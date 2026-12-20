package codexvideo

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// A hosted read has multiple private inference rounds but only one public
// response. Never expose a private function_call, upload handle or frame.
type streamKey struct{}
type responseStream struct {
	ctx        context.Context
	chunks     chan core.StreamChunk
	id         string
	seq, reads int
	text       map[[2]int]*strings.Builder
}

func streamFrom(ctx context.Context) *responseStream {
	s, _ := ctx.Value(streamKey{}).(*responseStream)
	return s
}

func Stream(ctx context.Context, run func(context.Context) ([]byte, error)) *core.StreamResult {
	s := &responseStream{ctx: ctx, chunks: make(chan core.StreamChunk), id: "resp_" + uuid.NewString(), text: make(map[[2]int]*strings.Builder)}
	go func() {
		defer close(s.chunks)
		body, err := run(context.WithValue(ctx, streamKey{}, s))
		if err == nil {
			err = s.complete(body)
		}
		if err != nil && ctx.Err() == nil {
			s.send(core.StreamChunk{Err: err, UpstreamResponseError: true})
		}
	}()
	return &core.StreamResult{Headers: http.Header{"Content-Type": {"text/event-stream"}}, Chunks: s.chunks}
}

func (s *responseStream) send(chunk core.StreamChunk) {
	select {
	case <-s.ctx.Done():
	case s.chunks <- chunk:
	}
}

func (s *responseStream) event(kind string, fields map[string]any) {
	fields["type"] = kind
	fields["sequence_number"] = s.seq
	s.seq++
	data, err := json.Marshal(fields)
	if err != nil {
		s.send(core.StreamChunk{Err: err})
		return
	}
	s.send(core.StreamChunk{Payload: []byte(fmt.Sprintf("event: %s\ndata: %s\n\n", kind, data))})
}

func (s *responseStream) begin(model string) {
	if s.seq > 0 {
		return
	}
	response := map[string]any{"id": s.id, "object": "response", "model": model, "status": "in_progress", "output": []any{}}
	for _, kind := range []string{"response.created", "response.in_progress"} {
		s.event(kind, map[string]any{"response": response})
	}
}

func (s *responseStream) read(result ojson.Result, item map[string]any) {
	s.begin(result.Get("model").String())
	s.event("response.output_item.added", map[string]any{"output_index": s.reads, "item": item})
	s.event("response.output_item.done", map[string]any{"output_index": s.reads, "item": item})
	s.reads++
}

func (s *responseStream) delta(index, content int, itemID, text string) {
	key := [2]int{index, content}
	if _, ok := s.text[key]; !ok {
		if content == 0 {
			s.event("response.output_item.added", map[string]any{"output_index": index, "item": map[string]any{"type": "message", "id": itemID, "status": "in_progress", "role": "assistant", "content": []any{}}})
		}
		s.event("response.content_part.added", map[string]any{"output_index": index, "content_index": content, "item_id": itemID, "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
	}
	if s.text[key] == nil {
		s.text[key] = new(strings.Builder)
	}
	s.text[key].WriteString(text)
	if text != "" {
		s.event("response.output_text.delta", map[string]any{"output_index": index, "content_index": content, "item_id": itemID, "delta": text})
	}
}

// Forward actual answer deltas only after at least one successful read.
func Observe(ctx context.Context, data []byte) {
	s := streamFrom(ctx)
	if s == nil || s.reads == 0 {
		return
	}
	ev := ojson.ParseBytes(data)
	if ev.Get("type").String() == "response.output_text.delta" {
		s.delta(s.reads+int(ev.Get("output_index").Int()), int(ev.Get("content_index").Int()), ev.Get("item_id").String(), ev.Get("delta").String())
	}
}

func (s *responseStream) complete(data []byte) error {
	doc := ojson.NewDoc(data)
	if !doc.Get("output").IsArray() || doc.Get("status").String() != "completed" {
		return turnError{"video response missing successful completion"}
	}
	s.begin(doc.Get("model").String())
	for i, item := range doc.Get("output").Array() {
		if i < s.reads {
			continue
		}
		id := item.Get("id").String()
		if item.Get("type").String() != "message" {
			s.event("response.output_item.added", map[string]any{"output_index": i, "item": json.RawMessage(item.Raw)})
		}
		for j, part := range item.Get("content").Array() {
			if part.Get("type").String() != "output_text" {
				continue
			}
			text := part.Get("text").String()
			key := [2]int{i, j}
			var prefix string
			if written := s.text[key]; written != nil {
				prefix = written.String()
			}
			if !strings.HasPrefix(text, prefix) {
				return turnError{"video answer did not match streamed text"}
			}
			s.delta(i, j, id, strings.TrimPrefix(text, prefix))
			delete(s.text, key)
			s.event("response.output_text.done", map[string]any{"output_index": i, "content_index": j, "item_id": id, "text": text})
			s.event("response.content_part.done", map[string]any{"output_index": i, "content_index": j, "item_id": id, "part": json.RawMessage(part.Raw)})
		}
		s.event("response.output_item.done", map[string]any{"output_index": i, "item": json.RawMessage(item.Raw)})
	}
	if len(s.text) > 0 {
		return turnError{"video response missing streamed items"}
	}
	if err := doc.Set("id", s.id); err != nil {
		return err
	}
	s.event("response.completed", map[string]any{"response": json.RawMessage(doc.Bytes())})
	return nil
}
