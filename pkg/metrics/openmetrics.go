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

package metrics

import "bytes"

// OpenMetrics names a counter in TYPE and HELP without the sample's _total
// suffix. expfmt v0.55 matches counters by exact name and drops empty families.
// Rewrite only metadata for declared counters with a matching _total sample.
func normalizeOpenMetrics(text []byte, openMetricsHeader bool, out *bytes.Buffer) []byte {
	// A final # EOF identifies OpenMetrics even with a missing or generic
	// Content-Type. The newline after the marker is optional.
	body, eof := bytes.CutSuffix(bytes.TrimRight(text, " \t\r\n"), []byte("# EOF"))
	if eof && (len(body) == 0 || body[len(body)-1] == '\n') {
		text = body
	} else if !openMetricsHeader {
		return text
	}

	// HELP may precede TYPE. Find the counters first, then insert suffixes
	// without changing any sample, label, or line number.
	counters := openMetricsCounters(text)
	if len(counters) == 0 {
		return text
	}
	out.Grow(len(text) + 2*len(counters)*len("_total"))
	start := 0
	for pos := 0; pos < len(text); {
		line, _, _ := bytes.Cut(text[pos:], []byte("\n"))
		if bytes.HasPrefix(line, []byte("# TYPE ")) || bytes.HasPrefix(line, []byte("# HELP ")) {
			const prefix = len("# TYPE ")
			end := metricNameEnd(line, prefix)
			if counters[string(line[prefix:end])] {
				out.Write(text[start : pos+end])
				out.WriteString("_total")
				start = pos + end
			}
		}
		pos += len(line) + 1
	}
	out.Write(text[start:])
	return out.Bytes()
}

// A declaration alone is insufficient: a classic counter may be sampled
// under its exact name, even when a separate metric ends in _total.
func openMetricsCounters(text []byte) map[string]bool {
	counters := make(map[string]bool)
	for len(text) > 0 {
		line, rest, _ := bytes.Cut(text, []byte("\n"))
		text = rest
		if decl, ok := bytes.CutPrefix(line, []byte("# TYPE ")); ok {
			name, typ, _ := bytes.Cut(decl, []byte(" "))
			if base, ok := bytes.CutSuffix(name, []byte("_total")); ok {
				// An explicit type on the suffixed family takes precedence.
				delete(counters, string(base))
			}
			if string(typ) == "counter" {
				counters[string(name)] = false
			}
			continue
		}
		name := line[:metricNameEnd(line, 0)]
		delete(counters, string(name))
		if base, ok := bytes.CutSuffix(name, []byte("_total")); ok {
			if matched, declared := counters[string(base)]; declared && !matched {
				counters[string(base)] = true
			}
		}
	}
	return counters
}
