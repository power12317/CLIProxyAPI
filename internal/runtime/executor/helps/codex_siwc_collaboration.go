package helps

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	multiagentv2 "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/optimize-multi-agent-v2"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const siwcCollaborationAlias = "collaboration-optimize"

// SIWCCollaboration is owned by one response, never by a credential or a model.
// Only the declared tool set may be inherited on the same live socket.
type SIWCCollaboration struct {
	PlainTools uint8
	Inherit    bool
	renamed    bool
	explicit   map[string]string
}

func siwcMessageTool(name string) uint8 {
	switch name {
	case "spawn_agent":
		return 1
	case "send_message":
		return 2
	case "followup_task":
		return 4
	}
	return 0
}

type SIWCAgentInputError struct{ field string }

func (e *SIWCAgentInputError) Error() string {
	return "SIWC cannot represent this agent task at " + e.field + "; reissue the task from the parent with plaintext and full context"
}
func (*SIWCAgentInputError) IsRequestScoped() bool { return true }
func (*SIWCAgentInputError) StatusCode() int       { return http.StatusBadRequest }

// PrepareCodexCollaboration uses the resolved route, not the credential's stored
// preference. The normal Codex and worker paths retain their original protocol.
func PrepareCodexCollaboration(doc *ojson.Doc, items []ojson.Result, ctx context.Context, headers http.Header, cfg *config.Config, auth *cliproxyauth.Auth, compat, siwc bool) ([]ojson.Result, bool, *SIWCCollaboration, error) {
	if !siwc {
		items, optimized := OptimizeCodexMultiAgentV2RequestForAuthDocWithItems(doc, items, ctx, headers, cfg, auth, compat)
		return items, optimized, nil, nil
	}
	if doc == nil {
		return items, false, nil, nil
	}
	items, _ = multiagentv2.RewriteCodexOrphanDelegationInputForConfigDocWithItems(doc, items, ctx, headers, cfg)
	if items == nil && doc.Get("input").IsArray() {
		items = doc.Get("input").Array()
	}
	turn := &SIWCCollaboration{}
	changed, err := turn.prepare(doc, items)
	if err != nil {
		return nil, false, nil, err
	}
	if changed {
		items = nil
	}
	return items, turn.PlainTools != 0, turn, nil
}

// No opaque part is converted to input_text. Even a string in encrypted_content
// can be a real sealed task, and it must not be forwarded as a user instruction.
func adaptSIWCMessage(doc *ojson.Doc, item ojson.Result, path string) error {
	content := item.Get("content")
	parts := content.Array()
	if item.Get("encrypted_content").Exists() || !content.IsArray() || len(parts) == 0 {
		return &SIWCAgentInputError{path + ".content"}
	}
	for i, part := range parts {
		if part.Get("type").String() != "input_text" || part.Get("text").Type != ojson.String || part.Get("encrypted_content").Exists() {
			return &SIWCAgentInputError{fmt.Sprintf("%s.content.%d", path, i)}
		}
	}
	// Keep routing context as data, never as a system/developer role.
	author, recipient := item.Get("author").String(), item.Get("recipient").String()
	if author != "" || recipient != "" {
		envelope, err := json.Marshal(map[string]string{"author": author, "recipient": recipient})
		if err != nil {
			return err
		}
		if err = doc.Set(path+".content.0.text", "Agent message "+string(envelope)+"\n"+parts[0].Get("text").String()); err != nil {
			return err
		}
	}
	if err := doc.Set(path+".type", "message"); err != nil {
		return err
	}
	if err := doc.Set(path+".role", "user"); err != nil {
		return err
	}
	for _, field := range []string{"author", "recipient", "internal_chat_message_metadata_passthrough", "id"} {
		if item.Get(field).Exists() {
			if err := doc.Delete(path + "." + field); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *SIWCCollaboration) prepare(doc *ojson.Doc, items []ojson.Result) (bool, error) {
	if doc.Get("multi_agent").Exists() {
		if err := doc.Delete("multi_agent"); err != nil {
			return false, err
		}
	}
	declared := doc.Get("tools").IsArray()
	var namespaces []string
	var flatNames map[string]bool
	collect := func(tools ojson.Result, base string) {
		for i, tool := range tools.Array() {
			name := tool.Get("name").String()
			if strings.HasPrefix(name, "collaboration__") || strings.HasPrefix(name, "collaboration.") {
				if flatNames == nil {
					flatNames = make(map[string]bool)
				}
				flatNames[name] = true
			}
			if tool.Get("type").String() == "namespace" && name == "collaboration" {
				namespaces = append(namespaces, base+"."+strconv.Itoa(i))
			}
		}
	}
	collect(doc.Get("tools"), "tools")
	changed := false
	for i, item := range items {
		switch item.Get("type").String() {
		case "additional_tools":
			declared = true
			collect(item.Get("tools"), fmt.Sprintf("input.%d.tools", i))
		case "function_call":
			if item.Get("namespace").String() == "collaboration" && siwcMessageTool(item.Get("name").String()) != 0 {
				if flags := item.Get("encrypted_function_args"); flags.Exists() && flags.Type != ojson.Null && (!flags.IsArray() || len(flags.Array()) != 0) {
					return false, &SIWCAgentInputError{fmt.Sprintf("input.%d.encrypted_function_args", i)}
				}
			}
		case "agent_message":
			if err := adaptSIWCMessage(doc, item, "input."+strconv.Itoa(i)); err != nil {
				return false, err
			}
			changed = true
		}
	}
	s.Inherit = !declared && doc.Get("previous_response_id").String() != ""
	if len(namespaces) == 0 && !s.Inherit {
		return changed, nil
	}
	if HasCodexMultiAgentV2NamespaceConflictDocWithItems(doc, items) {
		return false, &SIWCAgentInputError{"tools.collaboration-optimize"}
	}
	for _, path := range namespaces {
		var mask uint8
		for j, tool := range doc.Get(path + ".tools").Array() {
			bit := siwcMessageTool(tool.Get("name").String())
			if bit == 0 || tool.Get("type").String() != "function" || tool.Get("parameters.properties.message.type").String() != "string" {
				continue
			}
			mask |= bit
			if tool.Get("parameters.properties.message.encrypted").Exists() {
				if err := doc.Delete(fmt.Sprintf("%s.tools.%d.parameters.properties.message.encrypted", path, j)); err != nil {
					return false, err
				}
			}
		}
		if mask == 0 {
			continue
		}
		s.renamed = true
		s.PlainTools |= mask
		if err := doc.Set(path+".name", siwcCollaborationAlias); err != nil {
			return false, err
		}
		changed = true
	}
	if s.PlainTools == 0 && !s.Inherit {
		return changed, nil
	}
	for i, item := range items {
		if item.Get("type").String() != "function_call" || (flatNames[item.Get("name").String()] && item.Get("namespace").String() != "collaboration") {
			continue
		}
		path := "input." + strconv.Itoa(i)
		if name := rewriteSIWCReference(doc, path+".", item, "collaboration", siwcCollaborationAlias); name != "" {
			if flags := item.Get("encrypted_function_args"); siwcMessageTool(name) != 0 && flags.Exists() && flags.Type != ojson.Null && (!flags.IsArray() || len(flags.Array()) != 0) {
				return false, &SIWCAgentInputError{path + ".encrypted_function_args"}
			}
			changed = true
		}
	}
	rewriteSIWCChoice(doc, "tool_choice", "collaboration", siwcCollaborationAlias, flatNames)
	return changed, nil
}

func rewriteSIWCChoice(doc *ojson.Doc, path, from, to string, flatNames map[string]bool) {
	choice := doc.Get(path)
	if !choice.IsObject() {
		return
	}
	rename := func(base string, ref ojson.Result) {
		name := ref.Get("name").String()
		if ref.Get("type").String() == "namespace" && name == from {
			_ = doc.Set(base+"name", to)
		} else if !flatNames[name] || ref.Get("namespace").String() == from {
			rewriteSIWCReference(doc, base, ref, from, to)
		}
	}
	rename(path+".", choice)
	for i, ref := range choice.Get("tools").Array() {
		rename(fmt.Sprintf("%s.tools.%d.", path, i), ref)
	}
}

// Flat name encodings occur on compatible upstreams. Do not change ordinary
// unqualified functions named spawn_agent or inspect arbitrary tool arguments.
func rewriteSIWCReference(doc *ojson.Doc, path string, item ojson.Result, from, to string) string {
	name, ns := item.Get("name").String(), item.Get("namespace").String()
	if ns == from {
		_ = doc.Set(path+"namespace", to)
		return name
	}
	if ns != "" && ns != "functions" {
		return ""
	}
	for _, sep := range []string{"__", "."} {
		if short, ok := strings.CutPrefix(name, from+sep); ok && short != "" {
			_ = doc.Set(path+"namespace", to)
			_ = doc.Set(path+"name", short)
			return short
		}
	}
	return ""
}

// Restore is called sequentially on stream events and on the terminal response.
// Preserve any explicit encrypted parameter list, even when a later copy of the
// same call omits the field. Never infer plaintext for unrelated calls.
func (s *SIWCCollaboration) Restore(payload []byte, optimized bool) []byte {
	if s == nil {
		return RestoreCodexMultiAgentV2Response(payload, optimized)
	}
	if !s.renamed || !bytes.Contains(payload, []byte(siwcCollaborationAlias)) {
		return payload
	}
	doc := ojson.NewDoc(payload)
	restore := func(path string, item ojson.Result) {
		if item.Get("type").String() != "function_call" {
			return
		}
		name := rewriteSIWCReference(doc, path, item, siwcCollaborationAlias, "collaboration")
		if siwcMessageTool(name)&s.PlainTools == 0 {
			return
		}
		flags := item.Get("encrypted_function_args")
		id := item.Get("call_id").String()
		if flags.Exists() && flags.Type != ojson.Null {
			if id != "" && (!flags.IsArray() || len(flags.Array()) != 0) {
				if s.explicit == nil {
					s.explicit = make(map[string]string)
				}
				s.explicit[strings.Clone(id)] = strings.Clone(flags.Raw)
			}
			return
		}
		raw := s.explicit[id]
		if raw == "" {
			raw = "[]"
		}
		_ = doc.SetRaw(path+"encrypted_function_args", raw)
	}
	if item := doc.Get("item"); item.Exists() {
		restore("item.", item)
	}
	switch doc.Get("type").String() {
	case "function_call":
		restore("", ojson.ParseBytes(payload))
	case "response.function_call_arguments.delta", "response.function_call_arguments.done":
		rewriteSIWCReference(doc, "", ojson.ParseBytes(payload), siwcCollaborationAlias, "collaboration")
	}
	for _, prefix := range []string{"", "response."} {
		for i, item := range doc.Get(prefix + "output").Array() {
			restore(prefix+"output."+strconv.Itoa(i)+".", item)
		}
		for i, tool := range doc.Get(prefix + "tools").Array() {
			if tool.Get("type").String() == "namespace" && tool.Get("name").String() == siwcCollaborationAlias {
				_ = doc.Set(prefix+"tools."+strconv.Itoa(i)+".name", "collaboration")
			}
		}
		rewriteSIWCChoice(doc, prefix+"tool_choice", siwcCollaborationAlias, "collaboration", nil)
	}
	return doc.Bytes()
}

// ConfirmTools only reads the finalized payload. User filters can remove a
// function or restore the encrypted schema at the final payload barrier.
func (s *SIWCCollaboration) ConfirmTools(doc *ojson.Doc) {
	if s == nil || s.PlainTools == 0 {
		return
	}
	var mask uint8
	scan := func(tools ojson.Result) {
		for _, group := range tools.Array() {
			if group.Get("name").String() != siwcCollaborationAlias || group.Get("type").String() != "namespace" {
				continue
			}
			for _, tool := range group.Get("tools").Array() {
				if tool.Get("type").String() == "function" && tool.Get("parameters.properties.message.type").String() == "string" && !tool.Get("parameters.properties.message.encrypted").Bool() {
					mask |= siwcMessageTool(tool.Get("name").String())
				}
			}
		}
	}
	scan(doc.Get("tools"))
	for _, item := range doc.Get("input").Array() {
		if item.Get("type").String() == "additional_tools" {
			scan(item.Get("tools"))
		}
	}
	s.PlainTools &= mask
}

func (s *SIWCCollaboration) InheritTools(mask uint8) {
	if s != nil && s.Inherit {
		s.PlainTools = mask
		s.renamed = mask != 0
	}
}
