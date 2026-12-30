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

const siwcCollaborationAlias = "workers"
const siwcPlaintextHint = "Provide the complete task or message as readable plaintext, including all required context. Do not encode, encrypt, or imitate encrypted strings."

var siwcWorkerNames = [...]struct{ client, upstream string }{
	{"spawn_agent", "create_worker"},
	{"send_message", "deliver_message"},
	{"followup_task", "assign_task"},
}

// SIWCCollaboration is owned by one response, never by a credential or a model.
// Only the declared tool set may be inherited on the same live socket.
type SIWCCollaboration struct {
	SIWCToolSet
	ProtectedInput bool
	Inherit        bool
	explicit       map[string]string
	itemNames      map[string]string
}

// Namespace restoration also applies to encrypted tools. Only the subset
// declared plaintext may receive an inferred empty argument marker.
type SIWCToolSet struct {
	MappedTools uint8
	PlainTools  uint8
	namespace   string
	suffix      string
	shadowed    map[string]bool
	encrypted   uint8
}

func siwcMessageTool(name string) uint8 {
	for i, pair := range siwcWorkerNames {
		if name == pair.client {
			return 1 << i
		}
	}
	return 0
}

func (set SIWCToolSet) upstreamNamespace() string {
	if set.namespace != "" {
		return set.namespace
	}
	return siwcCollaborationAlias
}

func (set SIWCToolSet) upstreamName(name string) string {
	for _, pair := range siwcWorkerNames {
		if name == pair.client {
			return pair.upstream + set.suffix
		}
	}
	return name
}

func (set SIWCToolSet) clientName(name string) string {
	for _, pair := range siwcWorkerNames {
		if name == pair.upstream+set.suffix {
			return pair.client
		}
	}
	return name
}

// Reserve both namespace and flattened spellings. Never claim a caller's
// own workers namespace or a custom create_worker inside collaboration.
func (set *SIWCToolSet) chooseAliases(doc *ojson.Doc, items []ojson.Result, groups []string) {
	used := make(map[string]bool)
	reserve := func(x ojson.Result) {
		name := x.Get("name").String()
		if ns := x.Get("namespace").String(); ns != "" {
			used[ns] = true
			if ns == "collaboration" {
				used[name] = true
			}
		}
		if short, ok := strings.CutPrefix(name, "collaboration__"); ok {
			used[short] = true
		}
		if short, ok := strings.CutPrefix(name, "collaboration."); ok {
			used[short] = true
		}
		if strings.HasPrefix(name, siwcCollaborationAlias) {
			ns, _, _ := strings.Cut(name, "__")
			ns, _, _ = strings.Cut(ns, ".")
			used[ns] = true
		}
	}
	scan := func(list ojson.Result) {
		for _, tool := range list.Array() {
			reserve(tool)
		}
	}
	scan(doc.Get("tools"))
	for _, item := range items {
		switch item.Get("type").String() {
		case "function_call":
			reserve(item)
		case "additional_tools", "tool_search_output":
			scan(item.Get("tools"))
		}
	}
	reserve(doc.Get("tool_choice"))
	scan(doc.Get("tool_choice.tools"))
	for i := 2; used[set.upstreamNamespace()]; i++ {
		set.namespace = siwcCollaborationAlias + "_" + strconv.Itoa(i)
	}
	for _, group := range groups {
		for _, t := range doc.Get(group + ".tools").Array() {
			used[t.Get("name").String()] = true
		}
	}
	for i := 2; ; i++ {
		conflict := false
		for _, pair := range siwcWorkerNames {
			if used[pair.upstream+set.suffix] {
				conflict = true
				break
			}
		}
		if !conflict {
			return
		}
		set.suffix = "_" + strconv.Itoa(i)
	}
}

type SIWCAgentInputError struct{ field string }

func (e *SIWCAgentInputError) Error() string {
	return "invalid SIWC collaboration input at " + e.field
}
func (*SIWCAgentInputError) IsRequestScoped() bool { return true }
func (*SIWCAgentInputError) StatusCode() int       { return http.StatusBadRequest }

// PrepareCodexCollaboration uses the resolved route, not the credential's stored
// preference. The normal Codex and worker paths retain their original protocol.
func PrepareCodexCollaboration(doc *ojson.Doc, items []ojson.Result, ctx context.Context, headers http.Header, cfg *config.Config, auth *cliproxyauth.Auth, compat, siwc bool, previous ...SIWCToolSet) ([]ojson.Result, bool, *SIWCCollaboration, error) {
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
	changed, err := turn.prepare(doc, items, previous...)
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

func (mapping SIWCToolSet) declaredTools(tools ojson.Result) SIWCToolSet {
	var set SIWCToolSet
	for _, tool := range tools.Array() {
		bit := siwcMessageTool(mapping.clientName(tool.Get("name").String()))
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

func (s *SIWCCollaboration) prepare(doc *ojson.Doc, items []ojson.Result, previous ...SIWCToolSet) (bool, error) {
	if doc.Get("multi_agent").Exists() {
		if err := doc.Delete("multi_agent"); err != nil {
			return false, err
		}
	}
	declared := doc.Get("tools").IsArray()
	var namespaces []string
	eligible := false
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
				for _, fn := range tool.Get("tools").Array() {
					if fn.Get("type").String() == "function" && siwcMessageTool(fn.Get("name").String()) != 0 && fn.Get("parameters.properties.message.type").String() == "string" {
						eligible = true
						break
					}
				}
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
	if !eligible && !s.Inherit {
		return changed, nil
	}
	if s.Inherit && len(previous) > 0 {
		if previous[0].MappedTools == 0 {
			return changed, nil
		}
		s.namespace, s.suffix, s.shadowed = previous[0].namespace, previous[0].suffix, previous[0].shadowed
	} else {
		s.shadowed = flatNames
		s.chooseAliases(doc, items, namespaces)
	}
	for _, path := range namespaces {
		tools := doc.Get(path + ".tools")
		for i, tool := range tools.Array() {
			name := tool.Get("name").String()
			if tool.Get("type").String() != "function" || siwcMessageTool(name) == 0 {
				continue
			}
			base := path + ".tools." + strconv.Itoa(i)
			if err := doc.Set(base+".name", s.upstreamName(name)); err != nil {
				return false, err
			}
			message := tool.Get("parameters.properties.message")
			if message.Get("type").String() != "string" {
				continue
			}
			param := base + ".parameters.properties.message"
			if message.Get("encrypted").Bool() {
				s.encrypted |= siwcMessageTool(name)
				if err := doc.Delete(param + ".encrypted"); err != nil {
					return false, err
				}
			}
			description := message.Get("description").String()
			if !strings.Contains(description, siwcPlaintextHint) {
				if description != "" {
					description += "\n"
				}
				if err := doc.Set(param+".description", description+siwcPlaintextHint); err != nil {
					return false, err
				}
			}
		}
		s.merge(s.declaredTools(doc.Get(path + ".tools")))
		if err := doc.Set(path+".name", s.upstreamNamespace()); err != nil {
			return false, err
		}
		changed = true
	}
	if s.MappedTools == 0 && !s.Inherit {
		return changed, nil
	}
	for i, item := range items {
		if item.Get("type").String() != "function_call" {
			continue
		}
		path := "input." + strconv.Itoa(i)
		if name := s.rewriteReference(doc, path+".", item, false); name != "" {
			if siwcMessageTool(name) != 0 && !s.checkArgumentFlags(item) {
				return false, &SIWCAgentInputError{path + ".encrypted_function_args"}
			}
			changed = true
		}
	}
	s.rewriteChoice(doc, "tool_choice", false)
	return changed, nil
}

func (s *SIWCCollaboration) rewriteChoice(doc *ojson.Doc, path string, restore bool) {
	choice := doc.Get(path)
	if !choice.IsObject() {
		return
	}
	rename := func(base string, ref ojson.Result) {
		from, to := "collaboration", s.upstreamNamespace()
		if restore {
			from, to = to, from
		}
		if ref.Get("type").String() == "namespace" && ref.Get("name").String() == from {
			_ = doc.Set(base+"name", to)
		} else {
			s.rewriteReference(doc, base, ref, restore)
		}
	}
	rename(path+".", choice)
	for i, ref := range choice.Get("tools").Array() {
		rename(fmt.Sprintf("%s.tools.%d.", path, i), ref)
	}
}

// Only rewrite structured identifiers. User text, arguments, call IDs and
// output payloads may independently contain either spelling.
func (s *SIWCCollaboration) rewriteReference(doc *ojson.Doc, path string, item ojson.Result, restore bool) string {
	from, to := "collaboration", s.upstreamNamespace()
	if restore {
		from, to = to, from
	}
	name, ns := item.Get("name").String(), item.Get("namespace").String()
	if ns != from {
		if (ns != "" && ns != "functions") || (!restore && s.shadowed[name]) {
			return ""
		}
		switch {
		case strings.HasPrefix(name, from+"__"):
			name = strings.TrimPrefix(name, from+"__")
		case strings.HasPrefix(name, from+"."):
			name = strings.TrimPrefix(name, from+".")
		default:
			return ""
		}
	}
	_ = doc.Set(path+"namespace", to)
	mapped := s.upstreamName(name)
	if restore {
		mapped = s.clientName(name)
		name = mapped
	}
	if mapped != item.Get("name").String() {
		_ = doc.Set(path+"name", mapped)
	}
	return name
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

// Some argument events repeat the function name without the namespace.
// Only restore those names when the corresponding item established the mapping.
func (s *SIWCCollaboration) restoreEventReference(doc *ojson.Doc, path string, item ojson.Result, id string) string {
	name := s.rewriteReference(doc, path, item, true)
	if id == "" {
		return name
	}
	if name != "" && siwcMessageTool(name)&s.MappedTools != 0 {
		if s.itemNames == nil {
			s.itemNames = make(map[string]string)
		}
		s.itemNames[strings.Clone(id)] = strings.Clone(name)
	} else if original, ok := s.itemNames[id]; ok && item.Get("namespace").String() == "" && item.Get("name").String() == s.upstreamName(original) {
		_ = doc.Set(path+"name", original)
		_ = doc.Set(path+"namespace", "collaboration")
		return original
	}
	return name
}

// Restore is called sequentially on stream events and on the terminal response.
// Preserve any explicit encrypted parameter list, even when a later copy of the
// same call omits the field. Never infer plaintext for unrelated calls.
func (s *SIWCCollaboration) Restore(payload []byte, optimized bool) []byte {
	if s == nil {
		return RestoreCodexMultiAgentV2Response(payload, optimized)
	}
	if s.MappedTools == 0 || (!bytes.Contains(payload, []byte(s.upstreamNamespace())) && (len(s.itemNames) == 0 || !bytes.Contains(payload, []byte(`"name"`)))) {
		return payload
	}
	doc := ojson.NewDoc(payload)
	restore := func(path string, item ojson.Result) {
		if item.Get("type").String() != "function_call" {
			return
		}
		name := s.restoreEventReference(doc, path, item, item.Get("id").String())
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
		s.restoreEventReference(doc, "", ojson.ParseBytes(payload), doc.Get("item_id").String())
	}
	for _, prefix := range []string{"", "response."} {
		for i, item := range doc.Get(prefix + "output").Array() {
			restore(prefix+"output."+strconv.Itoa(i)+".", item)
		}
		s.restoreTools(doc, prefix+"tools")
		for i, item := range doc.Get(prefix + "input").Array() {
			path := prefix + "input." + strconv.Itoa(i)
			switch item.Get("type").String() {
			case "additional_tools":
				s.restoreTools(doc, path+".tools")
			case "function_call":
				s.rewriteReference(doc, path+".", item, true)
			}
		}
		s.rewriteChoice(doc, prefix+"tool_choice", true)
	}
	return doc.Bytes()
}

func (s *SIWCCollaboration) restoreTools(doc *ojson.Doc, toolsPath string) {
	for i, tool := range doc.Get(toolsPath).Array() {
		if tool.Get("type").String() == "namespace" && tool.Get("name").String() == s.upstreamNamespace() {
			base := toolsPath + "." + strconv.Itoa(i)
			_ = doc.Set(base+".name", "collaboration")
			for j, fn := range tool.Get("tools").Array() {
				name := fn.Get("name").String()
				if original := s.clientName(name); original != name {
					path := base + ".tools." + strconv.Itoa(j)
					_ = doc.Set(path+".name", original)
					if s.encrypted&siwcMessageTool(original) != 0 {
						_ = doc.Set(path+".parameters.properties.message.encrypted", true)
					}
					key := path + ".parameters.properties.message.description"
					if desc := doc.Get(key).String(); desc == siwcPlaintextHint {
						_ = doc.Delete(key)
					} else if orig, ok := strings.CutSuffix(desc, "\n"+siwcPlaintextHint); ok {
						_ = doc.Set(key, orig)
					}
				}
			}
		}
	}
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
			if group.Get("name").String() == s.upstreamNamespace() && group.Get("type").String() == "namespace" {
				final.merge(s.declaredTools(group.Get("tools")))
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
