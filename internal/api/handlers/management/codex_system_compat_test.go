package management

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexClientSystemForAuthDefaultsToMac(t *testing.T) {
	if got := codexClientSystemForAuth(&coreauth.Auth{Provider: "codex"}); got != "mac" {
		t.Fatalf("missing system = %q, want mac", got)
	}
	if got := codexClientSystemForAuth(&coreauth.Auth{Provider: "codex", Metadata: map[string]any{"codex_client_system": "windows"}}); got != "windows" {
		t.Fatalf("windows system = %q", got)
	}
}

func TestGetCodexCapabilities(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &Handler{}
	router := gin.New()
	router.GET("/codex-capabilities", h.GetCodexCapabilities)
	req := httptest.NewRequest(http.MethodGet, "/codex-capabilities", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["system_scoped_oauth"] != true {
		t.Fatalf("system_scoped_oauth = %#v", body["system_scoped_oauth"])
	}
	if _, exists := body["identity_confuse"]; exists {
		t.Fatal("deprecated identity confusion capability must be absent")
	}
	if body["codex_runtime"] != true {
		t.Fatal("Codex runtime capability must be preserved")
	}
}
