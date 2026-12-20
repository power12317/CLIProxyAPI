package management

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codexshared"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	bridge "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/codexruntime"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// Callback completion and status polling may observe the same completed login.
var runtimeOAuthCompletionMu sync.Mutex

// runtimeOAuthRecord uses the same identity and filename rules as native CPA OAuth.
func runtimeOAuthRecord(dir string, metadata map[string]any) (*coreauth.Auth, error) {
	raw, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("encode Codex credential: %w", err)
	}
	storage := &codexauth.CodexTokenStorage{}
	if err := json.Unmarshal(raw, storage); err != nil {
		return nil, fmt.Errorf("read Codex credential tokens: %w", err)
	}
	storage.ApplyLoginClaims()
	if storage.Email == "" || strings.TrimSpace(storage.AccessToken) == "" {
		return nil, fmt.Errorf("completed Codex OAuth credential is missing email or access token")
	}
	system, _ := metadata["codex_client_system"].(string)
	name, err := storage.LoginFileName(dir, system)
	if err != nil {
		return nil, err
	}
	metadata["email"] = storage.Email
	metadata["account_id"] = storage.AccountID
	metadata["plan_type"] = storage.PlanType
	metadata["auth_kind"] = coreauth.AuthKindOAuth
	return &coreauth.Auth{
		ID: name, FileName: name, Provider: "codex", Storage: storage,
		Metadata: metadata, Attributes: map[string]string{"plan_type": storage.PlanType},
	}, nil
}

func (h *Handler) completeRuntimeOAuth(c *gin.Context, state string, metadata map[string]any) bool {
	runtimeOAuthCompletionMu.Lock()
	defer runtimeOAuthCompletionMu.Unlock()
	_, _, _, _, completed, exists := GetOAuthSessionDetails(state)
	if exists && completed {
		return true
	}
	if err := guardOAuthSessionPendingForSave(state, "codex"); err != nil {
		runtimeHTTPError(c, err)
		return false
	}
	ctx := c.Request.Context()
	credentialID, _ := metadata["credential_id"].(string)
	cfg := h.codexRuntimeConfig()
	path := bridge.CredentialPath(cfg, credentialID)
	if isNew, _ := metadata["new_credential"].(bool); isNew {
		loginID := runtimeOAuthLoginID(metadata)
		id, errID := uuid.Parse(strings.TrimSuffix(credentialID, ".json"))
		if errID != nil || id.Version() != 4 || credentialID != id.String()+".json" || loginID == "" {
			runtimeHTTPError(c, fmt.Errorf("invalid temporary Codex OAuth credential"))
			return false
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			runtimeHTTPError(c, fmt.Errorf("invalid temporary Codex OAuth file"))
			return false
		}
		credential, err := codexshared.Read(path)
		if err != nil {
			runtimeHTTPError(c, fmt.Errorf("read completed Codex OAuth credential: %w", err))
			return false
		}
		token, _ := credential["access_token"].(string)
		record, err := runtimeOAuthRecord(cfg.AuthDir, credential)
		if err != nil {
			runtimeHTTPError(c, err)
			return false
		}
		// Use CPA's normal save path so repeat logins preserve existing account settings.
		savedPath, err := h.saveTokenRecord(ctx, record)
		if err != nil {
			runtimeHTTPError(c, fmt.Errorf("save named Codex OAuth credential: %w", err))
			return false
		}
		if savedPath == "" || filepath.Clean(savedPath) == filepath.Clean(path) {
			runtimeHTTPError(c, fmt.Errorf("no separate saved Codex credential"))
			return false
		}
		if err := cleanupRuntimeOAuth(ctx, cfg, credentialID, loginID, token); err != nil {
			runtimeHTTPError(c, err)
			return false
		}
		h.removeAuthsForPath(ctx, path, credentialID)
		_, ok := h.saveRuntimeConfig(c, func(next *config.Config) error {
			selected, found := next.Codex.Runtime.CredentialModes[credentialID]
			if !found {
				selected = true
			}
			if next.Codex.Runtime.CredentialModes == nil {
				next.Codex.Runtime.CredentialModes = make(map[string]bool)
			}
			delete(next.Codex.Runtime.CredentialModes, credentialID)
			next.Codex.Runtime.CredentialModes[record.ID] = selected
			return nil
		}, record.ID)
		if !ok {
			return false
		}
		path = savedPath
	}
	h.syncRuntimeAuth(ctx, path)
	CompleteOAuthSession(state)
	return true
}

func cleanupRuntimeOAuth(ctx context.Context, cfg *config.Config, credentialID, loginID, token string) error {
	path := bridge.CredentialPath(cfg, credentialID)
	bridge.CancelCredential(path)
	// Only the master owns CODEX_HOME. Stop and reap the worker before
	// removing the shared file or releasing its lock for the last time.
	err := codexauth.WithFileLock(path, func() error {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("invalid Codex OAuth placeholder file")
		}
		current, err := codexshared.Read(path)
		if err != nil || current["type"] != "codex" || current["access_token"] != token {
			return fmt.Errorf("Codex OAuth placeholder changed during save")
		}
		return codexauth.WriteJSONFileAtomic(path, map[string]any{
			"type": "codex", "auth_kind": coreauth.AuthKindOAuth, "disabled": true,
			"codex_cli": map[string]any{"enabled": false}, "cpa_oauth_cleanup_login_id": loginID,
		})
	})
	if err != nil {
		return fmt.Errorf("disable Codex OAuth placeholder: %w", err)
	}
	client, err := bridge.Dial(ctx, cfg.Codex.Runtime.Endpoint())
	if err != nil {
		return err
	}
	var result struct {
		HomeCleaned bool `json:"oauthHomeCleaned"`
	}
	err = client.Call("cpa/credential/reload", map[string]any{
		"credentialId": credentialID, "cleanupLoginId": loginID,
	}, &result)
	client.Close()
	if err != nil {
		return fmt.Errorf("stop Codex OAuth placeholder worker: %w", err)
	}
	if !result.HomeCleaned {
		log.Warn("Codex Server did not confirm temporary OAuth directory cleanup, upgrade Codex Server")
	}
	if err := codexauth.WithFileLock(path, func() error {
		current, err := codexshared.Read(path)
		if err != nil || current["cpa_oauth_cleanup_login_id"] != loginID || current["disabled"] != true ||
			current["access_token"] != nil || current["refresh_token"] != nil || current["id_token"] != nil {
			return fmt.Errorf("Codex OAuth placeholder no longer belongs to this login")
		}
		return os.Remove(path)
	}); err != nil {
		return fmt.Errorf("remove Codex OAuth placeholder: %w", err)
	}
	if err := os.Remove(path + ".lock"); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove Codex OAuth placeholder lock: %w", err)
	}
	return nil
}
