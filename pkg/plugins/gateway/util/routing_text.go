/*
Copyright 2026 The Aibrix Team.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package util

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/cespare/xxhash/v2"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils"
)

// PrefixCacheIncludeTools is loaded once at startup from AIBRIX_PREFIX_CACHE_INCLUDE_TOOLS.
// Many chat templates render the tool definitions ahead of the conversation, so the prompt
// the engine caches starts with the tools block. Off, the "tools" field is left out of the
// prompt text. It is atomic only so tests can flip it safely.
var PrefixCacheIncludeTools atomic.Bool

func init() {
	PrefixCacheIncludeTools.Store(utils.LoadEnvBool(constants.EnvPrefixCacheIncludeTools, true))
}

const (
	// promptTextMaxDepth bounds the recursion on hostile nesting; deeper values are copied as sent.
	promptTextMaxDepth = 64

	// A data URI is a blob from this size on. Short ones are ordinary text that happens to
	// start with "data:".
	dataURIMinBytes = 256
	// The header of a data URI ("data:image/png;base64,") ends at the first comma, within this many bytes.
	dataURIMaxHeaderBytes = 128
	// A string made only of base64 characters is a blob from this size on.
	base64BlobMinBytes = 1024
	// Only this many leading bytes are checked for base64 characters, so a long string is not
	// scanned twice (here, then again to hash or copy it). Encoded binary this long does not
	// turn into text later on.
	base64BlobScanBytes = 4096

	// plainBlob stands in for a blob in the plain text, so a base64 image does not count as
	// thousands of prompt tokens.
	plainBlob = "[blob]"
)

// PromptText is the prompt of a request, read from its JSON body by shape (see
// PromptTextBuilder.Build).
type PromptText struct {
	// Key is the text prefix-matching policies hash. It is canonical JSON-like text: requests
	// that share a prompt prefix give keys that share a prefix.
	Key string
	// Plain is the prompt as plain text: the string values of the prompt fields, in key order,
	// one per line. It has no JSON syntax, so it serves prompt-size estimates and logs, and for
	// a plain completions prompt it is exactly that prompt.
	Plain string
}

// PromptTextConfig tunes PromptTextBuilder. It holds the only knowledge of field names;
// everything else is decided by the shape of the JSON.
type PromptTextConfig struct {
	// PromptFields are the top-level fields kept whatever their type (except null and an empty
	// array or string). Every other field is dropped, whatever its type or size: a field that
	// only some turns carry, such as an engine option ("stop_token_ids", "guided_grammar",
	// "chat_template"), would otherwise sort ahead of the conversation and break the prefix
	// between turns.
	PromptFields []string
	// ToolFields are the tool definitions an engine renders ahead of the conversation: "tools"
	// and its legacy form "functions". A non-empty array in one of them is kept while
	// AIBRIX_PREFIX_CACHE_INCLUDE_TOOLS is on; they are dropped together while it is off.
	ToolFields []string
	// MediaFields carry prompt media beside the conversation, such as the images, audio clips
	// and videos of a decisions request. They are kept only as an array or a string: an object
	// under the same name is an option, such as OpenAI chat's "audio" reply-voice settings, and
	// a client may add it on a later turn.
	MediaFields []string
	// TrailingFields are placed after every other kept field, in this order: the parts an engine
	// renders ahead of the conversation ("query" before rerank documents, "documents" before chat
	// messages, as RAG templates place them), the fields that grow with every turn ("messages",
	// "input", "prompt"), and the parts an engine renders after them ("questions" after a
	// decisions input, "items" after a score query). The last kept field of all is left open in
	// the key (see Build).
	TrailingFields []string
	// IgnoredFields are top-level fields always dropped, even when listed or long: parameters
	// such as "stop".
	IgnoredFields []string
	// IgnoredNestedKeys are object keys dropped at every depth: markers that clients move from
	// block to block between turns without changing the prompt, such as "cache_control", and
	// the reasoning of earlier assistant turns ("reasoning", as vLLM returns it, and the older
	// "reasoning_content"), which clients often send for the latest turn only and which most
	// chat templates leave out of the history anyway.
	IgnoredNestedKeys []string
	// JSONStringKeys are object keys whose string value is itself JSON, such as tool-call
	// "arguments". When the string parses as a JSON object or array it is written as that value,
	// canonically, so a client that re-serializes it with other spacing or key order between
	// turns keeps the same key; the engine parses it before rendering the template too. Inside
	// it every member counts as sent: IgnoredNestedKeys, null, "" and [] members are kept, and an
	// object shaped like a text part stays an object, because the template renders the value.
	JSONStringKeys []string
}

// DefaultPromptTextConfig returns the configuration used when the environment sets none.
func DefaultPromptTextConfig() PromptTextConfig {
	return PromptTextConfig{
		PromptFields: []string{
			"messages", "input", "prompt", "contents", "system", "instructions", "instruct",
			"query", "documents", "questions", "state", "items",
		},
		ToolFields:        []string{"tools", "functions"},
		MediaFields:       []string{"images", "audio", "videos"},
		TrailingFields:    []string{"query", "documents", "messages", "input", "prompt", "contents", "state", "questions", "items"},
		IgnoredFields:     []string{"stop", "stop_sequences", "include", "modalities"},
		IgnoredNestedKeys: []string{"cache_control", "reasoning", "reasoning_content"},
		JSONStringKeys:    []string{"arguments"},
	}
}

// PromptTextConfigFromEnv returns DefaultPromptTextConfig with the environment overrides applied.
func PromptTextConfigFromEnv() PromptTextConfig {
	cfg := DefaultPromptTextConfig()
	if fields := fieldListFromEnv(constants.EnvPrefixCacheRoutingPromptFields); fields != nil {
		cfg.PromptFields = fields
	}
	if fields := fieldListFromEnv(constants.EnvPrefixCacheRoutingTrailingFields); fields != nil {
		cfg.TrailingFields = fields
	}
	if fields := fieldListFromEnv(constants.EnvPrefixCacheRoutingIgnoredFields); fields != nil {
		cfg.IgnoredFields = fields
	}
	return cfg
}

// fieldListFromEnv reads a comma-separated list, or nil when the variable is unset or empty.
// A nil list keeps the default, so the environment can replace a list with a non-empty one
// but cannot clear it. The lists are optional, so it reads the environment directly: utils.LoadEnv warns when unset.
func fieldListFromEnv(name string) []string {
	var fields []string
	for _, field := range strings.Split(strings.TrimSpace(os.Getenv(name)), ",") {
		if field = strings.TrimSpace(field); field != "" {
			fields = append(fields, field)
		}
	}
	return fields
}

// PromptTextBuilder builds prompt text for one configuration. It is safe for concurrent use.
type PromptTextBuilder struct {
	prompt      map[string]struct{}
	tools       map[string]struct{}
	media       map[string]struct{}
	ignored     map[string]struct{}
	ignoredKeys map[string]struct{}
	jsonKeys    map[string]struct{}
	trailing    map[string]int // field -> 1-based position in TrailingFields
}

// NewPromptTextBuilder compiles cfg.
func NewPromptTextBuilder(cfg PromptTextConfig) *PromptTextBuilder {
	b := &PromptTextBuilder{
		prompt:      make(map[string]struct{}, len(cfg.PromptFields)+len(cfg.TrailingFields)),
		tools:       make(map[string]struct{}, len(cfg.ToolFields)),
		media:       make(map[string]struct{}, len(cfg.MediaFields)),
		ignored:     make(map[string]struct{}, len(cfg.IgnoredFields)),
		ignoredKeys: make(map[string]struct{}, len(cfg.IgnoredNestedKeys)),
		jsonKeys:    make(map[string]struct{}, len(cfg.JSONStringKeys)),
		trailing:    make(map[string]int, len(cfg.TrailingFields)),
	}
	for _, field := range cfg.PromptFields {
		b.prompt[field] = struct{}{}
	}
	for _, field := range cfg.ToolFields {
		b.tools[field] = struct{}{}
	}
	for _, field := range cfg.MediaFields {
		b.media[field] = struct{}{}
	}
	for _, field := range cfg.IgnoredFields {
		b.ignored[field] = struct{}{}
	}
	for _, key := range cfg.IgnoredNestedKeys {
		b.ignoredKeys[key] = struct{}{}
	}
	for _, key := range cfg.JSONStringKeys {
		b.jsonKeys[key] = struct{}{}
	}
	for i, field := range cfg.TrailingFields {
		if _, seen := b.trailing[field]; !seen {
			b.trailing[field] = i + 1
		}
		// A trailing field is always a prompt field.
		b.prompt[field] = struct{}{}
	}
	return b
}

var defaultPromptTextBuilder = sync.OnceValue(func() *PromptTextBuilder {
	return NewPromptTextBuilder(PromptTextConfigFromEnv())
})

// BuildPromptText reads the prompt of a request body with the environment configuration.
// See PromptTextBuilder.Build.
func BuildPromptText(requestID string, body []byte) PromptText {
	return defaultPromptTextBuilder().Build(requestID, body)
}

// PromptTextOptions are the per-request choices that depend on the engine serving the request.
type PromptTextOptions struct {
	// ToolChoiceFiltersTools applies "tool_choice" to "tools" the way SGLang does before it
	// renders the chat template: "none" renders no tools, and a named function renders only that
	// tool. vLLM renders every tool whatever tool_choice says (unless it is started with
	// exclude_tools_when_tool_choice_none), so it leaves this off.
	ToolChoiceFiltersTools bool
}

// engineSGLang is the model.aibrix.ai/engine label value of SGLang pods.
const engineSGLang = "sglang"

// BuildPromptTextForEngine is BuildPromptText for a request served by engine, the
// model.aibrix.ai/engine label of the model's pods.
func BuildPromptTextForEngine(requestID string, body []byte, engine string) PromptText {
	return defaultPromptTextBuilder().BuildWith(requestID, body, PromptTextOptions{
		ToolChoiceFiltersTools: strings.EqualFold(engine, engineSGLang),
	})
}

// Build reads the prompt of a JSON request body by the shape of the data instead of by
// endpoint, so a new API or a new message, item or content type needs no new code. Prefix
// matching needs one property of the key: requests that share a prompt prefix produce keys
// that share a prefix, and requests that do not share one produce different keys.
//
// Fields (top level only):
//   - A field is dropped when it is null, an empty array or string, or in IgnoredFields.
//   - A field in PromptFields is kept whatever its type. A field in ToolFields ("tools" and
//     "functions") is kept when it is an array and AIBRIX_PREFIX_CACHE_INCLUDE_TOOLS is on. A
//     field in MediaFields ("images", "audio", "videos") is kept when it is an array or a
//     string; an object there, such as OpenAI chat's "audio" voice settings, is an option.
//   - Every other field is dropped, whatever its type or size: sampling parameters,
//     identifiers and engine options ("temperature", "model", "user", "stop_token_ids",
//     "guided_grammar", "chat_template", ...). A parameter that appears on a later turn cannot
//     sort ahead of the conversation and break the prefix. A request whose prompt is in an
//     unlisted field gives no prompt text, which aibrix_prefix_cache_routing_text_fallback_total
//     counts; add the field to AIBRIX_PREFIX_CACHE_ROUTING_PROMPT_FIELDS.
//
// Order: kept fields sort by name, except TrailingFields, which go last in their listed order,
// so a new turn adds to the end and the parts an engine renders first come first.
//
// The key writes values as JSON with object keys sorted at every level, compact, numbers as
// sent, strings with only the escapes JSON requires (so the text does not depend on how the
// client escaped it), and IgnoredNestedKeys dropped at every depth. Nested object members whose
// value is null, "" or [] are dropped too, so "content":null, "content":"" and no content are
// the same, as are "tool_calls":[] and no tool calls (vLLM drops an empty tool_calls before
// rendering), and a client that adds "refusal":null to a message it resends keeps the key. A
// string under one of JSONStringKeys that parses as a JSON object or array is written as that
// value, with every member kept.
// Two rules recognise equivalent forms by shape:
//   - A text part, an object whose "type" is text, input_text or output_text and whose "text"
//     is a string, becomes that string alone, so sibling keys do not count. An array whose
//     elements are all text parts becomes one string joined with "\n". `"content":"A"` and
//     `[{"type":"text","text":"A"}]` render the same in chat, messages and Responses requests.
//   - A blob, a data: URI or a long string of base64 characters, becomes a short hash, so an
//     image or audio clip is a stable, compact key. Ordinary text is never hashed.
//
// The key is not valid JSON by design: the last field is left open, with no closing bracket or
// quote, so the key of a conversation is a prefix of the key of the same conversation with more
// turns or more prompt text.
//
// The plain text is the same values without JSON syntax: each string and number on its own
// line, text parts already joined, blobs as "[blob]".
//
// Nothing here fails: a body that is not a JSON object, or that keeps no field, gives an empty
// PromptText.
func (b *PromptTextBuilder) Build(requestID string, body []byte) PromptText {
	return b.BuildWith(requestID, body, PromptTextOptions{})
}

// BuildWith is Build with the options of the engine serving the request.
func (b *PromptTextBuilder) BuildWith(requestID string, body []byte, opts PromptTextOptions) PromptText {
	root, end := scanValue(body, 0, 0)
	if root.kind != kindObject || skipSpace(body, end) != len(body) {
		klog.V(4).InfoS("request body is not a JSON object, no prompt text", "requestID", requestID)
		return PromptText{}
	}

	includeTools := PrefixCacheIncludeTools.Load()
	var fieldBuf [16]promptField
	fields := fieldBuf[:0]
	var toolChoice span
	eachPair(root.raw, func(key string, value span) {
		if key == "tool_choice" {
			toolChoice = value
		}
		if field, ok := b.keep(key, value, includeTools); ok {
			fields = append(fields, field)
		}
	})
	if opts.ToolChoiceFiltersTools && toolChoice.kind != kindInvalid {
		fields = filterToolsByChoice(fields, toolChoice)
	}
	if len(fields) == 0 {
		return PromptText{}
	}
	slices.SortStableFunc(fields, func(a, c promptField) int {
		if a.rank != c.rank {
			return a.rank - c.rank
		}
		return strings.Compare(a.key, c.key)
	})

	// The key and the plain text are usually about as long as the body, but a blob shrinks to
	// a hash, so a large body starts from a bounded buffer that grows as needed.
	initial := min(len(body), 64<<10)
	w := promptWriter{
		b:     b,
		key:   make([]byte, 0, initial),
		plain: make([]byte, 0, initial),
	}
	for i := range fields {
		if i > 0 {
			w.key = append(w.key, ',')
		}
		w.key = appendQuoted(w.key, fields[i].key)
		w.key = append(w.key, ':')
		w.field(fields[i].value, i == len(fields)-1)
	}
	// The buffers are not written again, so they become the strings without a copy.
	return PromptText{Key: bytesToString(w.key), Plain: bytesToString(w.plain)}
}

// filterToolsByChoice keeps the tools a tool_choice lets the engine render: none for "none",
// only the named one for a named choice ({"type":"function","function":{"name":...}}, or
// {"type":"function","name":...} in the Responses API). Any other choice keeps every tool.
func filterToolsByChoice(fields []promptField, choice span) []promptField {
	var name string
	switch choice.kind {
	case kindString:
		if decodeString(choice.raw) != "none" {
			return fields
		}
	case kindObject:
		var ok bool
		if name, ok = functionName(choice); !ok {
			return fields
		}
	default:
		return fields
	}
	out := fields[:0]
	for _, f := range fields {
		if f.key == "tools" {
			if name == "" { // "none"
				continue
			}
			kept := []byte{'['}
			eachElem(f.value.raw, func(tool span) {
				if n, ok := functionName(tool); ok && n == name {
					if len(kept) > 1 {
						kept = append(kept, ',')
					}
					kept = append(kept, tool.raw...)
				}
			})
			if len(kept) == 1 {
				continue
			}
			f.value = span{kind: kindArray, raw: append(kept, ']')}
		}
		out = append(out, f)
	}
	return out
}

// functionName returns the function name of a tool or a tool choice: function.name, or a name
// at the top of the object.
func functionName(value span) (string, bool) {
	if value.kind != kindObject {
		return "", false
	}
	var name string
	var ok bool
	eachPair(value.raw, func(key string, member span) {
		switch {
		case key == "function" && member.kind == kindObject:
			eachPair(member.raw, func(k string, v span) {
				if k == "name" && v.kind == kindString {
					name, ok = decodeString(v.raw), true
				}
			})
		case key == "name" && member.kind == kindString && !ok:
			name, ok = decodeString(member.raw), true
		}
	})
	return name, ok
}

// promptField is a top-level field that made it into the prompt text.
type promptField struct {
	key   string
	rank  int // 0 for an ordinary field, the 1-based position in TrailingFields otherwise
	value span
}

// keep applies the top-level field rules.
func (b *PromptTextBuilder) keep(key string, value span, includeTools bool) (promptField, bool) {
	if _, ignored := b.ignored[key]; ignored {
		return promptField{}, false
	}
	_, listed := b.prompt[key]
	if _, tool := b.tools[key]; tool {
		// Tool definitions are an array; any other value is not a tool list.
		if !includeTools || value.kind != kindArray {
			return promptField{}, false
		}
		listed = true
	}
	if _, media := b.media[key]; media {
		// Prompt media is a list or a single URI; an object under the same name is an option.
		if value.kind != kindArray && value.kind != kindString {
			return promptField{}, false
		}
		listed = true
	}
	if !listed {
		return promptField{}, false
	}
	switch value.kind {
	case kindArray:
		if isEmptyContainer(value.raw) {
			return promptField{}, false
		}
	case kindString:
		if len(value.raw) <= 2 { // ""
			return promptField{}, false
		}
	case kindObject, kindNumber, kindTrue, kindFalse:
	default: // null
		return promptField{}, false
	}
	return promptField{key: key, rank: b.trailing[key], value: value}, true
}

// promptWriter writes the key and the plain text in one walk.
type promptWriter struct {
	b     *PromptTextBuilder
	key   []byte
	plain []byte
	// verbatim is above zero while a parsed JSON string is written: its members all count.
	verbatim int
}

// plainValue appends one value to the plain text, on its own line.
func (w *promptWriter) plainValue(s string) {
	if len(w.plain) > 0 {
		w.plain = append(w.plain, '\n')
	}
	w.plain = append(w.plain, s...)
}

// field writes one top-level value. The last field is left open in the key: an array without
// its closing bracket and a string without its closing quote, so appending a turn or more
// prompt text only extends the key.
func (w *promptWriter) field(value span, last bool) {
	if !last {
		w.value(value, 0)
		return
	}
	switch value.kind {
	case kindArray:
		w.key = append(w.key, '[')
		first := true
		eachElem(value.raw, func(elem span) {
			if !first {
				w.key = append(w.key, ',')
			}
			first = false
			w.value(elem, 1)
		})
	case kindString:
		s := decodeString(value.raw)
		if isBlob(s) {
			w.blob(s)
			return
		}
		w.key = appendEscaped(append(w.key, '"'), s)
		w.plainValue(s)
	default:
		w.value(value, 0)
	}
}

// value writes a value, closed.
func (w *promptWriter) value(value span, depth int) {
	switch value.kind {
	case kindString:
		w.str(decodeString(value.raw))
	case kindNumber:
		w.key = append(w.key, value.raw...)
		w.plainValue(bytesToString(value.raw))
	case kindTrue:
		w.key = append(w.key, "true"...)
	case kindFalse:
		w.key = append(w.key, "false"...)
	case kindObject:
		if depth >= promptTextMaxDepth {
			w.key = append(w.key, value.raw...)
			return
		}
		w.object(value.raw, depth)
	case kindArray:
		if depth >= promptTextMaxDepth {
			w.key = append(w.key, value.raw...)
			return
		}
		w.array(value.raw, depth)
	default:
		w.key = append(w.key, "null"...)
	}
}

// str writes a closed string value: a blob as its hash, any other text escaped.
func (w *promptWriter) str(s string) {
	if isBlob(s) {
		w.blob(s)
		return
	}
	w.key = append(appendEscaped(append(w.key, '"'), s), '"')
	w.plainValue(s)
}

// blob writes the hash of a blob in place of its bytes.
func (w *promptWriter) blob(s string) {
	w.key = append(w.key, `"blob:`...)
	w.key = strconv.AppendUint(w.key, xxhash.Sum64String(s), 16)
	w.key = append(w.key, ':')
	w.key = strconv.AppendInt(w.key, int64(len(s)), 10)
	w.key = append(w.key, '"')
	w.plainValue(plainBlob)
}

// objectMember is a member of an object being written.
type objectMember struct {
	key   string
	value span
}

// object writes an object with sorted keys. A text part is written as its text alone. Members
// that are ignored, null, "" or [] are left out (a text part's own "text" is read before that),
// except inside a parsed JSON string, where every member counts.
func (w *promptWriter) object(raw []byte, depth int) {
	verbatim := w.verbatim > 0
	var memberBuf [8]objectMember
	members := memberBuf[:0]
	eachPair(raw, func(key string, value span) {
		if !verbatim {
			if _, ignored := w.b.ignoredKeys[key]; ignored || value.kind == kindNull {
				return
			}
		}
		members = append(members, objectMember{key: key, value: value})
	})
	if !verbatim {
		if text, ok := textPartOfMembers(members); ok {
			w.str(text)
			return
		}
		members = slices.DeleteFunc(members, func(m objectMember) bool {
			switch m.value.kind {
			case kindString:
				return len(m.value.raw) == 2 // ""
			case kindArray:
				return isEmptyContainer(m.value.raw)
			}
			return false
		})
	}
	slices.SortStableFunc(members, func(a, c objectMember) int { return strings.Compare(a.key, c.key) })
	w.key = append(w.key, '{')
	for i := range members {
		if i > 0 {
			w.key = append(w.key, ',')
		}
		w.key = appendQuoted(w.key, members[i].key)
		w.key = append(w.key, ':')
		if _, isJSON := w.b.jsonKeys[members[i].key]; isJSON && !verbatim {
			if parsed, ok := parsedJSONString(members[i].value); ok {
				w.verbatim++
				w.value(parsed, depth+1)
				w.verbatim--
				continue
			}
		}
		w.value(members[i].value, depth+1)
	}
	w.key = append(w.key, '}')
}

// parsedJSONString returns the JSON object or array a string value holds, and false when it
// holds anything else. The returned span reads from the decoded string, which outlives the write.
func parsedJSONString(value span) (span, bool) {
	if value.kind != kindString {
		return span{}, false
	}
	s := decodeString(value.raw)
	d := unsafe.Slice(unsafe.StringData(s), len(s))
	parsed, end := scanValue(d, 0, 0)
	if (parsed.kind != kindObject && parsed.kind != kindArray) || skipSpace(d, end) != len(d) {
		return span{}, false
	}
	return parsed, true
}

// array writes an array in one pass. While every element seen is a text part their texts are
// held back; if the array ends that way it is one string joined with "\n". At the first other
// element the held texts are written as strings, which is what a text part renders as inside a
// mixed array, and the rest follow.
func (w *promptWriter) array(raw []byte, depth int) {
	var textBuf [4]string
	texts := textBuf[:0]
	mixed := false
	eachElem(raw, func(elem span) {
		if !mixed {
			if text, ok := textPartOf(elem); ok {
				texts = append(texts, text)
				return
			}
			mixed = true
			w.key = append(w.key, '[')
			for i, text := range texts {
				if i > 0 {
					w.key = append(w.key, ',')
				}
				w.str(text)
			}
			if len(texts) > 0 {
				w.key = append(w.key, ',')
			}
		} else {
			w.key = append(w.key, ',')
		}
		w.value(elem, depth+1)
	})
	switch {
	case mixed:
		w.key = append(w.key, ']')
	case len(texts) == 1:
		w.str(texts[0])
	case len(texts) > 1:
		w.str(strings.Join(texts, "\n"))
	default:
		w.key = append(w.key, "[]"...)
	}
}

// textPartOf returns the text of a text part: an object whose "type" is a text type and whose
// "text" is a string.
func textPartOf(value span) (string, bool) {
	if value.kind != kindObject {
		return "", false
	}
	var text string
	var textType, hasText bool
	eachPair(value.raw, func(key string, member span) {
		switch key {
		case "type":
			textType = isTextType(member)
		case "text":
			if member.kind == kindString {
				text, hasText = decodeString(member.raw), true
			}
		}
	})
	return text, textType && hasText
}

// textPartOfMembers is textPartOf for an object whose members are already collected.
func textPartOfMembers(members []objectMember) (string, bool) {
	var text string
	var textType, hasText bool
	for i := range members {
		switch members[i].key {
		case "type":
			textType = isTextType(members[i].value)
		case "text":
			if members[i].value.kind == kindString {
				text, hasText = decodeString(members[i].value.raw), true
			}
		}
	}
	return text, textType && hasText
}

func isTextType(value span) bool {
	if value.kind != kindString {
		return false
	}
	s := decodeString(value.raw)
	return s == "text" || s == "input_text" || s == "output_text"
}

// isBlob reports whether s is binary data carried as text: a data: URI, or a long string whose
// first base64BlobScanBytes are only base64 characters (so it has no spaces) that mix upper
// case, lower case and digits, as encoded binary does. Ordinary text, however long, is not,
// and neither are long runs of one kind of character such as a DNA sequence or a hex dump.
func isBlob(s string) bool {
	n := len(s)
	if n >= dataURIMinBytes && strings.HasPrefix(s, "data:") {
		if comma := strings.IndexByte(s[:min(n, dataURIMaxHeaderBytes)], ','); comma > 0 &&
			!strings.ContainsAny(s[:comma], " \t\r\n") {
			return true
		}
	}
	if n < base64BlobMinBytes {
		return false
	}
	// Text fails on its first space or punctuation mark, so this stops early for anything but
	// data, and data stops at base64BlobScanBytes.
	var lower, upper, digit bool
	for i := range min(n, base64BlobScanBytes) {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
			lower = true
		case c >= 'A' && c <= 'Z':
			upper = true
		case c >= '0' && c <= '9':
			digit = true
		case c == '+', c == '/', c == '=', c == '-', c == '_':
		default:
			return false
		}
	}
	return lower && upper && digit
}

func appendQuoted(dst []byte, s string) []byte {
	return append(appendEscaped(append(dst, '"'), s), '"')
}

const hexDigits = "0123456789abcdef"

// appendEscaped writes s with only the JSON escapes that are required, so the text of a string
// does not depend on how the client escaped it. Python's json module sends a non-ASCII
// character such as é as a \u escape, most other clients send the character itself, and both
// are written here as the character.
func appendEscaped(dst []byte, s string) []byte {
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		dst = append(dst, s[start:i]...)
		switch c {
		case '"':
			dst = append(dst, '\\', '"')
		case '\\':
			dst = append(dst, '\\', '\\')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
		}
		start = i + 1
	}
	return append(dst, s[start:]...)
}

// bytesToString returns b as a string without copying it. b must not be written afterwards.
func bytesToString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}
