package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/client/grokbuild"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

func (e *CodexExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	if codexvideo.Active(ctx) && (e.runtime == nil || codexvideo.File(ctx) == nil) {
		return codexvideo.Stream(ctx, func(ctx context.Context) ([]byte, error) {
			res, err := e.Execute(ctx, auth, req, opts)
			return res.Payload, err
		}), nil
	}
	auth = e.requestAuth(auth)
	ctx = e.withCodexExtraUserAgents(ctx)
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	ctx = helps.WithCodexCommentaryPolicy(ctx, e.cfg)
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusBadRequest, msg: "streaming not supported for /responses/compact"}
	}
	if isCodexOpenAIImageRequest(opts) {
		if errExpand := helps.ExpandRecognizedResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
			return nil, compactionExpandError(errExpand)
		}
		return e.executeOpenAIImageStream(ctx, auth, req, opts)
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	isCompat, errExpand := e.expandCodexResponsesCompaction(ctx, auth, &req, &opts, baseModel)
	if errExpand != nil {
		return nil, compactionExpandError(errExpand)
	}
	if e.shouldCompactCompatResponsesTrigger(isCompat, req, opts) {
		return e.executeCodexResponsesCompactionStream(ctx, auth, req, opts)
	}
	if errPrev := rejectSyntheticCompactionPreviousResponseID(ctx, req.Payload); errPrev != nil {
		return nil, errPrev
	}

	apiKey, baseURL := codexCredsForRequest(ctx, auth, opts.Headers)
	if errSIWC := ensureCodexSIWCCredentialsForRequest(ctx, auth, apiKey, opts.Headers); errSIWC != nil {
		return nil, errSIWC
	}
	if baseURL == "" {
		baseURL = "https://chatgpt.com/backend-api/codex"
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	preserveNativeOutput := helps.IsNativeCodexRequest(req.Payload, opts)
	isGrokClient := grokbuild.IsGrokClientContext(ctx, opts.Headers)
	to := sdktranslator.FromString("codex")
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	hasPayloadRules := helps.HasConfiguredPayloadRules(e.cfg)
	var translateOriginalPayload []byte
	if hasPayloadRules {
		translateOriginalPayload = originalPayload
	}
	officialCodexRequest := codexOfficialRequest(originalPayload, req.Payload)
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	originalTranslated, body, updatesChanged, err := e.translateRequestPair(from, to, targetModel, translateOriginalPayload, req.Payload, true, opts.Headers, isCompat, ctx)
	if err != nil {
		return nil, err
	}
	if hasPayloadRules {
		originalTranslated = helps.SetStringIfDifferent(originalTranslated, "model", baseModel)
	}
	doc := ojson.NewDoc(body)
	if shouldPreserveFullCodexOpenAIInclude(ctx, auth, baseURL, opts.Headers) {
		if hasPayloadRules {
			originalTranslated = helps.PreserveCodexOpenAIResponsesInclude(originalTranslated, originalPayload, from)
		}
		helps.PreserveCodexOpenAIResponsesIncludeDoc(doc, req.Payload, from)
	}
	if shouldNormalizeCodexInputAudioToDataURL(ctx, auth, baseURL, opts.Headers) {
		if hasPayloadRules {
			originalTranslated = helps.NormalizeCodexInputAudio(originalTranslated)
		}
		helps.NormalizeCodexInputAudioDoc(doc)
	}
	normalizeCodexOutputBudgetDoc(doc)
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)

	if err = e.applyRequestThinkingDoc(doc, req, opts, from.String(), to.String(), updatesChanged); err != nil {
		return nil, err
	}

	body = doc.Bytes()
	requestPath := helps.PayloadRequestPath(opts)
	body = e.normalizeServiceTier(body)
	body = helps.ApplyCodexFastMode(body, e.cfg)
	ctx = helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizer(e.cfg, e.Identifier(), baseModel, to.String(), "", originalTranslated, req, opts, auth))
	if e.runtime == nil {
		body, _ = ojson.DeleteBytes(body, "previous_response_id")
		body, _ = ojson.DeleteBytes(body, "generate")
		body, _ = ojson.DeleteBytes(body, "prompt_cache_retention")
		body, _ = ojson.DeleteBytes(body, "safety_identifier")
		reasoningSummaryDelivery := ojson.GetBytes(body, "stream_options.reasoning_summary_delivery")
		body, _ = ojson.DeleteBytes(body, "stream_options")
		if reasoningSummaryDelivery.Exists() {
			body, _ = ojson.SetBytes(body, "stream_options.reasoning_summary_delivery", reasoningSummaryDelivery.Value())
		}
	}
	body = helps.SetStringIfDifferent(body, "model", baseModel)
	if e.runtime != nil {
		body = helps.SetBoolIfDifferent(body, "stream", true)
	}
	useSIWC := codexUseSIWCForRequest(ctx, auth, opts.Headers)
	if !useSIWC {
		body = normalizeCodexInstructions(body, preserveNativeOutput)
	}
	toolHeaders := codexToolPolicyHeaders(auth, opts.Headers, baseModel)
	if e.runtime != nil {
		body = helps.ApplyCodexRuntimeImagePolicy(body, codexShouldStripImageGeneration(e.cfg, requestPath, auth))
	} else if !useSIWC {
		body = ensureWebSearchToolForHistory(body, opts.Headers)
		if ojson.GetBytes(body, "client_metadata.ws_request_header_x_openai_internal_codex_responses_lite").Exists() {
			body = ensureCodexResponsesLiteMirror(body, toolHeaders)
		}
		body = helps.ReserveCodexSessionInstructions(ctx, body, req, opts, false)
		body, err = applyCodexImageGenerationPolicy(body, baseModel, auth, e.cfg, toolHeaders, requestPath, officialCodexRequest, originalPayload)
		if err != nil {
			return nil, err
		}
		body = normalizeCodexParallelToolCalls(body, toolHeaders, officialCodexRequest)
		body = helps.NormalizeCodexToolSchemas(body)
	} else {
		body = ensureWebSearchToolForHistory(body, opts.Headers)
		hasExplicitInstructions := ojson.GetBytes(req.Payload, "instructions").Exists() && strings.TrimSpace(ojson.GetBytes(req.Payload, "instructions").String()) != ""
		body = applyCodexSIWCRequestBodyRules(body, hasExplicitInstructions, cliproxyexecutor.Options{KeepTopLevelEffort: thinking.HasThinkingSuffix(req.Model)})
		body = normalizeCodexParallelToolCalls(body, toolHeaders, officialCodexRequest)
		body = helps.NormalizeCodexToolSchemas(body)
	}
	body, optimizeMultiAgentV2 := helps.OptimizeCodexMultiAgentV2RequestForAuth(ctx, opts.Headers, body, e.cfg, auth, isCompat)
	body, replayScope, errReplay := applyCodexReasoningReplayCacheRequired(ctx, from, req, opts, body)
	if errReplay != nil {
		return nil, errReplay
	}
	var inputItems []ojson.Result
	if e.runtime == nil {
		doc = ojson.NewDoc(body)
		inputItems, _ = sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLItemsDoc(ctx, "codex executor", doc, isCompat, targetModel, baseURL)
		body = doc.Bytes()
	}
	var oauthIdentity helps.CodexOAuthIdentity
	officialOAuthRequest := false
	var fixedInstallationID string
	if !useSIWC && (helps.CodexAuthUsesOAuthCookieJar(auth) || e.runtime != nil) && helps.IsOfficialCodexRequest(body) {
		inputItems = nil
		body, oauthIdentity, officialOAuthRequest = helps.ApplyCodexOAuthFidelity(body, codexInstallationAccountID(auth), codexInstallationCredentialSystem(auth), codexDeviceConvergenceEnabled(e.cfg))
	}
	reporter.SetCodexFastMode(e.cfg)

	url := strings.TrimSuffix(baseURL, "/") + "/responses"
	httpReq, upstreamBody, err := e.prepareCachedRequestWithItems(ctx, from, url, req, body, inputItems, opts.Headers)
	if err != nil {
		return nil, err
	}
	upstreamBody = helps.ApplyCodexTurnStateTicketBody(auth, e.cfg.Codex.EffectiveTurnStateTicket(), baseModel, upstreamBody)
	if !officialOAuthRequest && !useSIWC {
		upstreamBody, fixedInstallationID, _, _ = helps.ApplyCodexInstallationIdentity(upstreamBody, codexInstallationAccountID(auth), codexInstallationCredentialSystem(auth), codexDeviceConvergenceEnabled(e.cfg))
	}
	doc = ojson.NewDoc(upstreamBody)
	sessionInstructions, errSession := helps.PrepareCodexExecutorSessionInstructions(ctx, doc, req, opts, e.runtime != nil, codexCompactionSummaryFromContext(ctx))
	if errSession != nil {
		return nil, errSession
	}
	helps.FinalizePayloadDoc(ctx, doc)
	upstreamBody = doc.Bytes()
	if errFinal := sessionInstructions.ValidateOutbound(upstreamBody, from); errFinal != nil {
		return nil, errFinal
	}
	turnStateBody := upstreamBody
	if !officialOAuthRequest {
		replaceCodexRequestBody(httpReq, e.codexWireBody(ctx, url, upstreamBody, auth, opts.Headers))
		alignCodexContentEncoding(httpReq)
	} else {
		encodedBody, errEncode := helps.EncodeCodexOAuthBody(upstreamBody)
		if errEncode != nil {
			return nil, fmt.Errorf("codex oauth: encode zstd body: %w", errEncode)
		}
		replaceCodexRequestBody(httpReq, encodedBody)
		httpReq.Header.Set("Content-Encoding", "zstd")
	}
	upstreamModel := strings.TrimSpace(ojson.GetBytes(turnStateBody, "model").String())
	if upstreamModel != "" && upstreamModel != baseModel {
		reporter.SetUpstreamModel(upstreamModel)
	}
	reporter.SetTranslatedReasoningEffort(turnStateBody, to.String())
	applyCodexHeaders(httpReq, auth, apiKey, true, e.cfg, opts.Headers)
	helps.RestoreCodexMetadataHeaders(httpReq.Header, turnStateBody)
	applyCodexRoutingHint(ctx, httpReq.Header, auth, upstreamModel, turnStateBody, opts.Headers)
	applyModelHeaderOverrides(httpReq.Header, upstreamModel)
	if officialOAuthRequest {
		configuredUA, configuredBeta := codexHeaderDefaults(e.cfg, auth)
		helps.ApplyCodexOAuthHeaders(httpReq.Header, oauthIdentity, true, configuredUA, configuredBeta)
		applyCodexConfiguredHeaderOverrides(httpReq, auth, opts.Headers)
		applyModelHeaderOverrides(httpReq.Header, upstreamModel)
		httpReq.Header.Del("Cookie")
		httpReq.Header.Set("Authorization", "Bearer "+helps.CodexOAuthAccessToken(auth))
		httpReq.Header.Set("Chatgpt-Account-Id", helps.CodexOAuthAccountID(auth))
	} else {
		if fixedInstallationID != "" && httpReq.Header.Get("X-Codex-Turn-Metadata") != "" {
			httpReq.Header.Set("X-Codex-Turn-Metadata", helps.RewriteCodexTurnMetadataInstallation(httpReq.Header.Get("X-Codex-Turn-Metadata"), fixedInstallationID))
		}
	}
	ensureCodexResponsesLiteHeader(httpReq.Header, turnStateBody)
	turnState := helps.NewCodexTurnState(ctx, auth, url, turnStateBody, httpReq.Header, baseModel, opts.Headers)
	turnState.ApplyHeaders(httpReq.Header)
	if errTicket := helps.ApplyCodexTurnStateTicket(auth, e.cfg.Codex.EffectiveTurnStateTicket(), baseModel, httpReq.Header); errTicket != nil {
		return nil, errTicket
	}
	if errValidate := helps.ValidateCodexHostedImageGenerationDoc(ojson.NewDoc(turnStateBody), httpReq.Header, e.cfg, !useSIWC && !codexAuthUsesAPIKey(auth)); errValidate != nil {
		return nil, errValidate
	}
	if e.runtime != nil {
		ctx = sessionInstructions.RuntimeContext(ctx)
		return e.runtime.executeStreamViaMaster(ctx, auth, req, opts, reporter, turnStateBody, optimizeMultiAgentV2, replayScope)
	}
	turnState.ObserveRequest(httpReq.Header, nil)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      sessionInstructions.LogBody(upstreamBody),
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClientRoundTripOnly(httpClient)
	buffering := e.cfg != nil && e.cfg.Codex.StreamBootstrapBuffering
	var bootstrapTimeout time.Duration
	var bootstrapStart time.Time
	if buffering {
		bootstrapTimeout = e.cfg.Codex.StreamBootstrapTimeoutDuration()
	}
	// Start the bootstrap clock at response headers, before decoding may read body bytes.
	responseReady := func(response *http.Response) {
		if buffering && response.StatusCode >= 200 && response.StatusCode < 300 {
			bootstrapStart = nowCodexBootstrap()
		}
	}
	prepareHeaders := func(request *http.Request) {
		request.Header = httpReq.Header.Clone()
		alignCodexContentEncoding(request)
	}
	httpResp, err := doCodexRequest(httpClient, httpReq, upstreamBody, prepareHeaders, responseReady)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	turnState.ObserveResponse(httpResp)
	helps.RecordCodexTurnStateTicketOnResponse(auth, e.cfg.Codex.EffectiveTurnStateTicket(), baseModel, httpResp)
	turnState.LogResponse(ctx, e.cfg, false)
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		data, readErr := io.ReadAll(httpResp.Body)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("codex executor: close response body error: %v", errClose)
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, data)
		if readErr != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, readErr)
			return nil, readErr
		}
		if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, httpResp.StatusCode, data); errClearReplay != nil {
			return nil, errClearReplay
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), data))
		err = newCodexStatusErrWithHeadersAndCooling(httpResp.StatusCode, httpResp.Header, data, e.modelLevelCooling())
		return nil, err
	}

	bufferedFrames := 0
	bufferedBytes := 0
	budgetExhausted := false
	exhaustedReason := ""

	scanner := helps.NewCodexSSEScanner(ctx, httpResp.Body, 52_428_800) // 50MB
	scanner.SetOnLine(func(rawLine []byte) {
		helps.AppendAPIResponseChunk(ctx, e.cfg, rawLine)
	})
	if buffering {
		scanner.SetBudgetChecker(func(line []byte, heldLines, heldBytes int) bool {
			timeSinceStart := nowCodexBootstrap().Sub(bootstrapStart)
			if bootstrapTimeout > 0 && timeSinceStart >= bootstrapTimeout {
				budgetExhausted = true
				exhaustedReason = "time budget"
				return true
			}
			if bufferedFrames+heldLines >= codexBootstrapMaxBufferedFrames {
				budgetExhausted = true
				exhaustedReason = "frame budget"
				return true
			}
			if bufferedBytes+heldBytes >= codexBootstrapMaxBufferedBytes {
				budgetExhausted = true
				exhaustedReason = "byte budget"
				return true
			}
			return false
		})
	}
	claudeInputTokens := helps.NewClaudeInputTokenState(from, to, responseFormat, originalPayload)
	var param any
	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte

	var bufferedChunks [][]byte
	var initialChunks [][]byte
	streamStarted := false
	immediateTerminal := false
	immediateIncomplete := false
	// bootstrapTerminalErr holds a non-overload terminal failure seen while buffering. It is
	// delivered as an in-stream chunk after the buffered handshake so downstream behaviour stays
	// identical to the unbuffered path instead of silently turning into a credential failover.
	var bootstrapTerminalErr error

	closeBootstrapBody := func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("codex executor: close response body error: %v", errClose)
		}
	}

	sawOutputDelta := false
	if buffering {
		for scanner.Scan() {
			line := scanner.Bytes()
			if budgetExhausted {
				helps.LogWithRequestID(ctx).Debugf("codex executor: bootstrap %s exhausted after %d lines / %d bytes / %v, releasing stream without overload probing", exhaustedReason, bufferedFrames, bufferedBytes, nowCodexBootstrap().Sub(bootstrapStart))
				initialChunks = nil
				streamStarted = true
				break
			}
			var translatedLine []byte
			isHandshake := false
			terminalSuccess := false

			if transformed, ok := grokbuild.TransformKeepaliveSSELine(line, isGrokClient); ok {
				translatedLine = transformed
				isHandshake = true
			} else if bytes.HasPrefix(line, dataTag) {
				data := bytes.TrimSpace(line[5:])
				data = helps.RestoreCodexMultiAgentV2Response(data, optimizeMultiAgentV2)
				observeCodexTokenEvent(reporter, data)
				translatedLine = append([]byte("data: "), data...)
				eventType := ojson.GetBytesNoCopy(data, "type").String()
				if streamErr, terminalBody, ok := codexTerminalFailureErrWithCooling(data, e.modelLevelCooling()); ok {
					closeBootstrapBody()
					if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, streamErr.StatusCode(), terminalBody); errClearReplay != nil {
						helps.RecordAPIResponseError(ctx, e.cfg, errClearReplay)
						reporter.PublishFailure(ctx, errClearReplay)
						return nil, errClearReplay
					}
					helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
					reporter.PublishFailure(ctx, streamErr)
					overloadFailover := isCodexOverloadBootstrapFailure(terminalBody)
					accountQuotaFailover := isCodexAccountQuotaError(terminalBody)
					if overloadFailover || accountQuotaFailover {
						timeSinceStart := nowCodexBootstrap().Sub(bootstrapStart)
						timeoutReached := bootstrapTimeout > 0 && timeSinceStart >= bootstrapTimeout
						if !timeoutReached {
							// Transient capacity or account-wide quota rejection smuggled into
							// an HTTP 200 stream. Fail the attempt before the downstream headers are
							// committed so the conductor can transparently retry on another credential,
							// and report the status the upstream refused to put on the wire.
							if accountQuotaFailover {
								helps.LogWithRequestID(ctx).Debugf("codex executor: bootstrap account quota rejection after %d buffered lines, failing over", bufferedFrames)
								return nil, streamErr
							}
							helps.LogWithRequestID(ctx).Debugf("codex executor: bootstrap overload rejection after %d buffered lines, failing over", bufferedFrames)
							if streamErr.StatusCode() == http.StatusTooManyRequests && streamErr.RetryAfter() != nil {
								return nil, streamErr
							}
							return nil, newCodexBootstrapOverloadErrWithRetryAfter(terminalBody, streamErr.RetryAfter())
						}
						helps.LogWithRequestID(ctx).Debugf("codex executor: bootstrap overload rejection after %d lines / %v, time budget exhausted; delivering in-stream", bufferedFrames, timeSinceStart)
					}
					bootstrapTerminalErr = streamErr
					break
				}
				if helps.HasMeaningfulCodexOutputDelta(data) {
					sawOutputDelta = true
				}
				if helps.IsCodexTerminalEmptyIncomplete(data, len(outputItemsByIndex)+len(outputItemsFallback), sawOutputDelta) {
					closeBootstrapBody()
					streamErr := newCodexEmptyIncompleteStreamError()
					helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
					reporter.PublishFailure(ctx, streamErr)
					// Not an overload rejection, so it keeps its in-stream delivery: flush what is
					// held and hand the error downstream, matching the websocket executor and the
					// contract that only overload and rate-limit rejections fail the attempt over.
					// The conductor commits a stream once it has seen a payload, so this only takes
					// effect for downstream formats that render the held frames into a chunk.
					bootstrapTerminalErr = streamErr
					break
				}
				if isCodexBootstrapBufferableEvent(eventType, data) {
					isHandshake = true
				}
				switch eventType {
				case "response.output_item.done":
					collectCodexOutputItemDone(data, outputItemsByIndex, &outputItemsFallback)
				case "response.completed", "response.incomplete", "response.done":
					terminalSuccess = true
					immediateIncomplete = eventType == "response.incomplete"
					data = normalizeCodexWebsocketCompletion(data)
					if detail, ok := helps.ParseCodexUsageWithOutputItems(data, outputItemsByIndex, outputItemsFallback); ok {
						reporter.Publish(ctx, detail)
					} else {
						reporter.EnsurePublished(ctx)
					}
					publishCodexImageToolUsageWithOutputItems(ctx, reporter, body, data, outputItemsByIndex, outputItemsFallback)
					if !preserveNativeOutput {
						data = patchCodexCompletedOutput(data, outputItemsByIndex, outputItemsFallback)
					}
					if eventType == "response.completed" || eventType == "response.done" {
						cacheCodexReasoningReplayFromCompleted(replayScope, data)
					}
					translatedLine = append([]byte("data: "), data...)
				}
			} else {
				// Lines that are not data: frames - SSE comments, event:, id:, retry: and the blank
				// separator - carry no event to check against the allow-list, so they are held with
				// the frame they belong to. They spend the same budgets.
				// Non-data lines also need owned storage before translation can retain them.
				translatedLine = bytes.Clone(line)
				isHandshake = true
			}

			chunks := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, originalPayload, body, translatedLine, &param, claudeInputTokens)
			if isHandshake && !terminalSuccess {
				rawLineCount := scanner.RawLines()
				frameBytes := scanner.RawBytes()
				for i := range chunks {
					frameBytes += len(chunks[i])
				}
				timeSinceStart := nowCodexBootstrap().Sub(bootstrapStart)
				timeoutReached := bootstrapTimeout > 0 && timeSinceStart >= bootstrapTimeout
				totalFrames := bufferedFrames + scanner.HeldLines() + rawLineCount
				totalBytes := bufferedBytes + scanner.HeldBytes() + frameBytes
				if !timeoutReached && totalFrames <= codexBootstrapMaxBufferedFrames && totalBytes <= codexBootstrapMaxBufferedBytes {
					bufferedFrames += rawLineCount
					bufferedBytes += frameBytes
					bufferedChunks = append(bufferedChunks, chunks...)
					continue
				}
				exhausted := "frame budget"
				if timeoutReached {
					exhausted = "time budget"
				} else if totalFrames > codexBootstrapMaxBufferedFrames {
					exhausted = "frame budget"
				} else {
					exhausted = "byte budget"
				}
				helps.LogWithRequestID(ctx).Debugf("codex executor: bootstrap %s exhausted after %d lines / %d bytes / %v, releasing stream without overload probing", exhausted, bufferedFrames, bufferedBytes, timeSinceStart)
			}

			initialChunks = chunks
			streamStarted = true
			if terminalSuccess {
				immediateTerminal = true
			}
			break
		}
		scanner.SetBudgetChecker(nil)

		if !streamStarted && bootstrapTerminalErr == nil {
			closeBootstrapBody()
			if errScan := scanner.Err(); errScan != nil {
				// A cancelled downstream request must not be recorded as an upstream failure or
				// penalise the credential; mirror the unbuffered goroutine's guard.
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				helps.RecordAPIResponseError(ctx, e.cfg, errScan)
				reporter.PublishFailure(ctx, errScan)
				return nil, errScan
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if len(bufferedChunks) == 0 && len(initialChunks) == 0 {
				emptyErr := statusErr{code: http.StatusBadGateway, msg: "upstream stream closed before first payload"}
				helps.RecordAPIResponseError(ctx, e.cfg, emptyErr)
				reporter.PublishFailure(ctx, emptyErr)
				closedCh := make(chan cliproxyexecutor.StreamChunk)
				close(closedCh)
				return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: closedCh}, nil
			}
			streamErr := newCodexIncompleteStreamError()
			helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
			reporter.PublishFailure(ctx, streamErr)
			return nil, streamErr
		}
	}

	chanCapacity := len(bufferedChunks) + len(initialChunks)
	if bootstrapTerminalErr != nil || (immediateIncomplete && len(initialChunks) == 0) {
		chanCapacity++
	}
	out := make(chan cliproxyexecutor.StreamChunk, chanCapacity)
	for _, chunk := range bufferedChunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk}
	}
	for _, chunk := range initialChunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk, Incomplete: immediateIncomplete}
	}
	if immediateIncomplete && len(initialChunks) == 0 {
		out <- cliproxyexecutor.StreamChunk{Incomplete: true}
	}
	if bootstrapTerminalErr != nil {
		// Buffered handshake payloads are flushed first so the conductor observes a committed
		// stream and delivers this failure in-stream, exactly as the unbuffered path would.
		out <- cliproxyexecutor.StreamChunk{Err: bootstrapTerminalErr}
		close(out)
		return &cliproxyexecutor.StreamResult{Headers: helps.StripCodexInternalResponseHeaders(httpResp.Header), Chunks: out}, nil
	}
	if immediateTerminal {
		closeBootstrapBody()
		close(out)
		return &cliproxyexecutor.StreamResult{Headers: helps.StripCodexInternalResponseHeaders(httpResp.Header), Chunks: out}, nil
	}

	emittedCount := 0
	for _, chunk := range bufferedChunks {
		if len(chunk) > 0 {
			emittedCount++
		}
	}
	for _, chunk := range initialChunks {
		if len(chunk) > 0 {
			emittedCount++
		}
	}
	go func() {
		defer close(out)
		defer func() {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("codex executor: close response body error: %v", errClose)
			}
		}()
		for scanner.Scan() {
			line := scanner.Bytes()
			var translatedLine []byte
			terminalSuccess := false
			isIncompleteEvent := false

			if transformed, ok := grokbuild.TransformKeepaliveSSELine(line, isGrokClient); ok {
				translatedLine = transformed
			} else if bytes.HasPrefix(line, dataTag) {
				data := bytes.TrimSpace(line[5:])
				data = helps.RestoreCodexMultiAgentV2Response(data, optimizeMultiAgentV2)
				observeCodexTokenEvent(reporter, data)
				translatedLine = append([]byte("data: "), data...)
				eventType := ojson.GetBytesNoCopy(data, "type").String()
				if streamErr, terminalBody, ok := codexTerminalFailureErrWithCooling(data, e.modelLevelCooling()); ok {
					if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, streamErr.StatusCode(), terminalBody); errClearReplay != nil {
						helps.RecordAPIResponseError(ctx, e.cfg, errClearReplay)
						reporter.PublishFailure(ctx, errClearReplay)
						select {
						case out <- cliproxyexecutor.StreamChunk{Err: errClearReplay}:
						case <-ctx.Done():
						}
						return
					}
					helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
					reporter.PublishFailure(ctx, streamErr)
					select {
					case out <- cliproxyexecutor.StreamChunk{Err: streamErr}:
					case <-ctx.Done():
					}
					return
				}
				if helps.HasMeaningfulCodexOutputDelta(data) {
					sawOutputDelta = true
				}
				if helps.IsCodexTerminalEmptyIncomplete(data, len(outputItemsByIndex)+len(outputItemsFallback), sawOutputDelta) {
					streamErr := newCodexEmptyIncompleteStreamError()
					helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
					reporter.PublishFailure(ctx, streamErr)
					select {
					case out <- cliproxyexecutor.StreamChunk{Err: streamErr}:
					case <-ctx.Done():
					}
					return
				}
				switch eventType {
				case "response.output_item.done":
					collectCodexOutputItemDone(data, outputItemsByIndex, &outputItemsFallback)
				case "response.completed", "response.incomplete", "response.done":
					terminalSuccess = true
					isIncompleteEvent = eventType == "response.incomplete"
					data = normalizeCodexWebsocketCompletion(data)
					if detail, ok := helps.ParseCodexUsageWithOutputItems(data, outputItemsByIndex, outputItemsFallback); ok {
						reporter.Publish(ctx, detail)
					} else {
						reporter.EnsurePublished(ctx)
					}
					publishCodexImageToolUsageWithOutputItems(ctx, reporter, body, data, outputItemsByIndex, outputItemsFallback)
					if !preserveNativeOutput {
						data = patchCodexCompletedOutput(data, outputItemsByIndex, outputItemsFallback)
					}
					if eventType == "response.completed" || eventType == "response.done" {
						cacheCodexReasoningReplayFromCompleted(replayScope, data)
					}
					translatedLine = append([]byte("data: "), data...)
				}
			} else {
				translatedLine = bytes.Clone(line)
			}

			chunks := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, originalPayload, body, translatedLine, &param, claudeInputTokens)
			for i := range chunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunks[i], Incomplete: isIncompleteEvent}:
					if len(chunks[i]) > 0 {
						emittedCount++
					}
				case <-ctx.Done():
					return
				}
			}
			if terminalSuccess {
				if isIncompleteEvent && len(chunks) == 0 {
					select {
					case out <- cliproxyexecutor.StreamChunk{Incomplete: true}:
					case <-ctx.Done():
					}
				}
				return
			}
		}
		if errScan := scanner.Err(); errScan != nil {
			if ctx.Err() != nil {
				return
			}
			helps.RecordAPIResponseError(ctx, e.cfg, errScan)
		}
		if emittedCount == 0 {
			emptyErr := statusErr{code: http.StatusBadGateway, msg: "upstream stream closed before first payload"}
			helps.RecordAPIResponseError(ctx, e.cfg, emptyErr)
			reporter.PublishFailure(ctx, emptyErr)
			return
		}
		streamErr := newCodexIncompleteStreamError()
		helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
		reporter.PublishFailure(ctx, streamErr)
		select {
		case out <- cliproxyexecutor.StreamChunk{Err: streamErr}:
		case <-ctx.Done():
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: helps.StripCodexInternalResponseHeaders(httpResp.Header), Chunks: out}, nil
}
