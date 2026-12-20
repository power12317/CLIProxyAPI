package executor

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func (e *CodexWebsocketsExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	ctx = e.withCodexExtraUserAgents(ctx)
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	ctx = helps.WithCodexCommentaryPolicy(ctx, e.cfg)
	if opts.Alt == "responses/compact" {
		return e.CodexExecutor.executeCompact(ctx, auth, req, opts)
	}

	baseModel := thinking.ParseSuffix(req.Model).ModelName
	isCompat, errExpand := e.expandCodexResponsesCompaction(ctx, auth, &req, &opts, baseModel)
	if errExpand != nil {
		return resp, compactionExpandError(errExpand)
	}
	if e.shouldCompactCompatResponsesTrigger(isCompat, req, opts) {
		return e.CodexExecutor.executeCodexResponsesCompaction(ctx, auth, req, opts)
	}
	if errPrev := rejectSyntheticCompactionPreviousResponseID(ctx, req.Payload); errPrev != nil {
		return resp, errPrev
	}
	apiKey, baseURL := codexCredsForRequest(ctx, auth, opts.Headers)
	if errSIWC := ensureCodexSIWCCredentialsForRequest(ctx, auth, apiKey, opts.Headers); errSIWC != nil {
		return resp, errSIWC
	}
	useSIWC := codexUseSIWCForRequest(ctx, auth, opts.Headers)
	if baseURL == "" {
		if useSIWC {
			baseURL = defaultOpenAISIWCBaseURL
		} else {
			baseURL = "https://chatgpt.com/backend-api/codex"
		}
	}

	httpURL := strings.TrimSuffix(baseURL, "/") + "/responses"
	wsURL, err := buildCodexResponsesWebsocketURL(httpURL)
	if err != nil {
		return resp, err
	}

	executionSessionID := e.websocketSessionID(auth, req, opts, wsURL)
	var sess *codexWebsocketSession
	isEphemeralSession := false
	sessionLocked := false
	unlockSession := func() {
		if sess != nil && sessionLocked {
			sess.releaseRequest()
			sessionLocked = false
		}
	}
	if executionSessionID != "" {
		sess = e.getOrCreateSession(executionSessionID)
		if errAcquire := sess.acquireRequest(ctx); errAcquire != nil {
			return resp, errAcquire
		}
		sessionLocked = true
		defer unlockSession()
	} else {
		isEphemeralSession = true
		sess = newEphemeralCodexWebsocketSession()
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	ctx = helps.WithCodexOaiLBReporter(ctx, reporter)
	fellBackToHTTP := false
	defer func() {
		if !fellBackToHTTP && err != cliproxyexecutor.ErrCodexWebsocketFallback {
			reporter.TrackFailure(ctx, &err)
		}
	}()

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	nativeRequest := helps.IsNativeCodexRequest(req.Payload, opts)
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
	originalTranslated, body, updatesChanged, err := translateCodexRequestPairContext(ctx, from, to, targetModel, translateOriginalPayload, req.Payload, false, opts.Headers, isCompat)
	if err != nil {
		return resp, err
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
	if !cliproxyexecutor.DownstreamWebsocket(ctx) && codexHTTPToWebsocketsEnabled(auth) && (e.cfg == nil || !e.cfg.Codex.ForceWebsocket) {
		normalizeCodexHTTPOptionsDoc(doc, false)
	}
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)

	if err = helps.ApplyRequestThinkingDoc(doc, req, opts, from.String(), to.String(), e.Identifier(), updatesChanged); err != nil {
		return resp, err
	}
	body = doc.Bytes()

	requestPath := helps.PayloadRequestPath(opts)
	body = helps.NormalizeCodexServiceTier(body)
	body = helps.ApplyCodexFastMode(body, e.cfg)
	hasExplicitInstructions := ojson.GetBytes(req.Payload, "instructions").Exists() && strings.TrimSpace(ojson.GetBytes(req.Payload, "instructions").String()) != ""
	finalizePayload := helps.NewPayloadFinalizer(e.cfg, "codex-websockets", baseModel, to.String(), "", originalTranslated, req, opts, auth)
	body = helps.SetStringIfDifferent(body, "model", baseModel)
	body = helps.SetBoolIfDifferent(body, "stream", true)
	body, _ = ojson.DeleteBytes(body, "prompt_cache_retention")
	body, _ = ojson.DeleteBytes(body, "safety_identifier")
	toolHeaders := codexToolPolicyHeaders(auth, opts.Headers, baseModel)
	body = ensureWebSearchToolForHistory(body, opts.Headers)
	if !useSIWC {
		body = normalizeCodexInstructions(body, nativeRequest)
		if ojson.GetBytes(body, "client_metadata.ws_request_header_x_openai_internal_codex_responses_lite").Exists() {
			body = ensureCodexResponsesLiteMirror(body, toolHeaders)
		}
		body = helps.ReserveCodexSessionInstructions(ctx, body, req, opts, sess != nil && sess.sessionInstructions.Armed())
		body, err = applyCodexImageGenerationPolicy(body, baseModel, auth, e.cfg, toolHeaders, requestPath, officialCodexRequest, originalPayload)
		if err != nil {
			return resp, err
		}
	}
	body = normalizeCodexWebsocketParallelToolCalls(body, toolHeaders, officialCodexRequest)
	body = helps.NormalizeCodexToolSchemas(body)
	multiAgentV2Conflict := helps.HasCodexMultiAgentV2NamespaceConflict(body)
	body, optimizeMultiAgentV2 := helps.OptimizeCodexMultiAgentV2RequestForAuth(ctx, opts.Headers, body, e.cfg, auth, isCompat)
	body, replayScope, errReplay := applyCodexReasoningReplayCacheRequired(ctx, from, req, opts, body)
	if errReplay != nil {
		return resp, errReplay
	}
	doc = ojson.NewDoc(body)
	inputItems, _ := sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLItemsDoc(ctx, "codex websockets executor", doc, isCompat, targetModel, baseURL)

	wsHeaders, _, errPromptCache := applyCodexPromptCacheHeadersWithContextDoc(ctx, from, req, doc, opts.Headers)
	if errPromptCache != nil {
		return resp, errPromptCache
	}
	body = doc.Bytes()
	upstreamBody := body
	var oauthIdentity helps.CodexOAuthIdentity
	officialOAuthRequest := false
	if !useSIWC && helps.CodexAuthUsesOAuthCookieJar(auth) && helps.IsOfficialCodexRequest(upstreamBody) {
		upstreamBody, oauthIdentity, officialOAuthRequest = helps.ApplyCodexOAuthFidelity(upstreamBody, codexInstallationAccountID(auth), codexInstallationCredentialSystem(auth), codexDeviceConvergenceEnabled(e.cfg))
	}
	upstreamBody = ensureCodexResponsesLiteMirror(upstreamBody, toolHeaders)
	reporter.SetCodexFastMode(e.cfg)
	wsClientHeaders := helps.CodexWebsocketClientHeaders(ctx, opts.Headers)
	wsHeaders = applyCodexWebsocketHeaders(ctx, wsHeaders, auth, apiKey, e.cfg, nativeRequest, wsClientHeaders)
	helps.RestoreCodexMetadataHeaders(wsHeaders, upstreamBody)
	if officialOAuthRequest {
		ua, beta := codexHeaderDefaults(e.cfg, auth)
		helps.ApplyCodexOAuthWebsocketHeaders(wsHeaders, oauthIdentity, ua, beta)
		// Keep only one spelling of the routing session header on the wire.
		deleteHeaderCaseInsensitive(wsHeaders, "session_id")
	}
	if !useSIWC && (cliproxyexecutor.DownstreamWebsocket(ctx) || !codexHTTPToWebsocketsEnabled(auth) || (e.cfg != nil && e.cfg.Codex.ForceWebsocket) || officialOAuthRequest) {
		helps.RestoreCodexWebsocketIdentityHeaders(wsHeaders, wsClientHeaders, upstreamBody)
	}
	applyCodexConfiguredHeaderOverrides((&http.Request{Header: wsHeaders}).WithContext(ctx), auth, wsClientHeaders)
	if !officialOAuthRequest {
		ensureCodexResponsesLiteHeader(wsHeaders, upstreamBody)
	}
	turnState := helps.NewCodexTurnState(ctx, auth, wsURL, upstreamBody, wsHeaders, baseModel, opts.Headers)
	turnState.ApplyWebsocketHeaders(wsHeaders)
	upstreamBody = turnState.ApplyWebsocketBody(upstreamBody)
	if errTicket := helps.ApplyCodexTurnStateTicket(auth, e.cfg.Codex.EffectiveTurnStateTicket(), baseModel, wsHeaders); errTicket != nil {
		return resp, errTicket
	}
	upstreamBody = helps.ApplyCodexTurnStateTicketBody(auth, e.cfg.Codex.EffectiveTurnStateTicket(), baseModel, upstreamBody)
	doc = ojson.NewDoc(upstreamBody)
	sanitizeCachedCodexIDs(doc, body, upstreamBody, inputItems)
	upstreamBody = doc.Bytes()
	if useSIWC {
		upstreamBody = applyCodexSIWCWebsocketBodyRules(upstreamBody, hasExplicitInstructions, cliproxyexecutor.Options{KeepTopLevelEffort: thinking.HasThinkingSuffix(req.Model)})
	}
	doc = ojson.NewDoc(upstreamBody)
	sessionInstructions, errSession := e.prepareSessionInstructions(ctx, doc, auth, req, opts, sess, wsURL, useSIWC)
	if errSession != nil {
		return resp, errSession
	}
	finalizePayload.FinalizeDoc(doc)
	upstreamBody = doc.Bytes()
	if errFinal := sessionInstructions.ValidateOutbound(upstreamBody, from); errFinal != nil {
		return resp, errFinal
	}
	upstreamModel := strings.TrimSpace(ojson.GetBytes(upstreamBody, "model").String())
	if upstreamModel != "" && upstreamModel != baseModel {
		reporter.SetUpstreamModel(upstreamModel)
	}
	applyCodexRoutingHint(ctx, wsHeaders, auth, upstreamModel, upstreamBody, opts.Headers)
	reporter.SetCodexWebsocketMetadata(upstreamBody)
	applyModelHeaderOverrides(wsHeaders, upstreamModel)
	if errValidate := helps.ValidateCodexHostedImageGenerationDoc(ojson.NewDoc(upstreamBody), wsHeaders, e.cfg, !useSIWC && !codexAuthUsesAPIKey(auth)); errValidate != nil {
		return resp, errValidate
	}
	turnState.ObserveRequest(wsHeaders, upstreamBody)

	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}

	wsReqBody := frameCodexWebsocketRequestBody(upstreamBody)
	sess.setLogSessionID(turnState.SessionID())
	wsReqLog := helps.UpstreamRequestLog{
		URL:       wsURL,
		Method:    "WEBSOCKET",
		Headers:   wsHeaders.Clone(),
		Body:      sessionInstructions.LogBody(wsReqBody),
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	}

	var conn *websocket.Conn
	var closer *websocketConnectionCloser
	var respHS *http.Response
	var errDial error
	dialCtx := ctx
	if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) || sessionInstructions.ConnectionBound() {
		conn, closer = existingWebsocketSessionConn(sess, authID, wsURL, executionProxyURL(ctx, sess.effectiveConfig(authID, e.cfg), auth), useSIWC, helps.CodexConnectionFingerprint(auth, wsHeaders, executionProxyURL(ctx, sess.effectiveConfig(authID, e.cfg), auth)))
		if conn != nil {
			helps.RecordCodexOaiLBNode(ctx, sess.oaiLBNodeFor(conn))
		}
		if conn == nil {
			if errConn := sessionInstructions.OnConnection(nil); errConn != nil {
				return resp, errConn
			}
			return resp, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
		}
	} else {
		dialCtx = cliproxyexecutor.WithUpstreamAttemptTracker(ctx)
		conn, closer, respHS, errDial = e.ensureUpstreamConnWithSIWC(dialCtx, auth, sess, authID, wsURL, wsHeaders, useSIWC)
	}
	if errDial != nil {
		if errDial == cliproxyexecutor.ErrCodexWebsocketFallback {
			return resp, errDial
		}
		bodyErr := recordWebsocketDialFailure(ctx, e.cfg, wsReqLog, respHS, errDial)
		if opts.ExecutionLifecycle == nil && !cliproxyexecutor.RequiredUpstreamWebsocket(ctx) && ojson.GetBytes(req.Payload, "previous_response_id").String() == "" && !cliproxyexecutor.DownstreamWebsocket(ctx) && shouldFallbackCodexHTTPOnDialFailure(respHS) {
			fellBackToHTTP = true
			unlockSession()
			return e.CodexExecutor.Execute(ctx, auth, req, opts)
		}
		if respHS != nil && respHS.StatusCode == http.StatusUpgradeRequired {
			if cliproxyexecutor.UpstreamAttempted(dialCtx) {
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
			}
			return resp, statusErr{code: respHS.StatusCode, msg: string(bodyErr)}
		}
		if cliproxyexecutor.UpstreamAttempted(dialCtx) {
			cliproxyexecutor.MarkUpstreamAttempt(ctx)
		}
		if respHS != nil && respHS.StatusCode > 0 {
			return resp, newCodexStatusErrWithHeadersAndCooling(respHS.StatusCode, respHS.Header, bodyErr, e.modelLevelCooling())
		}
		return resp, errDial
	}
	if errConn := sessionInstructions.OnConnection(conn); errConn != nil {
		return resp, errConn
	}
	if errBind := sess.bindExecutionLifecycle(opts, conn, closer, req.Model); errBind != nil {
		unlockSession()
		closeWebsocketAfterBindFailure(sess, conn, closer)
		return resp, errBind
	}
	var upstreamHeaders http.Header
	if respHS != nil {
		upstreamHeaders = respHS.Header.Clone()
		if !cliproxyexecutor.DownstreamWebsocket(ctx) {
			stripWebsocketUpgradeResponseHeaders(upstreamHeaders)
		}
	}
	recordAPIWebsocketHandshake(ctx, e.cfg, respHS)
	if cliproxyexecutor.CodexTransport(ctx) == nil {
		turnState.ObserveResponse(respHS)
	}
	var continuation *helps.CodexContinuation
	if cliproxyexecutor.CodexTransport(ctx) != nil {
		continuation = sess.continuationFor(conn)
		wsReqBody = helps.CodexWebsocketTransportBody(continuation.Prepare(wsReqBody))
	}
	wsReqLog.Body = wsReqBody
	helps.RecordAPIWebsocketRequest(ctx, e.cfg, wsReqLog)
	helps.RecordCodexTurnStateTicketOnResponse(auth, e.cfg.Codex.EffectiveTurnStateTicket(), baseModel, respHS)
	defer turnState.LogResponse(ctx, e.cfg, true)
	reporter.StartResponseTTFT()
	if isEphemeralSession {
		defer func() {
			reason := "completed"
			if err != nil {
				reason = "error"
			}
			closeCodexWebsocketSession(sess, reason)
		}()
	}

	var readCh chan codexWebsocketRead
	if sess != nil {
		readCh = sess.activate(conn)
		defer func() {
			if sess.isTopicSession() && err != nil {
				e.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, "request_failed", err)
			}
			sess.clearActive(conn, readCh)
		}()
	}
	restoreMultiAgentV2 := !multiAgentV2Conflict && (optimizeMultiAgentV2 || sess.isMultiAgentV2Optimized(conn))

	effortUpdate := sess.inheritEffort(reporter, upstreamBody)
	sessionReceipt := sess.sessionInstructions.Sent(conn, sessionInstructions)
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	if errSend := writeCodexWebsocketRequest(ctx, sess, conn, closer, wsReqBody); errSend != nil {
		errSend = helps.GuardCodexWebsocketFailure(ctx, mapCodexWebsocketWriteError(sess, conn, errSend))
		if sess != nil && !isEphemeralSession {
			if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) {
				e.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, "send_error", errSend)
				if !shouldRetryCodexWebsocketSend(errSend) {
					helps.RecordAPIWebsocketError(ctx, e.cfg, "send", errSend)
					return resp, errSend
				}
				return resp, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
			}
			e.invalidateUpstreamConn(sess, conn, "send_error", errSend)
			helps.RecordAPIWebsocketError(ctx, e.cfg, "send", errSend)
			if !shouldRetryCodexWebsocketSend(errSend) {
				return resp, errSend
			}

			if errConn := sessionInstructions.OnConnection(nil); errConn != nil {
				return resp, errConn
			}

			// Retry once with a fresh websocket connection. This is mainly to handle
			// upstream closing the socket between sequential requests within the same
			// execution session.
			connRetry, closerRetry, respHSRetry, errDialRetry := e.ensureUpstreamConnWithSIWC(ctx, auth, sess, authID, wsURL, wsHeaders, useSIWC)
			if errDialRetry == nil && connRetry != nil {
				previousConn, previousReadCh := conn, readCh
				conn = connRetry
				closer = closerRetry
				reporter.SetCodexWebsocketMetadata(upstreamBody)
				effortUpdate = sess.inheritEffort(reporter, upstreamBody)
				if errBind := sess.bindExecutionLifecycle(opts, conn, closer, req.Model); errBind != nil {
					clearRetryActiveState(sess, previousConn, previousReadCh)
					unlockSession()
					closeWebsocketAfterBindFailure(sess, conn, closer)
					return resp, errBind
				}
				readCh = sess.activate(conn)
				restoreMultiAgentV2 = !multiAgentV2Conflict && (optimizeMultiAgentV2 || sess.isMultiAgentV2Optimized(conn))
				wsReqBodyRetry := frameCodexWebsocketRequestBody(upstreamBody)
				helps.RecordAPIWebsocketRequest(ctx, e.cfg, helps.UpstreamRequestLog{
					URL:       wsURL,
					Method:    "WEBSOCKET",
					Headers:   wsHeaders.Clone(),
					Body:      sessionInstructions.LogBody(wsReqBodyRetry),
					Provider:  e.Identifier(),
					AuthID:    authID,
					AuthLabel: authLabel,
					AuthType:  authType,
					AuthValue: authValue,
				})
				recordAPIWebsocketHandshake(ctx, e.cfg, respHSRetry)
				turnState.ObserveResponse(respHSRetry)
				helps.RecordCodexTurnStateTicketOnResponse(auth, e.cfg.Codex.EffectiveTurnStateTicket(), baseModel, respHSRetry)
				reporter.StartResponseTTFT()
				sessionReceipt = sess.sessionInstructions.Sent(conn, sessionInstructions)
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
				if errSendRetry := writeCodexWebsocketRequest(ctx, sess, conn, closer, wsReqBodyRetry); errSendRetry == nil {
					wsReqBody = wsReqBodyRetry
				} else {
					errSendRetry = mapCodexWebsocketWriteError(sess, connRetry, errSendRetry)
					e.invalidateUpstreamConn(sess, connRetry, "send_error", errSendRetry)
					helps.RecordAPIWebsocketError(ctx, e.cfg, "send_retry", errSendRetry)
					return resp, errSendRetry
				}
			} else {
				_ = recordWebsocketDialRetryFailure(ctx, e.cfg, wsReqLog, respHSRetry, errDialRetry)
				return resp, errDialRetry
			}
		} else {
			if sess != nil {
				e.invalidateUpstreamConn(sess, conn, "send_error", errSend)
				sess.clearActive(conn, readCh)
				if isEphemeralSession {
					closeCodexWebsocketSession(sess, "send_error")
				}
			}
			helps.RecordAPIWebsocketError(ctx, e.cfg, "send", errSend)
			return resp, errSend
		}
	}

	if optimizeMultiAgentV2 || multiAgentV2Conflict {
		sess.setMultiAgentV2Optimized(conn, optimizeMultiAgentV2 && !multiAgentV2Conflict)
	}

	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte
	sawOutputDelta := false
	for {
		if ctx != nil && ctx.Err() != nil {
			return resp, ctx.Err()
		}
		msgType, payload, errRead := readCodexWebsocketMessage(ctx, sess, conn, readCh)
		if errRead != nil {
			mappedErr := helps.GuardCodexWebsocketFailure(ctx, mapCodexWebsocketReadError(errRead))
			helps.RecordAPIWebsocketError(ctx, e.cfg, "read", mappedErr)
			return resp, mappedErr
		}
		if msgType != websocket.TextMessage {
			if msgType == websocket.BinaryMessage {
				err = fmt.Errorf("codex websockets executor: unexpected binary message")
				if sess != nil {
					e.invalidateUpstreamConn(sess, conn, "unexpected_binary", err)
				}
				helps.RecordAPIWebsocketError(ctx, e.cfg, "unexpected_binary", err)
				return resp, err
			}
			continue
		}

		payload = bytes.TrimSpace(payload)
		if len(payload) == 0 {
			continue
		}
		observeCodexTokenEvent(reporter, payload)
		turnState.ObserveEvent(payload)
		helps.RecordCodexTurnStateTicketOnEvent(auth, e.cfg.Codex.EffectiveTurnStateTicket(), baseModel, payload)
		helps.AppendCodexAPIWebsocketResponse(ctx, e.cfg, payload)
		helps.EmitWebSocketResponseEvent(ctx, opts, auth, e.Identifier(), req.Model, payload)
		payload = helps.RestoreCodexMultiAgentV2Response(payload, restoreMultiAgentV2)

		if wsErr, ok := parseCodexWebsocketErrorWithCooling(payload, e.modelLevelCooling()); ok {
			if sess != nil {
				e.invalidateUpstreamConn(sess, conn, "upstream_error", wsErr)
			}
			if errClearReplay := clearCodexReasoningReplayOnWebsocketError(ctx, replayScope, payload); errClearReplay != nil {
				return resp, errClearReplay
			}
			helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", wsErr)
			return resp, wsErr
		}
		if streamErr, terminalBody, ok := codexTerminalFailureErrWithCooling(payload, e.modelLevelCooling()); ok {
			if sess != nil {
				unlockSession()
				e.invalidateUpstreamConn(sess, conn, "terminal_failure", streamErr)
			}
			if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, streamErr.StatusCode(), terminalBody); errClearReplay != nil {
				return resp, errClearReplay
			}
			return resp, streamErr
		}

		sessionReceipt.Observe(payload)
		payload = normalizeCodexWebsocketCompletion(payload)
		eventType := ojson.GetBytesNoCopy(payload, "type").String()
		if helps.HasMeaningfulCodexOutputDelta(payload) {
			sawOutputDelta = true
		}
		switch eventType {
		case "response.output_item.done":
			collectCodexOutputItemDone(payload, outputItemsByIndex, &outputItemsFallback)
		case "response.completed", "response.done", "response.incomplete":
			continuation.Complete(upstreamBody, patchCodexCompletedOutput(payload, outputItemsByIndex, outputItemsFallback))
			if helps.IsCodexTerminalEmptyIncomplete(payload, len(outputItemsByIndex)+len(outputItemsFallback), sawOutputDelta) {
				if sess != nil {
					e.invalidateUpstreamConn(sess, conn, "terminal_empty_incomplete", nil)
					unlockSession()
				}
				streamErr := newCodexEmptyIncompleteStreamError()
				helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
				reporter.PublishFailure(ctx, streamErr)
				return resp, streamErr
			}
			sess.rememberEffort(payload, effortUpdate)
			payload = patchCodexCompletedOutput(payload, outputItemsByIndex, outputItemsFallback)
			if eventType != "response.incomplete" {
				cacheCodexReasoningReplayFromCompleted(replayScope, payload)
			}
			if detail, ok := helps.ParseCodexUsageWithOutputItems(payload, outputItemsByIndex, outputItemsFallback); ok {
				reporter.Publish(ctx, detail)
			} else {
				reporter.EnsurePublished(ctx)
			}
			publishCodexImageToolUsageWithOutputItems(ctx, reporter, body, payload, outputItemsByIndex, outputItemsFallback)
			var param any
			out := sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, originalPayload, body, payload, &param)
			if responseFormat == sdktranslator.FormatOpenAIResponse {
				out = helps.EnsureResponsesUsageDetails(out)
			}
			resp = cliproxyexecutor.Response{Payload: out, Incomplete: eventType == "response.incomplete", Headers: upstreamHeaders}
			return resp, nil
		}
	}
}
