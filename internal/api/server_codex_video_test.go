package api

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type videoRouteExecutor struct {
	codexSearchCaptureExecutor
	media    []byte
	selected string
	model    string
	delay    time.Duration
}

func (e *videoRouteExecutor) Execute(ctx context.Context, a *auth.Auth, req core.Request, _ core.Options) (core.Response, error) {
	e.model = req.Model
	e.selected = a.ID
	e.media = codexvideo.File(ctx)
	if e.delay > 0 {
		<-time.After(e.delay)
	}
	return core.Response{Payload: []byte(`{"id":"resp_1","object":"response","output":[]}`), Headers: http.Header{"Content-Type": {"text/event-stream"}, "X-Upstream": {"ok"}}}, nil
}

func (e *videoRouteExecutor) ExecuteStream(ctx context.Context, a *auth.Auth, req core.Request, _ core.Options) (*core.StreamResult, error) {
	if a.ID != "video-route-test" || len(codexvideo.File(ctx)) == 0 || ojson.GetBytes(req.Payload, "tools.0.type").String() != "video_read" {
		return nil, codexvideo.ErrUnsupported
	}
	result := make(chan core.StreamChunk, 2)
	result <- core.StreamChunk{Payload: []byte("data: " + `{"type":"response.created","response":{"id":"resp_video","model":"gpt-6.3-astra","status":"in_progress","output":[]}}` + "\n\n")}
	result <- core.StreamChunk{Payload: []byte("data: " + `{"type":"response.completed","response":{"id":"resp_video","model":"gpt-6.3-astra","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"read successfully"}]}]}}` + "\n\n")}
	close(result)
	return &core.StreamResult{Chunks: result}, nil
}
func TestVideoFileToResponses(t *testing.T) {
	cfg, err := config.ParseConfigBytes([]byte("config-version: 8\nmultimedia:\n  codex-video: true\n"))
	if err != nil || !cfg.CodexVideo {
		t.Fatalf("v8 config: %v", err)
	}
	cfg.APIKeys = []string{"video-test-one", "video-test-two"}
	cfg.PassthroughHeaders = true
	cfg.NonStreamKeepAliveInterval = 1
	s := newTestServerWithConfig(t, cfg)
	exec := new(videoRouteExecutor)
	s.handlers.AuthManager.RegisterExecutor(exec)
	a := &auth.Auth{ID: "video-route-test", Provider: "codex", Status: auth.StatusActive, Metadata: map[string]any{"access_token": "fixture", "account_id": "fixture"}}
	key := &auth.Auth{ID: "video-api-key", Provider: "codex", Status: auth.StatusActive, Attributes: map[string]string{"api_key": "fixture", "priority": "100"}}
	if _, err := s.handlers.AuthManager.Register(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(key.ID, "codex", []*registry.ModelInfo{{ID: "gpt-6.3-astra"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(key.ID) })
	if _, err := s.handlers.AuthManager.Register(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "gpt-6.3-astra"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
	request := func(method, path, key, mime string, body io.Reader, code int) string {
		req := httptest.NewRequest(method, path, body)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", mime)
		w := httptest.NewRecorder()
		s.engine.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatalf("%s %s: want %d got %d: %s", method, path, code, w.Code, w.Body.String())
		}
		if path == "/v1/responses" && code == http.StatusOK && (w.Header().Get("Content-Type") != "application/json" || w.Header().Get("X-Upstream") != "ok") {
			t.Fatalf("unexpected non-streaming response headers: %v", w.Header())
		}
		return w.Body.String()
	}
	var b bytes.Buffer
	form := multipart.NewWriter(&b)
	if err := form.WriteField("purpose", "user_data"); err != nil {
		t.Fatal(err)
	}
	file, err := form.CreateFormFile("file", "test.mp4")
	if err != nil {
		t.Fatal(err)
	}
	// Minimal ISO BMFF fixture with one video track.
	box := func(name, body string) string {
		return string([]byte{0, 0, 0, byte(len(body) + 8)}) + name + body
	}
	handler := box("hdlr", strings.Repeat("\x00", 8)+"vide")
	media := []byte(box("ftyp", "isom\x00\x00\x02\x00isommp42") + box("moov", box("trak", box("mdia", handler))) + box("mdat", "X"))
	if _, err := file.Write(media); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	owner, other := cfg.APIKeys[0], cfg.APIKeys[1]
	request("POST", "/v1/files", "not-authorized", form.FormDataContentType(), bytes.NewReader(b.Bytes()), 401)
	upload := request("POST", "/v1/files", owner, form.FormDataContentType(), &b, 200)
	id := ojson.Get(upload, "id").String()
	if !strings.HasPrefix(id, "file-") {
		t.Fatal(upload)
	}
	prompt := `{"model":"gpt-6.3-astra","tools":[{"type":"video_read","execution":"server"}],"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":"` + id + `"},{"type":"input_text","text":"What changes?"}]}]}`
	request("POST", "/v1/responses", other, "application/json", strings.NewReader(prompt), 404)
	request("POST", "/v1/responses", owner, "application/json", strings.NewReader(prompt), 200)
	const suffixed = "gpt-6.3-astra(high)"
	request("POST", "/v1/responses", owner, "application/json", strings.NewReader(strings.Replace(prompt, "gpt-6.3-astra", suffixed, 1)), 200)
	if exec.model != suffixed {
		t.Fatalf("lost model suffix: %q", exec.model)
	}
	if exec.selected != a.ID {
		t.Fatalf("video routed to %s", exec.selected)
	}
	if !bytes.Equal(exec.media, media) {
		t.Fatal("selected executor did not receive the uploaded bytes")
	}
	streamBody := strings.Replace(prompt, `"model"`, `"stream":true,"tool_choice":"auto","model"`, 1)
	request("POST", "/v1/responses", other, "application/json", strings.NewReader(streamBody), 404)
	request("POST", "/v1/responses", owner, "application/json", strings.NewReader(strings.Replace(streamBody, `"model"`, `"previous_response_id":"unproven","model"`, 1)), 409)
	reqStream := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(streamBody))
	reqStream.Header.Set("Authorization", "Bearer "+owner)
	reqStream.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.engine.ServeHTTP(rec, reqStream)
	if rec.Code != 200 || !rec.Flushed || !strings.Contains(rec.Body.String(), "read successfully") || !strings.Contains(rec.Body.String(), "response.completed") {
		t.Fatalf("invalid SSE %d %s", rec.Code, rec.Body.String())
	}
	for _, id := range []string{"resp_1", "resp_video"} {
		request("POST", "/v1/responses", owner, "application/json", strings.NewReader(`{"model":"gpt-6.3-astra","input":"more","previous_response_id":"`+id+`"}`), 409)
	}
	t.Run("websocket", func(t *testing.T) {
		srv := httptest.NewServer(s.engine)
		defer srv.Close()
		conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/responses", http.Header{"Authorization": {"Bearer " + owner}})
		if errDial != nil {
			t.Fatal(errDial)
		}
		defer func() { _ = conn.Close() }()
		follow := ojson.NewDocString(streamBody)
		_ = follow.SetRaw("input.-1", `{"role":"assistant","content":[{"type":"output_text","text":"read successfully"}]}`)
		_ = follow.SetRaw("input.-1", `{"role":"user","content":[{"type":"input_text","text":"what else?"}]}`)
		for _, turn := range []string{streamBody, follow.String()} {
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(strings.Replace(turn, `"model"`, `"type":"response.create","model"`, 1))); errWrite != nil {
				t.Fatal(errWrite)
			}
		readTurn:
			for {
				_, data, errRead := conn.ReadMessage()
				if errRead != nil {
					t.Fatal(errRead)
				}
				switch ojson.GetBytes(data, "type").String() {
				case "response.completed":
					if !bytes.Contains(data, []byte("read successfully")) {
						t.Fatal(string(data))
					}
					break readTurn
				case "error", "response.failed":
					t.Fatal(string(data))
				}
			}
		}
		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.3-astra","previous_response_id":"resp_video","input":[{"role":"user","content":"more"}]}`)); errWrite != nil {
			t.Fatal(errWrite)
		}
		_, data, errRead := conn.ReadMessage()
		if errRead != nil || ojson.GetBytes(data, "status").Int() != 409 {
			t.Fatalf("incremental video: %v %s", errRead, data)
		}

	})

	synctest.Test(t, func(t *testing.T) {
		exec.delay = 2200 * time.Millisecond
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(prompt))
		req.Header.Set("Authorization", "Bearer "+owner)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.engine.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !w.Flushed || !strings.HasPrefix(w.Body.String(), "\n\n") || !ojson.ValidBytes(w.Body.Bytes()) || w.Result().Header.Get("Content-Type") != "application/json" {
			t.Fatalf("missing JSON keepalive: status=%d flushed=%t body=%q", w.Code, w.Flushed, w.Body.String())
		}
	})
	request("DELETE", "/v1/files/"+id, owner, "", nil, 200)
	request("POST", "/v1/responses", owner, "application/json", strings.NewReader(prompt), 404)
}
