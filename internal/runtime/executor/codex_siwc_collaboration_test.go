package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const siwcProtectedItem = `{"type":"agent_message","author":"/root","recipient":"/root/worker","content":[{"type":"input_text","text":"NEW_TASK"},{"type":"encrypted_content","encrypted_content":"sealed-task"}]}`
const siwcAgentRequest = `{"model":"gpt-6.3-astra","input":[{"type":"agent_message","author":"/root","recipient":"/root/a","content":[{"type":"input_text","text":"task-body"}]},` + siwcProtectedItem + `,{"type":"additional_tools","tools":[{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"spawn_agent","parameters":{"type":"object","properties":{"message":{"type":"string","encrypted":true}}}}]}]}]}`
const siwcAgentResponse = `{"id":"resp_1","object":"response","status":"completed","output":[{"type":"function_call","name":"create_worker","namespace":"workers","arguments":"{\"message\":\"readable test task\"}","call_id":"reply"}]}`

func TestSIWCAgentTransport(t *testing.T) {
	for _, mode := range []string{"http", "http-stream", "compact", "ws", "ws-stream"} {
		t.Run(mode, func(t *testing.T) {
			captured := make(chan []byte, 3)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test-siwc" {
					t.Error("wrong credential partition")
				}
				event := `{"type":"response.completed","response":` + siwcAgentResponse + `}`
				if websocket.IsWebSocketUpgrade(r) {
					upgrader := websocket.Upgrader{}
					conn, err := upgrader.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer func() { _ = conn.Close() }()
					for i := 0; i < 2; i++ {
						_, body, err := conn.ReadMessage()
						if err != nil {
							return
						}
						captured <- body
						if err := conn.WriteMessage(websocket.TextMessage, []byte(event)); err != nil {
							t.Error(err)
							return
						}
					}
					return
				}
				b, _ := io.ReadAll(r.Body)
				captured <- b
				if mode == "compact" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, siwcAgentResponse)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
			}))
			defer server.Close()
			auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "codex", Attributes: map[string]string{"base_url": server.URL, "websockets": "true"}, Metadata: map[string]any{"access_token": "outer", "use_siwc": true, "siwc": map[string]any{"access_token": "test-siwc", "client_id": "oaiapp_test"}}}
			cfg := &config.Config{}
			cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "gpt-6.3-astra"}}, Params: map[string]any{"input.0.content.0.text": "override-task-body"}}}
			ex := NewCodexExecutor(cfg)
			execute, stream := ex.Execute, ex.ExecuteStream
			ws := strings.HasPrefix(mode, "ws")
			if ws {
				e := NewCodexWebsocketsExecutor(cfg)
				defer e.CloseExecutionSession(t.Name())
				execute, stream = e.Execute, e.ExecuteStream
			}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, ResponseFormat: sdktranslator.FormatOpenAIResponse, Metadata: map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()}}
			if mode == "compact" {
				opts.Alt = "responses/compact"
			}
			run := func(body string) []byte {
				t.Helper()
				req := cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: []byte(body)}
				var result []byte
				if strings.HasSuffix(mode, "stream") {
					r, err := stream(context.Background(), auth, req, opts)
					if err != nil {
						t.Fatal(err)
					}
					for chunk := range r.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
						result = append(result, chunk.Payload...)
					}
				} else {
					r, err := execute(context.Background(), auth, req, opts)
					if err != nil {
						t.Fatal(err)
					}
					result = r.Payload
				}
				if !strings.Contains(string(result), `"name":"spawn_agent"`) || strings.Contains(string(result), "workers") || !strings.Contains(string(result), `"encrypted_function_args":[]`) || !strings.Contains(string(result), `"namespace":"collaboration"`) {
					t.Fatalf("missing plaintext marker: %s", result)
				}
				return <-captured
			}
			body := run(siwcAgentRequest)
			if ojson.GetBytes(body, "input.0.role").String() != "user" || ojson.GetBytes(body, "input.0.content.0.text").String() != "override-task-body" || ojson.GetBytes(body, "input.1.type").String() != "message" || ojson.GetBytes(body, "input.1.role").String() != "user" || ojson.GetBytes(body, "input.1.content.1").Raw != ojson.Get(siwcProtectedItem, "content.1").Raw || ojson.GetBytes(body, "input.2.tools.0.name").String() != "workers" || ojson.GetBytes(body, "input.2.tools.0.tools.0.name").String() != "create_worker" || ojson.GetBytes(body, "input.2.tools.0.tools.0.parameters.properties.message.encrypted").Exists() {
				t.Fatalf("bad upstream payload %s", body)
			}
			if ws {
				run(`{"model":"gpt-6.3-astra","previous_response_id":"resp_1","input":[{"type":"function_call_output","call_id":"reply","output":"done"}]}`)
			}
		})
	}
}

func TestSIWCConnectionScopes(t *testing.T) {
	a, b := &websocket.Conn{}, &websocket.Conn{}
	s := &codexWebsocketSession{conn: a}
	s.bindSIWCCollaboration(a, &helps.SIWCCollaboration{SIWCToolSet: helps.SIWCToolSet{MappedTools: 1, PlainTools: 1}})
	s.setMultiAgentV2Optimized(a, true)
	first := &helps.SIWCCollaboration{Inherit: true}
	s.bindSIWCCollaboration(a, first)
	s.bindSIWCCollaboration(a, &helps.SIWCCollaboration{SIWCToolSet: helps.SIWCToolSet{MappedTools: 2}})
	if first.PlainTools != 1 {
		t.Fatal("overlapping turn replaced prior metadata")
	}
	protected := &helps.SIWCCollaboration{Inherit: true}
	s.bindSIWCCollaboration(a, protected)
	if protected.MappedTools != 2 || protected.PlainTools != 0 {
		t.Fatal("inherited stale plaintext declaration")
	}
	s.conn = b
	next := &helps.SIWCCollaboration{Inherit: true}
	s.bindSIWCCollaboration(b, next)
	if next.MappedTools != 0 || next.PlainTools != 0 {
		t.Fatal("new connection inherited a prior declaration")
	}
}

func TestSIWCCapabilityErrorIsRequestScoped(t *testing.T) {
	const body = `{"error":{"code":"subscription_sharing_unsupported_capability","param":"input","message":"unsupported"}}`
	ws, ok := parseCodexWebsocketError([]byte(`{"type":"error","status":400,` + body[1:]))
	if !ok {
		t.Fatal("websocket error not parsed")
	}
	stream, _, ok := codexTerminalFailureErr([]byte(`{"type":"response.failed","response":` + body + `}`))
	if !ok {
		t.Fatal("stream failure not parsed")
	}
	for _, err := range []error{newCodexStatusErrWithCooling(400, []byte(body), false), ws, stream} {
		var scoped cliproxyexecutor.RequestScopedError
		if !errors.As(err, &scoped) || !scoped.IsRequestScoped() {
			t.Fatalf("not request scoped: %v", err)
		}
	}
}

func TestSIWCProtectedHistoryRetainsUpstreamError(t *testing.T) {
	const event = `{"type":"response.failed","response":{"error":{"type":"invalid_request_error","code":"invalid_encrypted_content","param":"input.185","message":"upstream rejection"}}}`
	for _, turn := range []*helps.SIWCCollaboration{nil, {}, {ProtectedInput: true}} {
		got, _, ok := codexTurnFailureErr(turn, []byte(event), false)
		if !ok || got.StatusCode() != http.StatusBadRequest {
			t.Fatal("unexpected error status")
		}
		code := ojson.Get(got.Error(), "error.code").String()
		if turn != nil && turn.ProtectedInput {
			if code != "invalid_encrypted_content" || ojson.Get(got.Error(), "error.param").String() != "input.185" || !got.IsRequestScoped() {
				t.Fatal("lost protected input error")
			}
		} else if code != "thinking_signature_invalid" {
			t.Fatal("changed ordinary reasoning classification")
		}
	}
}
