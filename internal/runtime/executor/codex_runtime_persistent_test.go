package executor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	bridge "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/codexruntime"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestCodexRuntimeSDKPersistent(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			captured := make(chan bridge.Request, 1)
			settings, auth := runtimeTestMaster(t, "sdk-persistent", func(c *websocket.Conn, m runtimeTestRPC, request bridge.Request) {
				captured <- request
				runtimeTestAccept(c, m, request)
				runtimeTestFinish(c, request, runtimeTerminal)
			})
			e := NewCodexRuntimeExecutor(&config.Config{Codex: config.CodexConfig{Runtime: settings}})
			req := coreexecutor.Request{Model: "gpt-6.3-astra", Payload: []byte(`{"model":"gpt-6.3-astra","input":[{"role":"user","content":"review"}],` + persistentSDKSettings + `}`)}
			opts := runtimeTestOptions()
			opts.Stream = stream
			if stream {
				result, err := e.ExecuteStream(context.Background(), auth, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
				}
			} else if _, err := e.Execute(context.Background(), auth, req, opts); err != nil {
				t.Fatal(err)
			}
			body := ojson.ParseBytes((<-captured).Request)
			if body.Get("reasoning.effort").String() != "disabled" || body.Get("reasoning.experimental.persistent").Exists() ||
				body.Get(`tools.#(type=="clock")`).Exists() || body.Get("input.0.role").String() != "developer" ||
				!strings.HasPrefix(body.Get("input.0.content.0.text").String(), "<persistent_mode>") || strings.Count(body.Raw, "The task deadline is ") != 1 {
				t.Errorf("unexpected worker Persistent request: effort=%q, deadline count=%d", body.Get("reasoning.effort").String(), strings.Count(body.Raw, "The task deadline is "))
			}
		})
	}
}
