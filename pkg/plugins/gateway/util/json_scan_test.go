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
	"encoding/json"
	"testing"
)

// FuzzJSONScan checks the scanner against encoding/json: it accepts every valid document and
// decodes every string the same way, and it never panics on any input. It may accept a few
// invalid strings (see the scanner's doc). The one allowed difference in decoding is invalid
// UTF-8, which the scanner keeps as sent where encoding/json writes U+FFFD for each bad byte:
// the same bytes still give the same text.
func FuzzJSONScan(f *testing.F) {
	for _, seed := range []string{
		`{"a":[1,2.5e-3,true,false,null,{"b":"c"}]}`, `"é😀\n\/"`, `[]`, `{}`,
		`{"a":}`, `[1,]`, `"\ud800"`, `01`, `-`, `{"a" "b"}`, ` [ "x" , { } ] `, `"a\u0000b"`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, doc string) {
		data := []byte(doc)
		value, end := scanValue(data, 0, 0)
		ok := value.kind != kindInvalid && skipSpace(data, end) == len(data)
		if value.kind == kindString {
			_ = decodeString(value.raw)
		}
		if !json.Valid(data) {
			return
		}
		if !ok {
			t.Fatalf("scanner rejected a valid document %q", doc)
		}
		if value.kind != kindString {
			return
		}
		var want string
		if err := json.Unmarshal(value.raw, &want); err != nil {
			t.Fatalf("encoding/json rejected a string it called valid: %v", err)
		}
		if got := string([]rune(decodeString(value.raw))); got != want {
			t.Fatalf("decodeString(%q) = %q, want %q", value.raw, got, want)
		}
	})
}
