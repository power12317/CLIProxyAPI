package management

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	bridge "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/codexruntime"
)

// Drive the actual background scheduler and executor. No manual refresh or
// inference request should be needed to pick up a due grant after takeover.
func TestSIWCBackgroundRefreshAfterGlobalOff(t *testing.T) {
	for _, mode := range []string{"always-off", "normal-stop", "master-down", "startup-stale", "failed-enable"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			received := make(chan struct{}, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.FormValue("refresh_token") != "siwc-"+mode || r.FormValue("client_id") != "oaiapp_test" || r.FormValue("grant_type") != "refresh_token" {
					t.Error("wrong refresh partition")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"access_token":"rotated-access","refresh_token":"rotated-refresh","expires_in":3600}`)
				select {
				case received <- struct{}{}:
				default:
				}
			}))
			defer upstream.Close()
			defer codex.OverrideSIWCTokenEndpointURLForTest(upstream.URL)()
			endpoint, _ := runtimeMaster(t, func(string, map[string]any) any { return map[string]any{} })
			if mode != "normal-stop" {
				unreachable := httptest.NewServer(http.NotFoundHandler())
				endpoint = "ws" + strings.TrimPrefix(unreachable.URL, "http")
				unreachable.Close()
			}
			on := mode == "normal-stop" || mode == "master-down"
			h, path := runtimeHandler(t, on, endpoint)
			cfg := h.codexRuntimeConfig()
			defer bridge.StopReload(cfg)
			expiry := time.Now().Add(-time.Hour)
			if mode == "always-off" {
				expiry = time.Now().Add(2 * time.Minute)
			}
			writeRuntimeCredential(t, path, on || mode == "startup-stale", map[string]any{
				"auth_kind": "oauth", "use_siwc": true, "expired": time.Now().Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339),
				"siwc": map[string]any{"access_token": "siwc-access", "refresh_token": "siwc-" + mode, "client_id": "oaiapp_test", "expires_at": expiry.UTC().Format(time.RFC3339), "scope": "openid chatgpt.tokens.use.direct"},
			})
			ctx := baseauth.WithSkipRefreshReadiness(t.Context())
			if on {
				if err := bridge.ReconcileState(cfg); err != nil {
					t.Fatal(err)
				}
			} else if err := bridge.ApplyConfig(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			m := h.authManager
			m.SetConfig(cfg)
			m.RegisterExecutor(executor.NewCodexAutoExecutor(cfg))
			h.syncRuntimeAuth(ctx, path)
			h.SetConfigReloadHook(func(ctx context.Context, next *config.Config) {
				if err := bridge.ApplyConfig(ctx, next); err != nil {
					t.Error(err)
					return
				}
				m.SetConfig(next)
			})
			if mode == "failed-enable" {
				bad := cfg.CloneForRuntime()
				bad.Codex.Runtime.Enabled = true
				if err := bridge.ApplyConfig(ctx, bad); err == nil {
					t.Fatal("unreachable master accepted activation")
				}
			}
			m.StartAutoRefresh(ctx, 15*time.Minute)
			defer m.StopAutoRefresh()
			if on || mode == "failed-enable" {
				if rec := runtimeCall(t, h.PutCodexRuntime, "PUT", "/", `{"enabled":false}`); rec.Code != 200 {
					t.Fatal(rec.Code)
				}
			}
			select {
			case <-received:
			case <-time.After(8 * time.Second):
				t.Fatal("missing SIWC exchange")
			}
			if err := m.StopAutoRefreshContext(ctx); err != nil {
				t.Fatal(err)
			}
			disk := assertRuntimeEnabled(t, path, false)
			live, ok := m.GetByID(filepath.Base(path))
			if !ok || bridge.Enabled(cfg) || calls.Load() != 1 {
				t.Fatal("expected one automatic refresh under CPA ownership")
			}
			for _, meta := range []map[string]any{disk, live.Metadata} {
				siwc := meta["siwc"].(map[string]any)
				if siwc["access_token"] != "rotated-access" || siwc["refresh_token"] != "rotated-refresh" || meta["refresh_token"] != "existing-refresh" || meta["use_siwc"] != true {
					t.Fatal("incomplete or cross-partition write")
				}
			}
		})
	}
}
