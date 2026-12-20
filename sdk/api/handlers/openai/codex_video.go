package openai

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

func (h *OpenAIResponsesAPIHandler) videoEnabled() bool {
	cfg := h.CurrentConfig()
	return cfg != nil && cfg.CodexVideo && h.videos != nil
}

func (h *OpenAIResponsesAPIHandler) UploadVideo(c *gin.Context) {
	if !h.videoEnabled() {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	h.videos.Upload(c)
}

func (h *OpenAIResponsesAPIHandler) DeleteVideo(c *gin.Context) {
	if !h.videoEnabled() {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	h.videos.Delete(c)
}

func (h *OpenAIResponsesAPIHandler) videoContext(ctx context.Context, c *gin.Context, body []byte) (context.Context, *interfaces.ErrorMessage) {
	if !h.videoEnabled() {
		return ctx, nil
	}
	fileID, matched, err := codexvideo.Reference(body)
	if !matched && !h.videos.VideoParent(c, ojson.GetBytesNoCopy(body, "previous_response_id").String()) {
		return ctx, nil
	}
	reject := func(code int, err error) (context.Context, *interfaces.ErrorMessage) {
		return ctx, &interfaces.ErrorMessage{StatusCode: code, Error: err}
	}
	if ojson.GetBytesNoCopy(body, "previous_response_id").String() != "" {
		return reject(http.StatusConflict, errors.New("Video requires the complete conversation history without previous_response_id"))
	}
	if err != nil {
		return reject(http.StatusBadRequest, err)
	}
	model := ojson.GetBytesNoCopy(body, "model").String()
	baseModel := strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	if h.AuthManager == nil || h.AuthManager.HomeEnabled() || !slices.Contains(handlers.RegisteredModelProviders(model, baseModel), "codex") {
		return reject(http.StatusBadRequest, errors.New("Video requires a locally registered Codex OAuth model"))
	}
	if fileID == "" {
		if _, _, errClient := codexvideo.PrepareClient(body); errClient != nil {
			return reject(http.StatusBadRequest, errClient)
		}
		return codexvideo.WithFile(ctx, "", nil), nil
	}
	data, ok := h.videos.Lookup(c, fileID)
	if !ok {
		return reject(http.StatusNotFound, errors.New("Video file not found"))
	}
	return codexvideo.WithFile(ctx, fileID, data), nil
}

func (h *OpenAIResponsesAPIHandler) handleVideo(c *gin.Context, body []byte) bool {
	parent, failure := h.videoContext(c.Request.Context(), c, body)
	if failure != nil {
		c.AbortWithStatusJSON(failure.StatusCode, gin.H{"error": gin.H{"type": "invalid_request_error", "message": failure.Error.Error()}})
		return true
	}
	if !codexvideo.Active(parent) {
		return false
	}
	if ojson.GetBytesNoCopy(body, "stream").Bool() {
		h.handleStreamingResponse(c, body, parent)
		return true
	}
	model := ojson.GetBytesNoCopy(body, "model").String()
	c.Header("Content-Type", "application/json")
	ctx, cancel := h.GetContextWithCancel(h, c, parent)
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, ctx)
	res, failure := h.ExecuteProtocolWithAuthManager(ctx, handlers.ProtocolExecutionRequest{
		EntryProtocol: h.HandlerType(), ExitProtocol: h.HandlerType(), ForcedProvider: "codex", Model: model, Body: body,
	})
	stopKeepAlive()
	if failure != nil {
		h.WriteErrorResponse(c, failure)
		cancel(failure.Error)
		return true
	}
	h.videos.RememberResponse(c, ojson.GetBytesNoCopy(res.Body, "id").String())
	handlers.WriteUpstreamHeaders(c.Writer.Header(), res.Headers)
	_, _ = c.Writer.Write(res.Body)
	cancel()
	return true
}
