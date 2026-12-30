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
	SIWCToolSet
	ProtectedInput bool
	Inherit        bool
	explicit       map[string]string
}

// Namespace restoration also applies to encrypted tools. Only the subset
// declared plaintext may receive an inferred empty argument marker.
type SIWCToolSet struct {
	MappedTools uint8
	PlainTools  uint8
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
	return "invalid SIWC collaboration input at " + e.field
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
	return items, turn.MappedTools != 0, turn, nil
}

// SIWC needs a user message envelope even when the task is protected.
// Keep encrypted parts in place and never relabel their contents as text.
func (s *SIWCCollaboration) adaptSIWCMessage(doc *ojson.Doc, item ojson.Result, path string) error {
	content := item.Get("content")
	parts := content.Array()
	sealed := item.Get("encrypted_content")
	protected := sealed.Type == ojson.String && sealed.String() != ""
	if sealed.Exists() && !protected {
		return &SIWCAgentInputError{path + ".encrypted_content"}
	}
	if (content.Exists() && !content.IsArray()) || (len(parts) == 0 && !protected) {
		return &SIWCAgentInputError{path + ".content"}
	}
	textIndex := -1
	for i, part := range parts {
		opaque := part.Get("encrypted_content")
		switch part.Get("type").String() {
		case "input_text":
			if part.Get("text").Type == ojson.String && !opaque.Exists() {
				if textIndex < 0 {
					textIndex = i
				}
				continue
			}
		case "encrypted_content":
			if opaque.Type == ojson.String && opaque.String() != "" {
				protected = true
				continue
			}
		}
		return &SIWCAgentInputError{fmt.Sprintf("%s.content.%d", path, i)}
	}
	s.ProtectedInput = s.ProtectedInput || protected
	// Codex already puts routing context in the cleartext header of a
	// protected task. Do not duplicate it or modify the sealed parts.
	author, recipient := item.Get("author").String(), item.Get("recipient").String()
	var text string
	if textIndex >= 0 {
		text = parts[textIndex].Get("text").String()
	}
	hasRouting := protected && strings.Contains(text, "\nTask name: "+recipient+"\nSender: "+author+"\nPayload:\n")
	if !hasRouting && (author != "" || recipient != "") {
		envelope, err := json.Marshal(map[string]string{"author": author, "recipient": recipient})
		if err != nil {
			return err
		}
		prefix := "Agent message " + string(envelope)
		if textIndex < 0 {
			// Append routing data separately so a ciphertext-only message
			// retains every original part at its original index.
			err = doc.Set(path+".content."+strconv.Itoa(len(parts)), map[string]string{"type": "input_text", "text": prefix})
		} else {
			err = doc.Set(path+".content."+strconv.Itoa(textIndex)+".text", prefix+"\n"+text)
		}
		if err != nil {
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

func (s *SIWCCollaboration) checkArgumentFlags(item ojson.Result) bool {
	flags := item.Get("encrypted_function_args")
	if !validSIWCArgumentFlags(flags) {
		return false
	}
	if len(flags.Array()) > 0 || item.Get("encrypted_content").Type == ojson.String {
		s.ProtectedInput = true
	}
	return true
}

func validSIWCArgumentFlags(flags ojson.Result) bool {
	if !flags.Exists() || flags.Type == ojson.Null {
		return true
	}
	if !flags.IsArray() {
		return false
	}
	for _, field := range flags.Array() {
		if field.Type != ojson.String || field.String() == "" {
			return false
		}
	}
	return true
}

func siwcToolSet(tools ojson.Result) SIWCToolSet {
	var set SIWCToolSet
	for _, tool := range tools.Array() {
		bit := siwcMessageTool(tool.Get("name").String())
		message := tool.Get("parameters.properties.message")
		if bit == 0 || tool.Get("type").String() != "function" || message.Get("type").String() != "string" {
			continue
		}
		declared := SIWCToolSet{MappedTools: bit, PlainTools: bit}
		// An empty list asserts that *no* argument is encrypted.
		tool.Get("parameters.properties").ForEach(func(_, property ojson.Result) bool {
			if encrypted := property.Get("encrypted"); encrypted.Exists() && encrypted.Type != ojson.False {
				declared.PlainTools = 0
				return false
			}
			return true
		})
		set.merge(declared)
	}
	return set
}

func (set *SIWCToolSet) merge(other SIWCToolSet) {
	// A protected declaration wins if the tool appears in multiple groups.
	protected := (set.MappedTools &^ set.PlainTools) | (other.MappedTools &^ other.PlainTools)
	set.MappedTools |= other.MappedTools
	set.PlainTools = set.MappedTools &^ protected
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
				if !s.checkArgumentFlags(item) {
					return false, &SIWCAgentInputError{fmt.Sprintf("input.%d.encrypted_function_args", i)}
				}
			}
		case "agent_message":
			if err := s.adaptSIWCMessage(doc, item, "input."+strconv.Itoa(i)); err != nil {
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
		// SIWC accepts client-side collaboration, but rejects encrypted
		// task parts in user messages. Request plaintext at the producer.
		for i, tool := range doc.Get(path + ".tools").Array() {
			if tool.Get("type").String() != "function" || siwcMessageTool(tool.Get("name").String()) == 0 {
				continue
			}
			message := tool.Get("parameters.properties.message")
			if message.Get("type").String() == "string" && message.Get("encrypted").Bool() {
				if err := doc.Delete(fmt.Sprintf("%s.tools.%d.parameters.properties.message.encrypted", path, i)); err != nil {
					return false, err
				}
			}
		}
		set := siwcToolSet(doc.Get(path + ".tools"))
		if set.MappedTools == 0 {
			continue
		}
		s.merge(set)
		if err := doc.Set(path+".name", siwcCollaborationAlias); err != nil {
			return false, err
		}
		changed = true
	}
	if s.MappedTools == 0 && !s.Inherit {
		return changed, nil
	}
	for i, item := range items {
		if item.Get("type").String() != "function_call" || (flatNames[item.Get("name").String()] && item.Get("namespace").String() != "collaboration") {
			continue
		}
		path := "input." + strconv.Itoa(i)
		if name := rewriteSIWCReference(doc, path+".", item, "collaboration", siwcCollaborationAlias); name != "" {
			if siwcMessageTool(name) != 0 && !s.checkArgumentFlags(item) {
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

// A declaration alone is insufficient on partial events or when the
// provider returns an opaque token in place of the message.
func siwcReadableArguments(item ojson.Result) bool {
	if item.Get("encrypted_content").Type != ojson.Null {
		return false
	}
	arguments := item.Get("arguments").String()
	if !ojson.Valid(arguments) {
		return false
	}
	args := ojson.Parse(arguments)
	message := args.Get("message")
	if message.Type != ojson.String || args.Get("encrypted_content").Type != ojson.Null {
		return false
	}
	text := strings.TrimSpace(message.String())
	if text == "" || strings.HasPrefix(text, "gAAAA") {
		return false
	}
	if len(text) >= 64 && strings.Trim(text, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+/=_-") == "" {
		return false
	}
	return true
}

// Restore is called sequentially on stream events and on the terminal response.
// Preserve any explicit encrypted parameter list, even when a later copy of the
// same call omits the field. Never infer plaintext for unrelated calls.
func (s *SIWCCollaboration) Restore(payload []byte, optimized bool) []byte {
	if s == nil {
		return RestoreCodexMultiAgentV2Response(payload, optimized)
	}
	if s.MappedTools == 0 || !bytes.Contains(payload, []byte(siwcCollaborationAlias)) {
		return payload
	}
	doc := ojson.NewDoc(payload)
	restore := func(path string, item ojson.Result) {
		if item.Get("type").String() != "function_call" {
			return
		}
		name := rewriteSIWCReference(doc, path, item, siwcCollaborationAlias, "collaboration")
		if siwcMessageTool(name)&s.MappedTools == 0 {
			return
		}
		flags := item.Get("encrypted_function_args")
		id := item.Get("call_id").String()
		// Codex treats null like an omitted marker. A partial null must
		// not hide an explicit encrypted list or prevent a later clear task.
		plain := siwcMessageTool(name)&s.PlainTools != 0
		if flags.Exists() && (!plain || flags.Type != ojson.Null) {
			if id != "" && validSIWCArgumentFlags(flags) {
				if s.explicit == nil {
					s.explicit = make(map[string]string)
				}
				s.explicit[strings.Clone(id)] = strings.Clone(flags.Raw)
			}
			return
		}
		raw := s.explicit[id]
		if raw == "" {
			if !plain || !siwcReadableArguments(item) {
				return
			}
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
	if s == nil || s.MappedTools == 0 {
		return
	}
	var final SIWCToolSet
	scan := func(tools ojson.Result) {
		for _, group := range tools.Array() {
			if group.Get("name").String() == siwcCollaborationAlias && group.Get("type").String() == "namespace" {
				final.merge(siwcToolSet(group.Get("tools")))
			}
		}
	}
	scan(doc.Get("tools"))
	for _, item := range doc.Get("input").Array() {
		if item.Get("type").String() == "additional_tools" {
			scan(item.Get("tools"))
		}
	}
	s.MappedTools &= final.MappedTools
	s.PlainTools &= final.PlainTools
}

func (s *SIWCCollaboration) InheritTools(set SIWCToolSet) {
	if s != nil && s.Inherit {
		s.SIWCToolSet = set
	}
}
