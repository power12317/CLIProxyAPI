package codexruntime

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codexshared"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

var sharedRequests = struct {
	sync.Mutex
	next     uint64
	requests map[string]map[uint64]context.CancelFunc
}{requests: make(map[string]map[uint64]context.CancelFunc)}

// Serialize file transitions per shared directory, never across a master RPC.
type runtimeTransition struct {
	sync.Mutex
	applied    *config.CodexRuntimeConfig
	cancel     context.CancelFunc
	generation uint64
}

var transitions sync.Map

func transitionFor(dir string) *runtimeTransition {
	v, _ := transitions.LoadOrStore(dir, &runtimeTransition{})
	return v.(*runtimeTransition)
}

// StopReload releases a pending notification on service shutdown.
func StopReload(cfg *config.Config) {
	if cfg == nil || cfg.AuthDir == "" {
		return
	}
	state := transitionFor(cfg.AuthDir)
	state.Lock()
	defer state.Unlock()
	if state.cancel != nil {
		state.cancel()
		state.cancel = nil
	}
}

func Enabled(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	return codexshared.RuntimeEnabled(cfg.AuthDir, cfg.Codex.Runtime.Enabled)
}

func CancelCredential(path string) {
	sharedRequests.Lock()
	for _, cancel := range sharedRequests.requests[path] {
		cancel()
	}
	sharedRequests.Unlock()
}

func Track(ctx context.Context, path string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	sharedRequests.Lock()
	sharedRequests.next++
	id := sharedRequests.next
	if sharedRequests.requests[path] == nil {
		sharedRequests.requests[path] = make(map[uint64]context.CancelFunc)
	}
	sharedRequests.requests[path][id] = cancel
	sharedRequests.Unlock()
	return ctx, func() {
		cancel()
		sharedRequests.Lock()
		delete(sharedRequests.requests[path], id)
		if len(sharedRequests.requests[path]) == 0 {
			delete(sharedRequests.requests, path)
		}
		sharedRequests.Unlock()
	}
}

// Credential identifies an existing file by the same relative path as CPA Auth.ID.
type Credential struct {
	ID       string
	Path     string
	Metadata map[string]any
}

func CredentialPath(cfg *config.Config, id string) string {
	if cfg == nil || cfg.AuthDir == "" || id == "" {
		return ""
	}
	return filepath.Join(cfg.AuthDir, filepath.FromSlash(id))
}

func ListCredentials(cfg *config.Config) ([]Credential, error) {
	credentials := make([]Credential, 0)
	if cfg == nil || cfg.AuthDir == "" {
		return credentials, nil
	}
	err := filepath.WalkDir(cfg.AuthDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".json") {
			return nil
		}
		metadata, err := codexshared.Read(path)
		if err != nil {
			return fmt.Errorf("read credential %q: %w", filepath.Base(path), err)
		}
		provider, _ := metadata["type"].(string)
		if !strings.EqualFold(strings.TrimSpace(provider), "codex") {
			return nil
		}
		id, err := filepath.Rel(cfg.AuthDir, path)
		if err != nil {
			return err
		}
		if runtime.GOOS == "windows" {
			id = strings.ToLower(id)
		}
		credentials = append(credentials, Credential{ID: id, Path: path, Metadata: metadata})
		return nil
	})
	if os.IsNotExist(err) {
		err = nil
	}
	return credentials, err
}

// LoadSharedAuth rereads shared tokens in either mode without changing the file identity.
func LoadSharedAuth(cfg *config.Config, auth *coreauth.Auth) (*coreauth.Auth, string, error) {
	return loadSharedAuth(cfg, auth, false)
}

// LoadRefreshAuth also rereads files whose worker flag is missing after handoff.
func LoadRefreshAuth(cfg *config.Config, auth *coreauth.Auth) (*coreauth.Auth, string, error) {
	return loadSharedAuth(cfg, auth, true)
}

func loadSharedAuth(cfg *config.Config, auth *coreauth.Auth, refresh bool) (*coreauth.Auth, string, error) {
	if auth == nil {
		return auth, "", nil
	}
	_, shared := codexshared.Get(auth.Metadata)
	if !strings.EqualFold(auth.Provider, "codex") {
		return auth, "", nil
	}
	path := auth.Attributes[coreauth.AttributePath]
	if path == "" {
		path = CredentialPath(cfg, auth.ID)
	}
	if path == "" {
		if !shared {
			return auth, "", nil
		}
		return nil, "", fail(400, "Shared Codex credential has no file path")
	}
	metadata, err := codexshared.Read(path)
	if err != nil {
		if !shared && os.IsNotExist(err) {
			return auth, "", nil
		}
		return nil, "", fail(503, "Shared Codex credential could not be read")
	}
	if _, ok := codexshared.Get(metadata); !ok && !refresh {
		return auth, "", nil
	}
	copy := auth.Clone()
	copy.Metadata = metadata
	return copy, path, nil
}

func PrepareShared(ctx context.Context, cfg *config.Config, auth *coreauth.Auth) (context.Context, *coreauth.Auth, func(), bool, error) {
	fresh, path, err := LoadSharedAuth(cfg, auth)
	if err != nil {
		return ctx, auth, func() {}, false, err
	}
	if path == "" {
		return ctx, auth, func() {}, false, nil
	}
	ctx, release := Track(ctx, path)
	state, _ := codexshared.Get(fresh.Metadata)
	disabled, _ := fresh.Metadata["disabled"].(bool)
	return ctx, fresh, release, Enabled(cfg) && state.Enabled && !disabled, nil
}

type releasedBody struct {
	io.ReadCloser
	release func()
}

func (b *releasedBody) Close() error { defer b.release(); return b.ReadCloser.Close() }
func ReleaseBody(body io.ReadCloser, release func()) io.ReadCloser {
	return &releasedBody{ReadCloser: body, release: release}
}

// ReconcileState updates effective file flags only when selection changes.
func ReconcileState(cfg *config.Config) error {
	return applyRuntimeState(nil, cfg)
}

func (s *runtimeTransition) commit(cfg *config.Config) {
	current := cfg.Codex.Runtime
	current.CredentialModes = maps.Clone(current.CredentialModes)
	s.applied = &current
	codexshared.SetRuntimeEnabled(cfg.AuthDir, current.Enabled)
}

func (s *runtimeTransition) reconcile(cfg *config.Config, credentialIDs ...string) (bool, error) {
	previous, known := s.applied, s.applied != nil
	if !known {
		previous = &config.CodexRuntimeConfig{}
	}
	current := cfg.Codex.Runtime
	globalChanged := !known || previous.Enabled != current.Enabled
	modeChanged := globalChanged || previous.Endpoint() != current.Endpoint() || !maps.Equal(previous.CredentialModes, current.CredentialModes)
	if current.Enabled {
		codexshared.SetRuntimeEnabled(cfg.AuthDir, true)
	} else if known && previous.Enabled {
		// Keep CPA refresh stopped until every worker flag has been cleared under lock.
		codexshared.SetRuntimeEnabled(cfg.AuthDir, true)
	}
	credentials, err := ListCredentials(cfg)
	if err != nil {
		return false, fmt.Errorf("list Codex credentials: %w", err)
	}
	changed := false
	updated := 0
	for _, credential := range credentials {
		state, exists := codexshared.Get(credential.Metadata)
		if !current.Enabled && state.Enabled {
			codexshared.SetRuntimeEnabled(cfg.AuthDir, true)
		}
		selected, explicit := current.CredentialModes[credential.ID]
		prior, wasExplicit := previous.CredentialModes[credential.ID]
		selectionChanged := globalChanged || prior != selected || wasExplicit != explicit || slices.Contains(credentialIDs, credential.ID)
		// Unrelated reloads and token changes do not override a direct file toggle.
		if !selectionChanged && exists && (current.Enabled || !state.Enabled) {
			continue
		}
		if !explicit {
			selected = true
			if !known && current.Enabled && exists {
				selected = state.Enabled
			}
		}
		enabled := current.Enabled && selected
		if !exists && !enabled {
			continue
		}
		old, _ := credential.Metadata["codex_cli"].(map[string]any)
		_, oldOwner := old["owner"]
		_, oldWorker := old["worker_id"]
		if exists && state.Enabled == enabled && !oldOwner && !oldWorker {
			continue
		}
		CancelCredential(credential.Path)
		if err := SetCredentialEnabled(credential.Path, enabled); err != nil {
			return changed, fmt.Errorf("write Codex mode for credential %q: %w", credential.ID, err)
		}
		changed = true
		updated++
		log.WithFields(log.Fields{"auth_id": credential.ID, "auth_file": credential.ID, "enabled": enabled, "operation": "codex_mode_sync"}).Info("updated Codex credential mode")
	}
	if changed || modeChanged {
		log.WithFields(log.Fields{"enabled": current.Enabled, "updated_credentials": updated, "operation": "codex_mode_sync"}).Info("synchronized Codex credential files")
	}
	return changed || modeChanged && (current.Enabled || known && previous.Enabled) || Enabled(cfg) != current.Enabled, nil
}

// ApplyConfig requires the master for activation only. On shutdown, the locked
// file flags fence worker rotations even when the master is unreachable.
func ApplyConfig(ctx context.Context, cfg *config.Config, credentialIDs ...string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return applyRuntimeState(ctx, cfg, credentialIDs...)
}

func applyRuntimeState(ctx context.Context, cfg *config.Config, credentialIDs ...string) error {
	if cfg == nil || cfg.AuthDir == "" {
		return nil
	}
	s := transitionFor(cfg.AuthDir)
	s.Lock()
	defer s.Unlock()
	changed, err := s.reconcile(cfg, credentialIDs...)
	if err != nil {
		return err
	}
	if !changed && ctx != nil {
		s.commit(cfg)
		return nil
	}
	s.generation++
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	if ctx == nil {
		s.commit(cfg)
		return nil
	}
	if cfg.Codex.Runtime.Enabled {
		generation := s.generation
		callCtx, cancel := context.WithCancel(ctx)
		s.cancel = cancel
		s.Unlock()
		err = ReloadCredentials(callCtx, cfg)
		cancel()
		s.Lock()
		if generation != s.generation {
			return context.Canceled
		}
		s.cancel = nil
		if err != nil {
			return fmt.Errorf("reload Codex master: %w", err)
		}
	}
	s.commit(cfg)
	owner := "codex"
	if !cfg.Codex.Runtime.Enabled {
		owner = "cpa"
		// A dead or stalled master must not block the manager's refresh reschedule.
		notify, cancel := context.WithCancel(context.Background())
		s.cancel = cancel
		snapshot := &config.Config{AuthDir: cfg.AuthDir}
		snapshot.Codex.Runtime.URL = cfg.Codex.Runtime.Endpoint()
		go func() {
			defer cancel()
			if err := ReloadCredentials(notify, snapshot); err != nil && notify.Err() == nil {
				log.WithError(err).Warn("Codex master notification failed after local credential takeover")
			}
		}()
	}
	log.WithFields(log.Fields{"enabled": cfg.Codex.Runtime.Enabled, "refresh_owner": owner, "operation": "codex_mode_apply"}).Info("applied Codex runtime mode")
	return nil
}

// ReloadCredentials rescans file identities even when the mode flags have not changed.
func ReloadCredentials(ctx context.Context, cfg *config.Config) error {
	if cfg == nil {
		return nil
	}
	client, err := Dial(ctx, cfg.Codex.Runtime.Endpoint())
	if err != nil {
		return err
	}
	defer client.Close()
	return client.Call("cpa/credential/reload", map[string]any{}, nil)
}

// SetCredentialEnabled updates only the worker flag under the shared credential lock.
func SetCredentialEnabled(path string, enabled bool) error {
	return codex.WithFileLock(path, func() error {
		metadata, err := codexshared.Read(path)
		if err != nil {
			return err
		}
		codexshared.Set(metadata, codexshared.State{Enabled: enabled})
		return codex.WriteJSONFileAtomic(path, metadata)
	})
}
