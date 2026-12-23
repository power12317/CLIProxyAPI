package helps

import (
	"errors"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestSIWCAudioBoundaries(t *testing.T) {
	const audio = `{"type":"input_audio","audio_url":"data:audio/wav;base64,AAAA"}`
	const user = `{"role":"user","content":[` + audio + `]}`
	const text = `{"type":"message","role":"user","content":"input_audio"}`
	const tool = `{"type":"function_call_output","call_id":"c","output":[` + audio + `,{"type":"input_\u0061udio","input_audio":{"data":"AAAA","format":"wav"}}]}`
	for _, tc := range []struct {
		name, input     string
		compact, reject bool
		omitted         int
	}{
		{"assistant boundary", user + `,{"role":"assistant","content":"ok"},` + text, false, false, 1},
		{"tool boundary", user + `,{"type":"function_call","call_id":"c"},` + tool, false, false, 3},
		{"current after history", user + `,{"role":"assistant","content":"ok"},` + user, false, true, 1},
		{"parallel users", user + "," + text, false, true, 0},
		{"trailing context", user + `,{"type":"additional_tools","tools":[]}`, false, true, 0},
		{"tool result alone", tool, false, false, 2},
		{"tool result is not a reply", user + "," + tool, false, true, 2},
		{"compact", user, true, false, 1},
		{"no structural audio", text + `,{"type":"custom_tool_call_output","output":"input_audio"},{"type":"unknown","content":[` + audio + `]}`, false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"input":[` + tc.input + `]}`
			for _, siwc := range []bool{false, true} {
				doc := ojson.NewDocString(body)
				calls := 0
				err := FinalizeCodexInput(doc, siwc, tc.compact, func(d *ojson.Doc) { calls++ })
				var audioErr *SIWCAudioInputError
				if calls != 1 || (err != nil && !errors.As(err, &audioErr)) || (err != nil) != (tc.reject && siwc) {
					t.Fatalf("siwc=%t calls=%d err=%v", siwc, calls, err)
				}
				if !siwc || (tc.omitted == 0) {
					if doc.String() != body {
						t.Fatal("unchanged input was rewritten")
					}
				} else if strings.Count(doc.String(), siwcOmittedAudio) != tc.omitted {
					t.Fatalf("expected %d placeholders", tc.omitted)
				}
			}
		})
	}
}

func TestSIWCAudioFinalRules(t *testing.T) {
	doc := ojson.NewDocString(`{"input":[{"type":"function_call_output","output":[{"type":"input_audio","audio_url":"file.wav"}]},{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}]}]}`)
	err := FinalizeCodexInput(doc, true, false, func(d *ojson.Doc) {
		if d.Get("input.0.output.0").Raw != siwcOmittedAudio {
			t.Fatal("rules did not see omission")
		}
		_ = d.Set("input.0.output.0.text", "configured")
		_ = d.Delete("input.1.content.0")
	})
	if err != nil || doc.Get("input.0.output.0.text").String() != "configured" || doc.Get("input.1.content.0").Exists() {
		t.Fatalf("final rules lost: %v", err)
	}
}
