package executor

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	bridge "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/codexruntime"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const hostedVideoFixture = `{"model":"gpt-6.3-astra","stream":true,"tool_choice":"auto","tools":[{"type":"video_read","execution":"server"}],"input":[{"role":"user","content":[{"type":"input_video_reference","file_id":"file-control","execution":"server"},{"type":"input_text","text":"Describe the colors"}]}]}`

func TestVideoRuntimeHandoff(t *testing.T) {
	for _, capable := range []bool{true, false} {
		for _, stream := range []bool{true, false} {
			captured := make(chan bridge.Request, 2)
			cfg, a := runtimeTestMaster(t, "video.json", func(c *websocket.Conn, m runtimeTestRPC, r bridge.Request) {
				captured <- r
				runtimeTestAccept(c, m, r)
				runtimeTestFinish(c, r, `{"type":"response.completed","response":{"id":"resp_read","object":"response","model":"gpt-6.3-astra","status":"completed","output":[{"type":"video_read_call","execution":"server","status":"completed","call_id":"read1"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"blue"}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`)
			}, func(c *bridge.Capabilities) { c.VideoRead = capable })
			ctx := codexvideo.WithFile(t.Context(), "file-control", []byte("control"))
			req := core.Request{Model: "gpt-6.3-astra", Payload: []byte(hostedVideoFixture)}
			opts := runtimeTestOptions()
			opts.OriginalRequest = req.Payload
			ex := runtimeTestExecutor(cfg)
			send := func() (string, error) {
				if !stream {
					res, err := ex.Execute(ctx, a, req, opts)
					return string(res.Payload), err
				}
				result, err := ex.ExecuteStream(ctx, a, req, opts)
				if err != nil {
					return "", err
				}
				var out strings.Builder
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						return "", chunk.Err
					}
					out.Write(chunk.Payload)
				}
				return out.String(), nil
			}
			output, err := send()
			if !capable {
				if err == nil || len(captured) > 0 {
					t.Fatal("legacy worker received an unsupported request")
				}
				continue
			}
			if err != nil || !strings.Contains(output, "blue") || len(captured) != 1 {
				t.Fatalf("stream=%v err=%v output=%s sends=%d", stream, err, output, len(captured))
			}
			r := <-captured
			if r.CredentialID != a.ID || r.Video == nil || r.Video.FileID != "file-control" || r.Video.DataBase64 != "Y29udHJvbA==" || strings.Contains(string(r.Request), r.Video.DataBase64) || ojson.GetBytes(r.Request, "tools.0.type").String() != "video_read" {
				t.Fatal("invalid video attachment scope or reference")
			}
			if _, err = send(); err == nil || len(captured) != 0 {
				t.Fatal("worker replayed an uploaded video")
			}
		}
	}
}

func TestVideoDirectSSEWithForcedWS(t *testing.T) {
	for _, ws := range []bool{false, true} {
		transport := new(videoTransport)
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", transport)
		ctx = codexvideo.WithFile(ctx, "file-control", []byte("control"))
		if ws {
			ctx = core.WithDownstreamWebsocket(ctx)
		}
		a := &coreauth.Auth{ID: "test", Provider: "codex", Attributes: map[string]string{"auth_kind": "oauth", "websockets": "true"}, Metadata: map[string]any{"account_id": "acct", "access_token": "test"}}
		cfg := &config.Config{Codex: config.CodexConfig{ForceWebsocket: true}}
		req := core.Request{Model: "gpt-6.3-astra", Payload: []byte(hostedVideoFixture)}
		opts := runtimeTestOptions()
		opts.OriginalRequest = req.Payload
		res, err := NewCodexAutoExecutor(cfg).ExecuteStream(ctx, a, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		var events []string
		for c := range res.Chunks {
			if c.Err != nil {
				t.Fatal(c.Err)
			}
			for _, line := range strings.Split(string(c.Payload), "\n") {
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				event := ojson.Parse(line[6:])
				kind := event.Get("type").String()
				if event.Get("sequence_number").Int() != int64(len(events)) {
					t.Fatalf("event out of order: %s", line)
				}
				events = append(events, kind)
				if kind == "response.completed" && event.Get("response.usage.total_tokens").Int() != 50 {
					t.Fatal("usage was not aggregated")
				}
				if strings.Contains(line, "function_call") || strings.Contains(line, "sediment://") {
					t.Fatal("internal tool exposed")
				}
			}
		}
		types := strings.Join(events, ",")
		if transport.puts != 1 || transport.views != 1 || transport.turns != 2 || !strings.HasPrefix(types, "response.created,") || !strings.Contains(types, "response.output_text.delta") || strings.Count(types, "response.completed") != 1 || !strings.HasSuffix(types, "response.completed") {
			t.Fatalf("bad video stream %s", types)
		}
	}
}
