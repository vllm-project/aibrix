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
	"bytes"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

// A small JSON scanner for the prompt text. It works on spans of the request body and
// allocates nothing for structure: the prompt text needs each value once, in order, so
// building a tree of the body (as a generic decoder does) would only feed the garbage
// collector.
//
// It checks the structure of the document but skips over the inside of strings with
// bytes.IndexByte, so a large string (a long prompt, a base64 image) costs little each time an
// enclosing value is walked. It therefore accepts a few strings that strict JSON rejects, such
// as one with a raw control character or an unknown escape; every valid document is read
// exactly. The request body has been validated before the prompt text is built.

// jsonKind is the type of a JSON value.
type jsonKind uint8

const (
	kindInvalid jsonKind = iota
	kindNull
	kindTrue
	kindFalse
	kindNumber
	kindString
	kindArray
	kindObject
)

// maxScanDepth bounds the nesting the scanner accepts; a deeper body is not a prompt.
const maxScanDepth = 512

// span is one JSON value: its kind and its bytes, as sent.
type span struct {
	kind jsonKind
	raw  []byte
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// skipSpace returns the index of the first non-whitespace byte at or after i.
func skipSpace(d []byte, i int) int {
	for i < len(d) && isSpace(d[i]) {
		i++
	}
	return i
}

// scanValue reads the value starting at or after d[i] and returns it with the index just past
// it. A value that is not valid JSON gives kindInvalid.
func scanValue(d []byte, i, depth int) (span, int) {
	i = skipSpace(d, i)
	if i >= len(d) {
		return span{}, i
	}
	start := i
	switch c := d[i]; {
	case c == '"':
		end, ok := scanString(d, i)
		if !ok {
			return span{}, end
		}
		return span{kind: kindString, raw: d[start:end]}, end
	case c == '{' || c == '[':
		if depth >= maxScanDepth {
			return span{}, i
		}
		end, ok := scanContainer(d, i, depth)
		if !ok {
			return span{}, end
		}
		kind := kindObject
		if c == '[' {
			kind = kindArray
		}
		return span{kind: kind, raw: d[start:end]}, end
	case c == '-' || (c >= '0' && c <= '9'):
		end, ok := scanNumber(d, i)
		if !ok {
			return span{}, end
		}
		return span{kind: kindNumber, raw: d[start:end]}, end
	case c == 't':
		return scanLiteral(d, i, "true", kindTrue)
	case c == 'f':
		return scanLiteral(d, i, "false", kindFalse)
	case c == 'n':
		return scanLiteral(d, i, "null", kindNull)
	}
	return span{}, i
}

func scanLiteral(d []byte, i int, literal string, kind jsonKind) (span, int) {
	end := i + len(literal)
	if end > len(d) || string(d[i:end]) != literal {
		return span{}, i
	}
	return span{kind: kind, raw: d[i:end]}, end
}

// scanString returns the index just past the string starting at d[i] (a quote). It finds the
// closing quote with bytes.IndexByte: a quote preceded by an odd number of backslashes is
// escaped.
func scanString(d []byte, i int) (int, bool) {
	for k := i + 1; ; {
		j := bytes.IndexByte(d[k:], '"')
		if j < 0 {
			return len(d), false
		}
		q := k + j
		backslashes := 0
		for p := q - 1; p > i && d[p] == '\\'; p-- {
			backslashes++
		}
		if backslashes%2 == 0 {
			return q + 1, true
		}
		k = q + 1
	}
}

func isHex4(b []byte) bool {
	if len(b) != 4 {
		return false
	}
	for _, c := range b {
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'f'
		isUpper := c >= 'A' && c <= 'F'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return true
}

// scanNumber returns the index just past the number starting at d[i].
func scanNumber(d []byte, i int) (int, bool) {
	if d[i] == '-' {
		i++
	}
	digits := func() bool {
		start := i
		for i < len(d) && d[i] >= '0' && d[i] <= '9' {
			i++
		}
		return i > start
	}
	if i < len(d) && d[i] == '0' {
		i++
	} else if !digits() {
		return i, false
	}
	if i < len(d) && d[i] == '.' {
		i++
		if !digits() {
			return i, false
		}
	}
	if i < len(d) && (d[i] == 'e' || d[i] == 'E') {
		i++
		if i < len(d) && (d[i] == '+' || d[i] == '-') {
			i++
		}
		if !digits() {
			return i, false
		}
	}
	return i, true
}

// scanContainer returns the index just past the object or array starting at d[i].
func scanContainer(d []byte, i, depth int) (int, bool) {
	open := d[i]
	closing := byte(']')
	if open == '{' {
		closing = '}'
	}
	i = skipSpace(d, i+1)
	if i < len(d) && d[i] == closing {
		return i + 1, true
	}
	for {
		if open == '{' {
			if i >= len(d) || d[i] != '"' {
				return i, false
			}
			end, ok := scanString(d, i)
			if !ok {
				return end, false
			}
			i = skipSpace(d, end)
			if i >= len(d) || d[i] != ':' {
				return i, false
			}
			i++
		}
		value, end := scanValue(d, i, depth+1)
		if value.kind == kindInvalid {
			return end, false
		}
		i = skipSpace(d, end)
		if i >= len(d) {
			return i, false
		}
		switch d[i] {
		case ',':
			i = skipSpace(d, i+1)
		case closing:
			return i + 1, true
		default:
			return i, false
		}
	}
}

// isEmptyContainer reports whether raw, a scanned object or array, has no members.
func isEmptyContainer(raw []byte) bool {
	return skipSpace(raw, 1) == len(raw)-1
}

// eachPair calls fn with each member of raw, a scanned object, in order.
func eachPair(raw []byte, fn func(key string, value span)) {
	i := skipSpace(raw, 1)
	for i < len(raw)-1 {
		keyEnd, _ := scanString(raw, i)
		key := decodeString(raw[i:keyEnd])
		i = skipSpace(raw, keyEnd) + 1 // the colon
		value, end := scanValue(raw, i, 0)
		fn(key, value)
		i = skipSpace(raw, end)
		if i < len(raw) && raw[i] == ',' {
			i = skipSpace(raw, i+1)
		}
	}
}

// eachElem calls fn with each element of raw, a scanned array, in order.
func eachElem(raw []byte, fn func(value span)) {
	i := skipSpace(raw, 1)
	for i < len(raw)-1 {
		value, end := scanValue(raw, i, 0)
		fn(value)
		i = skipSpace(raw, end)
		if i < len(raw) && raw[i] == ',' {
			i = skipSpace(raw, i+1)
		}
	}
}

// decodeString returns the text of raw, a scanned JSON string with its quotes. Without escapes
// the text is raw itself, without a copy, so it must not outlive the body. An escape that is
// not valid JSON is kept as sent.
func decodeString(raw []byte) string {
	inner := raw[1 : len(raw)-1]
	escape := bytes.IndexByte(inner, '\\')
	if escape < 0 {
		return unsafe.String(unsafe.SliceData(inner), len(inner))
	}
	out := make([]byte, 0, len(inner))
	out = append(out, inner[:escape]...)
	for i := escape; i < len(inner); i++ {
		c := inner[i]
		if c != '\\' {
			out = append(out, c)
			continue
		}
		if i+1 >= len(inner) {
			out = append(out, c)
			continue
		}
		i++
		switch inner[i] {
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'u':
			if i+4 >= len(inner) || !isHex4(inner[i+1:i+5]) {
				out = append(out, '\\', 'u')
				continue
			}
			r := rune(hex4(inner[i+1 : i+5]))
			i += 4
			if utf16.IsSurrogate(r) && i+6 < len(inner) && inner[i+1] == '\\' && inner[i+2] == 'u' && isHex4(inner[i+3:i+7]) {
				if pair := utf16.DecodeRune(r, rune(hex4(inner[i+3:i+7]))); pair != utf8.RuneError {
					r = pair
					i += 6
				}
			}
			out = utf8.AppendRune(out, r)
		case '"', '\\', '/':
			out = append(out, inner[i])
		default:
			out = append(out, '\\', inner[i])
		}
	}
	return bytesToString(out)
}

func hex4(b []byte) uint16 {
	var v uint16
	for _, c := range b {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= uint16(c - '0')
		case c >= 'a' && c <= 'f':
			v |= uint16(c - 'a' + 10)
		default:
			v |= uint16(c - 'A' + 10)
		}
	}
	return v
}
