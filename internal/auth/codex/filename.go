package codex

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/MoeForge/moego/json"
)

// CredentialFileName keeps the installation path stable across subscription changes.
func CredentialFileName(email, hashAccountID string, includeProviderPrefix bool) string {
	prefix := ""
	if includeProviderPrefix {
		prefix = "codex"
	}
	if hash := strings.TrimSpace(hashAccountID); hash != "" {
		prefix += "-" + hash
	}
	return prefix + "-" + strings.TrimSpace(email) + ".json"
}

// LoginFileName reuses a single matching legacy file without renaming it.
// The short hash is for display only. Verify the actual account before reuse.
func (ts *CodexTokenStorage) LoginFileName(dir, system string) (string, error) {
	email := strings.TrimSpace(ts.Email)
	if email == "" || strings.ContainsAny(email, "/\\") {
		return "", fmt.Errorf("invalid Codex OAuth email for credential filename")
	}
	account := strings.TrimSpace(ts.AccountID)
	hash := ""
	if account != "" {
		hash = fmt.Sprintf("%x", sha256.Sum256([]byte(account)))[:8]
	}
	base := CredentialFileName(email, hash, true)
	stem := strings.TrimSuffix(base, ".json")
	windows := strings.EqualFold(strings.TrimSpace(system), "windows")
	if windows {
		base = stem + "-windows.json"
	}
	if dir == "" {
		return base, nil
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return base, nil
	}
	if err != nil {
		return "", err
	}
	var match string
	for _, entry := range entries {
		name := entry.Name()
		if name != base && !(strings.HasPrefix(name, stem+"-") && strings.HasSuffix(name, ".json")) {
			continue
		}
		if !entry.Type().IsRegular() {
			if name == base {
				return "", fmt.Errorf("invalid Codex credential destination %q", name)
			}
			continue
		}
		var old struct {
			CodexTokenStorage
			System string `json:"codex_client_system"`
		}
		raw, errRead := os.ReadFile(filepath.Join(dir, name))
		if errRead != nil {
			return "", errRead
		}
		if json.Unmarshal(raw, &old) != nil || old.Type != "codex" ||
			strings.TrimSpace(old.AccountID) != account || !strings.EqualFold(strings.TrimSpace(old.Email), email) ||
			strings.EqualFold(strings.TrimSpace(old.System), "windows") != windows ||
			!sameLoginUser(old.IDToken, ts.IDToken) {
			if name == base {
				return "", fmt.Errorf("Codex credential identity conflict for %q", name)
			}
			continue
		}
		if name == base {
			return base, nil
		}
		if account == "" || !legacyPlanName(strings.TrimPrefix(name, stem+"-"), old.PlanType, windows) {
			continue
		}
		if match != "" {
			return "", fmt.Errorf("multiple matching Codex credentials, reauthorize the intended file")
		}
		match = name
	}
	if match != "" {
		return match, nil
	}
	return base, nil
}

// Do not adopt an arbitrary copy such as <stem>-backup.json. The historical
// suffix may still refer to an earlier subscription after a token refresh.
func legacyPlanName(suffix, plan string, windows bool) bool {
	suffix = strings.TrimSuffix(suffix, ".json")
	if windows {
		var found bool
		suffix, found = strings.CutSuffix(suffix, "-windows")
		if !found {
			return false
		}
	} else {
		suffix = strings.TrimSuffix(suffix, "-mac")
	}
	switch suffix {
	case "free", "go", "plus", "pro", "team", "business", "enterprise", "edu", "k12":
		return true
	}
	fields := strings.FieldsFunc(strings.ToLower(plan), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	return suffix != "" && suffix == strings.Join(fields, "-")
}

func sameLoginUser(oldToken, newToken string) bool {
	old, _ := ParseJWTToken(oldToken)
	current, _ := ParseJWTToken(newToken)
	if old == nil || current == nil {
		return true
	}
	a, b := old.CodexAuthInfo.ChatgptUserID, current.CodexAuthInfo.ChatgptUserID
	return a == "" || b == "" || a == b
}

// ApplyLoginClaims uses the identity and subscription from the completed login.
func (ts *CodexTokenStorage) ApplyLoginClaims() {
	ts.Email = strings.TrimSpace(ts.Email)
	ts.AccountID = strings.TrimSpace(ts.AccountID)
	ts.PlanType = strings.TrimSpace(ts.PlanType)
	if claims, err := ParseJWTToken(ts.IDToken); err == nil && claims != nil {
		if ts.Email == "" {
			ts.Email = strings.TrimSpace(claims.GetUserEmail())
		}
		if account := strings.TrimSpace(claims.GetAccountID()); account != "" {
			ts.AccountID = account
		}
		if plan := strings.TrimSpace(claims.CodexAuthInfo.ChatgptPlanType); plan != "" {
			ts.PlanType = plan
		}
	}
	if ts.PlanType == "" {
		ts.PlanType = DefaultPlanType
	}
}
