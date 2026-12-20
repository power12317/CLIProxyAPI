package codexvideo

import (
	"errors"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

// Client reads are ordinary model tool calls. Only the caller has access to
// the source. Never resolve a video_id as a path, URI or hosted file.
const clientReadName = "video_read"
const clientMetadataName = "video_metadata"
const clientTools = `[
{"type":"function","name":"video_metadata","description":"Ask the client for duration, dimensions, frame rate and audio availability for its video.","parameters":{"type":"object","properties":{"video_id":{"type":"string"}},"required":["video_id"],"additionalProperties":false}},
{"type":"function","name":"video_read","description":"Ask the client for a time range from its video. Request frames, audio or both.","parameters":{"type":"object","properties":{"video_id":{"type":"string"},"start_seconds":{"type":"number","minimum":0},"end_seconds":{"type":"number"},"modalities":{"type":"array","items":{"type":"string","enum":["audio","frames"]},"minItems":1},"frames":{"type":"object","properties":{"fps":{"type":"number"},"size":{"type":"object","properties":{"width":{"type":"integer"},"height":{"type":"integer"}}}}},"compression":{"type":"number"}},"required":["video_id","start_seconds","end_seconds","modalities"],"additionalProperties":false}}
]`

type ClientVideo struct {
	evidence bool
	ids      map[string]bool
	original []byte
}

func clientName(n string) bool { return n == clientReadName || n == clientMetadataName }

var invalidClient = errors.New("invalid client video tool, reference or call history")

// PrepareClient translates public Responses items to the function protocol
// used by both the direct Codex sender and the model-only worker.
func PrepareClient(body []byte) (*ClientVideo, []byte, error) {
	c := &ClientVideo{ids: map[string]bool{}, original: body}
	root := ojson.ParseBytes(body)
	doc := ojson.NewDoc(body)
	_ = doc.SetRaw("tools", clientTools)
	readers := 0
	for _, tool := range root.Get("tools").Array() {
		if tool.Get("type").String() == "video_read" {
			if tool.Get("execution").String() != "client" {
				return nil, nil, invalidClient
			}
			readers++
			continue
		}
		if clientName(tool.Get("name").String()) || clientName(tool.Get("function.name").String()) {
			return nil, nil, invalidClient
		}
		if err := doc.SetRaw("tools.-1", tool.Raw); err != nil {
			return nil, nil, err
		}
	}
	if readers != 1 {
		return nil, nil, invalidClient
	}
	pending := map[string]string{}
	evidence := false
	for i, item := range root.Get("input").Array() {
		path := fmt.Sprintf("input.%d", i)
		for j, part := range item.Get("content").Array() {
			if part.Get("type").String() != "input_video_reference" {
				continue
			}
			id := part.Get("video_id")
			if part.Get("execution").String() != "client" || part.Get("file_id").Exists() || item.Get("role").String() != "user" || id.Type != ojson.String || id.String() == "" {
				return nil, nil, invalidClient
			}
			c.ids[id.String()] = true
			if err := doc.Set(fmt.Sprintf("%s.content.%d", path, j), map[string]string{"type": "input_text", "text": "[Client video identifier: " + id.Raw + "]"}); err != nil {
				return nil, nil, err
			}
		}
		kind, callID := item.Get("type").String(), item.Get("call_id").String()
		switch kind {
		case "video_metadata_call", "video_read_call":
			name := strings.TrimSuffix(kind, "_call")
			if callID == "" || item.Get("execution").String() != "client" || !c.ids[item.Get("video_id").String()] || pending[callID] != "" {
				return nil, nil, invalidClient
			}
			args := ojson.NewDocString(item.Raw)
			for _, field := range []string{"type", "execution", "call_id", "id", "status"} {
				_ = args.Delete(field)
			}
			pending[callID] = kind + "_output"
			if err := doc.Set(path, map[string]string{"type": "function_call", "name": name, "call_id": callID, "arguments": args.String()}); err != nil {
				return nil, nil, err
			}
		case "video_metadata_call_output", "video_read_call_output":
			if pending[callID] != kind || item.Get("execution").String() != "client" {
				return nil, nil, invalidClient
			}
			delete(pending, callID)
			out := item.Get("output")
			var output any = out.Raw
			if out.Type == ojson.String {
				output = out.String()
			}
			if kind == "video_read_call_output" && out.IsObject() {
				var parts []map[string]string
				for _, frame := range out.Get("frames").Array() {
					url := frame.Get("image_url").String()
					if !strings.HasPrefix(url, "data:image/") || !strings.Contains(url, ";base64,") || frame.Get("timestamp_seconds").Type != ojson.Number {
						return nil, nil, invalidClient
					}
					parts = append(parts, map[string]string{"type": "input_text", "text": "Frame at " + frame.Get("timestamp_seconds").Raw + " seconds"}, map[string]string{"type": "input_image", "image_url": url})
				}
				if audio := out.Get("audio"); audio.Exists() && audio.Type != ojson.Null {
					url := audio.Get("audio_url").String()
					if !strings.HasPrefix(url, "data:audio/") || !strings.Contains(url, ";base64,") || audio.Get("start_seconds").Type != ojson.Number {
						return nil, nil, invalidClient
					}
					parts = append(parts, map[string]string{"type": "input_text", "text": "Audio starting at " + audio.Get("start_seconds").Raw + " seconds"}, map[string]string{"type": "input_audio", "audio_url": url})
				}
				if len(parts) == 0 {
					return nil, nil, invalidClient
				}
				output = parts
				evidence = true
			}
			if err := doc.Set(path, map[string]any{"type": "function_call_output", "call_id": callID, "output": output}); err != nil {
				return nil, nil, err
			}
		}
	}
	if len(c.ids) == 0 || len(pending) != 0 {
		return nil, nil, invalidClient
	}
	c.evidence = evidence
	if !evidence {
		if err := doc.Set("tool_choice", map[string]string{"type": "function", "name": clientReadName}); err != nil {
			return nil, nil, err
		}
	}
	return c, doc.Bytes(), nil
}

func (c *ClientVideo) Restore(response []byte) ([]byte, error) {
	doc := ojson.NewDoc(response)
	if err := doc.SetRaw("tools", ojson.GetBytesNoCopy(c.original, "tools").Raw); err != nil {
		return nil, err
	}
	if choice := ojson.GetBytesNoCopy(c.original, "tool_choice"); choice.Exists() {
		_ = doc.SetRaw("tool_choice", choice.Raw)
	} else {
		_ = doc.Delete("tool_choice")
	}
	requested := false
	for i, item := range doc.Get("output").Array() {
		n := item.Get("name").String()
		if item.Get("type").String() != "function_call" || !clientName(n) || item.Get("namespace").String() != "" {
			continue
		}
		requested = true
		args := ojson.Parse(item.Get("arguments").String())
		call := item.Get("call_id").String()
		id := args.Get("video_id").String()
		if call == "" || !c.ids[id] {
			return nil, turnError{"model requested an unknown client video"}
		}
		obj := map[string]any{"type": n + "_call", "execution": "client", "video_id": id, "status": "completed", "call_id": call, "id": item.Get("id").String()}
		if n == clientReadName {
			start, end := args.Get("start_seconds"), args.Get("end_seconds")
			modes := args.Get("modalities")
			if start.Type != ojson.Number || end.Type != ojson.Number || start.Float() < 0 || end.Float() <= start.Float() || !modes.IsArray() || len(modes.Array()) == 0 {
				return nil, turnError{"invalid client video segment"}
			}
			for _, m := range modes.Array() {
				if m.String() != "frames" && m.String() != "audio" {
					return nil, turnError{"invalid client video modality"}
				}
			}
			for _, key := range []string{"start_seconds", "end_seconds", "modalities", "frames", "compression"} {
				if field := args.Get(key); field.Exists() {
					obj[key] = json.RawMessage(field.Raw)
				}
			}
		}
		if err := doc.Set(fmt.Sprintf("output.%d", i), obj); err != nil {
			return nil, err
		}
	}
	if !c.evidence && !requested {
		return nil, turnError{"model answered without requesting client video evidence"}
	}
	return doc.Bytes(), nil
}
