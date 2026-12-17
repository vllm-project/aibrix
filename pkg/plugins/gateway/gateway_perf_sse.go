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

package gateway

import "bytes"

var (
	sseDataPrefix        = []byte("data:")
	sseDoneSentinel      = []byte("[DONE]")
	jsonKeyChoices       = []byte("choices")
	jsonKeyDelta         = []byte("delta")
	jsonKeyContent       = []byte("content")
	jsonKeyReasoningCont = []byte("reasoning_content")
	jsonKeyReasoning     = []byte("reasoning")
	jsonKeyRefusal       = []byte("refusal")
	jsonKeyToolCalls     = []byte("tool_calls")
	jsonKeyFunctionCall  = []byte("function_call")
	jsonKeyText          = []byte("text")
	jsonKeyType          = []byte("type")
	jsonKeyThinking      = []byte("thinking")
	jsonKeyPartialJSON   = []byte("partial_json")

	respEventOutputTextDelta            = []byte("response.output_text.delta")
	respEventRefusalDelta               = []byte("response.refusal.delta")
	respEventFunctionCallArgumentsDelta = []byte("response.function_call_arguments.delta")
	respEventCustomToolCallInputDelta   = []byte("response.custom_tool_call_input.delta")
	respEventMCPCallArgumentsDelta      = []byte("response.mcp_call_arguments.delta")
	respEventReasoningPrefix            = []byte("response.reasoning")
	respEventDeltaSuffix                = []byte(".delta")

	anthropicEventContentBlockDelta = []byte("content_block_delta")
	anthropicDeltaText              = []byte("text_delta")
	anthropicDeltaThinking          = []byte("thinking_delta")
	anthropicDeltaInputJSON         = []byte("input_json_delta")
)

// scanSSEChunkOutput inspects an SSE response body chunk with zero heap
// allocations across all four generative endpoints (/v1/chat/completions,
// /v1/completions, /v1/responses, /v1/messages).
//
// It returns:
//   - hasGenerated: true when at least one SSE event in chunk carries generated
//     model output (visible text, reasoning/thinking tokens, or tool-call deltas),
//     ignoring metadata-only frames (role-only deltas, empty choices, usage-only
//     chunks, [DONE], response.created/in_progress/completed, message_start/ping).
//   - hasVisible: true when at least one SSE event carries user-visible output
//     text (delta.content, choices[].text, response.output_text.delta, or
//     Anthropic text_delta).
func scanSSEChunkOutput(reqPath string, chunk []byte) (hasGenerated, hasVisible bool) {
	if len(chunk) == 0 {
		return false, false
	}
	endpoint := stripQuery(reqPath)
	switch endpoint {
	case PathChatCompletions, PathCompletions, PathResponses, PathMessages:
	default:
		return false, false
	}

	rem := chunk
	for len(rem) > 0 {
		var line []byte
		if nl := bytes.IndexByte(rem, '\n'); nl >= 0 {
			line = rem[:nl]
			rem = rem[nl+1:]
		} else {
			line = rem
			rem = nil
		}
		gen, vis := scanSSELineForEndpoint(endpoint, line)
		if gen {
			hasGenerated = true
		}
		if vis {
			hasVisible = true
		}
		if hasGenerated && hasVisible {
			return true, true
		}
	}
	return hasGenerated, hasVisible
}

func scanSSELineForEndpoint(endpoint string, line []byte) (hasGenerated, hasVisible bool) {
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	if !bytes.HasPrefix(line, sseDataPrefix) {
		return false, false
	}
	payload := trimLeadingSpace(line[len(sseDataPrefix):])
	if len(payload) == 0 || payload[0] != '{' || bytes.Equal(payload, sseDoneSentinel) {
		return false, false
	}
	switch endpoint {
	case PathChatCompletions:
		return scanChatCompletionsJSON(payload)
	case PathCompletions:
		return scanCompletionsJSON(payload)
	case PathResponses:
		return scanResponsesJSON(payload)
	case PathMessages:
		return scanMessagesJSON(payload)
	default:
		return false, false
	}
}

// scanPerfStreamingChunk scans an ext_proc ResponseBody chunk with per-stream
// SSE line reassembly for chunks split mid-line across callbacks:
//   - Fast path (no carried partial line and chunk ends on '\n' or EOF):
//     scans chunk directly with zero copies and zero heap allocations.
//   - Split line: reassembles carried bytes in perf.sseLineBuf (capped at
//     maxStreamBufferSize) so splits before the output field or inside "data:"
//     are never dropped, while a carried partial line that already contains
//     output text counts immediately at that chunk's arrival (tracked via
//     perf.ssePartialHasGen/Vis so completing the same line later does not
//     re-trigger or shift timestamps).
func scanPerfStreamingChunk(perf *perfState, reqPath string, chunk []byte, endOfStream bool) (hasGen, hasVis bool) {
	endpoint := stripQuery(reqPath)
	switch endpoint {
	case PathChatCompletions, PathCompletions, PathResponses, PathMessages:
	default:
		return false, false
	}

	if len(chunk) == 0 {
		if endOfStream {
			hasGen, hasVis = flushCarriedSSELineOnEOF(perf, endpoint)
		}
		return hasGen, hasVis
	}

	// Fast path: 99.9% of SSE chunks arrive newline-terminated with no carryover.
	if len(perf.sseLineBuf) == 0 && !perf.sseLineOverflow && (endOfStream || chunk[len(chunk)-1] == '\n') {
		return scanSSEChunkOutput(endpoint, chunk)
	}

	rem, g, v, consumedAll := advanceCarriedSSELine(perf, endpoint, chunk, endOfStream)
	hasGen, hasVis = g, v
	if consumedAll || len(rem) == 0 {
		return hasGen, hasVis
	}

	if endOfStream || rem[len(rem)-1] == '\n' {
		g, v := scanSSEChunkOutput(endpoint, rem)
		return hasGen || g, hasVis || v
	}

	if lastNL := bytes.LastIndexByte(rem, '\n'); lastNL >= 0 {
		g, v := scanSSEChunkOutput(endpoint, rem[:lastNL+1])
		hasGen = hasGen || g
		hasVis = hasVis || v
		rem = rem[lastNL+1:]
	}

	if len(rem) > maxStreamBufferSize {
		perf.resetSSELineState()
		perf.sseLineOverflow = true
		return hasGen, hasVis
	}

	// Scan the carried partial line now so a split after output text already
	// arrived is timestamped at this chunk's arrival.
	g, v = scanSSELineForEndpoint(endpoint, rem)
	perf.sseLineBuf = append(perf.sseLineBuf[:0], rem...)
	perf.ssePartialHasGen = g
	perf.ssePartialHasVis = v
	return hasGen || g, hasVis || v
}

func flushCarriedSSELineOnEOF(perf *perfState, endpoint string) (hasGen, hasVis bool) {
	if len(perf.sseLineBuf) > 0 && (!perf.ssePartialHasGen || !perf.ssePartialHasVis) {
		g, v := scanSSELineForEndpoint(endpoint, perf.sseLineBuf)
		hasVis = v && !perf.ssePartialHasVis
		hasGen = (g && !perf.ssePartialHasGen) || hasVis
	}
	perf.resetSSELineState()
	return hasGen, hasVis
}

func advanceCarriedSSELine(perf *perfState, endpoint string, chunk []byte, endOfStream bool) (rem []byte, hasGen, hasVis, consumedAll bool) {
	if perf.sseLineOverflow {
		nl := bytes.IndexByte(chunk, '\n')
		if nl < 0 {
			if endOfStream {
				perf.resetSSELineState()
			}
			return nil, false, false, true
		}
		perf.resetSSELineState()
		return chunk[nl+1:], false, false, false
	}
	if len(perf.sseLineBuf) == 0 {
		return chunk, false, false, false
	}

	nl := bytes.IndexByte(chunk, '\n')
	var piece []byte
	lineComplete := endOfStream
	if nl >= 0 {
		piece = chunk[:nl]
		rem = chunk[nl+1:]
		lineComplete = true
	} else {
		piece = chunk
	}

	if len(perf.sseLineBuf)+len(piece) > maxStreamBufferSize {
		perf.resetSSELineState()
		if !lineComplete {
			perf.sseLineOverflow = true
			return nil, false, false, true
		}
		return rem, false, false, false
	}

	perf.sseLineBuf = append(perf.sseLineBuf, piece...)
	if !perf.ssePartialHasGen || !perf.ssePartialHasVis {
		g, v := scanSSELineForEndpoint(endpoint, perf.sseLineBuf)
		if v && !perf.ssePartialHasVis {
			hasVis = true
			perf.ssePartialHasVis = true
			// Preserve the visible => generated invariant so a split line that
			// carried reasoning in an earlier chunk and visible content in this
			// chunk also advances lastGeneratedOutputTime.
			hasGen = true
			perf.ssePartialHasGen = true
		} else if g && !perf.ssePartialHasGen {
			hasGen = true
			perf.ssePartialHasGen = true
		}
	}
	if lineComplete {
		perf.sseLineBuf = perf.sseLineBuf[:0]
		perf.ssePartialHasGen = false
		perf.ssePartialHasVis = false
		return rem, hasGen, hasVis, false
	}
	return nil, hasGen, hasVis, true
}

func stripQuery(path string) string {
	for i := 0; i < len(path); i++ {
		if path[i] == '?' {
			return path[:i]
		}
	}
	return path
}

func trimLeadingSpace(b []byte) []byte {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
		i++
	}
	return b[i:]
}

func skipJSONWS(b []byte, pos int) int {
	for pos < len(b) {
		switch b[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
		default:
			return pos
		}
	}
	return pos
}

// readJSONString parses a JSON string starting at b[pos] == '"'. It returns
// the raw unquoted inner slice (no escape decoding), the index immediately
// after the closing '"', and true if a closing quote was found.
func readJSONString(b []byte, pos int) (raw []byte, next int, ok bool) {
	if pos >= len(b) || b[pos] != '"' {
		return nil, pos, false
	}
	start := pos + 1
	i := start
	for i < len(b) {
		c := b[i]
		if c == '\\' {
			i += 2
			continue
		}
		if c == '"' {
			return b[start:i], i + 1, true
		}
		i++
	}
	return nil, len(b), false
}

// isNonEmptyJSONString reports whether b[pos:] starts with a non-empty JSON
// string (even if truncated after its first content byte by a TCP frame split).
func isNonEmptyJSONString(b []byte, pos int) bool {
	if pos+1 >= len(b) || b[pos] != '"' {
		return false
	}
	return b[pos+1] != '"'
}

// isNonEmptyJSONArray reports whether b[pos:] starts with a non-empty JSON
// array (ignoring whitespace between '[' and the first element).
func isNonEmptyJSONArray(b []byte, pos int) bool {
	if pos >= len(b) || b[pos] != '[' {
		return false
	}
	inner := skipJSONWS(b, pos+1)
	return inner < len(b) && b[inner] != ']'
}

// isNonEmptyJSONObject reports whether b[pos:] starts with a non-empty JSON
// object (ignoring whitespace between '{' and the first field).
func isNonEmptyJSONObject(b []byte, pos int) bool {
	if pos >= len(b) || b[pos] != '{' {
		return false
	}
	inner := skipJSONWS(b, pos+1)
	return inner < len(b) && b[inner] != '}'
}

// skipJSONValue advances past one JSON value starting at b[pos], returning the
// index immediately after the value (or len(b) on truncation/malformed input).
func skipJSONValue(b []byte, pos int) int {
	pos = skipJSONWS(b, pos)
	if pos >= len(b) {
		return len(b)
	}
	switch b[pos] {
	case '"':
		_, next, ok := readJSONString(b, pos)
		if !ok {
			return len(b)
		}
		return next
	case '{', '[':
		depth := 0
		inString := false
		for i := pos; i < len(b); i++ {
			c := b[i]
			if inString {
				if c == '\\' {
					i++
					continue
				}
				if c == '"' {
					inString = false
				}
				continue
			}
			switch c {
			case '"':
				inString = true
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
		}
		return len(b)
	default:
		// number, true, false, null
		i := pos
		for i < len(b) {
			switch b[i] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				return i
			}
			i++
		}
		return len(b)
	}
}

// nextJSONObjectField reads the next ("key": value) position inside a JSON
// object. pos should point just after '{' (for the first field) or right after
// the previous value. Returns valPos pointing to the first byte of the field's
// value and ok=true, or ok=false at '}' / end of slice.
func nextJSONObjectField(b []byte, pos int) (key []byte, valPos int, ok bool) {
	pos = skipJSONWS(b, pos)
	if pos >= len(b) || b[pos] == '}' {
		return nil, pos, false
	}
	if b[pos] == ',' {
		pos = skipJSONWS(b, pos+1)
	}
	if pos >= len(b) || b[pos] != '"' {
		return nil, pos, false
	}
	key, afterKey, ok := readJSONString(b, pos)
	if !ok {
		return nil, len(b), false
	}
	colon := skipJSONWS(b, afterKey)
	if colon >= len(b) || b[colon] != ':' {
		return nil, len(b), false
	}
	valPos = skipJSONWS(b, colon+1)
	if valPos >= len(b) {
		return nil, len(b), false
	}
	return key, valPos, true
}

func scanChatCompletionsJSON(b []byte) (hasGenerated, hasVisible bool) {
	pos := skipJSONWS(b, 0)
	if pos >= len(b) || b[pos] != '{' {
		return false, false
	}
	pos++
	for pos < len(b) {
		key, valPos, ok := nextJSONObjectField(b, pos)
		if !ok {
			return hasGenerated, hasVisible
		}
		if bytes.Equal(key, jsonKeyChoices) && b[valPos] == '[' {
			g, v := scanChatChoicesArray(b, valPos)
			if g {
				hasGenerated = true
			}
			if v {
				hasVisible = true
			}
			if hasGenerated && hasVisible {
				return true, true
			}
		}
		pos = skipJSONValue(b, valPos)
	}
	return hasGenerated, hasVisible
}

func scanChatChoicesArray(b []byte, arrPos int) (hasGenerated, hasVisible bool) {
	pos := skipJSONWS(b, arrPos+1)
	for pos < len(b) && b[pos] != ']' {
		if b[pos] == ',' {
			pos = skipJSONWS(b, pos+1)
			continue
		}
		if b[pos] == '{' {
			g, v := scanChatChoiceObject(b, pos)
			if g {
				hasGenerated = true
			}
			if v {
				hasVisible = true
			}
			if hasGenerated && hasVisible {
				return true, true
			}
		}
		next := skipJSONValue(b, pos)
		if next <= pos {
			return hasGenerated, hasVisible
		}
		pos = skipJSONWS(b, next)
	}
	return hasGenerated, hasVisible
}

func scanChatChoiceObject(b []byte, objPos int) (hasGenerated, hasVisible bool) {
	pos := objPos + 1
	for pos < len(b) {
		key, valPos, ok := nextJSONObjectField(b, pos)
		if !ok {
			return hasGenerated, hasVisible
		}
		if bytes.Equal(key, jsonKeyDelta) && b[valPos] == '{' {
			return scanChatDeltaObject(b, valPos)
		}
		pos = skipJSONValue(b, valPos)
	}
	return false, false
}

func scanChatDeltaObject(b []byte, objPos int) (hasGenerated, hasVisible bool) {
	pos := objPos + 1
	for pos < len(b) {
		key, valPos, ok := nextJSONObjectField(b, pos)
		if !ok {
			return hasGenerated, hasVisible
		}
		switch {
		case bytes.Equal(key, jsonKeyContent), bytes.Equal(key, jsonKeyRefusal):
			if isNonEmptyJSONString(b, valPos) {
				return true, true
			}
		case bytes.Equal(key, jsonKeyReasoningCont), bytes.Equal(key, jsonKeyReasoning):
			if isNonEmptyJSONString(b, valPos) {
				hasGenerated = true
			}
		case bytes.Equal(key, jsonKeyToolCalls):
			if isNonEmptyJSONArray(b, valPos) {
				hasGenerated = true
			}
		case bytes.Equal(key, jsonKeyFunctionCall):
			if isNonEmptyJSONObject(b, valPos) {
				hasGenerated = true
			}
		}
		pos = skipJSONValue(b, valPos)
	}
	return hasGenerated, hasVisible
}

func scanCompletionsJSON(b []byte) (hasGenerated, hasVisible bool) {
	pos := skipJSONWS(b, 0)
	if pos >= len(b) || b[pos] != '{' {
		return false, false
	}
	pos++
	for pos < len(b) {
		key, valPos, ok := nextJSONObjectField(b, pos)
		if !ok {
			return false, false
		}
		if bytes.Equal(key, jsonKeyChoices) && b[valPos] == '[' {
			if scanCompletionsChoicesArray(b, valPos) {
				return true, true
			}
		}
		pos = skipJSONValue(b, valPos)
	}
	return false, false
}

func scanCompletionsChoicesArray(b []byte, arrPos int) bool {
	pos := skipJSONWS(b, arrPos+1)
	for pos < len(b) && b[pos] != ']' {
		if b[pos] == ',' {
			pos = skipJSONWS(b, pos+1)
			continue
		}
		if b[pos] == '{' {
			inner := pos + 1
			for inner < len(b) {
				key, valPos, ok := nextJSONObjectField(b, inner)
				if !ok {
					break
				}
				if bytes.Equal(key, jsonKeyText) && isNonEmptyJSONString(b, valPos) {
					return true
				}
				inner = skipJSONValue(b, valPos)
			}
		}
		next := skipJSONValue(b, pos)
		if next <= pos {
			return false
		}
		pos = skipJSONWS(b, next)
	}
	return false
}

func scanResponsesJSON(b []byte) (hasGenerated, hasVisible bool) {
	pos := skipJSONWS(b, 0)
	if pos >= len(b) || b[pos] != '{' {
		return false, false
	}
	pos++
	var eventType []byte
	var hasDeltaField bool
	var deltaNonEmpty bool
	for pos < len(b) {
		key, valPos, ok := nextJSONObjectField(b, pos)
		if !ok {
			break
		}
		switch {
		case bytes.Equal(key, jsonKeyType):
			if s, next, ok := readJSONString(b, valPos); ok {
				eventType = s
				pos = next
				continue
			}
		case bytes.Equal(key, jsonKeyDelta):
			hasDeltaField = true
			deltaNonEmpty = isNonEmptyJSONString(b, valPos)
		}
		pos = skipJSONValue(b, valPos)
	}
	if len(eventType) == 0 {
		return false, false
	}
	if !hasDeltaField || !deltaNonEmpty {
		return false, false
	}
	switch {
	case bytes.Equal(eventType, respEventOutputTextDelta), bytes.Equal(eventType, respEventRefusalDelta):
		return true, true
	case bytes.Equal(eventType, respEventFunctionCallArgumentsDelta),
		bytes.Equal(eventType, respEventCustomToolCallInputDelta),
		bytes.Equal(eventType, respEventMCPCallArgumentsDelta),
		bytes.HasPrefix(eventType, respEventReasoningPrefix) && bytes.HasSuffix(eventType, respEventDeltaSuffix):
		return true, false
	default:
		return false, false
	}
}

func scanMessagesJSON(b []byte) (hasGenerated, hasVisible bool) {
	pos := skipJSONWS(b, 0)
	if pos >= len(b) || b[pos] != '{' {
		return false, false
	}
	pos++
	var isContentBlockDelta bool
	var deltaObjPos = -1
	for pos < len(b) {
		key, valPos, ok := nextJSONObjectField(b, pos)
		if !ok {
			break
		}
		switch {
		case bytes.Equal(key, jsonKeyType):
			if s, next, ok := readJSONString(b, valPos); ok {
				isContentBlockDelta = bytes.Equal(s, anthropicEventContentBlockDelta)
				pos = next
				continue
			}
		case bytes.Equal(key, jsonKeyDelta):
			if b[valPos] == '{' {
				deltaObjPos = valPos
			}
		}
		pos = skipJSONValue(b, valPos)
	}
	if !isContentBlockDelta || deltaObjPos < 0 {
		return false, false
	}
	var deltaType []byte
	var textNonEmpty, thinkingNonEmpty, partialJSONNonEmpty bool
	inner := deltaObjPos + 1
	for inner < len(b) {
		key, valPos, ok := nextJSONObjectField(b, inner)
		if !ok {
			break
		}
		switch {
		case bytes.Equal(key, jsonKeyType):
			if s, next, ok := readJSONString(b, valPos); ok {
				deltaType = s
				inner = next
				continue
			}
		case bytes.Equal(key, jsonKeyText):
			textNonEmpty = isNonEmptyJSONString(b, valPos)
		case bytes.Equal(key, jsonKeyThinking):
			thinkingNonEmpty = isNonEmptyJSONString(b, valPos)
		case bytes.Equal(key, jsonKeyPartialJSON):
			partialJSONNonEmpty = isNonEmptyJSONString(b, valPos)
		}
		inner = skipJSONValue(b, valPos)
	}
	switch {
	case bytes.Equal(deltaType, anthropicDeltaText) && textNonEmpty:
		return true, true
	case bytes.Equal(deltaType, anthropicDeltaThinking) && thinkingNonEmpty:
		return true, false
	case bytes.Equal(deltaType, anthropicDeltaInputJSON) && partialJSONNonEmpty:
		return true, false
	default:
		return false, false
	}
}
