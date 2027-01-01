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

package pd

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
)

type prefixCacheTestFixture struct {
	policy PrefillScorePolicy
	table  *prefixcacheindexer.PrefixHashTable
	pods   []*v1.Pod
	ready  map[string]struct{}
}

func newPrefixCacheTestFixture(t *testing.T, podNames ...string) *prefixCacheTestFixture {
	t.Helper()
	f := &prefixCacheTestFixture{
		table: prefixcacheindexer.NewPrefixHashTable(),
		ready: map[string]struct{}{},
	}
	f.policy = NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), f.table)
	for _, name := range podNames {
		f.pods = append(f.pods, tokenLoadTestPod(name))
		f.ready[utils.GeneratePodKey(testNamespace, name)] = struct{}{}
	}
	return f
}

// seedPrefix makes pod hold the first matchPct percent of hybridTestMessage.
func (f *prefixCacheTestFixture) seedPrefix(t *testing.T, pod string, matchPct int) {
	t.Helper()
	tokens, err := tokenizer.NewCharacterTokenizer().TokenizeInputText(hybridTestMessage)
	require.NoError(t, err)
	_, hashes := f.table.MatchPrefix(tokens, testModelName, nil)
	require.Len(t, hashes, 10)
	f.table.AddPrefix(hashes[:len(hashes)*matchPct/100], testModelName, utils.GeneratePodKey(testNamespace, pod))
}

// prepare resolves minMatchPct as the request's override, the way the PD router
// parks a profile's values on the request path; zero keeps the process default.
func (f *prefixCacheTestFixture) prepare(t *testing.T, minMatchPct float64) PrefillScorer {
	t.Helper()
	ctx := types.NewRoutingContext(context.Background(), "pd", testModelName, hybridTestMessage, "req-1", "")
	if minMatchPct > 0 {
		ctx.SetPDOverrides(&types.PDOverrides{MinMatchPct: minMatchPct})
	}
	scorer, err := f.policy.Prepare(ctx, f.pods, f.ready)
	require.NoError(t, err)
	return scorer
}

// TestPrefixCachePrefillPolicy_IncidentalMatchOutweighsLoad documents the
// default behaviour the minimum match exists for: a 10 % match on an
// otherwise busier pod beats an idle pod with no match, because the cache
// term spans 10.0 and the load term only 1.0.
func TestPrefixCachePrefillPolicy_IncidentalMatchOutweighsLoad(t *testing.T) {
	f := newPrefixCacheTestFixture(t, "idle", "magnet")
	f.seedPrefix(t, "magnet", 10)

	scorer := f.prepare(t, 0)
	assert.NotEmpty(t, scorer.PrefixHashes())
	idle := scorer.ScorePod(f.pods[0], 0, 4)
	magnet := scorer.ScorePod(f.pods[1], 4, 4)
	assert.Equal(t, float64(10), idle, "(100 - 0) × 0.1 + 0 / 4")
	assert.Equal(t, float64(10), magnet, "(100 - 10) × 0.1 + 4 / 4")
	assert.Less(t, scorer.ScorePod(f.pods[1], 3, 4), idle, "any match beats the whole load range short of saturation")
}

// TestPrefixCachePrefillPolicy_MinMatchClamp: with a threshold the incidental
// match is ignored, so the request follows the load; a match at the threshold
// still counts.
func TestPrefixCachePrefillPolicy_MinMatchClamp(t *testing.T) {
	f := newPrefixCacheTestFixture(t, "idle", "weak", "strong")
	f.seedPrefix(t, "weak", 10)
	f.seedPrefix(t, "strong", 30)

	scorer := f.prepare(t, 30)
	assert.Equal(t, float64(10), scorer.ScorePod(f.pods[0], 0, 4))
	assert.Equal(t, float64(10.25), scorer.ScorePod(f.pods[1], 1, 4), "a match below the threshold is no match, so load decides")
	assert.Equal(t, float64(7.25), scorer.ScorePod(f.pods[2], 1, 4), "a match at the threshold counts: (100 - 30) × 0.1 + 1 / 4")
}

func TestPrefixCachePrefillPolicy_DefaultHasNoThreshold(t *testing.T) {
	f := &prefixCacheTestFixture{table: prefixcacheindexer.NewPrefixHashTable(), ready: map[string]struct{}{utils.GeneratePodKey(testNamespace, "weak"): {}}}
	f.policy = NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), f.table)
	f.pods = []*v1.Pod{tokenLoadTestPod("weak")}
	f.seedPrefix(t, "weak", 10)

	scorer := f.prepare(t, 0)
	assert.Equal(t, float64(9), scorer.ScorePod(f.pods[0], 0, 1), "the plain constructor keeps every match")
}

func TestPrefixCachePrefillPolicy_CacheSalt(t *testing.T) {
	f := newPrefixCacheTestFixture(t, "unsalted", "tenant-a", "tenant-b")
	tokens, err := tokenizer.NewCharacterTokenizer().TokenizeInputText(hybridTestMessage)
	require.NoError(t, err)
	for i, salt := range []string{"", "tenant-a", "tenant-b"} {
		_, hashes := f.table.MatchPrefixScored(tokens, testModelName, salt, nil, nil)
		f.table.AddPrefix(hashes, testModelName, utils.GeneratePodKey(testNamespace, f.pods[i].Name))
	}

	ptr := func(s string) *string { return &s }
	seedable := f.policy.(PrefixSeedablePrefillPolicy)

	for _, tc := range []struct {
		name     string
		parsed   *string
		body     string
		wantSalt string
		wantIdx  int
	}{
		{"parsed unsalted ignores body", ptr(""), `{"cache_salt":"tenant-a"}`, "", 0},
		{"parsed tenant-a", ptr("tenant-a"), "", "tenant-a", 1},
		{"parsed other salt misses all", ptr("tenant-c"), "", "tenant-c", -1},
		{"unparsed body salt", nil, `{"cache_salt":"tenant-b"}`, "tenant-b", 2},
		{"unparsed unsalted", nil, `{}`, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newCtx := func() *types.RoutingContext {
				ctx := types.NewRoutingContext(context.Background(), "pd", testModelName, hybridTestMessage, "req-salt", "")
				ctx.CacheSalt = tc.parsed
				if tc.body != "" {
					ctx.ReqBody = []byte(tc.body)
				}
				t.Cleanup(ctx.Delete)
				return ctx
			}
			_, wantHashes := f.table.MatchPrefixScored(tokens, testModelName, tc.wantSalt, nil, nil)
			wantMatched := map[string]int{}
			if tc.wantIdx >= 0 {
				wantMatched[utils.GeneratePodKey(testNamespace, f.pods[tc.wantIdx].Name)] = 100
			}

			seededCtx := newCtx()
			matched, hashes, ok := seedable.SeedPrefixMatch(seededCtx, f.ready)
			require.True(t, ok)
			assert.Equal(t, wantMatched, matched)
			assert.Equal(t, wantHashes, hashes)
			seededScorer, err := f.policy.Prepare(seededCtx, f.pods, f.ready)
			require.NoError(t, err)

			unseededScorer, err := f.policy.Prepare(newCtx(), f.pods, f.ready)
			require.NoError(t, err)

			for _, scorer := range []PrefillScorer{seededScorer, unseededScorer} {
				assert.Equal(t, wantHashes, scorer.PrefixHashes())
				for i, pod := range f.pods {
					wantScore := float64(10)
					if i == tc.wantIdx {
						wantScore = 0
					}
					assert.Equal(t, wantScore, scorer.ScorePod(pod, 0, 1), pod.Name)
				}
			}
		})
	}
}

func BenchmarkPDSeedPrefixMatchUnsalted(b *testing.B) {
	tok := tokenizer.NewCharacterTokenizer()
	table := prefixcacheindexer.NewPrefixHashTable()
	prompt := strings.Repeat("unsalted pd benchmark prompt ", 32)
	tokens, err := tok.TokenizeInputText(prompt)
	if err != nil {
		b.Fatal(err)
	}
	podKey := utils.GeneratePodKey(testNamespace, "prefill-0")
	_, hashes := table.MatchPrefix(tokens, testModelName, nil)
	table.AddPrefix(hashes, testModelName, podKey)
	ready := map[string]struct{}{podKey: {}}
	noSalt := ""
	body := []byte(`{"model":"test-model","messages":[{"role":"user","content":"` + strings.Repeat("a", 4<<10) + `"}]}`)

	ctx := types.NewRoutingContext(context.Background(), "pd", testModelName, prompt, "bench-pd", "")
	ctx.CacheSalt = &noSalt
	ctx.ReqBody = body
	defer ctx.Delete()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		matched, outHashes, ok := seedPDPrefixMatch(ctx, tok, table, ready)
		if !ok || matched[podKey] != 100 || len(outHashes) == 0 {
			b.Fatalf("unexpected match: ok=%v matched=%v hashes=%d", ok, matched, len(outHashes))
		}
	}
}
