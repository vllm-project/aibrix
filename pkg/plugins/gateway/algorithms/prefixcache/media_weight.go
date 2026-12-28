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

package prefixcache

import (
	"encoding/binary"
	"fmt"
	"sort"

	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
)

// Media weighting matches the media URL parts of a chat request (ctx.PrefixMedia, from
// AIBRIX_PREFIX_CACHE_MEDIA_WEIGHT_*) as units, and gives each a fixed share of the match score.
//
// Tokens: the prefix-match key is split at its media parts. Each text segment is tokenized as
// usual, and each media part becomes the 8 bytes of its identity hash, so a part matches only
// when its normalized URL and the rest of the part match. A media part ends on a block boundary
// but does not start on one: its first block also holds the end of the text before it, so the
// JSON syntax that opens a request cannot match apart from the media that follows it. The last
// text segment is padded to a block, so a short question after the media still counts. A later
// turn matches every block before that padded one. A request without weighted media is tokenized
// exactly as before.
//
// Score: all the text blocks together weigh 1, and a media part of weight w adds w/(1-w). One
// image of weight 0.25 then takes 25% of the score and the text 75%; two take 20% each. A media
// part counts only once all its blocks match; text blocks count one by one. The text that shares
// a media part's first block counts with the part.

// mediaSpan is a media part's blocks, [start, end), and its weight relative to the text.
type mediaSpan struct {
	start, end int
	ratio      float64
}

// mediaScore turns a match depth, in blocks, into a match percentage.
type mediaScore struct {
	blocks    int     // complete blocks in the tokens
	textBlock float64 // weight of one text block
	total     float64 // weight of every block and media part
	media     []mediaSpan
	// mediaBlocksBefore[j] and creditBefore[j] are the blocks and the weight of media[:j].
	mediaBlocksBefore []int
	creditBefore      []float64
}

// newMediaScore precomputes the score of tokens with blocks complete blocks and media parts at
// spans, in order.
func newMediaScore(blocks int, spans []mediaSpan) *mediaScore {
	s := &mediaScore{
		blocks:            blocks,
		media:             spans,
		mediaBlocksBefore: make([]int, len(spans)+1),
		creditBefore:      make([]float64, len(spans)+1),
	}
	for j, m := range spans {
		s.mediaBlocksBefore[j+1] = s.mediaBlocksBefore[j] + m.end - m.start
		s.creditBefore[j+1] = s.creditBefore[j] + m.ratio
	}
	if textBlocks := blocks - s.mediaBlocksBefore[len(spans)]; textBlocks > 0 {
		s.textBlock = 1 / float64(textBlocks)
		s.total = 1
	}
	s.total += s.creditBefore[len(spans)]
	return s
}

// percent returns the match percentage of the first depth blocks: 100 only for a full match,
// otherwise in [1, 99]. It finds the media parts inside depth by binary search; a prefix lookup
// uses a cursor instead (see scorer).
func (s *mediaScore) percent(depth int) int {
	return s.percentAt(depth, s.mediaWithin(depth))
}

// mediaWithin returns how many media parts start inside the first depth blocks.
func (s *mediaScore) mediaWithin(depth int) int {
	return sort.Search(len(s.media), func(i int) bool { return s.media[i].start >= depth })
}

// scorer returns a scorer for one prefix lookup. The lookup asks for depths 1, 2, ... in order
// under the prefix index's read lock, so the scorer keeps a cursor over the media parts: each
// part is passed once, O(blocks + media) in all instead of a binary search per block, with no
// allocation per depth. A depth below the last one asked, which a lookup never does, falls back
// to a binary search. The cursor lives in the returned closure, so concurrent lookups of one
// request each take their own scorer (RoutingContext.PrefixMatchScore).
func (s *mediaScore) scorer() func(depth int) int {
	j, last := 0, 0
	return func(depth int) int {
		if depth < last {
			j = s.mediaWithin(depth)
		}
		for j < len(s.media) && s.media[j].start < depth {
			j++
		}
		last = depth
		return s.percentAt(depth, j)
	}
}

// percentAt is percent with j, the number of media parts that start inside depth, known.
func (s *mediaScore) percentAt(depth, j int) int {
	if depth <= 0 {
		return 0
	}
	if depth >= s.blocks || s.total <= 0 {
		return 100
	}
	// All but the last of the j media parts are fully matched; the last may be cut off, and then
	// earns no credit.
	mediaBlocks, credit := 0, 0.0
	if j > 0 {
		last := s.media[j-1]
		mediaBlocks = s.mediaBlocksBefore[j-1] + min(last.end, depth) - last.start
		credit = s.creditBefore[j-1]
		if last.end <= depth {
			credit += last.ratio
		}
	}
	score := (float64(depth-mediaBlocks)*s.textBlock + credit) / s.total
	return min(99, max(1, int(score*100)))
}

// mediaMatched returns how many media parts the first depth blocks cover in full.
func (s *mediaScore) mediaMatched(depth int) int {
	return sort.Search(len(s.media), func(i int) bool { return s.media[i].end > depth })
}

// textBlocks returns how many of the key's blocks are text, outside every media part.
func (s *mediaScore) textBlocks() int {
	return s.blocks - s.mediaBlocksBefore[len(s.media)]
}

// matchEnded names where a match of depth blocks stopped, for a log line: "none" or "full", the
// text before media part i ("text_before_media_i"), the part itself ("media_i_missed" when every
// block before it matched but its first did not, "inside_media_i" when the match cuts through
// it), or the text after the last part. A part's first block also holds the end of the text
// before it. Parts are numbered from 0 in key order.
func (s *mediaScore) matchEnded(depth int) string {
	switch {
	case depth <= 0:
		return "none"
	case depth >= s.blocks:
		return "full"
	case len(s.media) == 0:
		return "text"
	}
	i := s.mediaMatched(depth) // parts the match covers in full
	switch {
	case i == len(s.media):
		return fmt.Sprintf("text_after_media_%d", i-1)
	case depth < s.media[i].start:
		return fmt.Sprintf("text_before_media_%d", i)
	case depth == s.media[i].start:
		return fmt.Sprintf("media_%d_missed", i)
	default:
		return fmt.Sprintf("inside_media_%d", i)
	}
}

// describeMediaParts lists a key's media parts for a log line: the order, the identity hash the
// part is matched by (not its URL, which can carry credentials), the blocks it occupies, and its
// weight as a share of the score.
func describeMediaParts(media []types.MediaRef, score *mediaScore) []string {
	parts := make([]string, 0, len(media))
	for i, ref := range media {
		span := score.media[i]
		parts = append(parts, fmt.Sprintf("#%d id=%016x blocks=[%d,%d) weight=%.2f", i, ref.ID, span.start, span.end, ref.Weight))
	}
	return parts
}

// mediaRatio is a media weight w as a weight relative to all the text, w/(1-w).
func mediaRatio(w float64) float64 {
	return w / (1 - w)
}

// mediaWeightedTokens tokenizes key with its media parts as units (see the comment at the top of
// this file) and returns the tokens with their score. tok must be a local tokenizer: it is called
// once per text segment.
func mediaWeightedTokens(ctx *types.RoutingContext, tok tokenizer.Tokenizer, key string, media []types.MediaRef) ([]byte, *mediaScore, error) {
	blockSize := prefixcacheindexer.BlockSize()
	if blockSize <= 0 {
		return nil, nil, fmt.Errorf("invalid prefix cache block size %d", blockSize)
	}
	tokens := make([]byte, 0, len(key))
	spans := make([]mediaSpan, 0, len(media))
	pos := 0
	for _, ref := range media {
		if ref.Start < pos || ref.End <= ref.Start || ref.End > len(key) {
			return nil, nil, fmt.Errorf("media part [%d, %d) does not fit the prefix key of %d bytes after %d", ref.Start, ref.End, len(key), pos)
		}
		segment, err := tokenizeText(ctx, tok, key[pos:ref.Start])
		if err != nil {
			return nil, nil, err
		}
		tokens = append(tokens, segment...)
		// No padding here: the part's first block also holds the end of the text before it.
		start := len(tokens) / blockSize
		tokens = padToBlock(binary.LittleEndian.AppendUint64(tokens, ref.ID), blockSize)
		spans = append(spans, mediaSpan{start: start, end: len(tokens) / blockSize, ratio: mediaRatio(ref.Weight)})
		pos = ref.End
	}
	segment, err := tokenizeText(ctx, tok, key[pos:])
	if err != nil {
		return nil, nil, err
	}
	// Padded so that it is hashed even when it is shorter than a block.
	tokens = padToBlock(append(tokens, segment...), blockSize)
	return tokens, newMediaScore(len(tokens)/blockSize, spans), nil
}

// padToBlock pads tokens with 0xFF bytes to a multiple of blockSize, so padding cannot equal
// text. A character-tokenized key is UTF-8, which never holds 0xFF. A tiktoken (cl100k_base)
// token is 4 bytes, big-endian, of an ID below 2^24, so its first byte is always 0x00. Zero
// padding would not do: token 0 ("!") encodes as four zero bytes.
func padToBlock(tokens []byte, blockSize int) []byte {
	for len(tokens)%blockSize != 0 {
		tokens = append(tokens, 0xFF)
	}
	return tokens
}
