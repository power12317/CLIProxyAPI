package helps

import (
	"bytes"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestCodexFastModeSupportedSpeeds(t *testing.T) {
	for _, tc := range []struct {
		tiers       modelcatalog.CodexServiceTiers
		fast, ultra string
	}{
		{modelcatalog.CodexServiceTiers{}, "", ""},
		{modelcatalog.CodexServiceTiers{Priority: true}, "priority", "priority"},
		{modelcatalog.CodexServiceTiers{Ultrafast: true}, "", "ultrafast"},
		{modelcatalog.CodexServiceTiers{Priority: true, Ultrafast: true}, "priority", "ultrafast"},
	} {
		for request, want := range map[string]string{"priority": tc.fast, "ultrafast": tc.ultra} {
			if got := codexSupportedSpeed(request, tc.tiers); got != want {
				t.Errorf("request=%s tiers=%+v got=%q want=%q", request, tc.tiers, got, want)
			}
		}
	}
}

func TestCodexFastModeOverrides(t *testing.T) {
	for _, mode := range []string{"", "auto", "default", "fast", "ultrafast", " FAST ", "unknown"} {
		for _, input := range []string{"", "default", "fast", "priority", "ultrafast"} {
			t.Run(mode+"/"+input, func(t *testing.T) {
				body := []byte("{ \"model\":\"unknown-speed\", \"input\":[] }")
				if input != "" {
					body = []byte("{ \"model\":\"unknown-speed\", \"input\":[], \"service_tier\":\"" + input + "\" }")
				}
				original := bytes.Clone(body)
				cfg := &config.Config{CodexHeaderDefaults: config.CodexHeaderDefaults{FastMode: mode}}
				got := ApplyCodexFastMode(body, cfg)
				want := input
				switch mode {
				case "default", "fast", " FAST ", "ultrafast":
					want = ""
				default:
					if !bytes.Equal(got, body) {
						t.Fatal("auto must preserve the body byte for byte")
					}
				}
				tier := ojson.GetBytes(got, "service_tier")
				if tier.String() != want || (want == "" && tier.Exists()) {
					t.Fatalf("tier=%s want=%q", tier.Raw, want)
				}
				if !bytes.Equal(body, original) {
					t.Fatal("source payload changed")
				}
				if ojson.GetBytes(got, "model").String() != "unknown-speed" || !ojson.GetBytes(got, "input").IsArray() {
					t.Fatal("unrelated fields changed")
				}
			})
		}
	}
	body := []byte("{\"service_tier\":\"priority\"}")
	if !bytes.Equal(ApplyCodexFastMode(body, nil), body) {
		t.Fatal("nil config changed payload")
	}
}

func TestCodexFastModeUsageRecord(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{{"auto", "auto"}, {"default", "default"}, {"fast", "priority"}, {"ultrafast", "ultrafast"}} {
		t.Run(tc.mode, func(t *testing.T) {
			reporter := &UsageReporter{model: "gpt-6-astra", serviceTier: "auto"}
			reporter.SetCodexFastMode(&config.Config{CodexHeaderDefaults: config.CodexHeaderDefaults{FastMode: tc.mode}})
			record := reporter.buildRecordForModel("gpt-6-astra", usage.Detail{ResponseServiceTier: "default"}, false, usage.Failure{})
			if record.ServiceTier != tc.want {
				t.Fatalf("request tier=%q want=%q", record.ServiceTier, tc.want)
			}
			if record.ResponseServiceTier != "default" {
				t.Fatal("upstream reported tier changed")
			}
		})
	}
	reporter := &UsageReporter{serviceTier: "fast"}
	reporter.SetCodexFastMode(&config.Config{})
	if reporter.serviceTier != "fast" {
		t.Fatal("auto changed the client-requested tier")
	}
}
