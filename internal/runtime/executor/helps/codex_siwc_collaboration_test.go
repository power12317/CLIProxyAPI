package helps

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const siwcTestTools = `[{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"spawn_agent","parameters":{"properties":{"message":{"type":"string","encrypted":true},"task_name":{"type":"string"}}}},{"type":"function","name":"send_message","parameters":{"properties":{"message":{"type":"string","encrypted":true}}}},{"type":"function","name":"followup_task","parameters":{"properties":{"message":{"type":"string","encrypted":true}}}},{"type":"function","name":"wait_agent"}]},{"type":"function","name":"send_message","parameters":{"properties":{"message":{"type":"string","encrypted":true}}}}]`

func TestSIWCCollaborationRequest(t *testing.T) {
	for _, lite := range []bool{false, true} {
		for _, opt := range []bool{false, true} {
			cfg := &config.Config{}
			cfg.Client.Codex.OptimizeMultiAgentV2 = opt
			doc := ojson.NewDocString(`{"multi_agent":true,"tool_choice":{"type":"function","name":"spawn_agent","namespace":"collaboration"},"input":[{"id":"m_1","type":"agent_message","author":"/root","recipient":"/root/a","internal_chat_message_metadata_passthrough":{"foo":1},"content":[{"type":"input_text","text":"NEW_TASK"},{"type":"input_text","text":" keep exactly "}]},{"type":"function_call","namespace":"collaboration","name":"send_message","call_id":"c","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"collaboration-optimize"},{"type":"function_call","name":"spawn_agent","call_id":"user"}]}`)
			path := "tools"
			if lite {
				path = "input.4.tools"
				_ = doc.Set("input.4.type", "additional_tools")
			}
			_ = doc.SetRaw(path, siwcTestTools)
			items, optimized, state, err := PrepareCodexCollaboration(doc, doc.Get("input").Array(), context.Background(), http.Header{}, cfg, nil, false, true)
			if err != nil || !optimized || items != nil {
				t.Fatalf("prepare: %v", err)
			}
			if doc.Get(path+".0.name").String() != siwcCollaborationAlias || doc.Get(path+".0.tools.0.parameters.properties.task_name.type").String() != "string" || !doc.Get(path+".1.parameters.properties.message.encrypted").Bool() {
				t.Fatal("unrelated schema changed")
			}
			for i, want := range map[string]string{"0": "create_worker", "1": "deliver_message", "2": "assign_task"} {
				base := path + ".0.tools." + i
				if doc.Get(base+".name").String() != want || !strings.Contains(doc.Get(base+".parameters.properties.message.description").String(), "readable plaintext") {
					t.Fatalf("missing upstream tool %s or guidance", want)
				}
				if doc.Get(path + ".0.tools." + i + ".parameters.properties.message.encrypted").Exists() {
					t.Fatal("SIWC still requests an encrypted task")
				}
			}
			if doc.Get("input.0.type").String() != "message" || doc.Get("input.0.role").String() != "user" || !strings.Contains(doc.Get("input.0.content.0.text").String(), "/root/a") || !strings.HasSuffix(doc.Get("input.0.content.0.text").String(), "NEW_TASK") || doc.Get("input.0.content.1.text").String() != " keep exactly " {
				t.Fatal("lost task or sender")
			}
			for _, field := range []string{"multi_agent", "input.0.author", "input.0.recipient", "input.0.internal_chat_message_metadata_passthrough", "input.0.id", "input.3.namespace"} {
				if doc.Get(field).Exists() {
					t.Fatalf("unexpected %s", field)
				}
			}
			if doc.Get("input.1.name").String() != "deliver_message" || doc.Get("tool_choice.name").String() != "create_worker" || doc.Get("input.1.namespace").String() != siwcCollaborationAlias || doc.Get("tool_choice.namespace").String() != siwcCollaborationAlias || doc.Get("input.2.output").String() != "collaboration-optimize" {
				t.Fatal("bad call / result mapping")
			}
			_ = doc.Set(path+".0.tools.0.parameters.properties.message.encrypted", true)
			_ = doc.Delete(path + ".0.tools.2")
			before := doc.String()
			state.ConfirmTools(doc)
			if state.PlainTools != siwcMessageTool("send_message") || doc.String() != before {
				t.Fatal("final payload did not win")
			}
		}
	}
}

func TestSIWCProtectedHistoryUsesMessageEnvelope(t *testing.T) {
	const sealed = `{"id":"amsg_1","type":"agent_message","author":"/root","recipient":"/root/worker","internal_chat_message_metadata_passthrough":{"keep":true},"content":[{"type":"input_text","text":"NEW_TASK"},{"type":"encrypted_content","encrypted_content":"sealed-task"}]}`
	const call = `{"type":"function_call","namespace":"collaboration","name":"spawn_agent","call_id":"original","encrypted_function_args":["message"],"arguments":"opaque","encrypted_content":"sealed-call"}`
	for _, tools := range []string{"[]", siwcTestTools} {
		doc := ojson.NewDocString(`{"tools":` + tools + `,"input":[` + strings.Repeat(`{"type":"message","role":"user","content":"history"},`, 184) + call + "," + sealed + `,{"type":"agent_message","content":[{"type":"input_text","text":"next"}]}]}`)
		_, _, _, err := PrepareCodexCollaboration(doc, nil, context.Background(), nil, &config.Config{}, nil, false, true)
		if err != nil {
			t.Fatal(err)
		}
		got := doc.Get("input.185")
		if got.Get("type").String() != "message" || got.Get("role").String() != "user" || got.Get("content.1").Raw != ojson.Get(sealed, "content.1").Raw ||
			!strings.HasSuffix(got.Get("content.0.text").String(), "NEW_TASK") || !strings.Contains(got.Get("content.0.text").String(), "/root/worker") ||
			doc.Get("input.186.role").String() != "user" || len(doc.Get("input").Array()) != 187 {
			t.Fatal("lost mixed history")
		}
		for _, field := range []string{"author", "recipient", "id", "internal_chat_message_metadata_passthrough"} {
			if got.Get(field).Exists() {
				t.Fatalf("leaked agent-only field %s", field)
			}
		}
		want := call
		if tools != "[]" {
			want = strings.Replace(strings.Replace(call, "collaboration", siwcCollaborationAlias, 1), "spawn_agent", "create_worker", 1)
		}
		if doc.Get("input.184").Raw != want {
			t.Fatal("changed protected function call")
		}
	}
}

func TestSIWCRejectsMalformedTask(t *testing.T) {
	for _, item := range []string{
		`{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":7}]}`,
		`{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"opaque"},{"type":"unsupported"}]}`,
		`{"type":"agent_message","content":[{"type":"input_text","text":"SENSITIVE","encrypted_content":"hidden"}]}`,
		`{"type":"agent_message","content":[]}`,
		`{"type":"function_call","namespace":"collaboration","name":"spawn_agent","encrypted_function_args":true,"arguments":"SENSITIVE"}`,
	} {
		body := `{"input":[` + item + `]}`
		for _, siwc := range []bool{true, false} {
			doc := ojson.NewDocString(body)
			_, _, _, err := PrepareCodexCollaboration(doc, nil, context.Background(), nil, &config.Config{}, nil, false, siwc)
			if !siwc {
				if err != nil || doc.String() != body {
					t.Fatal("ordinary path changed")
				}
				continue
			}
			var invalid *SIWCAgentInputError
			if !errors.As(err, &invalid) || invalid.StatusCode() != 400 || !invalid.IsRequestScoped() || !strings.Contains(err.Error(), "input.0") || strings.Contains(err.Error(), "SENSITIVE") {
				t.Fatalf("wrong request error %v", err)
			}
		}
	}
}

func TestSIWCResponseFlagsAndIsolation(t *testing.T) {
	s := &SIWCCollaboration{SIWCToolSet: SIWCToolSet{MappedTools: 7, PlainTools: 7}}
	for _, name := range []string{"spawn_agent", "send_message", "followup_task", "wait_agent", "interrupt_agent"} {
		upstream := map[string]string{"spawn_agent": "create_worker", "send_message": "deliver_message", "followup_task": "assign_task", "wait_agent": "wait_agent", "interrupt_agent": "interrupt_agent"}[name]
		for _, form := range []string{`"namespace":"workers","name":"` + upstream + `"`, `"name":"workers__` + upstream + `"`, `"name":"workers.` + upstream + `"`} {
			call := `{"type":"function_call","call_id":"c",` + form + `,"arguments":"{\"message\":\"collaboration-optimize\"}"}`
			for _, pair := range [][2]string{{`{"type":"response.output_item.added","item":` + call + `}`, "item"}, {`{"type":"response.output_item.done","item":` + call + `}`, "item"}, {`{"type":"response.completed","response":{"output":[` + call + `]}}`, "response.output.0"}, {`{"output":[` + call + `]}`, "output.0"}} {
				got := ojson.GetBytes(s.Restore([]byte(pair[0]), true), pair[1])
				if got.Get("namespace").String() != "collaboration" || got.Get("name").String() != name || got.Get("arguments").String() != `{"message":"collaboration-optimize"}` || got.Get("call_id").String() != "c" || (got.Get("encrypted_function_args").Raw == "[]") != (siwcMessageTool(name) != 0) {
					t.Fatalf("unexpected call: %s", got.Raw)
				}
			}
		}
	}
	marked := `{"type":"function_call","namespace":"workers","name":"deliver_message","call_id":"explicit","arguments":"{\"message\":\"task\"}","encrypted_function_args":["message"]}`
	missing := strings.ReplaceAll(marked, `,"encrypted_function_args":["message"]`, "")
	for _, call := range []string{marked, missing} {
		if got := ojson.GetBytes(s.Restore([]byte(call), true), "encrypted_function_args").Raw; got != `["message"]` {
			t.Fatalf("lost explicit marker %s", got)
		}
	}
	other := &SIWCCollaboration{SIWCToolSet: SIWCToolSet{MappedTools: 7, PlainTools: 7}}
	if got := ojson.GetBytes(other.Restore([]byte(missing), true), "encrypted_function_args").Raw; got != "[]" {
		t.Fatal("call metadata crossed turns")
	}
	custom := `{"type":"function_call","namespace":"other","name":"spawn_agent","arguments":"collaboration-optimize"}`
	if string(s.Restore([]byte(custom), true)) != custom {
		t.Fatal("changed user call")
	}
}

func TestSIWCFlatShadowAndChoice(t *testing.T) {
	doc := ojson.NewDocString(`{"input":[{"type":"function_call","name":"collaboration__spawn_agent","arguments":"unchanged"},{"type":"function_call","name":"collaboration.followup_task","call_id":"abc"}],"tool_choice":{"type":"allowed_tools","tools":[{"type":"namespace","name":"collaboration"},{"type":"function","name":"collaboration__spawn_agent"},{"type":"function","namespace":"collaboration","name":"send_message"}]}}`)
	_ = doc.SetRaw("tools", siwcTestTools)
	_ = doc.SetRaw("tools.2", `{"name":"collaboration__spawn_agent","type":"function"}`)
	_, _, _, err := PrepareCodexCollaboration(doc, nil, context.Background(), nil, &config.Config{}, nil, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Get("input.0.namespace").Exists() || doc.Get("input.0.name").String() != "collaboration__spawn_agent" || doc.Get("tool_choice.tools.1.namespace").Exists() {
		t.Fatal("flat function shadowed")
	}
	if doc.Get("input.1.name").String() != "assign_task" || doc.Get("tool_choice.tools.2.name").String() != "deliver_message" || doc.Get("input.1.namespace").String() != siwcCollaborationAlias || doc.Get("tool_choice.tools.2.namespace").String() != siwcCollaborationAlias || doc.Get("tool_choice.tools.0.name").String() != siwcCollaborationAlias {
		t.Fatal("choice or history name not adapted")
	}
}

func TestSIWCNonAgentContinuation(t *testing.T) {
	doc := ojson.NewDocString(`{"previous_response_id":"resp","input":[{"type":"message","role":"user","content":"next"}]}`)
	before := doc.String()
	_, _, s, err := PrepareCodexCollaboration(doc, nil, context.Background(), nil, &config.Config{}, nil, false, true)
	if err != nil || doc.String() != before || !s.Inherit || s.PlainTools != 0 {
		t.Fatal("unrelated continuation changed")
	}
	s.InheritTools(SIWCToolSet{MappedTools: 1, PlainTools: 1})
	if s.PlainTools != 1 || s.MappedTools != 1 {
		t.Fatal("missing inherited collaboration tools")
	}
}

func TestSIWCProtectedAndPlainTools(t *testing.T) {
	doc := ojson.NewDocString(`{"input":[]}`)
	_ = doc.SetRaw("tools", siwcTestTools)
	_ = doc.Delete("tools.0.tools.1.parameters.properties.message.encrypted")
	_ = doc.Set("tools.0.tools.2.parameters.properties.message.encrypted", false)
	_, _, state, err := PrepareCodexCollaboration(doc, nil, context.Background(), nil, &config.Config{}, nil, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if state.PlainTools != 7 || doc.Get("tools.0.tools.0.parameters.properties.message.encrypted").Exists() {
		t.Fatal("SIWC should request plaintext before payload rules")
	}
	// Explicit payload overrides can still protect individual tools.
	_ = doc.Set("tools.0.tools.0.parameters.properties.message.encrypted", true)
	state.ConfirmTools(doc)
	if state.MappedTools != 7 || state.PlainTools != 6 {
		t.Fatal("mixed tool declarations were not preserved")
	}
	for _, tc := range []struct{ name, flags, expected string }{
		{"spawn_agent", "", ""}, {"spawn_agent", "null", "null"}, {"spawn_agent", "[]", "[]"}, {"spawn_agent", `["message"]`, `["message"]`},
		{"send_message", "", "[]"}, {"send_message", "null", "[]"}, {"followup_task", "", "[]"},
	} {
		call := ojson.NewDocString(`{"type":"function_call","namespace":"workers","call_id":"call","arguments":"{\"message\":\"test message\"}"}`)
		_ = call.Set("name", map[string]string{"spawn_agent": "create_worker", "send_message": "deliver_message", "followup_task": "assign_task"}[tc.name])
		if tc.flags != "" {
			_ = call.SetRaw("encrypted_function_args", tc.flags)
		}
		turn := &SIWCCollaboration{Inherit: true}
		turn.InheritTools(state.SIWCToolSet)
		got := ojson.ParseBytes(turn.Restore(call.Bytes(), true))
		if got.Get("namespace").String() != "collaboration" || got.Get("encrypted_function_args").Raw != tc.expected {
			t.Errorf("%s, flags %q: unexpected marker", tc.name, tc.flags)
		}
		_ = call.Delete("encrypted_function_args")
		next := ojson.ParseBytes(turn.Restore(call.Bytes(), true))
		if next.Get("encrypted_function_args").Raw != tc.expected {
			t.Error("marker not retained across events")
		}
	}
	for _, args := range []string{`{"message":"gAAAA-sealed"}`, `{"message":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}`, `{"message":"incomplete"`, `{}`, `{"encrypted_content":"opaque","message":"test"}`} {
		call := ojson.NewDocString(`{"type":"function_call","name":"deliver_message","namespace":"workers"}`)
		_ = call.Set("arguments", args)
		if ojson.GetBytes(state.Restore(call.Bytes(), true), "encrypted_function_args").Exists() {
			t.Error("inferred plaintext for uncertain arguments")
		}
	}
	_ = doc.Set("tools.0.tools.1.parameters.properties.message.encrypted", true)
	before := doc.String()
	state.ConfirmTools(doc)
	if state.PlainTools != 4 || doc.String() != before {
		t.Fatal("final payload policy not respected")
	}
}

func TestSIWCProtectedMessageShapes(t *testing.T) {
	for _, item := range []string{
		`{"type":"agent_message","author":"/root","recipient":"/root/w","content":[{"type":"input_text","text":"Message Type: NEW_TASK\nTask name: /root/w\nSender: /root\nPayload:\n"},{"type":"encrypted_content","encrypted_content":"task"}]}`,
		`{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"first"},{"type":"input_text","text":"between"},{"type":"encrypted_content","encrypted_content":"second"}]}`,
		`{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"only"}]}`,
		`{"type":"agent_message","encrypted_content":"top"}`,
	} {
		body := `{"input":[` + item + `]}`
		for _, siwc := range []bool{false, true} {
			doc := ojson.NewDocString(body)
			_, _, turn, err := PrepareCodexCollaboration(doc, nil, context.Background(), nil, &config.Config{}, nil, false, siwc)
			if err != nil {
				t.Fatal(err)
			}
			if !siwc {
				if doc.String() != body {
					t.Fatal("ordinary OAuth message changed")
				}
				continue
			}
			got := doc.Get("input.0")
			if !turn.ProtectedInput || got.Get("type").String() != "message" || got.Get("role").String() != "user" || got.Get("content").Raw != ojson.Get(item, "content").Raw || got.Get("encrypted_content").Raw != ojson.Get(item, "encrypted_content").Raw {
				t.Fatalf("wrong protected envelope: %s", got.Raw)
			}
		}
	}
}

func TestSIWCProtectedRoutingWithoutHeader(t *testing.T) {
	for _, content := range []string{
		`"content":[{"type":"encrypted_content","encrypted_content":"only"}]`,
		`"encrypted_content":"top"`,
	} {
		doc := ojson.NewDocString(`{"input":[{"type":"agent_message","author":"/root/a","recipient":"/root",` + content + `}]}`)
		_, _, turn, err := PrepareCodexCollaboration(doc, nil, context.Background(), nil, &config.Config{}, nil, false, true)
		if err != nil {
			t.Fatal(err)
		}
		got := doc.Get("input.0")
		parts := got.Get("content").Array()
		if !turn.ProtectedInput || got.Get("type").String() != "message" || got.Get("role").String() != "user" || len(parts) == 0 {
			t.Fatal("missing protected message or routing")
		}
		last := parts[len(parts)-1]
		if last.Get("type").String() != "input_text" || !strings.Contains(last.Get("text").String(), "/root/a") {
			t.Fatal("lost sender")
		}
		if got.Get("encrypted_content").String() != "top" && (parts[0].Get("type").String() != "encrypted_content" || parts[0].Get("encrypted_content").String() != "only" || parts[0].Get("text").Exists()) {
			t.Fatal("rewrote sealed task")
		}
	}
}

func TestSIWCPlaintextAfterPartialNull(t *testing.T) {
	doc := ojson.NewDocString(`{"tools":` + siwcTestTools + `}`)
	_, _, turn, err := PrepareCodexCollaboration(doc, nil, context.Background(), nil, &config.Config{}, nil, false, true)
	if err != nil {
		t.Fatal(err)
	}
	turn.ConfirmTools(doc)
	const opened = `{"type":"response.output_item.added","item":{"type":"function_call","namespace":"workers","name":"create_worker","arguments":"","call_id":"task","encrypted_function_args":null}}`
	const completed = `{"type":"response.output_item.done","item":{"type":"function_call","namespace":"workers","name":"create_worker","arguments":"{\"message\":\"readable test task\"}","call_id":"task","encrypted_content":null}}`
	if ojson.GetBytes(turn.Restore([]byte(opened), true), "item.encrypted_function_args").Raw != "null" {
		t.Fatal("marked unfinished call")
	}
	if ojson.GetBytes(turn.Restore([]byte(completed), true), "item.encrypted_function_args").Raw != "[]" {
		t.Fatal("missing plaintext marker on completed task")
	}
	protected := strings.Replace(opened, `"encrypted_function_args":null`, `"encrypted_function_args":["message"]`, 1)
	turn.Restore([]byte(protected), true)
	turn.Restore([]byte(opened), true)
	if ojson.GetBytes(turn.Restore([]byte(completed), true), "item.encrypted_function_args").Raw != `["message"]` {
		t.Fatal("lost explicit encrypted marker")
	}
}

func TestSIWCWorkerAliasCollisionAndContinuation(t *testing.T) {
	doc := ojson.NewDocString(`{"tools":[{"type":"namespace","name":"workers","tools":[{"name":"create_worker","type":"function"}]},{"type":"function","name":"workers_2__create_worker"}],"input":[{"type":"additional_tools"},{"type":"function_call","namespace":"workers","name":"create_worker","arguments":"unchanged"},{"type":"function_call","namespace":"collaboration","name":"spawn_agent","call_id":"one","arguments":"keep"},{"type":"function_call_output","call_id":"one","output":"collaboration.spawn_agent"}],"tool_choice":{"type":"allowed_tools","tools":[{"type":"function","namespace":"collaboration","name":"spawn_agent"}]}}`)
	_ = doc.SetRaw("input.0.tools", siwcTestTools)
	_ = doc.SetRaw("input.0.tools.0.tools.4", `{"type":"function","name":"create_worker"}`)
	_ = doc.Set("input.0.tools.0.tools.0.parameters.properties.message.description", "Existing task details")
	_, _, state, err := PrepareCodexCollaboration(doc, nil, context.Background(), nil, &config.Config{}, nil, false, true)
	if err != nil {
		t.Fatal(err)
	}
	state.ConfirmTools(doc)
	if doc.Get("input.0.tools.0.name").String() != "workers_3" || doc.Get("input.0.tools.0.tools.0.name").String() != "create_worker_2" || doc.Get("input.0.tools.0.tools.4.name").String() != "create_worker" || state.PlainTools != 7 {
		t.Fatal("collided with a caller tool")
	}
	if doc.Get("input.2.name").String() != "create_worker_2" || doc.Get("input.2.arguments").String() != "keep" || doc.Get("input.2.call_id").String() != "one" || doc.Get("input.1.namespace").String() != "workers" || doc.Get("input.3.output").String() != "collaboration.spawn_agent" || doc.Get("tool_choice.tools.0.name").String() != "create_worker_2" {
		t.Fatal("wrong references")
	}
	echo := ojson.ParseBytes(state.Restore(doc.Bytes(), true))
	if echo.Get("input.0.tools.0.tools.0.name").String() != "spawn_agent" || echo.Get("input.0.tools.0.tools.0.parameters.properties.message.description").String() != "Existing task details" || !echo.Get("input.0.tools.0.tools.0.parameters.properties.message.encrypted").Bool() || echo.Get("tool_choice.tools.0.name").String() != "spawn_agent" || echo.Get("input.2.name").String() != "spawn_agent" {
		t.Fatal("client schema or choice not restored")
	}
	next := ojson.NewDocString(`{"previous_response_id":"resp","input":[{"type":"function_call","namespace":"collaboration","name":"followup_task","arguments":"unchanged"}],"tool_choice":{"type":"function","name":"collaboration__send_message"}}`)
	_, _, turn, err := PrepareCodexCollaboration(next, nil, context.Background(), nil, &config.Config{}, nil, false, true, state.SIWCToolSet)
	if err != nil {
		t.Fatal(err)
	}
	turn.InheritTools(state.SIWCToolSet)
	if next.Get("input.0.namespace").String() != "workers_3" || next.Get("input.0.name").String() != "assign_task_2" || next.Get("tool_choice.name").String() != "deliver_message_2" {
		t.Fatal("lost continuation aliases")
	}
	event := []byte(`{"type":"response.function_call_arguments.done","namespace":"workers_3","name":"assign_task_2","arguments":"workers_3.assign_task_2"}`)
	got := ojson.ParseBytes(turn.Restore(event, true))
	if got.Get("namespace").String() != "collaboration" || got.Get("name").String() != "followup_task" || got.Get("arguments").String() != "workers_3.assign_task_2" {
		t.Fatal("event not restored")
	}
	foreign := `{"type":"function_call","namespace":"workers","name":"create_worker","arguments":"workers_3"}`
	if string(turn.Restore([]byte(foreign), true)) != foreign {
		t.Fatal("changed unrelated namespace")
	}
}

func TestSIWCUnrelatedCollaborationNamespace(t *testing.T) {
	const raw = `{"tools":[{"type":"namespace","name":"collaboration","tools":[{"name":"ping","type":"function"}]}],"input":[]}`
	doc := ojson.NewDocString(raw)
	_, changed, _, err := PrepareCodexCollaboration(doc, nil, context.Background(), nil, &config.Config{}, nil, false, true)
	if err != nil || changed || doc.String() != raw {
		t.Fatal("changed unrelated tool")
	}
}

func TestSIWCWorkerPartialIdentity(t *testing.T) {
	s := &SIWCCollaboration{SIWCToolSet: SIWCToolSet{MappedTools: 7, PlainTools: 7}}
	start := []byte(`{"type":"response.output_item.added","item":{"type":"function_call","id":"fc_1","namespace":"workers","name":"deliver_message","call_id":"c1","arguments":""}}`)
	s.Restore(start, true)
	for _, event := range []string{"response.function_call_arguments.delta", "response.function_call_arguments.done"} {
		raw := `{"type":"` + event + `","item_id":"fc_1","name":"deliver_message","delta":"workers.create_worker"}`
		got := ojson.ParseBytes(s.Restore([]byte(raw), true))
		if got.Get("namespace").String() != "collaboration" || got.Get("name").String() != "send_message" || got.Get("delta").String() != "workers.create_worker" {
			t.Fatal("lost partial identity")
		}
		other := strings.Replace(raw, "fc_1", "fc_2", 1)
		if string(s.Restore([]byte(other), true)) != other {
			t.Fatal("unrelated function changed")
		}
	}
}
