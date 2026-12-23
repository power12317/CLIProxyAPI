package helps

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// Match Codex's unsupported-media placeholder without changing the stored turn.
const siwcOmittedAudio = `{"type":"input_text","text":"audio content omitted because you do not support audio input"}`

type SIWCAudioInputError struct{ field string }

func (e *SIWCAudioInputError) Error() string {
	return "SIWC does not support audio input at " + e.field + ". Process the audio locally and send the result as text."
}

func (*SIWCAudioInputError) IsRequestStop() bool   { return true }
func (*SIWCAudioInputError) IsRequestScoped() bool { return true }
func (*SIWCAudioInputError) StatusCode() int       { return http.StatusBadRequest }

// FinalizeCodexInput adapts only the outgoing SIWC document. User rules may
// remove or replace current audio, so validate it read-only after those rules.
func FinalizeCodexInput(doc *ojson.Doc, siwc, compact bool, finalize func(*ojson.Doc)) error {
	if !siwc || doc == nil {
		finalize(doc)
		return nil
	}
	omit, current := siwcAudioPaths(doc, compact)
	for _, path := range omit {
		if err := doc.SetRaw(path, siwcOmittedAudio); err != nil {
			return fmt.Errorf("replace SIWC audio at %s: %w", path, err)
		}
	}
	finalize(doc)
	if current != "" {
		if _, remaining := siwcAudioPaths(doc, false); remaining != "" {
			return &SIWCAudioInputError{field: remaining}
		}
	}
	return nil
}

// Work backwards. Consecutive user messages may belong to one submission.
// Only a later model response establishes that a user message is history.
// Tool results can always be represented by text, even in an incremental turn.
func siwcAudioPaths(doc *ojson.Doc, history bool) (omit []string, current string) {
	input := doc.Get("input")
	if !input.IsArray() || (!strings.Contains(input.Raw, "input_audio") && !strings.Contains(input.Raw, `\u`)) {
		return nil, ""
	}
	items := input.Array()
	for i := len(items) - 1; i >= 0; i-- {
		item := items[i]
		var field string
		canOmit := history
		switch item.Get("type").String() {
		case "function_call", "custom_tool_call":
			history = true
			continue
		case "function_call_output", "custom_tool_call_output":
			field, canOmit = "output", true
		case "message", "":
			field = "content"
			switch item.Get("role").String() {
			case "assistant":
				history, canOmit = true, true
			case "tool":
				canOmit = true
			}
		default:
			continue
		}
		parts := item.Get(field)
		if !parts.IsArray() {
			continue
		}
		for j, part := range parts.Array() {
			if part.Get("type").String() != "input_audio" {
				continue
			}
			path := fmt.Sprintf("input.%d.%s.%d", i, field, j)
			if canOmit {
				omit = append(omit, path)
			} else if current == "" {
				current = path
			}
		}
	}
	return omit, current
}
