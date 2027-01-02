package helps

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog"
)

func codexFastModeTier(cfg *config.Config) (string, bool) {
	if cfg == nil {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(cfg.CodexHeaderDefaults.FastMode)) {
	case "default":
		return "default", true
	case "fast":
		return "priority", true
	case "ultrafast":
		return "ultrafast", true
	default:
		return "", false
	}
}

// ApplyCodexFastMode applies the same override to a translated byte payload.
func ApplyCodexFastMode(body []byte, cfg *config.Config) []byte {
	tier, override := codexFastModeTier(cfg)
	if !override {
		return body
	}
	doc := ojson.NewDoc(body)
	if err := applyCodexTier(doc, tier); err != nil {
		return body
	}
	return doc.Bytes()
}

// SetCodexFastMode records the operator-selected request tier for monitoring.
// Auto retains the original client-requested tier and its existing fallback.
func (r *UsageReporter) SetCodexFastMode(cfg *config.Config) {
	if r == nil {
		return
	}
	if tier, override := codexFastModeTier(cfg); override {
		r.serviceTier = tier
	}
}

// ApplyCodexFastModeDoc applies the operator override before final payload rules.
func ApplyCodexFastModeDoc(doc *ojson.Doc, cfg *config.Config) {
	if doc == nil {
		return
	}
	tier, override := codexFastModeTier(cfg)
	if !override {
		return
	}
	_ = applyCodexTier(doc, tier)
}

// Only explicit speed overrides consult the catalog. The model has already
// been resolved to the upstream slug. Never upgrade fast to ultrafast.
func applyCodexTier(doc *ojson.Doc, tier string) error {
	if tier == "default" {
		return doc.Delete("service_tier")
	}
	supported := registry.CodexClientModelServiceTiers(doc.Get("model").String())
	if speed := codexSupportedSpeed(tier, supported); speed != "" {
		return doc.Set("service_tier", speed)
	}
	return doc.Delete("service_tier")
}

func codexSupportedSpeed(tier string, supported modelcatalog.CodexServiceTiers) string {
	if tier == "ultrafast" && supported.Ultrafast {
		return "ultrafast"
	}
	if supported.Priority {
		return "priority"
	}
	return ""
}
