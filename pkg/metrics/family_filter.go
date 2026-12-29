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

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
)

// maxPooledScrapeBuffer bounds the scrape buffers kept for reuse.
const maxPooledScrapeBuffer = 4 << 20

// maxKeptScrapeLines bounds the bytes of read families' lines that a ScrapeCache keeps, as
// maxKeptScrapeSeries bounds their series. A scrape with more lines is parsed without reuse and,
// if it parses, empties the cache.
const maxKeptScrapeLines = 256 << 10

// maxKeptScrapeSeries bounds the series that a ScrapeCache keeps, a histogram or a summary with
// its buckets or quantiles counting as one. The parse of a series takes several times the heap of
// its line, so the bound on the lines does not bound it. A scrape that would keep more empties
// the cache.
const maxKeptScrapeSeries = 1024

// Parsed families copy their strings, so a scrape buffer can be reused once parsed.
var scrapeBufferPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// ScrapeCache keeps an endpoint's last parsed scrape, so that a family whose lines are
// byte-identical to that scrape's is not parsed again. The zero value is empty and ready.
// Once closed, it keeps nothing again: a scrape with it parses every family, as without a cache.
type ScrapeCache struct {
	last atomic.Pointer[keptScrape]
}

// closedScrape marks a closed cache. A scrape swaps against the kept scrape it loaded, so a
// scrape in flight when the cache is closed cannot replace the marker.
var closedScrape = new(keptScrape)

// Close empties the cache for good.
func (c *ScrapeCache) Close() {
	c.last.Store(closedScrape)
}

// HasKeptScrape reports whether the cache keeps the parse of any family.
func (c *ScrapeCache) HasKeptScrape() bool {
	kept := c.last.Load()
	return kept != nil && len(*kept) > 0
}

// keptScrape holds each read family of a scrape that parsed. A scrape never changes one:
// it builds the next and swaps it in whole, so concurrent scrapes need no lock.
type keptScrape map[string]keptFamily

type keptFamily struct {
	// lines are the family's lines, each with its newline, in a slice of their own.
	lines []byte
	// family is the parse as the parser returned it, before any merge. Nothing writes into it.
	family *dto.MetricFamily
}

// parseFamilies is ParseMetricsFromReader restricted to families: it skips the lines of other
// families that start with a HELP or TYPE line. Every family it returns parses the same.
// With a cache, it also skips a family whose lines equal those of the cache's last scrape.
func parseFamilies(reader io.Reader, families map[string]struct{}, cache *ScrapeCache) (map[string]*dto.MetricFamily, error) {
	parsed, counterBases, err := parseFamiliesRaw(reader, families, cache)
	if err != nil {
		return nil, err
	}
	// An OpenMetrics counter's TYPE line belongs to its base family, outside
	// the read set, so its _total samples parse as UNTYPED; the filter saw the
	// declaration even though it blanked the line. Normalizing here, after
	// the cache has stored the parse as the parser returned it, keeps cached
	// families untouched.
	return normalizeOpenMetricsCounters(parsed, counterBases), nil
}

func parseFamiliesRaw(reader io.Reader, families map[string]struct{}, cache *ScrapeCache) (map[string]*dto.MetricFamily, map[string]struct{}, error) {
	var kept *keptScrape
	if cache != nil {
		kept = cache.last.Load()
	}
	buf := scrapeBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= maxPooledScrapeBuffer {
			scrapeBufferPool.Put(buf)
		}
	}()
	if _, err := buf.ReadFrom(reader); err != nil {
		return nil, nil, fmt.Errorf("error parsing metric families: %v", err)
	}
	filter := familyLineFilter{keepFamilies: families, seen: make(map[string]familyState, 128)}
	if text := buf.Bytes(); cache != nil && kept != closedScrape && lastLineTerminated(text) {
		parsed, err := filter.parseReusing(text, cache, kept)
		return parsed, filter.counterBases, err
	}
	var parser expfmt.TextParser
	parsed, err := parser.TextToMetricFamilies(bytes.NewReader(filter.apply(buf.Bytes())))
	if err != nil {
		return nil, nil, fmt.Errorf("error parsing metric families: %v", err)
	}
	return parsed, filter.counterBases, nil
}

// lastLineTerminated reports whether text ends with a newline or a blank line. An unterminated
// last line fails the parse otherwise, with an error that can depend on its family's earlier
// lines, so such a scrape is parsed without the cache.
func lastLineTerminated(text []byte) bool {
	tail := text[bytes.LastIndexByte(text, '\n')+1:]
	return skipBlankTab(tail, 0) == len(tail)
}

// parseReusing parses text as parseFamilies does without a cache, except that a read family
// whose lines, over all its blocks and in order, equal those of kept is blanked too and its
// kept parse returned. Only a parse that succeeds changes the cache, and only if the cache
// still holds kept.
func (f *familyLineFilter) parseReusing(text []byte, cache *ScrapeCache, kept *keptScrape) (map[string]*dto.MetricFamily, error) {
	var last keptScrape
	if kept != nil {
		last = *kept
	}
	f.record = true
	text = f.apply(text)

	size := 0
	for _, b := range f.blocks {
		size += b.end - b.start
	}
	if size > maxKeptScrapeLines {
		// Too large to keep: parsed without reuse, and what the cache kept is released.
		var parser expfmt.TextParser
		parsed, err := parser.TextToMetricFamilies(bytes.NewReader(text))
		if err != nil {
			return nil, fmt.Errorf("error parsing metric families: %v", err)
		}
		cache.last.CompareAndSwap(kept, nil)
		return parsed, nil
	}

	matches := make(map[string]familyMatch, len(last))
	for _, b := range f.blocks {
		m, ok := matches[b.family]
		if !ok {
			m.kept, m.equal = last[b.family]
		}
		lines := text[b.start:b.end]
		m.equal = m.equal && m.size+len(lines) <= len(m.kept.lines) &&
			bytes.Equal(lines, m.kept.lines[m.size:m.size+len(lines)])
		m.size += len(lines)
		matches[b.family] = m
	}
	unchanged := 0
	for name, m := range matches {
		if m.equal = m.equal && m.size == len(m.kept.lines); m.equal {
			unchanged++
		} else {
			m.lines = make([]byte, 0, m.size)
		}
		matches[name] = m
	}
	w, r := 0, 0
	for _, b := range f.blocks {
		// Blanking has written no further than the end of the last block it blanked, so this
		// block is still whole.
		m := matches[b.family]
		if !m.equal {
			m.lines = append(m.lines, text[b.start:b.end]...)
			matches[b.family] = m
			continue
		}
		w += copy(text[w:], text[r:b.start])
		for i := 0; i < b.lines; i++ {
			text[w] = '\n'
			w++
		}
		r = b.end
	}
	w += copy(text[w:], text[r:])

	var parser expfmt.TextParser
	parsed, err := parser.TextToMetricFamilies(bytes.NewReader(text[:w]))
	if err != nil {
		return nil, fmt.Errorf("error parsing metric families: %v", err)
	}
	changed := unchanged != len(last)
	for name, m := range matches {
		if m.equal {
			parsed[name] = shareFamily(m.kept.family)
		} else if parsed[name] != nil {
			changed = true
		}
	}
	if !changed {
		// The kept scrape holds exactly the families that have series here, all unchanged: it
		// stays as it is. A family declared without series is parsed at each scrape and not kept.
		return parsed, nil
	}
	series := 0
	for name := range matches {
		if family := parsed[name]; family != nil {
			series += len(family.Metric)
		}
	}
	if series > maxKeptScrapeSeries {
		// Too many series to keep: what the cache kept is released.
		cache.last.CompareAndSwap(kept, nil)
		return parsed, nil
	}
	next := make(keptScrape, len(matches))
	for name, m := range matches {
		if m.equal {
			next[name] = m.kept
		} else if family := parsed[name]; family != nil {
			// A family the parser dropped for having no series is not kept.
			next[name] = keptFamily{lines: m.lines, family: shareFamily(family)}
		}
	}
	cache.last.CompareAndSwap(kept, &next)
	return parsed, nil
}

type familyMatch struct {
	kept  keptFamily
	equal bool
	size  int
	lines []byte
}

// shareFamily returns a new family object with mf's fields and series. The merges replace a
// family's list of series, so they change the new object and not mf, and the list's capacity
// is cut so that an append cannot write into mf's list either.
func shareFamily(mf *dto.MetricFamily) *dto.MetricFamily {
	return &dto.MetricFamily{Name: mf.Name, Help: mf.Help, Type: mf.Type, Unit: mf.Unit,
		Metric: mf.Metric[:len(mf.Metric):len(mf.Metric)]}
}

// typeNotSet marks a family the text parser has created but not typed yet.
const typeNotSet dto.MetricType = -1

type familyState struct {
	typ dto.MetricType
	// A family that starts with a sample rather than a HELP or TYPE line is
	// always kept, so a response that is not metrics text fails as before.
	passthrough bool
}

// familyLineFilter assigns each line to a metric family the way expfmt.TextParser in
// prometheus/common v0.55.0 does, so kept families parse as before; re-check it on upgrades.
type familyLineFilter struct {
	keepFamilies map[string]struct{}
	seen         map[string]familyState
	// counterBases holds the names declared counter by a TYPE line, kept or
	// blanked, for normalizeOpenMetricsCounters.
	counterBases map[string]struct{}
	// With record, apply notes where the lines of each kept family that does not start
	// with a sample end up, as blocks of consecutive lines.
	record bool
	blocks []familyBlock
}

type familyBlock struct {
	family            string
	start, end, lines int
}

// apply blanks, in place, the lines that keep rejects. Newlines stay, so a
// parse error still names the line of the original input.
func (f *familyLineFilter) apply(text []byte) []byte {
	w := 0
	for r := 0; r < len(text); {
		end := bytes.IndexByte(text[r:], '\n')
		if end < 0 {
			// An unterminated last line fails the parse unless it is blank.
			w += copy(text[w:], text[r:])
			break
		}
		if keep, family := f.keep(text[r : r+end]); keep {
			if f.record && family != nil {
				// Before the copy, which can overwrite the line that family points into.
				f.addLine(family, w, end+1)
			}
			w += copy(text[w:], text[r:r+end+1])
		} else {
			text[w] = '\n'
			w++
		}
		r += end + 1
	}
	return text[:w]
}

// keep reports whether a line must reach the parser: it belongs to a kept or
// passthrough family, or it is malformed and the parser should report it. For a
// line of a kept family that is not passthrough it also returns the family.
func (f *familyLineFilter) keep(line []byte) (bool, []byte) {
	i := skipBlankTab(line, 0)
	if i == len(line) {
		return false, nil
	}
	if line[i] != '#' {
		end := metricNameEnd(line, i)
		if end == i {
			return true, nil
		}
		family := f.family(line[i:end], true)
		state := f.seen[string(family)]
		if state.typ == typeNotSet {
			state.typ = dto.MetricType_UNTYPED
			f.seen[string(family)] = state
		}
		return f.keepFamily(family, state)
	}
	i = skipBlankTab(line, i+1)
	keywordEnd := i
	for keywordEnd < len(line) && line[keywordEnd] != ' ' && line[keywordEnd] != '\t' {
		keywordEnd++
	}
	isType := string(line[i:keywordEnd]) == "TYPE"
	if keywordEnd == len(line) || (!isType && string(line[i:keywordEnd]) != "HELP") {
		return false, nil
	}
	i = skipBlankTab(line, keywordEnd)
	end := metricNameEnd(line, i)
	if end == len(line) {
		return false, nil
	}
	if line[end] != ' ' && line[end] != '\t' {
		return true, nil
	}
	family := f.family(line[i:end], false)
	state := f.seen[string(family)]
	if isType && state.typ == typeNotSet {
		if typ, ok := parseMetricType(line[skipBlankTab(line, end):]); ok {
			state.typ = typ
			f.seen[string(family)] = state
			if typ == dto.MetricType_COUNTER {
				if f.counterBases == nil {
					f.counterBases = make(map[string]struct{})
				}
				f.counterBases[string(family)] = struct{}{}
			}
		}
	}
	return f.keepFamily(family, state)
}

func (f *familyLineFilter) keepFamily(family []byte, state familyState) (bool, []byte) {
	if state.passthrough {
		return true, nil
	}
	if f.kept(family) {
		return true, family
	}
	return false, nil
}

func (f *familyLineFilter) kept(family []byte) bool {
	_, ok := f.keepFamilies[string(family)]
	return ok
}

// addLine notes a line of n bytes of family that apply wrote at start.
func (f *familyLineFilter) addLine(family []byte, start, n int) {
	if last := len(f.blocks) - 1; last >= 0 && f.blocks[last].end == start && f.blocks[last].family == string(family) {
		f.blocks[last].end += n
		f.blocks[last].lines++
		return
	}
	f.blocks = append(f.blocks, familyBlock{family: string(family), start: start, end: start + n, lines: 1})
}

// family mirrors expfmt.TextParser.setOrCreateCurrentMF: an existing family by
// that name, else the summary or histogram the suffix belongs to, else a new one.
func (f *familyLineFilter) family(name []byte, fromSample bool) []byte {
	if _, ok := f.seen[string(name)]; ok {
		return name
	}
	if base := trimSummarySuffix(name); len(base) < len(name) {
		if state, ok := f.seen[string(base)]; ok && state.typ == dto.MetricType_SUMMARY {
			return base
		}
	}
	if base := trimHistogramSuffix(name); len(base) < len(name) {
		if state, ok := f.seen[string(base)]; ok && state.typ == dto.MetricType_HISTOGRAM {
			return base
		}
	}
	f.seen[string(name)] = familyState{typ: typeNotSet, passthrough: fromSample}
	return name
}

// parseMetricType reads the rest of a TYPE line as expfmt.TextParser does,
// which drops every backslash from it.
func parseMetricType(token []byte) (dto.MetricType, bool) {
	if bytes.IndexByte(token, '\\') >= 0 {
		token = bytes.ReplaceAll(token, []byte(`\`), nil)
	}
	switch string(token) {
	case "counter":
		return dto.MetricType_COUNTER, true
	case "gauge":
		return dto.MetricType_GAUGE, true
	case "histogram":
		return dto.MetricType_HISTOGRAM, true
	case "summary":
		return dto.MetricType_SUMMARY, true
	case "untyped":
		return dto.MetricType_UNTYPED, true
	}
	typ, ok := dto.MetricType_value[strings.ToUpper(string(token))]
	return dto.MetricType(typ), ok
}

func skipBlankTab(line []byte, i int) int {
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	return i
}

// metricNameEnd returns the end of the metric name starting at i, or i if none.
func metricNameEnd(line []byte, i int) int {
	if i == len(line) || !isMetricNameStart(line[i]) {
		return i
	}
	for i++; i < len(line) && (isMetricNameStart(line[i]) || (line[i] >= '0' && line[i] <= '9')); i++ {
	}
	return i
}

func isMetricNameStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == ':'
}

func trimSummarySuffix(name []byte) []byte {
	switch {
	case len(name) > 6 && bytes.HasSuffix(name, []byte("_count")):
		return name[:len(name)-6]
	case len(name) > 4 && bytes.HasSuffix(name, []byte("_sum")):
		return name[:len(name)-4]
	}
	return name
}

func trimHistogramSuffix(name []byte) []byte {
	if len(name) > 7 && bytes.HasSuffix(name, []byte("_bucket")) {
		return name[:len(name)-7]
	}
	return trimSummarySuffix(name)
}
