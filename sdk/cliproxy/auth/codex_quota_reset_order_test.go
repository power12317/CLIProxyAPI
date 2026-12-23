package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestCodexResetAgainstLateQuotaResult(t *testing.T) {
	for _, scope := range []string{"credential", "model"} {
		t.Run(scope, func(t *testing.T) {
			withQuotaCooldownEnabled(t)
			const model = "gpt-6.3-astra"
			const id = "isolated-codex-reset"
			ctx := WithSkipPersist(context.Background())
			m := NewManager(nil, &RoundRobinSelector{}, nil)
			r := registry.GetGlobalRegistry()
			r.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model, Type: "codex"}})
			t.Cleanup(func() { r.UnregisterClient(id) })
			if _, err := m.Register(ctx, &Auth{ID: id, Provider: "codex", Status: StatusActive}); err != nil {
				t.Fatal(err)
			}
			report := func(seq uint64) {
				retry := time.Hour
				m.MarkResult(ctx, Result{AuthID: id, Provider: "codex", Model: model, CredentialScope: scope == "credential", RetryAfter: &retry, ExecutionSeq: seq, Error: &Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached", Message: "quota exhausted"}})
			}
			check := func(label string, want bool) {
				t.Helper()
				a, ok := m.GetByID(id)
				if !ok {
					t.Fatal("credential missing")
				}
				s := a.ModelStates[model]
				got := a.Quota.Exceeded || a.Unavailable || (s != nil && (s.Quota.Exceeded || s.Unavailable))
				if got != want {
					t.Fatalf("%s blocked=%v want=%v", label, got, want)
				}
			}
			stale := m.nextExecutionSeq()
			report(m.nextExecutionSeq())
			check("before reset", true)
			if _, _, err := m.ResetQuota(ctx, id); err != nil {
				t.Fatal(err)
			}
			check("after reset", false)
			report(stale)
			check("late 429", false)
			report(m.nextExecutionSeq())
			check("fresh 429", true)
		})
	}
}
