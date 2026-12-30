package test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestSIWCProtectedCollaborationRoundTrip(t *testing.T) {
	const task = `{"type":"agent_message","author":"/root","recipient":"/root/a","content":[{"type":"input_text","text":"Message Type: NEW_TASK\nTask name: /root/a\nSender: /root\nPayload:\n"},{"type":"encrypted_content","encrypted_content":"sealed-test-task"}]}`
	const tools = `[{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"spawn_agent","parameters":{"type":"object","properties":{"message":{"type":"string","encrypted":true}}}}]}]`
	const denied = `{"error":{"code":"%s","message":"unsupported test input","param":"input","type":"invalid_request_error"}}`
	const call = `{"type":"function_call","namespace":"workers","name":"create_worker","call_id":"c1","arguments":"{\"message\":\"sealed-reply\"}","encrypted_function_args":["message"]}`
	const done = `{"type":"response.completed","response":{"object":"response","id":"resp_1","status":"completed","output":[` + call + `]}}`
	for _, mode := range []string{"http", "stream", "ws", "subscription_sharing_unsupported_capability", "invalid_encrypted_content"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get("Authorization") != "Bearer test-siwc" || r.URL.Path != "/responses" {
					t.Error("wrong SIWC destination or credential")
				}
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				data := ojson.ParseBytes(raw)
				agent := data.Get("input.185")
				if agent.Get("type").String() != "message" || agent.Get("role").String() != "user" || agent.Get("content").Raw != ojson.Get(task, "content").Raw || len(data.Get("input").Array()) != 186 || data.Get("tools.0.tools.0.parameters.properties.message.encrypted").Exists() || data.Get("tools.0.name").String() != "workers" || data.Get("tools.0.tools.0.name").String() != "create_worker" {
					t.Errorf("history or declaration changed: count=%d, protected=%t, declaration=%s", len(data.Get("input").Array()), agent.Get("content").Raw == ojson.Get(task, "content").Raw, data.Get("tools.0.tools.0.parameters.properties.message.encrypted").Raw)
				}
				if mode == "subscription_sharing_unsupported_capability" || mode == "invalid_encrypted_content" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprintf(w, denied, mode)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: %s\n\n", done)
			}))
			defer upstream.Close()
			cfg := &config.Config{AuthDir: t.TempDir()}
			cfg.Client.Codex.OptimizeMultiAgentV2 = true
			manager := coreauth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(runtimeexecutor.NewCodexExecutor(cfg))
			auth := &coreauth.Auth{ID: t.Name(), Provider: "codex", Status: coreauth.StatusActive, ProxyURL: "direct", Attributes: map[string]string{"base_url": upstream.URL}, Metadata: map[string]any{"access_token": "outer", "use_siwc": true, "siwc": map[string]any{"access_token": "test-siwc", "client_id": "oaiapp_test"}}}
			if _, err := manager.Register(context.Background(), auth); err != nil {
				t.Fatal(err)
			}
			const model = "siwc-agent-test-model"
			registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			h := openai.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
			router := gin.New()
			router.POST("/v1/responses", h.Responses)
			router.GET("/v1/responses", h.ResponsesWebsocket)
			body := fmt.Sprintf(`{"model":%q,"stream":%t,"tools":%s,"input":[%s%s]}`, model, mode == "stream", tools, strings.Repeat(`{"type":"message","role":"user","content":"prior"},`, 185), task)
			const ua = "codex_cli_rs/0.180.0"
			var reply string
			if mode == "ws" {
				srv := httptest.NewServer(router)
				defer srv.Close()
				conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/responses", http.Header{"User-Agent": {ua}})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				if err = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create",`+body[1:])); err != nil {
					t.Fatal(err)
				}
				_, b, err := conn.ReadMessage()
				if err != nil {
					t.Fatal(err)
				}
				reply = string(b)
			} else {
				req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
				req.Header.Set("User-Agent", ua)
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				reply = w.Body.String()
				if mode == "subscription_sharing_unsupported_capability" || mode == "invalid_encrypted_content" {
					if w.Code != 400 || ojson.Get(reply, "error.code").String() != mode || ojson.Get(reply, "error.param").String() != "input" || ojson.Get(reply, "error.message").String() != "unsupported test input" || calls.Load() != 1 {
						t.Fatalf("rejection lost, status=%d calls=%d response=%s", w.Code, calls.Load(), reply)
					}
					return
				}
				if w.Code != 200 {
					t.Fatalf("status %d: %s", w.Code, reply)
				}
			}
			if calls.Load() != 1 || !strings.Contains(reply, `"name":"spawn_agent"`) || !strings.Contains(reply, `"encrypted_function_args":["message"]`) || !strings.Contains(reply, `"namespace":"collaboration"`) || !strings.Contains(reply, "sealed-reply") {
				t.Fatalf("wrong response or call count %d: %s", calls.Load(), reply)
			}
		})
	}
}
