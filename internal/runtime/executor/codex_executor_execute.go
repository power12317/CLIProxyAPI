package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

type codexCompactionSummaryContextKey struct{}

type codexCompactionSummaryState struct {
	provider       string
	baseModel      string
	compactionOpts cliproxyexecutor.Options
	decision       cliproxyexecutor.CompactionHookResponse
}

func withCodexCompactionSummary(ctx context.Context, provider, baseModel string, compactionOpts cliproxyexecutor.Options, decision cliproxyexecutor.CompactionHookResponse) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	decisionCopy := decision
	decisionCopy.Headers = decision.Headers.Clone()
	return context.WithValue(ctx, codexCompactionSummaryContextKey{}, &codexCompactionSummaryState{
		provider:       provider,
		baseModel:      baseModel,
		compactionOpts: compactionOpts,
		decision:       decisionCopy,
	})
}

func withoutCodexCompactionSummary(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, codexCompactionSummaryContextKey{}, (*codexCompactionSummaryState)(nil))
}

func codexCompactionSummaryStateFromContext(ctx context.Context) *codexCompactionSummaryState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(codexCompactionSummaryContextKey{}).(*codexCompactionSummaryState)
	return state
}

func codexCompactionSummaryFromContext(ctx context.Context) bool {
	return codexCompactionSummaryStateFromContext(ctx) != nil
}

func rejectSyntheticCompactionPreviousResponseID(ctx context.Context, payload []byte) error {
	prevID := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "previous_response_id").String())
	if !helps.RecognizedResponsesCompactionResponseID(prevID) {
		return nil
	}
	if cliproxyexecutor.DownstreamWebsocket(ctx) {
		return &cliproxyexecutor.UpstreamWebsocketTurnError{
			FullContextRequired: true,
			EventID:             strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(payload, "event_id").String())),
		}
	}
	return statusErr{
		code: http.StatusBadRequest,
		msg:  "previous_response_id references a local compaction response; resend full conversation input without previous_response_id",
	}
}

func validateCodexLocalCompactionSource(ctx context.Context, payload []byte) error {
	prevID := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "previous_response_id").String())
	reqType := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "type").String())
	if prevID != "" || reqType == "response.append" {
		if cliproxyexecutor.DownstreamWebsocket(ctx) {
			return &cliproxyexecutor.UpstreamWebsocketTurnError{
				FullContextRequired: true,
				EventID:             strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(payload, "event_id").String())),
			}
		}
		return statusErr{
			code: http.StatusBadRequest,
			msg:  "local summary compaction requires full conversation input without previous_response_id",
		}
	}
	if !helps.HasResponsesCompactionConversationInput(payload) {
		return statusErr{
			code: http.StatusBadRequest,
			msg:  "local summary compaction requires non-empty conversation input",
		}
	}
	return nil
}

func (e *CodexExecutor) expandCodexResponsesCompaction(ctx context.Context, auth *cliproxyauth.Auth, req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options, baseModel string) (bool, error) {
	if req == nil || opts == nil {
		return false, nil
	}
	isCompat := e.resolveCodexModelIsCompat(auth, *req, baseModel)
	if e.runtime == nil && isCompat && opts.SourceFormat == sdktranslator.FormatOpenAIResponse && opts.Alt != "responses/compact" {
		return true, helps.ExpandResponsesCompactionCapsulesWithContext(ctx, req, opts, e.Identifier())
	}
	return isCompat, helps.ExpandRecognizedResponsesCompactionCapsulesWithContext(ctx, req, opts, e.Identifier())
}

func (e *CodexExecutor) shouldCompactCompatResponsesTrigger(isCompat bool, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	return e.runtime == nil && isCompat && opts.SourceFormat == sdktranslator.FormatOpenAIResponse && opts.Alt != "responses/compact" && helps.HasResponsesCompactionTriggerRequest(req, opts)
}

func (e *CodexExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	auth = e.requestAuth(auth)
	ctx = e.withCodexExtraUserAgents(ctx)
	if codexvideo.Active(ctx) && codexvideo.File(ctx) == nil {
		if e.runtime == nil && !cliproxyauth.SupportsCodexVideo(ctx, auth, opts.Headers) {
			return resp, codexvideo.ErrUnsupported
		}
		client, converted, errClient := codexvideo.PrepareClient(req.Payload)
		if errClient != nil {
			return resp, codexvideo.ErrUnsupported
		}
		if !codexvideo.Claim(ctx) {
			return resp, codexvideo.ErrReplay
		}
		req.Payload, opts.OriginalRequest = converted, converted
		resp, err = e.executeTurn(ctx, auth, req, opts, nil)
		if err == nil {
			resp.Payload, err = client.Restore(resp.Payload)
		}
		return resp, err
	}
	if e.runtime != nil || codexvideo.File(ctx) == nil {
		return e.executeTurn(ctx, auth, req, opts, nil)
	}
	// Bind upload, viewing and inference to this exact OAuth selection. In
	// particular, never forward a video to a configured OpenAI-compatible URL.
	if !cliproxyauth.SupportsCodexVideo(ctx, auth, opts.Headers) || opts.SourceFormat != sdktranslator.FormatOpenAIResponse {
		return resp, codexvideo.ErrUnsupported
	}
	token, _ := codexCredsForRequest(ctx, auth, opts.Headers)
	account, _ := auth.Metadata["account_id"].(string)
	if strings.TrimSpace(token) == "" || strings.TrimSpace(account) == "" {
		return resp, codexvideo.ErrUnsupported
	}
	remote := codexvideo.Remote{Client: helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0), Token: token, AccountID: account}
	payload, err := codexvideo.Run(ctx, req.Payload, remote, func(body []byte, video *codexvideo.Turn) ([]byte, error) {
		req.Payload, opts.OriginalRequest = body, body
		turn, errTurn := e.executeTurn(ctx, auth, req, opts, video)
		resp = turn
		if turn.Incomplete && errTurn == nil {
			return nil, newCodexIncompleteStreamError()
		}
		return turn.Payload, errTurn
	})
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	resp.Payload = payload
	return resp, nil
}

func (e *CodexExecutor) executeTurn(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, video *codexvideo.Turn) (resp cliproxyexecutor.Response, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	ctx = helps.WithCodexCommentaryPolicy(ctx, e.cfg)
	if opts.Alt == "responses/compact" {
		return e.executeCompact(ctx, auth, req, opts)
	}
	if isCodexOpenAIImageRequest(opts) {
		if errExpand := helps.ExpandRecognizedResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
			return resp, compactionExpandError(errExpand)
		}
		return e.executeOpenAIImage(ctx, auth, req, opts)
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	isCompat, errExpand := e.expandCodexResponsesCompaction(ctx, auth, &req, &opts, baseModel)
	if errExpand != nil {
		return resp, compactionExpandError(errExpand)
	}
	if !codexCompactionSummaryFromContext(ctx) && e.shouldCompactCompatResponsesTrigger(isCompat, req, opts) {
		return e.executeCodexResponsesCompaction(ctx, auth, req, opts)
	}
	if errPrev := rejectSyntheticCompactionPreviousResponseID(ctx, req.Payload); errPrev != nil {
		return resp, errPrev
	}

	apiKey, baseURL := codexCredsForRequest(ctx, auth, opts.Headers)
	if errSIWC := ensureCodexSIWCCredentialsForRequest(ctx, auth, apiKey, opts.Headers); errSIWC != nil {
		return resp, errSIWC
	}
	if baseURL == "" {
		baseURL = "https://chatgpt.com/backend-api/codex"
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("codex")
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	useSIWC := codexUseSIWCForRequest(ctx, auth, opts.Headers)
	isCompactionSummary := codexCompactionSummaryFromContext(ctx)

	hasPayloadRules, useDocForOriginalTools := prepareCodexOriginalPayloadMode(e.cfg, e.Identifier(), baseModel, to.String(), originalPayload, req.Payload, req, opts, auth, !useSIWC && video == nil && !isCompactionSummary)
	var translateOriginalPayload []byte
	if hasPayloadRules {
		translateOriginalPayload = originalPayload
	}
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	originalTranslated, doc, inputItems, updatesChanged, err := e.translateHTTPDoc(ctx, from, to, targetModel, translateOriginalPayload, req.Payload, false, opts.Headers, isCompat)
	if err != nil {
		return resp, err
	}
	if hasPayloadRules {
		originalTranslated = helps.SetStringIfDifferent(originalTranslated, "model", baseModel)
	}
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
		inputItems, _ = helps.NormalizeCodexInputAudioDocWithItems(doc, inputItems)
	}
	normalizeCodexOutputBudgetDoc(doc)
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)

	var persistent *helps.CodexPersistentTurn
	if e.runtime != nil {
		inputItems = nil
		persistent, err = helps.ApplyCodexRuntimeThinkingDoc(ctx, doc, req, opts, to, updatesChanged)
	} else {
		persistent, inputItems, err = helps.ApplyCodexRequestThinkingDocWithItemsContext(ctx, doc, inputItems, req, opts, to, codexTargetsChatGPTBackend(ctx, auth, baseURL, opts.Headers), updatesChanged)
	}
	if err != nil {
		return resp, err
	}

	var originalDoc *ojson.Doc
	if useDocForOriginalTools {
		originalDoc = doc
	}
	if e.runtime != nil {
		helps.NormalizeCodexRuntimeServiceTierDoc(doc)
	} else {
		helps.NormalizeCodexServiceTierDoc(doc)
	}
	helps.ApplyCodexFastModeDoc(doc, e.cfg)
	requestCtx := helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizerWithOriginalDoc(e.cfg, e.Identifier(), baseModel, to.String(), "", originalTranslated, originalDoc, req, opts, auth))
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	toolHeaders := codexToolPolicyHeaders(auth, opts.Headers, baseModel)
	instructionsResult := ojson.GetBytesNoCopy(req.Payload, "instructions")
	explicit := instructionsResult.Exists() && strings.TrimSpace(instructionsResult.String()) != ""
	if e.runtime == nil {
		_ = doc.Delete("previous_response_id")
		normalizeCodexHTTPOptionsDoc(doc, false)
	}
	helps.SetBoolIfDifferentDoc(doc, "stream", true)
	if !useSIWC {
		normalizeCodexInstructionsDoc(doc, helps.IsNativeCodexRequest(req.Payload, opts))
	}
	if e.runtime != nil {
		doc = ojson.NewDoc(helps.ApplyCodexRuntimeImagePolicy(doc.Bytes(), codexShouldStripImageGeneration(e.cfg, helps.PayloadRequestPath(opts), auth)))
		inputItems = nil
	} else {
		if video == nil && !isCompactionSummary {
			inputItems, _ = ensureWebSearchToolForHistoryDocWithItems(doc, inputItems, opts.Headers)
			if !useSIWC {
				doc, inputItems, err = applyCodexToolPolicyDoc(ctx, doc, inputItems, auth, e.cfg, toolHeaders, baseModel, req, opts, originalPayload, false)
				if err != nil {
					return resp, err
				}
			}
		}
		if useSIWC {
			inputItems, _ = applyCodexSIWCRequestBodyRulesDocWithItems(doc, inputItems, explicit, cliproxyexecutor.Options{KeepTopLevelEffort: thinking.HasThinkingSuffix(req.Model)})
		}
		if isCodexResponsesLiteRequestDoc(doc, toolHeaders) {
			helps.SetBoolIfDifferentDoc(doc, "parallel_tool_calls", false)
		}
		helps.NormalizeCodexToolSchemasDoc(doc)
	}
	inputItems, optimizeMultiAgentV2, collaboration, errCollab := helps.PrepareCodexCollaboration(doc, inputItems, ctx, opts.Headers, e.cfg, auth, isCompat, useSIWC)
	if errCollab != nil {
		return resp, errCollab
	}
	replayScope, replayChanged, errReplay := applyCodexReasoningReplayCacheRequiredDocWithItems(ctx, from, req, opts, doc, inputItems)
	if errReplay != nil {
		return resp, errReplay
	}
	if replayChanged {
		inputItems = nil
	}
	replayScope.persistent = persistent
	if e.runtime == nil {
		inputItems, _ = sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLItemsDocWithItems(ctx, "codex executor", doc, inputItems, isCompat, targetModel, baseURL)
	}
	var oauthIdentity helps.CodexOAuthIdentity
	officialOAuthRequest := false
	var fixedInstallationID string
	if !useSIWC && (helps.CodexAuthUsesOAuthCookieJar(auth) || e.runtime != nil) && doc.Get("client_metadata.x-codex-turn-metadata").Exists() {
		var projected []byte
		projected, oauthIdentity, officialOAuthRequest = helps.ApplyCodexOAuthFidelity(doc.Bytes(), codexInstallationAccountID(auth), codexInstallationCredentialSystem(auth), codexDeviceConvergenceEnabled(e.cfg))
		doc = ojson.NewDoc(projected)
		inputItems = nil
	}
	reporter.SetCodexFastMode(e.cfg)
	url := strings.TrimSuffix(baseURL, "/") + "/responses"
	if t := e.cfg.Codex.EffectiveTurnStateTicket(); t.Enabled && !codexAuthUsesAPIKey(auth) {
		meta := helps.ApplyCodexTurnStateTicketBody(auth, t, baseModel, codexRequestMetadata(doc))
		if v := ojson.GetBytesNoCopy(meta, "client_metadata.x-codex-turn-state"); v.Exists() {
			_ = doc.SetRaw("client_metadata.x-codex-turn-state", v.Raw)
		}
	}
	if !officialOAuthRequest && !useSIWC && (doc.Get("client_metadata.x-codex-installation-id").Exists() || doc.Get("client_metadata.x-codex-turn-metadata").Exists()) {
		var projected []byte
		projected, fixedInstallationID, _, _ = helps.ApplyCodexInstallationIdentity(doc.Bytes(), codexInstallationAccountID(auth), codexInstallationCredentialSystem(auth), codexDeviceConvergenceEnabled(e.cfg))
		doc = ojson.NewDoc(projected)
		inputItems = nil
	}
	sessionInstructions, errSession := helps.PrepareCodexExecutorSessionInstructions(ctx, doc, req, opts, e.runtime != nil, isCompactionSummary)
	if errSession != nil {
		return resp, errSession
	}
	if !isCompactionSummary {
		if err = persistent.Apply(ctx, doc, req, opts, false); err != nil {
			return resp, err
		}
	}
	if sessionInstructions.Managed() || persistent != nil {
		inputItems = nil
	}
	httpReq, err := e.prepareCodexHTTPRequestDocWithInputItems(requestCtx, from, url, req, doc, inputItems, auth, opts.Headers)
	if err != nil {
		return resp, err
	}
	if helps.PayloadFinalizerMutated(requestCtx) {
		inputItems = nil
	}
	collaboration.ConfirmTools(doc)
	httpReq = httpReq.WithContext(ctx)
	turnStateBody := codexRequestMetadata(doc)
	if e.runtime != nil {
		turnStateBody = doc.Bytes()
		err = sessionInstructions.ValidateOutbound(turnStateBody, from)
	} else {
		err = sessionInstructions.CheckFinalDoc(doc)
	}
	if err != nil {
		return resp, err
	}
	if officialOAuthRequest && e.runtime == nil {
		encodedBody, errEncode := helps.EncodeCodexOAuthBody(doc.Bytes())
		if errEncode != nil {
			return resp, fmt.Errorf("codex oauth: encode zstd body: %w", errEncode)
		}
		replaceCodexRequestBody(httpReq, encodedBody)
		httpReq.Header.Set("Content-Encoding", "zstd")
	}
	upstreamModel := strings.Clone(strings.TrimSpace(doc.Get("model").String()))
	if upstreamModel != "" && upstreamModel != baseModel {
		reporter.SetUpstreamModel(upstreamModel)
	}
	reporter.SetTranslatedCodexRequestMetadataDoc(doc, inputItems, to.String())
	applyCodexHeaders(httpReq, auth, apiKey, true, e.cfg, opts.Headers)
	helps.RestoreCodexMetadataHeaders(httpReq.Header, turnStateBody)
	applyCodexRoutingHintWithServiceTier(ctx, httpReq.Header, auth, upstreamModel, codexRoutingServiceTierDoc(doc), opts.Headers)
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
		return resp, errTicket
	}
	if errValidate := helps.ValidateCodexHostedImageGenerationDocWithItems(doc, inputItems, httpReq.Header, e.cfg, !useSIWC && !codexAuthUsesAPIKey(auth)); errValidate != nil {
		return resp, errValidate
	}
	if e.runtime != nil {
		ctx = sessionInstructions.RuntimeContext(ctx)
		return e.runtime.executeViaMaster(ctx, auth, req, opts, reporter, turnStateBody, optimizeMultiAgentV2, replayScope)
	}
	turnState.ObserveRequest(httpReq.Header, nil)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	if video != nil {
		// Custom auth headers and model overrides must not move frames to another account.
		account, _ := auth.Metadata["account_id"].(string)
		if httpReq.Host != "chatgpt.com" || httpReq.Header.Get("Authorization") != "Bearer "+strings.TrimSpace(apiKey) ||
			httpReq.Header.Get("ChatGPT-Account-ID") != strings.TrimSpace(account) {
			return resp, codexvideo.ErrUnsupported
		}
		if errPrepare := video.Prepare(ctx, doc); errPrepare != nil {
			return resp, errPrepare
		}
		// The uncompressed retry clones the verified headers. Do not reapply overrides.

	}
	logReq := helps.UpstreamRequestLog{URL: url, Method: http.MethodPost, Headers: httpReq.Header.Clone(), Provider: e.Identifier(), AuthID: authID, AuthLabel: authLabel, AuthType: authType, AuthValue: authValue}
	if !codexvideo.Active(ctx) && !sessionInstructions.Managed() {
		logReq.BodyWriter = doc
		logReq.BodyLen = doc.Len()
	}
	helps.RecordAPIRequest(ctx, e.cfg, logReq)
	var modelOnlyNonStream sdktranslator.ResponseNonStreamTransform
	if from == sdktranslator.FormatOpenAIResponse && responseFormat == from {
		modelOnlyNonStream = sdktranslator.Default().ModelOnlyNonStream(to, responseFormat)
	}
	var imageModel string
	var imageDetails *usage.ImageDetails
	if modelOnlyNonStream != nil {
		imageModel = codexImageGenerationToolModelDoc(doc)
		imageDetails = helps.ParseRequestImageDetailsDoc(doc)
	}
	inputItems = nil

	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	prepareHeaders := func(request *http.Request) {
		request.Header = httpReq.Header.Clone()
		alignCodexContentEncoding(request)
	}
	if video != nil {
		prepareHeaders = nil
		httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	httpResp, err := doCodexRequestWithDoc(httpClient, httpReq, doc, prepareHeaders, nil)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("codex executor: close response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	turnState.ObserveResponse(httpResp)
	helps.RecordCodexTurnStateTicketOnResponse(auth, e.cfg.Codex.EffectiveTurnStateTicket(), baseModel, httpResp)
	turnState.LogResponse(ctx, e.cfg, false)
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		b, errRead := io.ReadAll(httpResp.Body)
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, httpResp.StatusCode, b); errClearReplay != nil {
			return resp, errClearReplay
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
		err = newCodexStatusErrWithHeadersAndCooling(httpResp.StatusCode, httpResp.Header, b, e.modelLevelCooling())
		return resp, err
	}
	var events *helps.CodexSSEScanner
	var errRead error
	if video != nil {
		events = helps.NewCodexSSEScanner(ctx, httpResp.Body, 64<<20)
	} else {
		var data []byte
		data, errRead = io.ReadAll(httpResp.Body)
		helps.AppendAPIResponseChunk(ctx, e.cfg, data)
		events = helps.NewCodexSSEScanner(ctx, bytes.NewReader(data), len(data)+1)
	}
	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte
	sawOutputDelta := false
	for events.Scan() {
		line := events.Bytes()
		if !bytes.HasPrefix(line, dataTag) {
			continue
		}

		eventData := bytes.TrimSpace(line[5:])
		eventData = collaboration.Restore(eventData, optimizeMultiAgentV2)
		reporter.ObserveResponseModel(eventData)
		eventType := ojson.GetBytesNoCopy(eventData, "type").String()

		if video != nil {
			codexvideo.Observe(ctx, eventData)
		}
		if helps.HasMeaningfulCodexOutputDelta(eventData) {
			sawOutputDelta = true
		}

		if streamErr, terminalBody, ok := codexTerminalFailureErrWithCooling(eventData, e.modelLevelCooling()); ok {
			if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, streamErr.StatusCode(), terminalBody); errClearReplay != nil {
				if detail, hasDetail := helps.ParseCodexUsageWithOutputItems(eventData, outputItemsByIndex, outputItemsFallback); hasDetail {
					reporter.PublishFailureWithDetail(ctx, detail, errClearReplay)
				}
				return resp, errClearReplay
			}
			err = streamErr
			if detail, hasDetail := helps.ParseCodexUsageWithOutputItems(eventData, outputItemsByIndex, outputItemsFallback); hasDetail {
				reporter.PublishFailureWithDetail(ctx, detail, err)
			}
			return resp, err
		}

		if eventType == "response.output_item.done" {
			itemResult := ojson.GetBytesNoCopy(eventData, "item")
			if !itemResult.Exists() || itemResult.Type != ojson.JSON {
				continue
			}
			outputIndexResult := ojson.GetBytesNoCopy(eventData, "output_index")
			if outputIndexResult.Exists() {
				outputItemsByIndex[outputIndexResult.Int()] = []byte(itemResult.Raw)
			} else {
				outputItemsFallback = append(outputItemsFallback, []byte(itemResult.Raw))
			}
			continue
		}

		if eventType != "response.completed" && eventType != "response.incomplete" {
			continue
		}

		if helps.IsCodexTerminalEmptyIncomplete(eventData, len(outputItemsByIndex)+len(outputItemsFallback), sawOutputDelta) {
			err = newCodexEmptyIncompleteStreamError()
			if detail, hasDetail := helps.ParseCodexUsageWithOutputItems(eventData, outputItemsByIndex, outputItemsFallback); hasDetail {
				reporter.PublishFailureWithDetail(ctx, detail, err)
			}
			return resp, err
		}

		completedData := patchCodexCompletedOutput(eventData, outputItemsByIndex, outputItemsFallback)
		if eventType == "response.completed" {
			cacheCodexReasoningReplayFromCompleted(replayScope, completedData)
		}

		var body []byte
		if modelOnlyNonStream == nil {
			body = docBytes(doc)
		}
		doc = nil
		publishImageUsage := func() {
			if modelOnlyNonStream == nil {
				publishCodexImageToolUsageWithOutputItems(ctx, reporter, body, completedData, outputItemsByIndex, outputItemsFallback)
				return
			}
			if imgDetail, okImg := helps.ParseCodexImageToolUsageWithOutputItems(nil, completedData, outputItemsByIndex, outputItemsFallback); okImg {
				imgDetail.RequestedImageDetails = imageDetails
				reporter.EnsurePublished(ctx)
				reporter.PublishAdditionalModel(ctx, imageModel, imgDetail)
			}
		}
		var param any
		var out []byte
		if modelOnlyNonStream != nil {
			out = modelOnlyNonStream(ctx, req.Model, nil, nil, completedData, &param)
		} else {
			out = sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, originalPayload, body, completedData, &param)
		}
		if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
			return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
		}
		detail, hasDetail := helps.ParseCodexUsageWithOutputItems(completedData, outputItemsByIndex, outputItemsFallback)
		if responseFormat == sdktranslator.FormatOpenAIResponse {
			out = helps.EnsureResponsesUsageDetails(out)
		}
		if summaryState := codexCompactionSummaryStateFromContext(ctx); summaryState != nil {
			if eventType == "response.incomplete" {
				err = statusErr{code: http.StatusBadGateway, msg: "compaction summary response status is \"incomplete\", want \"completed\""}
				if hasDetail {
					reporter.PublishFailureWithDetail(ctx, detail, err)
				} else {
					reporter.PublishFailure(ctx, err)
				}
				return cliproxyexecutor.Response{}, err
			}
			compactedPayload, errBuild := helps.BuildResponsesCompactionResponseFromSummaryWithHooks(withoutCodexCompactionSummary(ctx), summaryState.provider, req.Model, summaryState.baseModel, summaryState.compactionOpts, summaryState.decision, out)
			if errBuild != nil {
				err = statusErr{code: http.StatusBadGateway, msg: errBuild.Error()}
				if hasDetail {
					reporter.PublishFailureWithDetail(ctx, detail, err)
				} else {
					reporter.PublishFailure(ctx, err)
				}
				return cliproxyexecutor.Response{}, err
			}
			if hasDetail {
				reporter.Publish(ctx, detail)
			} else {
				reporter.EnsurePublished(ctx)
			}
			publishImageUsage()
			resp = cliproxyexecutor.Response{
				Payload: compactedPayload,
				Headers: helps.MergeCompactionHeaders(helps.StripCodexInternalResponseHeaders(httpResp.Header), summaryState.decision.Headers),
			}
			return resp, nil
		}
		if hasDetail {
			reporter.Publish(ctx, detail)
		}
		publishImageUsage()
		resp = cliproxyexecutor.Response{Payload: out, Incomplete: eventType == "response.incomplete", Headers: helps.StripCodexInternalResponseHeaders(httpResp.Header)}
		return resp, nil
	}
	if video != nil {
		errRead = events.Err()
	}
	if errRead != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errCtx)
			err = errCtx
			return resp, err
		}
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
	}
	err = newCodexIncompleteStreamError()
	return resp, err
}

func (e *CodexExecutor) executeCodexResponsesCompaction(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	var resp cliproxyexecutor.Response
	sourcePayload := helps.ResponsesCompactionSourcePayload(req, opts)
	if errValidate := validateCodexLocalCompactionSource(ctx, sourcePayload); errValidate != nil {
		return resp, errValidate
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	decision := helps.EvaluatePluginCompaction(ctx, e.Identifier(), req, opts, baseModel, sourcePayload)
	if errReject := helps.PluginCompactionRejectionError(decision); errReject != nil {
		return resp, errReject
	}
	if helps.PluginCompactionHasTakeover(decision) {
		return helps.BuildPluginCompactionResponse(ctx, nil, auth, e.Identifier(), req, opts, baseModel, decision)
	}

	summaryPayload, errPrep := helps.PreparePluginOrDefaultCompactionSummaryPayload(sourcePayload, baseModel, decision, false)
	if errPrep != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errPrep.Error()}
	}
	summaryReq := req
	summaryReq.Payload = summaryPayload
	summaryOpts := opts
	summaryOpts.Alt = ""
	summaryOpts.Stream = false
	summaryOpts.OriginalRequest = nil
	summaryOpts.SourceFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.ResponseFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.CompactionHooks = nil

	return e.Execute(withCodexCompactionSummary(ctx, e.Identifier(), baseModel, opts, decision), auth, summaryReq, summaryOpts)
}

func (e *CodexExecutor) executeCodexResponsesCompactionStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	cliproxyexecutor.MarkLocalWebsocketTurn(ctx)
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	summaryResp, errSummary := e.executeCodexResponsesCompaction(ctx, auth, req, opts)
	if errSummary != nil {
		return nil, errSummary
	}
	chunks, errChunks := helps.BuildResponsesCompactionStreamChunksFromResponse(baseModel, summaryResp.Payload)
	if errChunks != nil {
		return nil, statusErr{code: http.StatusBadGateway, msg: errChunks.Error()}
	}
	out := make(chan cliproxyexecutor.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk}
	}
	close(out)

	headers := summaryResp.Headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "text/event-stream")
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: out}, nil
}

func (e *CodexExecutor) executeCompact(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	if errExpand := helps.ExpandRecognizedResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
		return resp, compactionExpandError(errExpand)
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	apiKey, baseURL := codexCredsForRequest(ctx, auth, opts.Headers)
	if errSIWC := ensureCodexSIWCCredentialsForRequest(ctx, auth, apiKey, opts.Headers); errSIWC != nil {
		return resp, errSIWC
	}
	if baseURL == "" {
		baseURL = "https://chatgpt.com/backend-api/codex"
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("openai-response")
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	useSIWC := codexUseSIWCForRequest(ctx, auth, opts.Headers)

	hasPayloadRules, useDocForOriginalTools := prepareCodexOriginalPayloadMode(e.cfg, e.Identifier(), baseModel, to.String(), originalPayload, req.Payload, req, opts, auth, false)
	var translateOriginalPayload []byte
	if hasPayloadRules {
		translateOriginalPayload = originalPayload
	}
	isCompat := e.resolveCodexModelIsCompat(auth, req, baseModel)
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	originalTranslated, doc, inputItems, updatesChanged, err := e.translateHTTPDoc(ctx, from, to, targetModel, translateOriginalPayload, req.Payload, false, opts.Headers, isCompat)
	if err != nil {
		return resp, err
	}
	if hasPayloadRules {
		originalTranslated = helps.SetStringIfDifferent(originalTranslated, "model", baseModel)
	}

	if shouldNormalizeCodexInputAudioToDataURL(ctx, auth, baseURL, opts.Headers) {
		if hasPayloadRules {
			originalTranslated = helps.NormalizeCodexInputAudio(originalTranslated)
		}
		inputItems, _ = helps.NormalizeCodexInputAudioDocWithItems(doc, inputItems)
	}
	if e.runtime != nil {
		inputItems = nil
		_, err = helps.ApplyCodexRuntimeThinkingDoc(ctx, doc, req, opts, to, updatesChanged)
	} else {
		_, inputItems, err = helps.ApplyCodexRequestThinkingDocWithItemsContext(ctx, doc, inputItems, req, opts, to, codexTargetsChatGPTBackend(ctx, auth, baseURL, opts.Headers), updatesChanged)
	}
	if err != nil {
		return resp, err
	}

	var originalDoc *ojson.Doc
	if useDocForOriginalTools {
		originalDoc = doc
	}
	if e.runtime != nil {
		helps.NormalizeCodexRuntimeServiceTierDoc(doc)
	} else {
		helps.NormalizeCodexServiceTierDoc(doc)
	}
	helps.ApplyCodexFastModeDoc(doc, e.cfg)
	requestCtx := helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizerWithOriginalDoc(e.cfg, e.Identifier(), baseModel, to.String(), "", originalTranslated, originalDoc, req, opts, auth))
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	toolHeaders := codexToolPolicyHeaders(auth, opts.Headers, baseModel)
	instructionsResult := ojson.GetBytesNoCopy(req.Payload, "instructions")
	explicit := instructionsResult.Exists() && strings.TrimSpace(instructionsResult.String()) != ""
	_ = doc.Delete("stream")
	if codexShouldStripImageGeneration(e.cfg, helps.PayloadRequestPath(opts), auth) {
		doc = ojson.NewDoc(stripCodexImageGenerationTools(doc.Bytes()))
		inputItems = nil
	}
	if doc.Get("client_metadata.ws_request_header_x_openai_internal_codex_responses_lite").Exists() {
		doc = ojson.NewDoc(ensureCodexResponsesLiteMirror(doc.Bytes(), toolHeaders))
		inputItems = nil
	}
	if !useSIWC {
		normalizeCodexInstructionsDoc(doc, helps.IsNativeCodexRequest(req.Payload, opts))
	} else {
		inputItems, _ = applyCodexSIWCCompactBodyRulesDocWithItems(doc, inputItems, explicit, cliproxyexecutor.Options{KeepTopLevelEffort: thinking.HasThinkingSuffix(req.Model)})
	}
	inputItems, _ = ensureWebSearchToolForHistoryDocWithItems(doc, inputItems, opts.Headers)
	if isCodexResponsesLiteRequestDoc(doc, toolHeaders) {
		helps.SetBoolIfDifferentDoc(doc, "parallel_tool_calls", false)
	}
	helps.NormalizeCodexToolSchemasDoc(doc)
	inputItems, optimizeMultiAgentV2, collaboration, errCollab := helps.PrepareCodexCollaboration(doc, inputItems, ctx, opts.Headers, e.cfg, auth, isCompat, useSIWC)
	if errCollab != nil {
		return resp, errCollab
	}
	inputItems, _ = sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLItemsDocWithItems(ctx, "codex executor", doc, inputItems, isCompat, targetModel, baseURL)
	var compactIdentity helps.CodexOAuthIdentity
	compactOAuth := false
	if !useSIWC && (helps.CodexAuthUsesOAuthCookieJar(auth) || e.runtime != nil) && doc.Get("client_metadata.x-codex-turn-metadata").Exists() {
		var projected []byte
		projected, compactIdentity, compactOAuth = helps.ApplyCodexOAuthFidelity(doc.Bytes(), codexInstallationAccountID(auth), codexInstallationCredentialSystem(auth), codexDeviceConvergenceEnabled(e.cfg))
		doc = ojson.NewDoc(projected)
		inputItems = nil
	}
	reporter.SetCodexFastMode(e.cfg)
	url := strings.TrimSuffix(baseURL, "/") + "/responses/compact"
	if t := e.cfg.Codex.EffectiveTurnStateTicket(); t.Enabled && !codexAuthUsesAPIKey(auth) {
		meta := helps.ApplyCodexTurnStateTicketBody(auth, t, baseModel, codexRequestMetadata(doc))
		if v := ojson.GetBytesNoCopy(meta, "client_metadata.x-codex-turn-state"); v.Exists() {
			_ = doc.SetRaw("client_metadata.x-codex-turn-state", v.Raw)
		}
	}
	helps.StripCodexSessionInstructionMarker(doc, from)
	httpReq, err := e.prepareCodexHTTPRequestDocWithInputItems(requestCtx, from, url, req, doc, inputItems, auth, opts.Headers)
	if err != nil {
		return resp, err
	}
	if helps.PayloadFinalizerMutated(requestCtx) {
		inputItems = nil
	}
	collaboration.ConfirmTools(doc)
	httpReq = httpReq.WithContext(ctx)
	turnStateBody := codexRequestMetadata(doc)
	if e.runtime != nil {
		turnStateBody = doc.Bytes()
	}
	reporter.SetTranslatedCodexRequestMetadataDoc(doc, inputItems, to.String())
	applyCodexHeaders(httpReq, auth, apiKey, false, e.cfg, opts.Headers)
	helps.RestoreCodexMetadataHeaders(httpReq.Header, turnStateBody)
	applyCodexRoutingHintWithServiceTier(ctx, httpReq.Header, auth, baseModel, codexRoutingServiceTierDoc(doc), opts.Headers)
	if compactOAuth {
		ua, beta := codexHeaderDefaults(e.cfg, auth)
		helps.ApplyCodexOAuthHeaders(httpReq.Header, compactIdentity, false, ua, beta)
		applyCodexConfiguredHeaderOverrides(httpReq, auth, opts.Headers)
	}
	applyModelHeaderOverrides(httpReq.Header, baseModel)
	ensureCodexResponsesLiteHeader(httpReq.Header, turnStateBody)
	turnState := helps.NewCodexTurnState(ctx, auth, url, turnStateBody, httpReq.Header, baseModel, opts.Headers)
	turnState.ApplyHeaders(httpReq.Header)
	if errTicket := helps.ApplyCodexTurnStateTicket(auth, e.cfg.Codex.EffectiveTurnStateTicket(), baseModel, httpReq.Header); errTicket != nil {
		return resp, errTicket
	}
	if e.runtime != nil {
		return e.runtime.executeViaMaster(ctx, auth, req, opts, reporter, turnStateBody, optimizeMultiAgentV2, codexReasoningReplayScope{})
	}
	turnState.ObserveRequest(httpReq.Header, nil)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	logReq := helps.UpstreamRequestLog{URL: url, Method: http.MethodPost, Headers: httpReq.Header.Clone(), Provider: e.Identifier(), AuthID: authID, AuthLabel: authLabel, AuthType: authType, AuthValue: authValue}
	if !codexvideo.Active(ctx) {
		logReq.BodyWriter = doc
		logReq.BodyLen = doc.Len()
	}
	helps.RecordAPIRequest(ctx, e.cfg, logReq)
	modelOnlyCompact := sdktranslator.Default().ModelOnlyNonStream(to, responseFormat)
	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	prepareHeaders := func(request *http.Request) {
		request.Header = httpReq.Header.Clone()
		alignCodexContentEncoding(request)
	}
	httpResp, err := doCodexRequestWithDoc(httpClient, httpReq, doc, prepareHeaders, nil)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("codex executor: close response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	turnState.ObserveResponse(httpResp)
	helps.RecordCodexTurnStateTicketOnResponse(auth, e.cfg.Codex.EffectiveTurnStateTicket(), baseModel, httpResp)
	turnState.LogResponse(ctx, e.cfg, false)
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		b, errRead := io.ReadAll(httpResp.Body)
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
		err = newCodexStatusErrWithHeadersAndCooling(httpResp.StatusCode, httpResp.Header, b, e.modelLevelCooling())
		return resp, err
	}
	data, err := io.ReadAll(httpResp.Body)
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	upstreamData := collaboration.Restore(data, optimizeMultiAgentV2)
	var param any
	var out []byte
	if modelOnlyCompact != nil {
		out = modelOnlyCompact(ctx, req.Model, nil, nil, upstreamData, &param)
	} else {
		body := docBytes(doc)
		doc = nil
		out = sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, originalPayload, body, upstreamData, &param)
	}
	if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
		return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
	}
	reporter.Publish(ctx, helps.ParseOpenAIUsage(upstreamData))
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	resp = cliproxyexecutor.Response{Payload: out, Headers: helps.StripCodexInternalResponseHeaders(httpResp.Header)}
	return resp, nil
}
