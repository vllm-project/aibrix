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
	"encoding/binary"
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
	"github.com/vllm-project/aibrix/pkg/types"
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
	// promptTextScanBudgetPerByte bounds how many times the writer re-walks the body. Each
	// container scans its contents again, so a value wrapped many times would otherwise take
	// time proportional to its size times its depth. Past the budget a large container is
	// copied as sent.
	promptTextScanBudgetPerByte = 8
	// promptTextScanBudgetMin is the smallest budget, so a short body is still canonicalized.
	promptTextScanBudgetMin = 1 << 20
	// promptTextRawCopyMinBytes is the smallest container the budget may copy as sent. Smaller
	// ones are always canonicalized.
	promptTextRawCopyMinBytes = 4096
	// mimeLineMin is the shortest non-final line accepted as wrapped base64. Standard MIME
	// lines are 76 characters; shorter newline-delimited text is not a blob.
	mimeLineMin = 64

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
	// Media locates the weighted media URL parts of the chat messages in Key, in key order, when
	// PromptTextConfig.MediaPartWeights weighs any part type. Key is the same either way.
	Media []types.MediaRef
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
	// IgnoredFields are top-level fields dropped even when a prompt, trailing or media list
	// would keep them. The default is empty: a field that is not in those lists is already
	// dropped.
	IgnoredFields []string
	// IgnoredNestedKeys are object keys dropped at every depth. They are markers that do not
	// change the rendered prompt: "cache_control", which clients move from block to block
	// between turns; the reasoning of earlier assistant turns ("reasoning", as vLLM returns
	// it, and the older "reasoning_content"); and text-part metadata ("annotations",
	// "logprobs"). A text part collapses to its text only when every other member is one of
	// these or empty, so a document "id" or "title" stays in the key.
	IgnoredNestedKeys []string
	// JSONStringKeys are object keys whose string value is itself JSON, such as tool-call
	// "arguments". When the string parses as a JSON object or array it is written as that value,
	// canonically, so a client that re-serializes it with other spacing or key order between
	// turns keeps the same key; the engine parses it before rendering the template too. Inside
	// it every member counts as sent: IgnoredNestedKeys, null, "" and [] members are kept, and an
	// object shaped like a text part stays an object, because the template renders the value.
	JSONStringKeys []string
	// MediaPartWeights maps a chat content-part type, such as "image_url", to the share of the
	// prefix-match score one part of that type takes when it is the request's only media. A
	// part of a listed type in messages[].content[] whose URL is not inline data is recorded in
	// PromptText.Media, so the prefix-cache router can match it as one unit. Images, audio
	// and video all default to 0.90. An empty map records nothing.
	MediaPartWeights map[string]float64
	// MediaURL tunes how a recorded part's URL is normalized for its identity (see
	// NormalizeMediaURL).
	MediaURL MediaURLOptions
	// MediaOptionFields are top-level request fields that change how an engine loads or
	// processes media, such as vLLM's "mm_processor_kwargs" and "media_io_kwargs" (a video's
	// frame count). They are not prompt text, so the key leaves them out, but their canonical
	// form is part of a recorded media part's identity: the same URL processed another way
	// is other media to the engine. A part takes only the options of its own modality and those
	// shared by all (see scopeMediaOption).
	MediaOptionFields []string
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
		IgnoredNestedKeys: []string{"cache_control", "reasoning", "reasoning_content", "annotations", "logprobs"},
		JSONStringKeys:    []string{"arguments"},
		MediaPartWeights:  defaultMediaWeights(),
		MediaURL:          MediaURLOptions{SortQuery: true},
		MediaOptionFields: []string{"mm_processor_kwargs", "media_io_kwargs"},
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
	cfg.MediaPartWeights = mediaWeightsFromEnv()
	cfg.MediaURL = mediaURLOptionsFromEnv()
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
	mediaParts  map[string]float64
	mediaURL    MediaURLOptions
	mediaOpts   []string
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
		mediaURL:    cfg.MediaURL,
		mediaOpts:   slices.Clone(cfg.MediaOptionFields),
	}
	for typ, weight := range cfg.MediaPartWeights {
		if weight > 0 && weight < 1 {
			if b.mediaParts == nil {
				b.mediaParts = make(map[string]float64, len(cfg.MediaPartWeights))
			}
			b.mediaParts[typ] = weight
		}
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
//     counts. AIBRIX_PREFIX_CACHE_ROUTING_PROMPT_FIELDS replaces the default list; it does not
//     add to it. Trailing fields are kept anyway, so the default conversation fields stay while
//     system, instructions and instruct are dropped unless the new list names them.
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
//     is a string, becomes that string alone when every other member is empty or in
//     IgnoredNestedKeys. Any other non-empty sibling, such as a document "id" or "title",
//     keeps the object. An array whose elements are all text parts becomes one string joined
//     with "\n". `"content":"A"` and `[{"type":"text","text":"A"}]` render the same in chat,
//     messages and Responses requests. An empty text part renders like "content":"".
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
	var optionBuf [2]objectMember
	mediaOptions := optionBuf[:0]
	eachPair(root.raw, func(key string, value span) {
		if key == "tool_choice" {
			toolChoice = value
		}
		if len(b.mediaParts) > 0 && slices.Contains(b.mediaOpts, key) {
			mediaOptions = append(mediaOptions, objectMember{key: key, value: value})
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
	budget := promptTextScanBudgetPerByte * len(body)
	if budget < promptTextScanBudgetMin {
		budget = promptTextScanBudgetMin
	}
	w := promptWriter{
		b:          b,
		key:        make([]byte, 0, initial),
		plain:      make([]byte, 0, initial),
		scanBudget: budget,
	}
	if len(mediaOptions) > 0 {
		w.mediaOptions = make(map[string]uint64, len(b.mediaParts))
		for typ := range b.mediaParts {
			w.mediaOptions[typ] = b.mediaOptionsDigest(typ, mediaOptions, budget)
		}
	}
	for i := range fields {
		if i > 0 {
			w.key = append(w.key, ',')
		}
		w.key = appendQuoted(w.key, fields[i].key)
		w.key = append(w.key, ':')
		w.inMessages = len(b.mediaParts) > 0 && fields[i].key == "messages"
		w.field(fields[i].value, i == len(fields)-1)
	}
	w.inMessages = false
	media := w.media
	if !validMediaRefs(media, w.key) {
		klog.V(2).InfoS("media parts of the prompt text dropped: their offsets do not fit the key",
			"requestID", requestID, "parts", len(media))
		media = nil
	}
	// The buffers are not written again, so they become the strings without a copy.
	return PromptText{Key: bytesToString(w.key), Plain: bytesToString(w.plain), Media: media}
}

// validMediaRefs reports whether every media ref spans one object of key, in order, without
// overlapping the one before. The writer keeps them so; this guards a future rewind that forgets
// to (see promptWriter.shiftMedia).
func validMediaRefs(refs []types.MediaRef, key []byte) bool {
	prev := 0
	for _, r := range refs {
		if r.Start < prev || r.End <= r.Start || r.End > len(key) || key[r.Start] != '{' || key[r.End-1] != '}' {
			return false
		}
		prev = r.End
	}
	return true
}

// filterToolsByChoice keeps the tools a tool_choice lets the engine render: none for "none"
// or {"type":"none"} (Anthropic), only the named one for a named choice
// ({"type":"function","function":{"name":...}}, {"type":"function","name":...} in the Responses
// API, or {"type":"tool","name":...}). Any other choice keeps every tool.
func filterToolsByChoice(fields []promptField, choice span) []promptField {
	name, drop := selectedTool(choice)
	if !drop {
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

// selectedTool reports whether tool_choice drops tools, and the only tool it keeps. drop is
// false when the choice keeps every tool. name is empty when it keeps none.
func selectedTool(choice span) (name string, drop bool) {
	switch choice.kind {
	case kindString:
		return "", decodeString(choice.raw) == "none"
	case kindObject:
		if typ, ok := objectString(choice, "type"); ok && typ == "none" {
			return "", true
		}
		name, ok := functionName(choice)
		return name, ok
	default:
		return "", false
	}
}

// objectString returns the string stored at key.
func objectString(value span, want string) (string, bool) {
	if value.kind != kindObject {
		return "", false
	}
	var s string
	var ok bool
	eachPair(value.raw, func(key string, member span) {
		if key == want && member.kind == kindString {
			s, ok = decodeString(member.raw), true
		}
	})
	return s, ok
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
	// scanned counts container bytes the writer has re-walked. scanBudget stops a deeply
	// wrapped payload from being scanned once per nesting level.
	scanned    int
	scanBudget int

	// The writer records the weighted media parts of messages[].content[] (see
	// PromptTextConfig.MediaPartWeights). inMessages is set while the top-level "messages"
	// field is written and inContent while a message's "content" member is. capture follows
	// the part being written, and media collects the parts written.
	inMessages bool
	inContent  bool
	capture    *mediaCapture
	media      []types.MediaRef
	// mediaOptions holds, for each weighted part type, the digest of the request's media
	// processing options that apply to it, part of the identity of each such part. It is nil
	// when the request sends none.
	mediaOptions map[string]uint64
}

// The depths the writer gives the chat messages: a message of the top-level "messages" array
// is an object at messageDepth, so its members are written at messageDepth+1 and the parts of
// its content array are objects at mediaPartDepth.
const (
	messageDepth   = 1
	mediaPartDepth = messageDepth + 2
)

// mediaCapture follows a media part while it is written, to find its URL in the key.
type mediaCapture struct {
	// typ is the part type, also the name of the member that holds the URL.
	typ string
	// inURLObject is set while that member is written, when it is an object holding "url".
	inURLObject bool
	// urlStart and urlEnd are the byte range of the URL string value in the key, quotes
	// included. urlStart is -1 until it is written.
	urlStart, urlEnd int
}

// mediaPart reports whether members form a weighted media URL part: a "type" the builder
// weighs and a member of that name holding the URL, as its "url" or as the string itself. A
// part whose media is inline, a data: URI or a base64 blob, is not a URL part.
func (b *PromptTextBuilder) mediaPart(members []objectMember) (typ, rawURL string, weight float64, ok bool) {
	for i := range members {
		if members[i].key == "type" && members[i].value.kind == kindString {
			typ = decodeString(members[i].value.raw)
		}
	}
	if weight, ok = b.mediaParts[typ]; !ok {
		return "", "", 0, false
	}
	for i := range members {
		if members[i].key != typ {
			continue
		}
		switch members[i].value.kind {
		case kindString:
			rawURL = decodeString(members[i].value.raw)
		case kindObject:
			rawURL, _ = objectString(members[i].value, "url")
		}
	}
	// URI schemes are case-insensitive, so DATA: is inline media too.
	if rawURL == "" || (len(rawURL) >= len("data:") && strings.EqualFold(rawURL[:len("data:")], "data:")) || isBlob(rawURL) {
		return "", "", 0, false
	}
	return typ, rawURL, weight, true
}

// mediaID hashes a media part written at key[start:end]: its type, its normalized URL, the
// rest of the part as written, so a sibling such as "detail" keeps parts apart, and the
// request's media processing options for its type (see mediaOptionsDigest).
func (w *promptWriter) mediaID(typ, rawURL string, start, end int, c *mediaCapture) uint64 {
	d := xxhash.New()
	sep := []byte{0}
	_, _ = d.WriteString(typ)
	_, _ = d.Write(sep)
	_, _ = d.WriteString(NormalizeMediaURL(rawURL, w.b.mediaURL))
	_, _ = d.Write(sep)
	_, _ = d.Write(w.key[start:c.urlStart])
	_, _ = d.Write(sep)
	_, _ = d.Write(w.key[c.urlEnd:end])
	_, _ = d.Write(sep)
	var opts [8]byte
	binary.LittleEndian.PutUint64(opts[:], w.mediaOptions[typ])
	_, _ = d.Write(opts[:])
	return d.Sum64()
}

// mediaOptionNames are the names the media processing options use for the modality of a part
// type: its member of "media_io_kwargs" and its member of "mm_processor_kwargs".
var mediaOptionNames = map[string][]string{
	"image_url": {"image", "images_kwargs"},
	"audio_url": {"audio", "audio_kwargs"},
	"video_url": {"video", "videos_kwargs"},
}

// scopeMediaOption returns option without the members named for a modality other than that of
// part type typ, as vLLM does when it hashes a media item, so sampling a video another way
// leaves an image's identity alone. Every other member applies to all modalities and is kept.
// A type that is not in mediaOptionNames keeps the whole option.
func scopeMediaOption(typ string, option span) span {
	if option.kind != kindObject || mediaOptionNames[typ] == nil {
		return option
	}
	kept := []byte{'{'}
	eachPair(option.raw, func(key string, value span) {
		for other, names := range mediaOptionNames {
			if other != typ && slices.Contains(names, key) {
				return
			}
		}
		if len(kept) > 1 {
			kept = append(kept, ',')
		}
		kept = append(append(appendQuoted(kept, key), ':'), value.raw...)
	})
	return span{kind: kindObject, raw: append(kept, '}')}
}

// mediaOptionsDigest hashes the media processing options of a request (MediaOptionFields) that
// apply to part type typ, in canonical form, with object keys sorted, so the same options sent
// in another key order or spacing give one digest. Every member counts, null, "" and []
// included: to an engine "image_mode": null is not an omitted image_mode. An option that is
// null, or {} or [] once scoped, counts as absent; 0 means none.
func (b *PromptTextBuilder) mediaOptionsDigest(typ string, options []objectMember, budget int) uint64 {
	d := xxhash.New()
	present := false
	for _, name := range b.mediaOpts {
		for _, opt := range options {
			if opt.key != name || opt.value.kind == kindNull {
				continue
			}
			value := scopeMediaOption(typ, opt.value)
			if (value.kind == kindObject || value.kind == kindArray) && isEmptyContainer(value.raw) {
				continue
			}
			// verbatim keeps every member, as inside a parsed JSON string.
			sw := promptWriter{b: b, scanBudget: budget, verbatim: 1}
			sw.value(value, 0)
			_, _ = d.WriteString(name)
			_, _ = d.Write([]byte{0})
			_, _ = d.Write(sw.key)
			_, _ = d.Write([]byte{0})
			present = true
		}
	}
	if !present {
		return 0
	}
	return d.Sum64()
}

// shiftMedia moves the media refs from index from on by delta bytes, after the writer moved
// the key bytes they point at.
func (w *promptWriter) shiftMedia(from, delta int) {
	for i := from; i < len(w.media); i++ {
		w.media[i].Start += delta
		w.media[i].End += delta
	}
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
// except inside a parsed JSON string, where every member counts. text is set when the object
// collapsed to a text part, so an array can join several of them without walking each one twice.
func (w *promptWriter) object(raw []byte, depth int) (text string, collapsed bool) {
	if w.copyRaw(raw) {
		return "", false
	}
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
		if part, ok := textPartOfMembers(members); ok {
			w.str(part)
			return part, true
		}
		members = slices.DeleteFunc(members, isEmptyMember)
	}
	var capture *mediaCapture
	var typ, rawURL string
	var weight float64
	if w.inContent && depth == mediaPartDepth && !verbatim {
		var ok bool
		if typ, rawURL, weight, ok = w.b.mediaPart(members); ok {
			capture = &mediaCapture{typ: typ, urlStart: -1}
			w.capture = capture
		}
	}
	slices.SortStableFunc(members, func(a, c objectMember) int { return strings.Compare(a.key, c.key) })
	start := len(w.key)
	w.key = append(w.key, '{')
	first := true
	for i := range members {
		w.writeMember(members[i], depth+1, &first, verbatim)
	}
	w.key = append(w.key, '}')
	if capture != nil {
		w.capture = nil
		if capture.urlStart >= 0 {
			w.media = append(w.media, types.MediaRef{
				Start:  start,
				End:    len(w.key),
				ID:     w.mediaID(typ, rawURL, start, len(w.key), capture),
				Weight: weight,
			})
		}
	}
	return "", false
}

// copyRaw reports whether raw was written unchanged. A large container past the scan budget is
// copied as sent, so a deeply wrapped payload is not scanned once per level. Its plain text is
// left out; ordinary requests stay under the budget and are canonicalized.
func (w *promptWriter) copyRaw(raw []byte) bool {
	n := len(raw)
	if n < promptTextRawCopyMinBytes {
		w.scanned += n
		return false
	}
	if w.scanned+n > w.scanBudget {
		w.key = append(w.key, raw...)
		return true
	}
	w.scanned += n
	return false
}

func isEmptyMember(m objectMember) bool {
	switch m.value.kind {
	case kindString:
		return len(m.value.raw) == 2 // ""
	case kindArray:
		return isEmptyContainer(m.value.raw)
	default:
		return false
	}
}

// writeMember writes one object member. A value that canonicalizes to "" is omitted, so an
// empty text part matches a missing or empty content field. Inside a parsed JSON string every
// member is kept.
func (w *promptWriter) writeMember(m objectMember, depth int, first *bool, verbatim bool) {
	markK, markP := len(w.key), len(w.plain)
	if !*first {
		w.key = append(w.key, ',')
	}
	w.key = appendQuoted(w.key, m.key)
	w.key = append(w.key, ':')
	valStart := len(w.key)
	if _, isJSON := w.b.jsonKeys[m.key]; isJSON && !verbatim {
		if parsed, ok := parsedJSONString(m.value); ok {
			w.verbatim++
			w.value(parsed, depth)
			w.verbatim--
			if w.omitEmptyValue(markK, markP, valStart, verbatim) {
				return
			}
			*first = false
			return
		}
	}
	switch c := w.capture; {
	case c != nil && depth == mediaPartDepth+1 && m.key == c.typ:
		// The member holding the URL: the URL string itself, or an object with "url".
		c.inURLObject = m.value.kind == kindObject
		w.value(m.value, depth)
		if !c.inURLObject && c.urlStart < 0 {
			c.urlStart, c.urlEnd = valStart, len(w.key)
		}
		c.inURLObject = false
	case c != nil && c.inURLObject && depth == mediaPartDepth+2 && m.key == "url":
		w.value(m.value, depth)
		if c.urlStart < 0 {
			c.urlStart, c.urlEnd = valStart, len(w.key)
		}
	case w.inMessages && !verbatim && depth == messageDepth+1 && m.key == "content":
		w.inContent = true
		w.value(m.value, depth)
		w.inContent = false
	default:
		w.value(m.value, depth)
	}
	if w.omitEmptyValue(markK, markP, valStart, verbatim) {
		return
	}
	*first = false
}

// omitEmptyValue drops a member whose canonical value is "". It returns whether it did.
func (w *promptWriter) omitEmptyValue(markK, markP, valStart int, verbatim bool) bool {
	if verbatim || valStart > len(w.key)-2 || w.key[valStart] != '"' || w.key[valStart+1] != '"' || valStart+2 != len(w.key) {
		return false
	}
	w.key = w.key[:markK]
	w.plain = w.plain[:markP]
	return true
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

// array writes an array. While every element seen is a text part their texts are held back; if
// the array ends that way it is one string joined with "\n". At the first other element the
// held texts are written as strings, which is what a text part renders as inside a mixed array,
// and the rest follow. Inside a parsed JSON string nothing is collapsed: an array of text-shaped
// objects keeps every sibling. Each object is walked once, in object.
func (w *promptWriter) array(raw []byte, depth int) {
	if w.copyRaw(raw) {
		return
	}
	var textBuf [4]string
	texts := textBuf[:0]
	opened := false
	verbatim := w.verbatim > 0
	eachElem(raw, func(elem span) {
		if !opened && !verbatim && elem.kind == kindObject {
			w.holdOrOpenObject(elem, depth, &texts, &opened)
			return
		}
		if !opened {
			w.key = append(w.key, '[')
			opened = true
			if len(texts) > 0 {
				w.writeHeldTexts(texts)
				w.key = append(w.key, ',')
				texts = nil
			}
		} else {
			w.key = append(w.key, ',')
		}
		w.value(elem, depth+1)
	})
	if opened {
		w.key = append(w.key, ']')
		return
	}
	switch len(texts) {
	case 0:
		w.key = append(w.key, "[]"...)
	case 1:
		w.str(texts[0])
	default:
		w.str(strings.Join(texts, "\n"))
	}
}

// holdOrOpenObject writes an array element that may be a text part. A text part is held so the
// array can still collapse; anything else opens the array in front of it.
func (w *promptWriter) holdOrOpenObject(elem span, depth int, texts *[]string, opened *bool) {
	if len(*texts) == 0 {
		w.key = append(w.key, '[')
		markK, markP := len(w.key), len(w.plain)
		text, collapsed := w.object(elem.raw, depth+1)
		if !collapsed {
			*opened = true
			return
		}
		*texts = append(*texts, text)
		w.key = w.key[:markK-1]
		w.plain = w.plain[:markP]
		return
	}
	markK, markP, markM := len(w.key), len(w.plain), len(w.media)
	text, collapsed := w.object(elem.raw, depth+1)
	if collapsed {
		*texts = append(*texts, text)
		w.key = w.key[:markK]
		w.plain = w.plain[:markP]
		return
	}
	obj := append([]byte(nil), w.key[markK:]...)
	objPlain := append([]byte(nil), w.plain[markP:]...)
	w.key = w.key[:markK]
	w.plain = w.plain[:markP]
	w.key = append(w.key, '[')
	w.writeHeldTexts(*texts)
	w.key = append(w.key, ',')
	// The object moves behind the held texts, and the media parts recorded in it move along.
	w.shiftMedia(markM, len(w.key)-markK)
	w.key = append(w.key, obj...)
	// The object's plain text was written while the held parts were rewound. Written
	// against an empty buffer, it has no leading newline, so put one back once the held
	// text is in front of it. Written against text already there, it already starts with one.
	if markP == 0 && len(w.plain) > 0 && len(objPlain) > 0 {
		w.plain = append(w.plain, '\n')
	}
	w.plain = append(w.plain, objPlain...)
	*texts = nil
	*opened = true
}

func (w *promptWriter) writeHeldTexts(texts []string) {
	for i, text := range texts {
		if i > 0 {
			w.key = append(w.key, ',')
		}
		w.str(text)
	}
}

// textPartOfMembers returns the text of an object whose members are already collected, when it
// is a text part with no other non-empty sibling. Ignored and empty members were not all
// removed yet: empty siblings are skipped here, and anything else keeps the object.
func textPartOfMembers(members []objectMember) (string, bool) {
	var text string
	var textType, hasText bool
	for i := range members {
		m := members[i]
		if m.key != "type" && m.key != "text" && isEmptyMember(m) {
			continue
		}
		switch m.key {
		case "type":
			if !isTextType(m.value) {
				return "", false
			}
			textType = true
		case "text":
			if m.value.kind != kindString {
				return "", false
			}
			text, hasText = decodeString(m.value.raw), true
		default:
			return "", false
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
// first base64BlobScanBytes are only base64 characters (newlines allowed at MIME line width)
// that mix upper case, lower case and digits, as encoded binary does. Ordinary text, however
// long, is not, and neither are long runs of one kind of character such as a DNA sequence or
// a hex dump.
func isBlob(s string) bool {
	if isDataURI(s) {
		return true
	}
	return isBase64Blob(s)
}

// isDataURI reports whether s is a data: URI rather than text that happens to start with
// "data:". The header has to be a media type (data:;base64, and data:, included). A payload
// whose head is whitespace-separated prose is text, as is an SSE line such as data:{...}.
func isDataURI(s string) bool {
	n := len(s)
	if n < dataURIMinBytes || !strings.HasPrefix(s, "data:") {
		return false
	}
	head := s[:min(n, dataURIMaxHeaderBytes)]
	comma := strings.IndexByte(head, ',')
	if comma < len("data:") {
		return false
	}
	if !validDataHeader(s[len("data:"):comma]) {
		return false
	}
	return !payloadIsProse(s[comma+1:])
}

// validDataHeader reports whether header (the bytes between "data:" and the comma) is a media
// type. An empty header is data:,. JSON punctuation is rejected so a log line is not a blob.
func validDataHeader(header string) bool {
	for i := 0; i < len(header); i++ {
		c := header[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '/' || c == ';' || c == '=' || c == '+' || c == '-' || c == '.' || c == '_':
		default:
			return false
		}
	}
	return true
}

// payloadIsProse reports whether the start of a data: payload is words separated by whitespace.
// Space and tab are always a word break. A carriage return or line feed is one only when the
// line it ends is shorter than mimeLineMin, so RFC 2045 wrapping inside a data URI stays a
// blob while a payload of short lines stays text.
func payloadIsProse(payload string) bool {
	head := payload
	if len(head) > dataURIMaxHeaderBytes {
		head = head[:dataURIMaxHeaderBytes]
	}
	lineLen := 0
	seenToken := false
	for i := 0; i < len(head); i++ {
		c := head[i]
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			seenToken = true
			lineLen++
			continue
		}
		next := i + 1
		if c == '\r' || c == '\n' {
			if c == '\r' && next < len(head) && head[next] == '\n' {
				next++
			}
			// A long line's break is MIME wrapping, and a leading break is not a word yet.
			if lineLen >= mimeLineMin || !seenToken {
				lineLen = 0
				i = next - 1
				continue
			}
			i = next - 1
		}
		if !seenToken {
			continue
		}
		for j := i + 1; j < len(head); j++ {
			d := head[j]
			if d != ' ' && d != '\t' && d != '\r' && d != '\n' {
				return true
			}
		}
	}
	return false
}

// isBase64Blob reports whether s is a long base64 string, including RFC 2045 line wrapping.
// A newline is a wrap only when the line it ends is at least mimeLineMin characters, so a
// newline-delimited list of short ids is text. The final line may be shorter.
func isBase64Blob(s string) bool {
	n := len(s)
	if n < base64BlobMinBytes {
		return false
	}
	var lower, upper, digit bool
	lineLen := 0
	limit := min(n, base64BlobScanBytes)
scan:
	for i := 0; i < limit; i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
			lower = true
			lineLen++
		case c >= 'A' && c <= 'Z':
			upper = true
			lineLen++
		case c >= '0' && c <= '9':
			digit = true
			lineLen++
		case c == '+' || c == '/' || c == '=' || c == '-' || c == '_':
			lineLen++
		case c == '\r' || c == '\n':
			next := i + 1
			if c == '\r' && next < n && s[next] == '\n' {
				next++
			}
			if lineLen >= mimeLineMin {
				lineLen = 0
				i = next - 1
				continue
			}
			if onlyLineBreaks(s[next:]) {
				break scan
			}
			return false
		default:
			return false
		}
	}
	return lower && upper && digit
}

func onlyLineBreaks(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '\n' && s[i] != '\r' {
			return false
		}
	}
	return true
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
