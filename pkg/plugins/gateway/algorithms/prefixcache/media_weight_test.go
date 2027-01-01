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
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
)

func TestMediaScore_OneImage(t *testing.T) {
	// 10 text blocks, an image of weight 0.25 in blocks [10, 12), then 8 text blocks. The text
	// blocks weigh 1/18 each and the image 1/3, out of 4/3.
	s := newMediaScore(20, []mediaSpan{{start: 10, end: 12, ratio: mediaRatio(0.25)}})
	for depth, want := range map[int]int{
		0:  0,
		1:  4,   // (1/18) / (4/3)
		10: 41,  // the text before the image
		11: 41,  // half the image: no credit for a partial media match
		12: 66,  // the whole image
		16: 83,  // and 4 blocks of the question
		19: 95,  // all but the last block
		20: 100, // a full match
		25: 100,
	} {
		assert.Equal(t, want, s.percent(depth), "depth %d", depth)
	}
}

func TestMediaScore_Shares(t *testing.T) {
	// The media share of a full match, the depth just past the last media block minus the
	// text, follows w/(1-w) against all the text weighing 1.
	share := func(spans []mediaSpan, blocks int) float64 {
		s := newMediaScore(blocks, spans)
		return s.creditBefore[len(spans)] / s.total
	}
	img, aud, vid := mediaRatio(0.25), mediaRatio(0.5), mediaRatio(0.75)
	assert.InDelta(t, 0.25, share([]mediaSpan{{1, 3, img}}, 10), 1e-9, "one image")
	assert.InDelta(t, 0.50, share([]mediaSpan{{1, 3, aud}}, 10), 1e-9, "one audio clip")
	assert.InDelta(t, 0.75, share([]mediaSpan{{1, 3, vid}}, 10), 1e-9, "one video")
	assert.InDelta(t, 0.40, share([]mediaSpan{{1, 3, img}, {4, 6, img}}, 10), 1e-9, "two images, 20% each")
	assert.InDelta(t, (1.0/3+3)/(1+1.0/3+3), share([]mediaSpan{{1, 3, img}, {4, 6, vid}}, 10), 1e-9, "image and video")
}

func TestMediaScore_TwoImages(t *testing.T) {
	// Images in [5, 7) and [15, 17) among 26 text blocks: text 1/26 each, images 1/3 each,
	// out of 5/3.
	s := newMediaScore(30, []mediaSpan{{5, 7, mediaRatio(0.25)}, {15, 17, mediaRatio(0.25)}})
	assert.Equal(t, 31, s.percent(7))  // (5/26 + 1/3) / (5/3)
	assert.Equal(t, 50, s.percent(16)) // the second image cut off: (13/26 + 1/3) / (5/3)
	assert.Equal(t, 70, s.percent(17)) // (13/26 + 2/3) / (5/3)
}

func TestMediaScore_NeverFullBeforeTheEnd(t *testing.T) {
	s := newMediaScore(1000, nil)
	assert.Equal(t, 99, s.percent(999), "rounding must not report a full match early")
	assert.Equal(t, 1, s.percent(1), "a real hit is never reported as 0")
	assert.Equal(t, 100, s.percent(1000))
}

func mediaPromptBuilder() *util.PromptTextBuilder {
	cfg := util.DefaultPromptTextConfig()
	cfg.MediaPartWeights = map[string]float64{"image_url": 0.25, "audio_url": 0.5, "video_url": 0.75}
	return util.NewPromptTextBuilder(cfg)
}

// mediaSystemPrompt and mediaQuestionOpening are longer than the block the shipped gateway
// manifest sets (128 bytes), so at that size too there are blocks of text before the media, and
// two questions that open the same way share a block after it.
var (
	mediaSystemPrompt    = "You are a vision assistant." + strings.Repeat(" Answer briefly.", 8)
	mediaQuestionOpening = strings.Repeat("Look closely. ", 10)
)

func chatWithImage(question, url string) string {
	return `{"model":"m1","messages":[{"role":"system","content":"` + mediaSystemPrompt + `"},{"role":"user","content":[` +
		`{"type":"image_url","image_url":{"url":"` + url + `"}},{"type":"text","text":"` + question + `"}]}]}`
}

// mediaCtx builds a routing context the way the gateway does for body.
func mediaCtx(t *testing.T, id, body string) *types.RoutingContext {
	t.Helper()
	p := mediaPromptBuilder().Build(id, []byte(body))
	ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", p.Plain, id, "")
	ctx.PrefixMatchText = p.Key
	ctx.SetPrefixMedia(p.Media)
	return ctx
}

func TestMediaWeightedTokens_Layout(t *testing.T) {
	charTok, err := tokenizer.NewTokenizer("character", nil)
	require.NoError(t, err)
	for name, tok := range map[string]tokenizer.Tokenizer{"character": charTok, "tiktoken": tokenizer.NewTiktokenTokenizer()} {
		t.Run(name, func(t *testing.T) {
			body := `{"messages":[{"role":"user","content":[{"type":"text","text":"Compare"},` +
				`{"type":"image_url","image_url":{"url":"https://x.com/a.jpg"}},{"type":"text","text":"with"},` +
				`{"type":"video_url","video_url":{"url":"https://x.com/v.mp4"}},{"type":"text","text":"please"}]}]}`
			ctx := mediaCtx(t, "r1", body)
			key, media := ctx.PrefixText(), ctx.PrefixMedia()
			require.Len(t, media, 2)

			tokens, score, err := mediaWeightedTokens(ctx, tok, key, media)
			require.NoError(t, err)
			bs := prefixcacheindexer.BlockSize()
			require.Len(t, score.media, 2)
			encode := func(text string) []byte {
				encoded, err := tok.TokenizeInputText(text)
				require.NoError(t, err)
				return encoded
			}
			// Each part follows the text before it with no padding, and ends on a block boundary.
			var want []byte
			pos := 0
			for i, span := range score.media {
				want = append(want, encode(key[pos:media[i].Start])...)
				assert.Equal(t, len(want)/bs, span.start, "media %d starts in the block the text before it ends in", i)
				want = padToBlock(binary.LittleEndian.AppendUint64(want, media[i].ID), bs)
				assert.Equal(t, len(want)/bs, span.end, "media %d ends on a block boundary", i)
				assert.Equal(t, mediaRatio(media[i].Weight), span.ratio)
				pos = media[i].End
			}
			// The last text segment is padded, so it is hashed however short it is.
			want = padToBlock(append(want, encode(key[pos:])...), bs)
			assert.Equal(t, want, tokens)
			assert.Equal(t, len(tokens)/bs, score.blocks)
		})
	}
}

func TestPadToBlock_NeverEqualsTiktokenText(t *testing.T) {
	// tiktoken encodes token 0 ("!") as four zero bytes, so zero padding after "Hello" would
	// hash like "Hello!" in a block of more than 4 bytes (128 in the shipped manifest).
	tok := tokenizer.NewTiktokenTokenizer()
	bang, err := tok.TokenizeInputText("!")
	require.NoError(t, err)
	require.Equal(t, []byte{0, 0, 0, 0}, bang, `"!" must be token 0 for this test to mean anything`)
	hello, err := tok.TokenizeInputText("Hello")
	require.NoError(t, err)
	for _, blockSize := range []int{8, 16, 128} {
		padded := padToBlock(append([]byte(nil), hello...), blockSize)
		require.Len(t, padded, ((len(hello)+blockSize-1)/blockSize)*blockSize)
		withBang := append(append([]byte(nil), hello...), bang...)
		assert.NotEqual(t, withBang, padded[:len(withBang)], "block size %d: padding must not read as a token", blockSize)
		for i := len(hello); i < len(padded); i += 4 {
			assert.Equal(t, byte(0xFF), padded[i], "block size %d: no padded word can start like a tiktoken ID", blockSize)
		}
	}
}

func TestMediaWeightedTokens_LaterTurnExtends(t *testing.T) {
	tok, err := tokenizer.NewTokenizer("character", nil)
	require.NoError(t, err)
	turn1 := `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x.com/a.jpg"}},{"type":"text","text":"What is this?"}]}]}`
	turn2 := `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x.com/a.jpg"}},{"type":"text","text":"What is this?"}]},` +
		`{"role":"assistant","content":"A cat."},{"role":"user","content":"What color?"}]}`
	c1, c2 := mediaCtx(t, "r1", turn1), mediaCtx(t, "r2", turn2)
	tokens1, score1, err := mediaWeightedTokens(c1, tok, c1.PrefixText(), c1.PrefixMedia())
	require.NoError(t, err)
	tokens2, _, err := mediaWeightedTokens(c2, tok, c2.PrefixText(), c2.PrefixMedia())
	require.NoError(t, err)

	// Turn 1's last block is padded where turn 2 has more text. Every block before it is shared,
	// the media included.
	tail, err := tok.TokenizeInputText(c1.PrefixText()[c1.PrefixMedia()[0].End:])
	require.NoError(t, err)
	bs := prefixcacheindexer.BlockSize()
	require.Len(t, score1.media, 1)
	shared := (score1.media[0].end*bs + len(tail)) / bs * bs
	assert.Equal(t, tokens1[:shared], tokens2[:shared], "turn 2 extends turn 1 up to its padded block")
}

func TestMediaWeightedTokens_RejectsRefsOutsideTheKey(t *testing.T) {
	tok, err := tokenizer.NewTokenizer("character", nil)
	require.NoError(t, err)
	ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", "", "r1", "")
	for name, media := range map[string][]types.MediaRef{
		"past the key":   {{Start: 2, End: 50, Weight: 0.25}},
		"empty":          {{Start: 3, End: 3, Weight: 0.25}},
		"overlapping":    {{Start: 0, End: 4, Weight: 0.25}, {Start: 3, End: 6, Weight: 0.25}},
		"before the key": {{Start: -1, End: 2, Weight: 0.25}},
	} {
		_, _, err := mediaWeightedTokens(ctx, tok, "0123456789", media)
		assert.Error(t, err, name)
	}
}

func newMediaTestRouter(t *testing.T) (prefixCacheRouter, types.PodList) {
	t.Helper()
	readyPods := getReadyPods()
	c := cache.NewWithPodsMetricsForTest(
		readyPods,
		"m1",
		map[string]map[string]metrics.MetricValue{
			"p1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p3": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p4": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
		})
	tok, err := tokenizer.NewTokenizer("character", nil)
	require.NoError(t, err)
	return prefixCacheRouter{
		cache:              c,
		tokenizer:          tok,
		prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
	}, podsFromCache(c)
}

// scoresByPod returns ScoreAll's scores keyed by pod name.
func scoresByPod(t *testing.T, router prefixCacheRouter, ctx *types.RoutingContext, pods types.PodList) map[string]float64 {
	t.Helper()
	scores, _, err := router.ScoreAll(ctx, pods)
	require.NoError(t, err)
	byPod := make(map[string]float64, len(scores))
	for i, pod := range pods.All() {
		byPod[pod.Name] = scores[i]
	}
	return byPod
}

func TestPrefixCacheMediaWeighting_Routing(t *testing.T) {
	router, pods := newMediaTestRouter(t)
	signed := func(sig string) string {
		return "https://b.s3.amazonaws.com/cat.jpg?X-Amz-Date=20261217T10000" + sig + "Z&X-Amz-Signature=" + sig
	}

	// Turn one routes somewhere and indexes the prompt there.
	ctx1 := mediaCtx(t, "r1", chatWithImage(mediaQuestionOpening+"What animal is this?", signed("1")))
	_, err := router.Route(ctx1, pods)
	require.NoError(t, err)
	holder := ctx1.TargetPod().Name

	// The same image, signed again, with a new question: only the holder matches, through the
	// image, so it gets the text before the image, the image's full 25% and part of the question.
	ctx2 := mediaCtx(t, "r2", chatWithImage(mediaQuestionOpening+"What color is it?", signed("2")))
	scores := scoresByPod(t, router, ctx2, pods)
	for name, score := range scores {
		if name != holder {
			assert.Zero(t, score, "pod %s holds nothing", name)
		}
	}
	tokens2, score2, err := mediaWeightedTokens(ctx2, router.tokenizer, ctx2.PrefixText(), ctx2.PrefixMedia())
	require.NoError(t, err)
	require.Len(t, score2.media, 1)
	throughImage := score2.percent(score2.media[0].end)
	assert.Greater(t, scores[holder], float64(throughImage), "the match reaches past the image")
	assert.Less(t, scores[holder], float64(100))
	assert.Equal(t, tokens2, ctx2.PrefixTokens(), "ScoreAll stored the weighted tokens")

	_, err = router.Route(ctx2, pods)
	require.NoError(t, err)
	assert.Equal(t, holder, ctx2.TargetPod().Name, "a re-signed URL routes to the pod holding the image")

	// Another image on the same host: the URL shares "https://b.s3.amazonaws.com/" but the image
	// earns nothing; only the text before it counts.
	ctx3 := mediaCtx(t, "r3", chatWithImage("What animal is this?", "https://b.s3.amazonaws.com/dog.jpg"))
	scores = scoresByPod(t, router, ctx3, pods)
	_, score3, err := mediaWeightedTokens(ctx3, router.tokenizer, ctx3.PrefixText(), ctx3.PrefixMedia())
	require.NoError(t, err)
	assert.Equal(t, float64(score3.percent(score3.media[0].start)), scores[holder], "no credit for a partial URL")
}

func TestPrefixCacheMediaWeighting_ShortQuestionIsScored(t *testing.T) {
	router, pods := newMediaTestRouter(t)
	body := func(question string) string { return chatWithImage(question, "https://x.com/cat.jpg") }
	exact, other := pods.All()[0], pods.All()[1]
	require.NoError(t, router.PostRouteUpdate(mediaCtx(t, "r1", body("What animal is this?")), pods, exact))
	require.NoError(t, router.PostRouteUpdate(mediaCtx(t, "r2", body("What color is it?")), pods, other))

	// Both pods hold the image; only one holds the question.
	ctx := mediaCtx(t, "r3", body("What animal is this?"))
	scores := scoresByPod(t, router, ctx, pods)
	assert.Equal(t, float64(100), scores[exact.Name], "an exact repeat is a full match")
	assert.Less(t, scores[other.Name], float64(100), "another question is not")
	assert.Greater(t, scores[other.Name], float64(0), "the image still counts")
	_, err := router.Route(ctx, pods)
	require.NoError(t, err)
	assert.Equal(t, exact.Name, ctx.TargetPod().Name)
}

func TestPrefixCacheMediaWeighting_UnrelatedImageEarnsNothing(t *testing.T) {
	// The JSON that opens a request whose first content part is media.
	const opening = `"messages":[{"content":[`
	if prefixcacheindexer.BlockSize() <= len(opening) {
		t.Skip("at this block size the opening JSON fills blocks of its own, as it does with media matched as text")
	}
	router, pods := newMediaTestRouter(t)
	body := func(url, question string) string {
		return `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + url + `"}},` +
			`{"type":"text","text":"` + question + `"}]}]}`
	}
	first := mediaCtx(t, "r1", body("https://a.example.com/cat.jpg", "What animal is this?"))
	require.True(t, strings.HasPrefix(first.PrefixText(), opening))
	require.NoError(t, router.PostRouteUpdate(first, pods, pods.All()[0]))

	second := mediaCtx(t, "r2", body("https://z.other.org/invoice.png", "Total the line items."))
	for name, score := range scoresByPod(t, router, second, pods) {
		assert.Zero(t, score, "pod %s holds neither the image nor the question", name)
	}
}

// The block size is read once at package init, so the media-weighting tests run again in a child
// test binary with the size the shipped gateway manifest sets.
func TestPrefixCacheMediaWeighting_ShippedBlockSize(t *testing.T) {
	const child = "AIBRIX_TEST_PREFIX_CACHE_BLOCK_SIZE_CHILD"
	if os.Getenv(child) == "1" {
		require.Equal(t, 128, prefixcacheindexer.BlockSize())
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^(TestMediaWeightedTokens_|TestPrefixCacheMediaWeighting_)", "-test.count=1")
	cmd.Env = append(os.Environ(), child+"=1", "AIBRIX_PREFIX_CACHE_BLOCK_SIZE=128")
	out, err := cmd.CombinedOutput()
	assert.NoError(t, err, "media weighting tests failed at block size 128:\n%s", out)
}

func TestPrefixCacheMediaWeighting_PlainWhenOff(t *testing.T) {
	router, pods := newMediaTestRouter(t)
	key := mediaPromptBuilder().Build("r1", []byte(chatWithImage("What is this?", "https://x.com/a.jpg"))).Key

	// No media refs (weighting off): the key is tokenized as plain text, as before.
	ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", "", "r1", "")
	ctx.PrefixMatchText = key
	tokens, err := router.tokenize(ctx, pods)
	require.NoError(t, err)
	assert.Equal(t, []byte(key), tokens)
	assert.Nil(t, ctx.PrefixMatchScore())

	// With a remote tokenizer the refs are ignored, so no call is made per text segment.
	remote := router
	remote.tokenizerPool = &mockTokenizerPool{tokenizer: router.tokenizer}
	ctx = mediaCtx(t, "r2", chatWithImage("What is this?", "https://x.com/a.jpg"))
	require.NotEmpty(t, ctx.PrefixMedia())
	tokens, err = remote.tokenize(ctx, pods)
	require.NoError(t, err)
	assert.Equal(t, []byte(ctx.PrefixText()), tokens)
	assert.Nil(t, ctx.PrefixMatchScore())
}

func TestPrefixCacheMediaWeighting_TokensCachedOnce(t *testing.T) {
	router, pods := newMediaTestRouter(t)
	counting := &countingTokenizer{Tokenizer: router.tokenizer}
	router.tokenizer = counting
	ctx := mediaCtx(t, "r1", chatWithImage("What is this?", "https://x.com/a.jpg"))
	first, err := router.tokenize(ctx, pods)
	require.NoError(t, err)
	calls := counting.calls
	assert.Equal(t, 2, calls, "one call per text segment: before and after the image")
	second, err := router.tokenize(ctx, pods)
	require.NoError(t, err)
	assert.Equal(t, first, second)
	assert.Equal(t, calls, counting.calls, "the weighted tokens are reused for the rest of the decision")
	assert.NotNil(t, ctx.PrefixMatchScore())
	score, _ := ctx.PrefixScoreDetail().(*mediaScore)
	assert.NotNil(t, score, "the score is kept for logMediaMatch, which would otherwise tokenize again")
}

func TestPrefixCacheMediaWeighting_ManyImages(t *testing.T) {
	router, pods := newMediaTestRouter(t)
	var parts strings.Builder
	for i := range 256 {
		if i > 0 {
			parts.WriteByte(',')
		}
		fmt.Fprintf(&parts, `{"type":"image_url","image_url":{"url":"https://x.com/img/%d.jpg"}}`, i)
	}
	ctx := mediaCtx(t, "r1", `{"messages":[{"role":"user","content":[`+parts.String()+`]}]}`)
	require.Len(t, ctx.PrefixMedia(), 256)
	_, err := router.Route(ctx, pods)
	require.NoError(t, err)

	// The same request again fully matches its pod.
	again := mediaCtx(t, "r2", `{"messages":[{"role":"user","content":[`+parts.String()+`]}]}`)
	scores := scoresByPod(t, router, again, pods)
	assert.Equal(t, float64(100), scores[ctx.TargetPod().Name])
}

// countingTokenizer counts tokenize calls.
type countingTokenizer struct {
	tokenizer.Tokenizer
	calls int
}

func (c *countingTokenizer) TokenizeInputText(text string) ([]byte, error) {
	c.calls++
	return c.Tokenizer.TokenizeInputText(text)
}

func TestPrefixCacheMediaWeighting_SameMediaAfterOtherText(t *testing.T) {
	router, pods := newMediaTestRouter(t)
	body := func(system string) string {
		return `{"messages":[{"role":"system","content":"` + system + `"},{"role":"user","content":[` +
			`{"type":"video_url","video_url":{"url":"https://x.com/v.mp4"}},{"type":"text","text":"Summarize."}]}]}`
	}
	ctx1 := mediaCtx(t, "r1", body("You are a video assistant."))
	_, err := router.Route(ctx1, pods)
	require.NoError(t, err)
	holder := ctx1.TargetPod().Name

	// The engine caches the video after the text before it, so another system prompt means no
	// reuse: the match stops in the text and the video earns nothing.
	ctx2 := mediaCtx(t, "r2", body("You are a helpful assistant."))
	scores := scoresByPod(t, router, ctx2, pods)
	_, score2, err := mediaWeightedTokens(ctx2, router.tokenizer, ctx2.PrefixText(), ctx2.PrefixMedia())
	require.NoError(t, err)
	assert.LessOrEqual(t, scores[holder], float64(score2.percent(score2.media[0].start)))
}

func TestPrefixCacheMediaWeighting_CandidatesThenScores(t *testing.T) {
	router, pods := newMediaTestRouter(t)
	ctx1 := mediaCtx(t, "r1", chatWithImage("What animal is this?", "https://x.com/cat.jpg"))
	_, err := router.Route(ctx1, pods)
	require.NoError(t, err)
	holder := ctx1.TargetPod()

	// The candidate stage seeds the lookup; the blend's ScoreAll then reuses it, with the same
	// weighted scores a fresh lookup gives.
	ctx := mediaCtx(t, "r2", chatWithImage("What color is it?", "https://x.com/cat.jpg"))
	found := router.FindCandidates(ctx, pods, 2)
	require.Len(t, found, 1)
	assert.Equal(t, holder.Name, found[0].Name)
	seeded, _, err := router.CandidateScores(ctx, pods)
	require.NoError(t, err)
	require.NotNil(t, ctx.SeededPrefixMatch())
	reused, _, err := router.ScoreAll(ctx, pods)
	require.NoError(t, err)
	assert.Equal(t, seeded, reused)

	fresh := scoresByPod(t, router, mediaCtx(t, "r3", chatWithImage("What color is it?", "https://x.com/cat.jpg")), pods)
	for i, pod := range pods.All() {
		assert.Equal(t, fresh[pod.Name], reused[i], "pod %s", pod.Name)
	}
	assert.Equal(t, float64(ctx.SeededPrefixMatch().Matches[utils.GeneratePodKey(holder.Namespace, holder.Name)]), fresh[holder.Name])
	assert.Greater(t, fresh[holder.Name], float64(0))
}

// manyMediaScore is the score of a request with n media parts of two blocks each, every part
// after textBlocks blocks of text, followed by textBlocks more.
func manyMediaScore(n, textBlocks int) *mediaScore {
	spans := make([]mediaSpan, n)
	at := 0
	for i := range spans {
		at += textBlocks
		spans[i] = mediaSpan{start: at, end: at + 2, ratio: mediaRatio([]float64{0.25, 0.5, 0.75}[i%3])}
		at += 2
	}
	return newMediaScore(at+textBlocks, spans)
}

func TestMediaScore_ScorerMatchesPercent(t *testing.T) {
	for _, s := range []*mediaScore{
		newMediaScore(20, nil),
		newMediaScore(20, []mediaSpan{{10, 12, mediaRatio(0.25)}}),
		newMediaScore(30, []mediaSpan{{5, 7, mediaRatio(0.25)}, {7, 9, mediaRatio(0.75)}, {15, 17, mediaRatio(0.5)}}),
		manyMediaScore(256, 3),
	} {
		// In order, as a lookup asks.
		scorer := s.scorer()
		for depth := 1; depth <= s.blocks+1; depth++ {
			require.Equal(t, s.percent(depth), scorer(depth), "depth %d of %d", depth, s.blocks)
		}
		// Out of order still gives the same answers.
		scorer = s.scorer()
		for _, depth := range []int{s.blocks / 2, 1, s.blocks, 3, s.blocks / 3, s.blocks - 1, 0} {
			require.Equal(t, s.percent(depth), scorer(depth), "depth %d of %d", depth, s.blocks)
		}
	}
}

func TestMediaScore_ScorersAreIndependent(t *testing.T) {
	s := manyMediaScore(8, 4)
	a, b := s.scorer(), s.scorer()
	for depth := 1; depth <= s.blocks; depth++ {
		require.Equal(t, s.percent(depth), a(depth))
	}
	// a's cursor is at the end; b starts from the beginning.
	assert.Equal(t, s.percent(1), b(1))
	assert.Equal(t, s.percent(5), b(5))
}

// BenchmarkMediaScore scores every depth of one lookup over a request with 256 images, as
// seqSearchPrefix does under the index's read lock.
func BenchmarkMediaScore(b *testing.B) {
	s := manyMediaScore(256, 8)
	b.Run("binary-search", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			for depth := 1; depth <= s.blocks; depth++ {
				_ = s.percent(depth)
			}
		}
	})
	b.Run("cursor", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			score := s.scorer()
			for depth := 1; depth <= s.blocks; depth++ {
				_ = score(depth)
			}
		}
	})
}

func TestMediaScore_MediaMatched(t *testing.T) {
	s := newMediaScore(30, []mediaSpan{{5, 7, mediaRatio(0.25)}, {15, 17, mediaRatio(0.75)}})
	for depth, want := range map[int]int{0: 0, 5: 0, 6: 0, 7: 1, 16: 1, 17: 2, 30: 2} {
		assert.Equal(t, want, s.mediaMatched(depth), "depth %d", depth)
	}
}

func TestPrefixCacheMediaWeighting_Logs(t *testing.T) {
	router, pods := newMediaTestRouter(t)
	_, err := router.Route(mediaCtx(t, "r1", chatWithImage("What animal is this?", "https://x.com/cat.jpg?X-Amz-Date=1&X-Amz-Signature=a")), pods)
	require.NoError(t, err)

	logs := capturePrebleKlog(t, "4")
	// The same image, re-signed: the target held it.
	_, err = router.Route(mediaCtx(t, "r2", chatWithImage("What color is it?", "https://x.com/cat.jpg?X-Amz-Date=2&X-Amz-Signature=b")), pods)
	require.NoError(t, err)
	// Another image: the target held only the text before it.
	_, err = router.Route(mediaCtx(t, "r3", chatWithImage("What color is it?", "https://x.com/dog.jpg")), pods)
	require.NoError(t, err)
	// No media.
	plain := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", "just text", "r4", "")
	_, err = router.Route(plain, pods)
	require.NoError(t, err)

	lines := strings.Split(logs(), "\n")
	line := func(event, requestID string) string {
		for _, l := range lines {
			if strings.Contains(l, `"`+event+`"`) && strings.Contains(l, `request_id="`+requestID+`"`) {
				return l
			}
		}
		return ""
	}
	route2 := line("prefix_cache_route", "r2")
	assert.Contains(t, route2, "media_weighted=true")
	assert.Contains(t, route2, "media_parts=1")
	match2 := line("prefix_cache_media_match", "r2")
	assert.Contains(t, match2, "media_parts=1")
	assert.Contains(t, match2, "matched_media_parts=1", "the re-signed image was held")
	assert.Contains(t, match2, `match_ended="text_after_media_0"`, "only the new question missed")
	assert.Contains(t, match2, "pods_holding_prefix=1")
	assert.Contains(t, match2, "media=1/1", "the holder is listed with its media parts")
	match3 := line("prefix_cache_media_match", "r3")
	assert.Contains(t, match3, "matched_media_parts=0", "another image on the same host is not held")
	assert.Contains(t, match3, `match_ended="media_0_missed"`, "the text before the image was held, the image was not")
	weighted2 := line("prefix_cache_media_weighted", "r2")
	assert.Contains(t, weighted2, "media_parts=1")
	assert.Contains(t, weighted2, "block_size=")
	assert.Contains(t, weighted2, "weight=", "each part is listed with its blocks and weight")
	assert.NotContains(t, weighted2, "cat.jpg", "a part is logged by its identity hash, not its URL")
	assert.NotContains(t, weighted2, "X-Amz", "a signed URL stays out of the log")
	assert.NotContains(t, logs(), `"prefix_hashes"`, "the per-block hash dump is gone")
	route4 := line("prefix_cache_route", "r4")
	assert.Contains(t, route4, "media_weighted=false")
	assert.Contains(t, route4, "media_parts=0")
	assert.Empty(t, line("prefix_cache_media_match", "r4"), "no media, no media line")
}

func TestMediaScore_MatchEnded(t *testing.T) {
	s := newMediaScore(30, []mediaSpan{{5, 7, mediaRatio(0.25)}, {15, 17, mediaRatio(0.75)}})
	for depth, want := range map[int]string{
		0:  "none",
		3:  "text_before_media_0",
		5:  "media_0_missed",
		6:  "inside_media_0",
		7:  "text_before_media_1",
		15: "media_1_missed",
		16: "inside_media_1",
		17: "text_after_media_1",
		29: "text_after_media_1",
		30: "full",
	} {
		assert.Equal(t, want, s.matchEnded(depth), "depth %d", depth)
	}
	assert.Equal(t, "text", newMediaScore(10, nil).matchEnded(4), "a key without media")
}

func TestMediaScore_TextBlocks(t *testing.T) {
	s := newMediaScore(30, []mediaSpan{{5, 7, mediaRatio(0.25)}, {15, 17, mediaRatio(0.75)}})
	assert.Equal(t, 26, s.textBlocks())
	assert.Equal(t, 10, newMediaScore(10, nil).textBlocks())
}

func TestDescribeMediaParts(t *testing.T) {
	s := newMediaScore(10, []mediaSpan{{2, 4, mediaRatio(0.25)}})
	got := describeMediaParts([]types.MediaRef{{ID: 0xabc, Weight: 0.25}}, s)
	assert.Equal(t, []string{"#0 id=0000000000000abc blocks=[2,4) weight=0.25"}, got)
}

func TestPrefixCacheMediaWeighting_MediaLogsOnlyAtV4(t *testing.T) {
	router, pods := newMediaTestRouter(t)
	logs := capturePrebleKlog(t, "0")
	_, err := router.Route(mediaCtx(t, "r1", chatWithImage("What animal is this?", "https://x.com/cat.jpg")), pods)
	require.NoError(t, err)
	out := logs()
	assert.NotContains(t, out, "prefix_cache_route", "the routing decision itself logs only at V(4)")
	assert.NotContains(t, out, "prefix_cache_media_weighted", "the key layout dump runs only at V(4)")
	assert.NotContains(t, out, "prefix_cache_media_match", "the extra lookup runs only at V(4)")

	logs = capturePrebleKlog(t, "4")
	_, err = router.Route(mediaCtx(t, "r2", chatWithImage("What animal is this?", "https://x.com/cat.jpg")), pods)
	require.NoError(t, err)
	out = logs()
	assert.Contains(t, out, `"prefix_cache_route" request_id="r2"`, "the routing decision appears at V(4)")
	assert.Contains(t, out, "media_weighted=true", "the route line carries the media fields")
	assert.Contains(t, out, `"prefix_cache_media_weighted" request_id="r2"`, "the key layout dump appears at V(4)")
	assert.Contains(t, out, `"prefix_cache_media_match" request_id="r2"`, "the match detail appears at V(4)")
}

func TestPrefixCacheMediaWeighting_WeighsMedia(t *testing.T) {
	router, _ := newMediaTestRouter(t)
	withMedia := mediaCtx(t, "r1", chatWithImage("What is this?", "https://x.com/a.jpg"))
	assert.True(t, router.weighsMedia(withMedia))
	assert.Equal(t, 1, router.weightedMediaParts(withMedia))

	noMedia := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", "text", "r2", "")
	assert.False(t, router.weighsMedia(noMedia))
	assert.Zero(t, router.weightedMediaParts(noMedia))

	remote := router
	remote.tokenizerPool = &mockTokenizerPool{tokenizer: router.tokenizer}
	assert.False(t, remote.weighsMedia(withMedia), "a remote tokenizer matches media as text")
	assert.Zero(t, remote.weightedMediaParts(withMedia))
}
