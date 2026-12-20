package codexvideo

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sync/atomic"

	"github.com/MoeForge/moego/ojson"
)

// Keep file bytes out of JSON, headers, auth metadata and request logging.
type fileKey struct{}

type stagedFile struct {
	sent *atomic.Bool
	id   string
	data []byte
}

func WithFile(ctx context.Context, id string, data []byte) context.Context {
	return context.WithValue(ctx, fileKey{}, stagedFile{sent: new(atomic.Bool), id: id, data: data})
}

func fileFromContext(ctx context.Context) stagedFile {
	if ctx == nil {
		return stagedFile{}
	}
	file, _ := ctx.Value(fileKey{}).(stagedFile)
	return file
}

var ErrReplay = turnError{"video request already sent; automatic replay is forbidden"}

func Active(ctx context.Context) bool   { return fileFromContext(ctx).sent != nil }
func FileID(ctx context.Context) string { return fileFromContext(ctx).id }
func Claim(ctx context.Context) bool {
	p := fileFromContext(ctx).sent
	return p != nil && p.CompareAndSwap(false, true)
}

func File(ctx context.Context) []byte { return fileFromContext(ctx).data }

// Reference recognizes the hosted subset only. Unrelated Responses requests
// (including functions named video_read) must keep their existing route.
func Reference(body []byte) (string, bool, error) {
	root := ojson.ParseBytes(body)
	var id string
	var found, invalid, hasText, client bool
	readers := 0
	for _, t := range root.Get("tools").Array() {
		if t.Get("type").String() == "video_read" {
			found = true
			readers++
			if t.Get("execution").String() == "client" {
				client = true
			} else if t.Get("execution").String() != "server" {
				invalid = true
			}
		} else if t.Get("name").String() == "video_read" || t.Get("function.name").String() == "video_read" {
			invalid = true
		}
	}
	for _, m := range root.Get("input").Array() {
		for _, part := range m.Get("content").Array() {
			switch part.Get("type").String() {
			case "input_video_reference":
				found = true
				kind := m.Get("type").String()
				if id != "" || m.Get("role").String() != "user" || (kind != "" && kind != "message") {
					invalid = true
				}
				if client {
					if part.Get("execution").String() != "client" || part.Get("file_id").Exists() || part.Get("video_id").Type != ojson.String || part.Get("video_id").String() == "" {
						invalid = true
					}
					id = "client"
				} else {
					if part.Get("execution").String() != "server" || part.Get("file_id").Type != ojson.String || part.Get("video_id").Exists() {
						invalid = true
					}
					id = part.Get("file_id").String()
				}
			case "input_text":
				if part.Get("text").Type != ojson.String {
					invalid = true
				} else if m.Get("role").String() == "user" {
					hasText = true
				}
			}
		}
	}
	if !found {
		return "", false, nil
	}
	choice := root.Get("tool_choice")
	validChoice := !choice.Exists() || choice.String() == "auto" || choice.String() == "required" || choice.Get("type").String() == "video_read"
	if invalid || !hasText || id == "" || readers != 1 || root.Get("previous_response_id").String() != "" || !validChoice || !ojson.ValidBytes(body) {
		return "", true, errors.New("expected matching video_read and input_video_reference execution modes, user text and complete history")
	}
	if client {
		return "", true, nil
	}
	return id, true, nil
}

// The service receives a server-generated reference, never a model-provided
// file name or URL. One selected credential owns all rounds of a request.
type Viewer interface {
	Upload(context.Context, []byte, string) (string, error)
	View(context.Context, string, float64, float64, float64) ([]string, error)
}

type turnError struct{ reason string }

var ErrUnsupported = turnError{"video requires an eligible Codex OAuth credential or a video-capable Codex worker"}

func (e turnError) Error() string       { return e.reason }
func (turnError) StatusCode() int       { return 422 }
func (turnError) IsRequestScoped() bool { return true }
func (turnError) IsRequestStop() bool   { return true }

const reader = `[{"type":"function","name":"video_read","description":"Inspect the attached video in seconds [start,end), frames only. Start at 0. At most 12 frames per call, 4 calls total. Choose fps for the window. Shorter results may indicate the end.","strict":true,"parameters":{"type":"object","properties":{"start":{"type":"number"},"end":{"type":"number"},"fps":{"type":"number"}},"required":["start","end","fps"],"additionalProperties":false}}]`

// Turn binds the upload and all frames to one sequence of inference requests.
type Turn struct {
	viewer Viewer
	ref    string
	frames []string
}

// Prepare checks the finalized business payload without restoring filtered fields.
// Only upload once the first request has passed payload and identity checks.
func (t *Turn) Prepare(ctx context.Context, doc *ojson.Doc) error {
	model := doc.Get("model")
	if model.Type != ojson.String || model.String() == "" ||
		doc.Get("tools.0.type").String() != "function" || doc.Get("tools.0.name").String() != "video_read" {
		return turnError{"video requires a model and the video_read function in the final payload"}
	}
	remaining := t.frames
	for _, item := range doc.Get("input").Array() {
		for _, part := range item.Get("content").Array() {
			if part.Get("type").String() != "input_image" {
				continue
			}
			if item.Get("role").String() != "user" || len(remaining) == 0 || part.Get("image_url").String() != remaining[0] {
				return turnError{"video frames changed in the final payload"}
			}
			remaining = remaining[1:]
		}
	}
	if len(remaining) != 0 {
		return turnError{"video frames missing from the final payload"}
	}
	if t.ref == "" {
		if !Claim(ctx) {
			return ErrReplay
		}
		ref, err := t.viewer.Upload(ctx, File(ctx), model.String())
		if err != nil || ref == "" {
			if status, ok := errors.AsType[upstreamStatus](err); ok && status.beforeUpload {
				fileFromContext(ctx).sent.Store(false)
			}
			return videoFailure(ctx, err)
		}
		t.ref = ref
	}
	return nil
}

// Run uses normal Codex Responses inference for each turn. Never let a
// failed read degrade into an answer based on the prompt alone.
func Run(ctx context.Context, body []byte, v Viewer, infer func([]byte, *Turn) ([]byte, error)) (out []byte, errRun error) {
	// Interceptors can rewrite the request after the caller-scoped lookup.
	file := fileFromContext(ctx)
	if id, matched, errRef := Reference(body); !matched || errRef != nil || len(file.data) == 0 || id != file.id {
		return nil, turnError{"invalid hosted video request"}
	}
	doc := ojson.NewDoc(body)
	for i, m := range doc.Get("input").Array() {
		if m.Get("type").String() == "video_read_call" && m.Get("execution").String() == "server" {
			if err := doc.Set(fmt.Sprintf("input.%d", i), map[string]any{"role": "assistant", "content": []map[string]string{{"type": "output_text", "text": "[Previous hosted video read completed]"}}}); err != nil {
				return nil, err
			}
			continue
		}
		for j, p := range m.Get("content").Array() {
			if p.Get("type").String() == "input_video_reference" {
				if err := doc.Set(fmt.Sprintf("input.%d.content.%d", i, j), map[string]string{"type": "input_text", "text": "[Attached video: use video_read to inspect it before answering.]"}); err != nil {
					return nil, err
				}
			}
		}
	}
	tools := doc.Get("tools").Array()
	if err := doc.SetRaw("tools", reader); err != nil {
		return nil, err
	}
	for _, tool := range tools {
		if tool.Get("type").String() != "video_read" {
			if err := doc.SetRaw("tools.-1", tool.Raw); err != nil {
				return nil, err
			}
		}
	}
	if err := doc.Set("parallel_tool_calls", false); err != nil {
		return nil, err
	}
	if err := doc.Set("tool_choice", map[string]string{"type": "function", "name": "video_read"}); err != nil {
		return nil, err
	}
	turn := &Turn{viewer: v}
	for _, item := range doc.Get("input").Array() {
		for _, part := range item.Get("content").Array() {
			if part.Get("type").String() == "input_image" {
				turn.frames = append(turn.frames, part.Get("image_url").String())
			}
		}
	}
	if err := doc.Set("stream", true); err != nil {
		return nil, err
	}
	// A local failure while assembling a later turn must not replay an upload either.
	defer func() {
		if errRun != nil {
			errRun = videoFailure(ctx, errRun)
		}
	}()
	// Sum every numeric usage field, including nested details such as
	// cached_tokens and reasoning_tokens, across all rounds.
	totals := map[string]int64{}
	var reads []map[string]any
	var bytes int
	for round := 0; round <= 4; round++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		response, errInfer := infer(doc.Bytes(), turn)
		if errInfer != nil {
			return nil, errInfer
		}
		if turn.ref == "" {
			return nil, turnError{"video inference skipped upload validation"}
		}
		result := ojson.ParseBytes(response)
		result.Get("usage").ForEach(func(key, value ojson.Result) bool {
			if value.Type == ojson.Number {
				totals[key.String()] += value.Int()
			}
			value.ForEach(func(detail, count ojson.Result) bool {
				if value.IsObject() && count.Type == ojson.Number {
					totals[key.String()+"."+detail.String()] += count.Int()
				}
				return true
			})
			return true
		})
		if status := result.Get("status").String(); status != "" && status != "completed" {
			return nil, turnError{"video inference did not complete"}
		}
		var call ojson.Result
		external := false
		for _, item := range result.Get("output").Array() {
			if item.Get("type").String() != "function_call" {
				continue
			}
			if item.Get("name").String() != "video_read" || item.Get("namespace").String() != "" {
				external = true
				continue
			}
			if call.Exists() {
				return nil, turnError{"unexpected Codex video tool call"}
			}
			call = item
		}
		if external && call.Exists() {
			return nil, turnError{"parallel client and video reads require separate turns"}
		}
		if !call.Exists() {
			if round == 0 || !result.Get("output").IsArray() {
				return nil, turnError{"Codex did not inspect the video"}
			}
			final := ojson.NewDoc(response)
			if err := final.SetRaw("tools", ojson.GetBytesNoCopy(body, "tools").Raw); err != nil {
				return nil, err
			}
			for _, path := range slices.Sorted(maps.Keys(totals)) {
				if err := final.Set("usage."+path, totals[path]); err != nil {
					return nil, err
				}
			}
			// Reads happened before the answer, so they precede it in output.
			if err := final.SetRaw("output", "[]"); err != nil {
				return nil, err
			}
			for _, r := range reads {
				if err := final.Set("output.-1", r); err != nil {
					return nil, err
				}
			}
			for _, item := range result.Get("output").Array() {
				if err := final.SetRaw("output.-1", item.Raw); err != nil {
					return nil, err
				}
			}
			if choice := ojson.GetBytesNoCopy(body, "tool_choice"); choice.Exists() {
				_ = final.SetRaw("tool_choice", choice.Raw)
			} else {
				_ = final.Delete("tool_choice")
			}
			return final.Bytes(), nil
		}
		rawArgs := []byte(call.Get("arguments").String())
		if !ojson.ValidBytes(rawArgs) {
			return nil, turnError{"invalid video read arguments"}
		}
		args := ojson.ParseBytes(rawArgs)
		start, end, fps := args.Get("start").Float(), args.Get("end").Float(), args.Get("fps").Float()
		callID := call.Get("call_id").String()
		if round == 4 || callID == "" || args.Get("start").Type != ojson.Number || args.Get("end").Type != ojson.Number || args.Get("fps").Type != ojson.Number || !(start >= 0 && start < end && end <= 36000 && fps >= 0.01 && fps <= 60 && math.Ceil((end-start)*fps) <= 12) {
			return nil, turnError{"invalid video read or sample limit exceeded"}
		}
		images, errView := v.View(ctx, turn.ref, start, end, fps)
		if errView != nil || len(images) == 0 || len(images) > 12 {
			return nil, videoFailure(ctx, errView)
		}
		reads = append(reads, map[string]any{"type": "video_read_call", "id": "vrc_" + callID, "call_id": callID, "status": "completed", "execution": "server", "start_seconds": start, "end_seconds": end, "modalities": []string{"frames"}, "frames": map[string]any{"fps": fps}})
		if stream := streamFrom(ctx); stream != nil {
			stream.read(result, reads[len(reads)-1])
		}
		// Replay the round in order like Codex CLI does with store=false:
		// without upstream item ids, keeping reasoning only when it carries
		// encrypted_content that the next round can use.
		for _, item := range result.Get("output").Array() {
			if item.Get("type").String() == "reasoning" && item.Get("encrypted_content").String() == "" {
				continue
			}
			replay := ojson.NewDocString(item.Raw)
			if err := replay.Delete("id"); err != nil {
				return nil, err
			}
			if err := doc.SetRaw("input.-1", replay.String()); err != nil {
				return nil, err
			}
		}
		if err := doc.Set("input.-1", map[string]string{"type": "function_call_output", "call_id": callID, "output": fmt.Sprintf("%d frames follow in order for [%g, %g) seconds at %g fps. %d further reads available.", len(images), start, end, fps, 3-round)}); err != nil {
			return nil, err
		}
		parts := make([]map[string]string, 0, len(images))
		for _, img := range images {
			bytes += len(img)
			if bytes > 16<<20 {
				return nil, turnError{"video frame budget exceeded"}
			}
			turn.frames = append(turn.frames, img)
			parts = append(parts, map[string]string{"type": "input_image", "image_url": img})
		}
		if err := doc.Set("input.-1", map[string]any{"role": "user", "content": parts}); err != nil {
			return nil, err
		}
		choice := "auto"
		if round == 3 {
			choice = "none"
		}
		if err := doc.Set("tool_choice", choice); err != nil {
			return nil, err
		}
	}
	return nil, turnError{"video read limit exceeded"}
}
