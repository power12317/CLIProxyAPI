package codex

import (
	"path/filepath"
	"testing"
)

func TestCredentialFileName(t *testing.T) {
	for _, tt := range []struct{ hash, want string }{
		{" abc12345 ", "codex-abc12345-user@example.com.json"},
		{"", "codex-user@example.com.json"},
	} {
		if got := CredentialFileName(" user@example.com ", tt.hash, true); got != tt.want {
			t.Fatalf("got %q, want %q", got, tt.want)
		}
	}
}

func TestLoginFileNamePlanChange(t *testing.T) {
	dir := t.TempDir()
	ts := CodexTokenStorage{AccountID: "account", Email: "user@example.com", PlanType: "pro"}
	mac, err := ts.LoginFileName(dir, "mac")
	if err != nil || mac != "codex-9af21132-user@example.com.json" {
		t.Fatal(mac, err)
	}
	ts.PlanType = "plus"
	windows, err := ts.LoginFileName(dir, "windows")
	if err != nil || windows != "codex-9af21132-user@example.com-windows.json" {
		t.Fatal(windows, err)
	}
	old := "codex-9af21132-user@example.com-pro.json"
	save := func(name, account string) {
		t.Helper()
		if err := WriteJSONFileAtomic(filepath.Join(dir, name), map[string]any{
			"type": "codex", "email": ts.Email, "account_id": account, "plan_type": "pro",
		}); err != nil {
			t.Fatal(err)
		}
	}
	save("codex-9af21132-user@example.com-backup.json", ts.AccountID)
	if got, err := ts.LoginFileName(dir, "mac"); err != nil || got != mac {
		t.Fatal("custom backup file treated as a legacy credential", got, err)
	}
	save(old, ts.AccountID)
	if got, err := ts.LoginFileName(dir, "mac"); err != nil || got != old {
		t.Fatal("legacy credential not reused", got, err)
	}
	if got, err := ts.LoginFileName(dir, "windows"); err != nil || got != windows {
		t.Fatal("windows matched mac credential", got, err)
	}
	save("codex-9af21132-user@example.com-plus.json", ts.AccountID)
	if _, err := ts.LoginFileName(dir, "mac"); err == nil {
		t.Fatal("ambiguous legacy credentials should require explicit reauthorization")
	}
	save(mac, "other")
	if _, err := ts.LoginFileName(dir, "mac"); err == nil {
		t.Fatal("would overwrite another account")
	}
}
