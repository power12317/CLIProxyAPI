package executor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	bridge "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/codexruntime"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func assertSIWCAudioError(t *testing.T, err error) {
	t.Helper()
	var e *helps.SIWCAudioInputError
	if !errors.As(err, &e) || !e.IsRequestScoped() || !e.IsRequestStop() || e.StatusCode() != http.StatusBadRequest || !strings.Contains(e.Error(), "locally") || strings.Contains(e.Error(), "UklG") {
		t.Fatalf("expected local request-scoped audio error, got %v", err)
	}
}

// Reproduce the Lite tool result at input[46].output[1] with synthetic silence.
func siwcToolAudioFixture() string {
	wav := make([]byte, 160044)
	copy(wav, "RIFF")
	copy(wav[8:], "WAVEfmt ")
	copy(wav[36:], "data")
	for i, n := range map[int]uint32{4: 160036, 16: 16, 24: 16000, 28: 32000, 40: 160000} {
		binary.LittleEndian.PutUint32(wav[i:], n)
	}
	wav[20], wav[22], wav[32], wav[34] = 1, 1, 2, 16
	audio := base64.StdEncoding.EncodeToString(wav)
	const msg = `{"type":"message","role":"user","content":"continue"}`
	return `{"model":"gpt-6.3-astra","input":[` + strings.Repeat(msg+",", 45) +
		`{"type":"custom_tool_call","name":"exec","call_id":"c","input":"audio()"},
	{"type":"custom_tool_call_output","call_id":"c","output":[{"type":"input_text","text":"keep"},{"type":"input_audio","audio_url":"data:audio/wav;base64,` + audio + `"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]},` +
		strings.Repeat(msg+",", 5) + `{"type":"additional_tools","tools":[{"type":"function","name":"example","parameters":{"type":"object","properties":{}}}]}]}`
}

func TestSIWCAudioTransport(t *testing.T) {
	body := siwcToolAudioFixture()
	for _, mode := range []string{"http", "sse", "ws", "ws-stream", "compact", "oauth", "key", "override"} {
		t.Run(mode, func(t *testing.T) {
			srv, requests := codexAudioCaptureUpstream(t, false)
			auth := codexSIWCTestAuth(srv.URL)
			cfg := &config.Config{}
			switch mode {
			case "oauth":
				auth = codexOAuthTestAuth(srv.URL)
			case "key":
				auth = codexAPIKeyTestAuth(srv.URL)
			case "override":
				cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*", Match: []map[string]any{{"input.46.output.1.type": "input_text"}}}}, Params: map[string]any{"input.46.output.1.text": "configured"}}}
			}
			var ex cliproxyauth.ProviderExecutor = NewCodexExecutor(cfg)
			if strings.HasPrefix(mode, "ws") {
				ex = NewCodexWebsocketsExecutor(cfg)
			}
			req := core.Request{Model: "gpt-6.3-astra", Payload: []byte(body)}
			opts := core.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: req.Payload, Headers: http.Header{"X-Openai-Internal-Codex-Responses-Lite": {"true"}}}
			if mode == "compact" {
				opts.Alt = "responses/compact"
			}
			if mode == "ws-stream" || mode == "sse" {
				opts.Stream = true
				resp, err := ex.ExecuteStream(t.Context(), auth, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range resp.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
				}
			} else {
				if _, err := ex.Execute(t.Context(), auth, req, opts); err != nil {
					t.Fatal(err)
				}
			}
			if len(requests) != 1 || string(req.Payload) != body || string(opts.OriginalRequest) != body {
				t.Fatal("expected one send and immutable original")
			}
			got := <-requests
			item := ojson.GetBytes(got, "input.46")
			if item.Get("call_id").String() != "c" || item.Get("output.0.text").String() != "keep" || item.Get("output.2.type").String() != "input_image" || ojson.GetBytes(got, "input.#").Int() != 53 {
				t.Fatal("tool or adjacent content changed")
			}
			if mode == "oauth" || mode == "key" {
				if item.Get("output.1.audio_url").String() != ojson.Get(body, "input.46.output.1.audio_url").String() {
					t.Fatal("non-SIWC audio changed")
				}
				return
			}
			want := "audio content omitted because you do not support audio input"
			if mode == "override" {
				want = "configured"
			}
			if item.Get("output.1.type").String() != "input_text" || item.Get("output.1.text").String() != want || bytes.Contains(got, []byte("data:audio/")) {
				t.Fatalf("incorrect SIWC audio replacement: %q", item.Get("output.1.text").String())
			}
		})
	}
}

func TestSIWCAudioDuplexContinuation(t *testing.T) {
	const output = `"input":[{"type":"function_call_output","call_id":"c","output":[{"type":"input_audio","audio_url":"data:audio/wav;base64,AAAA"}]}]}`
	rules := config.PayloadConfig{Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"metadata.check": "ok"}}}}
	bodies := runCodexDuplexPayloadTurns(t, rules, []string{
		`{"input":[]}`,
		`{"type":"response.create","previous_response_id":"$previous",` + output,
		`{"type":"response.append",` + output,
		`{"type":"response.steer","previous_response_id":"$previous",` + output,
	}, false, true)
	for i, body := range bodies[1:] {
		if ojson.GetBytes(body, "input.0.output.0.type").String() != "input_text" || bytes.Contains(body, []byte("audio_url")) {
			t.Fatalf("turn %d did not replace audio", i+1)
		}
	}
}

const siwcCurrentAudio = `[{"role":"user","content":[{"type":"input_audio","audio_url":"data:audio/wav;base64,UklGRg=="}]}]`

func TestSIWCAudioRuntimeRoute(t *testing.T) {
	settings, auth := runtimeTestMaster(t, "siwc-audio.json", func(conn *websocket.Conn, rpc runtimeTestRPC, req bridge.Request) {
		if ojson.GetBytes(req.Request, "input.0.content.0.audio_url").String() != "data:audio/wav;base64,UklGRg==" {
			t.Error("audio was lost before the worker")
		}
		runtimeTestAccept(conn, rpc, req)
		runtimeTestFinish(conn, req, runtimeTerminal)
	})
	auth.Metadata["use_siwc"] = true
	auth.Metadata["access_token"] = "ordinary-token"
	auth.Attributes["use_siwc"] = "true"
	req := core.Request{Model: "runtime-model", Payload: []byte(`{"model":"runtime-model","input":` + siwcCurrentAudio + `}`)}
	if _, err := runtimeTestExecutor(settings).Execute(t.Context(), auth, req, runtimeTestOptions()); err != nil {
		t.Fatal(err)
	}
}

func TestSIWCAudioDoesNotRotateOrCool(t *testing.T) {
	for _, mode := range []string{"http", "sse", "count"} {
		t.Run(mode, func(t *testing.T) {
			srv, requests := codexAudioCaptureUpstream(t, false)
			m := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
			m.SetRetryConfig(2, time.Second, 2)
			m.RegisterExecutor(NewCodexExecutor(&config.Config{}))
			reg := registry.GetGlobalRegistry()
			const model = "gpt-6.3-astra"
			siwc, other := codexSIWCTestAuth(srv.URL), codexOAuthTestAuth(srv.URL)
			siwc.ID, other.ID = "aa-audio-siwc", "zz-audio-other"
			for _, a := range []*cliproxyauth.Auth{siwc, other} {
				a.Status = cliproxyauth.StatusActive
				reg.RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: model}})
				defer reg.UnregisterClient(a.ID)
				if _, err := m.Register(t.Context(), a); err != nil {
					t.Fatal(err)
				}
			}
			req := core.Request{Model: model, Payload: []byte(`{"model":"gpt-6.3-astra","input":` + siwcCurrentAudio + `}`)}
			opts := core.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
			var err error
			switch mode {
			case "sse":
				opts.Stream = true
				_, err = m.ExecuteStream(t.Context(), []string{"codex"}, req, opts)
			case "count":
				_, err = m.ExecuteCount(t.Context(), []string{"codex"}, req, opts)
			default:
				_, err = m.Execute(t.Context(), []string{"codex"}, req, opts)
			}
			assertSIWCAudioError(t, err)
			if len(requests) != 0 {
				t.Fatal("sent an upstream request on rejected audio")
			}
			got, ok := m.GetByID(siwc.ID)
			if !ok || got.Unavailable || (got.ModelStates[model] != nil && got.ModelStates[model].Unavailable) {
				t.Fatal("request error affected availability")
			}
		})
	}
}

func TestSIWCAudioDuplexRejectAndResume(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = c.Close() }()
		for _, id := range []string{"first", "second"} {
			_, body, err := c.ReadMessage()
			if err != nil {
				t.Error(err)
				return
			}
			if bytes.Contains(body, []byte("input_audio")) {
				t.Error("user audio reached socket")
				return
			}
			for _, event := range []string{"response.created", "response.completed"} {
				if err := c.WriteMessage(websocket.TextMessage, []byte(`{"type":"`+event+`","response":{"id":"`+id+`","output":[]}}`)); err != nil {
					t.Error(err)
					return
				}
			}
		}
		_, _, _ = c.ReadMessage()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	input := make(chan core.WebsocketInput, 1)
	ctx = core.WithWebsocketInput(core.WithDownstreamWebsocket(ctx), input)
	ex := NewCodexWebsocketsExecutor(&config.Config{Codex: config.CodexConfig{ResponseSteering: true}})
	ex.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	defer ex.CloseExecutionSession(t.Name())
	opts := core.Options{SourceFormat: sdktranslator.FormatCodex, Metadata: map[string]any{core.ExecutionSessionMetadataKey: t.Name()}}
	res, err := ex.ExecuteStream(ctx, codexSIWCAuthForUpdateTest(srv.URL), core.Request{Model: "gpt-6.3-astra", Payload: []byte(`{"input":[]}`)}, opts)
	if err != nil {
		t.Fatal(err)
	}
	next := func(want string) []byte {
		t.Helper()
		select {
		case chunk, ok := <-res.Chunks:
			if !ok || chunk.Err != nil || ojson.GetBytes(chunk.Payload, "type").String() != want {
				t.Fatalf("want %s, got %s (%v)", want, chunk.Payload, chunk.Err)
			}
			return chunk.Payload
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}
	next("response.created")
	next("response.completed")
	for _, kind := range []string{"response.create", "response.append", "response.steer"} {
		input <- core.WebsocketInput{Payload: []byte(`{"type":"` + kind + `","event_id":"bad","previous_response_id":"first","input":` + siwcCurrentAudio + `}`)}
		rejected := next("error")
		if ojson.GetBytes(rejected, "status").Int() != 400 || ojson.GetBytes(rejected, "error.event_id").String() != "bad" || !bytes.Contains(rejected, []byte("SIWC")) {
			t.Fatalf("bad rejection %s", rejected)
		}
	}
	input <- core.WebsocketInput{Payload: []byte(`{"type":"response.create","previous_response_id":"first","input":"continue"}`)}
	next("response.created")
	next("response.completed")
	cancel()
	for range res.Chunks {
	}
}
