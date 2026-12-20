package codexvideo

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestVideoClientRoundTrip(t *testing.T) {
	body := []byte(strings.NewReplacer("server", "client", "file_id", "video_id").Replace(requestBody))
	if id, matched, err := Reference(body); id != "" || !matched || err != nil {
		t.Fatalf("%q %v %v", id, matched, err)
	}
	client, converted, err := PrepareClient(body)
	if err != nil || ojson.GetBytes(converted, "tools.1.name").String() != "video_read" || strings.Contains(string(converted), "input_video_reference") {
		t.Fatalf("%s %v", converted, err)
	}
	restored, err := client.Restore([]byte(`{"status":"completed","output":[{"type":"function_call","name":"video_read","call_id":"r1","id":"a","arguments":"{\"video_id\":\"file-control\",\"start_seconds\":0,\"end_seconds\":1,\"modalities\":[\"frames\",\"audio\"]}"}]}`))
	if err != nil || ojson.GetBytes(restored, "output.0.type").String() != "video_read_call" || ojson.GetBytes(restored, "output.0.call_id").String() != "r1" {
		t.Fatalf("%s %v", restored, err)
	}
	next := ojson.NewDoc(body)
	_ = next.SetRaw("input.-1", ojson.GetBytes(restored, "output.0").Raw)
	_ = next.SetRaw("input.-1", `{"type":"video_read_call_output","execution":"client","call_id":"r1","output":{"frames":[{"timestamp_seconds":0,"image_url":"data:image/jpeg;base64,YWJj"}],"audio":{"start_seconds":0,"audio_url":"data:audio/wav;base64,YWJj"}}}`)
	_, converted, err = PrepareClient(next.Bytes())
	if err != nil || ojson.GetBytes(converted, "input.2.output.1.type").String() != "input_image" || ojson.GetBytes(converted, "input.2.output.3.type").String() != "input_audio" {
		t.Fatalf("%s %v", converted, err)
	}
	_ = next.Set("input.2.call_id", "wrong")
	if _, _, err := PrepareClient(next.Bytes()); err == nil {
		t.Fatal("accepted unmatched client result")
	}
}

func TestVideoStreamReadProgressAndCompletion(t *testing.T) {
	ctx := WithFile(t.Context(), "file-control", []byte("control"))
	viewer := new(fakeViewer)
	advanced := make(chan struct{})
	result := Stream(ctx, func(ctx context.Context) ([]byte, error) {
		doc := ojson.NewDocString(requestBody)
		_ = doc.Set("stream", true)
		_ = doc.Set("tool_choice", "auto")
		_ = doc.SetRaw("tools.-1", `{"type":"function","name":"lookup","parameters":{"type":"object","additionalProperties":true}}`)
		_ = doc.SetRaw("input.-1", `{"type":"video_read_call","execution":"server","status":"completed","call_id":"history"}`)
		round := 0
		return runVideoFixture(ctx, doc.Bytes(), viewer, func(body []byte) ([]byte, error) {
			if !ojson.GetBytes(body, "tools.1.parameters.additionalProperties").Bool() || ojson.GetBytes(body, "input.1.role").String() != "assistant" {
				return nil, errors.New("lost tool or history")
			}
			round++
			if round == 1 {
				return []byte(callBody), nil
			}
			Observe(ctx, []byte(`{"type":"response.output_text.delta","item_id":"msg","output_index":0,"content_index":0,"delta":"col"}`))
			select {
			case <-advanced:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return []byte(`{"id":"resp_a","status":"completed","output":[{"id":"msg","type":"message","role":"assistant","content":[{"type":"output_text","text":"colors"}]}],"usage":{"total_tokens":5}}`), nil
		})
	})
	var text string
	var completed int
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		for _, line := range strings.Split(string(chunk.Payload), "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			event := ojson.Parse(line[6:])
			switch event.Get("type").String() {
			case "response.output_text.delta":
				text += event.Get("delta").String()
				if text == "col" {
					close(advanced)
				}
			case "response.completed":
				completed++
				if event.Get("response.usage.total_tokens").Int() != 18 {
					t.Fatal(line)
				}
			}
		}
	}
	if completed != 1 || text != "colors" || viewer.uploads != 1 || Claim(ctx) {
		t.Fatalf("unexpected result %s, %d, %d", text, completed, viewer.uploads)
	}
}

func TestVideoCanceledOrMissingCompletion(t *testing.T) {
	for _, cancelEarly := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		if cancelEarly {
			cancel()
		}
		result := Stream(ctx, func(ctx context.Context) ([]byte, error) {
			return []byte(`{"id":"unconfirmed","output":[]}`), ctx.Err()
		})
		failed := false
		for chunk := range result.Chunks {
			if strings.Contains(string(chunk.Payload), "response.completed") {
				t.Fatal("false successful response")
			}
			failed = failed || chunk.Err != nil
		}
		cancel()
		if !cancelEarly && !failed {
			t.Fatal("missing completion was ignored")
		}
	}
}
