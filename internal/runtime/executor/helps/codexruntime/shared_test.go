package codexruntime

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codexshared"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexModeOffTakesOwnershipEvenIfMasterDoesNotReply(t *testing.T) {
	cfg := &config.Config{AuthDir: t.TempDir(), Codex: config.CodexConfig{Runtime: config.CodexRuntimeConfig{Enabled: true}}}
	path := CredentialPath(cfg, "original.json")
	if err := codexshared.Write(path, map[string]any{"type": "codex", "access_token": "worker-access"}); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileState(cfg); err != nil {
		t.Fatal(err)
	}
	stale := cfg.CloneForRuntime()
	var calls atomic.Int32
	received := make(chan struct{}, 2)
	release := make(chan struct{})
	defer close(release)
	cfg.Codex.Runtime.URL = serveMaster(t, validCaps(), func(conn *websocket.Conn, msg message) {
		if msg.Method != "cpa/credential/reload" {
			t.Error("unexpected method")
		}
		calls.Add(1)
		received <- struct{}{}
		<-release
		_ = conn.WriteJSON(map[string]any{"id": msg.ID, "result": map[string]any{}})
	})
	cfg.Codex.Runtime.Enabled = false
	done := make(chan error, 1)
	go func() { done <- ApplyConfig(t.Context(), cfg) }()
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("master was not notified")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("unresponsive master blocked local takeover")
	}
	disk, err := codexshared.Read(path)
	state, _ := codexshared.Get(disk)
	if err != nil || state.Enabled || Enabled(stale) || Enabled(cfg) {
		t.Fatal("failed to transfer refresh ownership")
	}
	if err := ApplyConfig(context.Background(), cfg); err != nil || calls.Load() != 1 {
		t.Fatal("unchanged applied mode reloaded master", err)
	}
}

func TestCodexModeOffSupersedesStalledActivation(t *testing.T) {
	cfg := &config.Config{AuthDir: t.TempDir()}
	path := CredentialPath(cfg, "stalled.json")
	if err := codexshared.Write(path, map[string]any{"type": "codex"}); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileState(cfg); err != nil {
		t.Fatal(err)
	}
	waiting := make(chan struct{})
	defer StopReload(cfg)
	enable := cfg.CloneForRuntime()
	enable.Codex.Runtime.Enabled = true
	enable.Codex.Runtime.URL = serveMaster(t, validCaps(), func(conn *websocket.Conn, _ message) {
		close(waiting)
		_, _, _ = conn.ReadMessage()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- ApplyConfig(ctx, enable) }()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("activation was not requested")
	}
	cfg.Codex.Runtime.URL = "ws://127.0.0.1:1"
	if err := ApplyConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != context.Canceled {
			t.Fatal("stale activation was not cancelled", err)
		}
	case <-ctx.Done():
		t.Fatal("pending activation survived shutdown")
	}
	disk, err := codexshared.Read(path)
	state, _ := codexshared.Get(disk)
	if err != nil || state.Enabled || Enabled(enable) {
		t.Fatal("late activation overrode local ownership")
	}
}

func TestCodexModeOffDoesNotIgnoreLocalWriteFailure(t *testing.T) {
	cfg := &config.Config{AuthDir: t.TempDir()}
	cfg.Codex.Runtime.Enabled = true
	path := CredentialPath(cfg, "blocked.json")
	if err := codexshared.Write(path, map[string]any{"type": "codex"}); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileState(cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path + ".lock"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".lock", 0700); err != nil {
		t.Fatal(err)
	}
	cfg.Codex.Runtime.Enabled = false
	if err := ApplyConfig(t.Context(), cfg); err == nil || !Enabled(cfg) {
		t.Fatal("unsafe takeover without the file lock")
	}
	disk, err := codexshared.Read(path)
	state, _ := codexshared.Get(disk)
	if err != nil || !state.Enabled {
		t.Fatal("failed takeover modified the worker flag")
	}
}

func TestCodexSharedModeAndOriginalFileIdentity(t *testing.T) {
	dir := t.TempDir()
	id := "team/中文 Original.JSON"
	path := filepath.Join(dir, id)
	metadata := map[string]any{"type": "codex", "access_token": "latest", "refresh_token": "latest-refresh", "extension": true, "use_siwc": true, "siwc": map[string]any{"access_token": "siwc-current", "refresh_token": "siwc-refresh"}, "codex_cli": map[string]any{"enabled": true, "owner": "codex", "worker_id": "old"}}
	if err := codexshared.Write(path, metadata); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{AuthDir: dir, Codex: config.CodexConfig{Runtime: config.CodexRuntimeConfig{CredentialModes: map[string]bool{id: true}}}}
	check := func(enabled bool) {
		t.Helper()
		got, err := codexshared.Read(path)
		if err != nil {
			t.Fatal(err)
		}
		state, _ := codexshared.Get(got)
		flags := got["codex_cli"].(map[string]any)
		if got["use_siwc"] != true || !reflect.DeepEqual(got["siwc"], metadata["siwc"]) {
			t.Fatal("mode update changed the SIWC partition", got)
		}
		if state.Enabled != enabled || got["access_token"] != "latest" || got["extension"] != true || flags["owner"] != nil || flags["worker_id"] != nil {
			t.Fatal(got)
		}
	}
	if err := ReconcileState(cfg); err != nil {
		t.Fatal(err)
	}
	check(false)
	cfg.Codex.Runtime.Enabled = true
	if err := ReconcileState(cfg); err != nil {
		t.Fatal(err)
	}
	check(true)
	creds, err := ListCredentials(cfg)
	if err != nil || len(creds) != 1 || creds[0].ID != id {
		t.Fatal(creds, err)
	}
	fresh, pathRead, err := LoadSharedAuth(cfg, &coreauth.Auth{ID: id, Provider: "codex", Metadata: map[string]any{"access_token": "stale"}})
	if err != nil || pathRead != path || fresh.Metadata["access_token"] != "latest" {
		t.Fatal(fresh, pathRead, err)
	}
	// A direct edit remains effective across unrelated reloads.
	metadata, _ = codexshared.Read(path)
	codexshared.Set(metadata, codexshared.State{Enabled: false})
	if err := codexshared.Write(path, metadata); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileState(cfg); err != nil {
		t.Fatal(err)
	}
	check(false)
	cfg.Codex.Runtime.Enabled = false
	if err := ReconcileState(cfg); err != nil {
		t.Fatal(err)
	}
	check(false)
	fresh, _, err = LoadSharedAuth(cfg, &coreauth.Auth{ID: id, Provider: "codex", Metadata: map[string]any{"access_token": "stale"}})
	if err != nil || fresh.Metadata["access_token"] != "latest" {
		t.Fatal("disabled mode lost latest token", err)
	}
}

func TestCodexSharedOffNeedsNoMaster(t *testing.T) {
	cfg := &config.Config{AuthDir: t.TempDir(), Codex: config.CodexConfig{Runtime: config.CodexRuntimeConfig{URL: "ws://127.0.0.1:1"}}}
	if err := ApplyConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if err := ApplyConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
}

func TestCodexSharedPreferenceChangeLeavesOtherFileToggleAlone(t *testing.T) {
	cfg := &config.Config{AuthDir: t.TempDir(), Codex: config.CodexConfig{Runtime: config.CodexRuntimeConfig{Enabled: true, CredentialModes: map[string]bool{"a.json": true, "b.json": false}}}}
	for _, id := range []string{"a.json", "b.json"} {
		if err := codexshared.Write(CredentialPath(cfg, id), map[string]any{"type": "codex"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := ReconcileState(cfg); err != nil {
		t.Fatal(err)
	}
	first, err := codexshared.Read(CredentialPath(cfg, "a.json"))
	if err != nil {
		t.Fatal(err)
	}
	codexshared.Set(first, codexshared.State{Enabled: false})
	if err := codexshared.Write(CredentialPath(cfg, "a.json"), first); err != nil {
		t.Fatal(err)
	}
	cfg.Codex.Runtime.CredentialModes["b.json"] = true
	if err := ReconcileState(cfg); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"a.json": false, "b.json": true} {
		metadata, err := codexshared.Read(CredentialPath(cfg, id))
		if err != nil {
			t.Fatal(err)
		}
		state, _ := codexshared.Get(metadata)
		if state.Enabled != want {
			t.Fatalf("%s enabled=%v want=%v", id, state.Enabled, want)
		}
	}
}
