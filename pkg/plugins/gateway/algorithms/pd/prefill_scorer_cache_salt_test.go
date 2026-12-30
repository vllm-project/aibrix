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
	"fmt"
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

func TestPDPrefixMatch_CacheSaltIsolation(t *testing.T) {
	tok := tokenizer.NewCharacterTokenizer()
	table := prefixcacheindexer.NewPrefixHashTable()

	podA := utils.GeneratePodKey(testNamespace, "prefill-a")
	podB := utils.GeneratePodKey(testNamespace, "prefill-b")
	podU := utils.GeneratePodKey(testNamespace, "prefill-unsalted")
	pods := []*v1.Pod{
		tokenLoadTestPod("prefill-a"),
		tokenLoadTestPod("prefill-b"),
		tokenLoadTestPod("prefill-unsalted"),
	}
	podKeys := []string{podA, podB, podU}
	reqCnts := []float64{0, 0, 0}
	ready := map[string]struct{}{podA: {}, podB: {}, podU: {}}
	idxByPod := map[string]int{podA: 0, podB: 1, podU: 2}

	tokens, err := tok.TokenizeInputText(hybridTestMessage)
	require.NoError(t, err)
	_, hashesA := table.MatchPrefixScored(tokens, testModelName, "tenant-a", nil, nil)
	_, hashesB := table.MatchPrefixScored(tokens, testModelName, "tenant-b", nil, nil)
	_, hashesU := table.MatchPrefixScored(tokens, testModelName, "", nil, nil)
	table.AddPrefix(hashesA, testModelName, podA)
	table.AddPrefix(hashesB, testModelName, podB)
	table.AddPrefix(hashesU, testModelName, podU)

	newCtx := func(parsed *string, rawBody string) *types.RoutingContext {
		ctx := types.NewRoutingContext(context.Background(), "pd", testModelName, hybridTestMessage, "req-salt", "")
		ctx.CacheSalt = parsed
		if rawBody != "" {
			ctx.ReqBody = []byte(rawBody)
		}
		return ctx
	}
	ptr := func(s string) *string { return &s }

	cases := []struct {
		name     string
		parsed   *string
		rawBody  string
		wantPod  string
		wantHash []uint64
		missPods []string
	}{
		{
			name:     "gateway parsed tenant-a",
			parsed:   ptr("tenant-a"),
			wantPod:  podA,
			wantHash: hashesA,
			missPods: []string{podB, podU},
		},
		{
			name:     "body fallback tenant-b",
			rawBody:  `{"model":"m","cache_salt":"tenant-b","messages":[]}`,
			wantPod:  podB,
			wantHash: hashesB,
			missPods: []string{podA, podU},
		},
		{
			name:     "gateway parsed unsalted overrides body",
			parsed:   ptr(""),
			rawBody:  `{"model":"m","cache_salt":"tenant-a","messages":[]}`,
			wantPod:  podU,
			wantHash: hashesU,
			missPods: []string{podA, podB},
		},
		{
			name:     "unsalted without gateway parse",
			rawBody:  `{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
			wantPod:  podU,
			wantHash: hashesU,
			missPods: []string{podA, podB},
		},
	}

	scorerListPolicy, err := ResolvePrefillScorerList("prefix_cache:5,least_request:4", func() PrefillScorePolicy {
		return NewPrefixCachePrefillPolicy(tok, table)
	})
	require.NoError(t, err)

	policies := []struct {
		name   string
		policy PrefillScorePolicy
	}{
		{name: PrefillScorePolicyPrefixCache, policy: NewPrefixCachePrefillPolicy(tok, table)},
		{
			name:   PrefillScorePolicyHybridCacheLoad,
			policy: NewHybridCacheLoadPrefillPolicy(tok, table, newTokenLoadTracker(TokenLoadConfig{KVWeight: 0.5}, nil)),
		},
		{name: PrefillScorePolicyConductor, policy: NewConductorPrefillPolicy(tok, table, nil, NewConductorPrefillPolicyConfig())},
		{name: scorerListPolicy.Name(), policy: scorerListPolicy},
	}

	assertScores := func(t *testing.T, polName string, scorer PrefillScorer, wantPod string, missPods []string) {
		t.Helper()
		hitIdx := idxByPod[wantPod]
		hitScore := scorer.ScorePod(pods[hitIdx], 0, 1)
		if polName == PrefillScorePolicyPrefixCache {
			assert.Equal(t, float64(0), hitScore)
		}
		if pms, ok := scorer.(PrefixMatchScorer); ok {
			assert.Equal(t, 100, pms.PrefixMatchPercent(wantPod))
		}
		var blended, pairing []float64
		batchScorer, isBatch := scorer.(BatchPrefillScorer)
		if isBatch {
			blended, pairing = batchScorer.ScorePods(pods, podKeys, reqCnts, 1)
		}
		for _, miss := range missPods {
			missIdx := idxByPod[miss]
			missScore := scorer.ScorePod(pods[missIdx], 0, 1)
			assert.Less(t, hitScore, missScore, "matched pod %s must score strictly better than %s", wantPod, miss)
			if polName == PrefillScorePolicyPrefixCache {
				assert.Equal(t, float64(10), missScore)
			}
			if pms, ok := scorer.(PrefixMatchScorer); ok {
				assert.Equal(t, 0, pms.PrefixMatchPercent(miss))
			}
			if isBatch {
				assert.Less(t, blended[hitIdx], blended[missIdx])
				assert.Less(t, pairing[hitIdx], pairing[missIdx])
			}
		}
	}

	for _, pol := range policies {
		seedable, ok := pol.policy.(PrefixSeedablePrefillPolicy)
		require.True(t, ok, "policy %s should be seedable", pol.name)
		for _, tc := range cases {
			t.Run(pol.name+"/seeded/"+tc.name, func(t *testing.T) {
				ctx := newCtx(tc.parsed, tc.rawBody)
				defer ctx.Delete()

				matched, hashes, ok := seedable.SeedPrefixMatch(ctx, ready)
				require.True(t, ok)
				assert.Equal(t, map[string]int{tc.wantPod: 100}, matched)
				assert.Equal(t, tc.wantHash, hashes)

				scorer, err := pol.policy.Prepare(ctx, pods, ready)
				require.NoError(t, err)
				assert.Equal(t, tc.wantHash, scorer.PrefixHashes())
				assertScores(t, pol.name, scorer, tc.wantPod, tc.missPods)
			})

			t.Run(pol.name+"/unseeded/"+tc.name, func(t *testing.T) {
				ctx := newCtx(tc.parsed, tc.rawBody)
				defer ctx.Delete()

				scorer, err := pol.policy.Prepare(ctx, pods, ready)
				require.NoError(t, err)
				assert.Equal(t, tc.wantHash, scorer.PrefixHashes())
				assertScores(t, pol.name, scorer, tc.wantPod, tc.missPods)
			})
		}
	}
}

func TestPDPrefixMatch_SharedIndexInteroperability(t *testing.T) {
	tok := tokenizer.NewCharacterTokenizer()
	table := prefixcacheindexer.NewPrefixHashTable()
	policy := NewPrefixCachePrefillPolicy(tok, table)
	podKey := utils.GeneratePodKey(testNamespace, "shared-pod")
	pod := tokenLoadTestPod("shared-pod")
	ready := map[string]struct{}{podKey: {}}
	salt := "tenant-shared"

	tokens, err := tok.TokenizeInputText(hybridTestMessage)
	require.NoError(t, err)

	ctxPD := types.NewRoutingContext(context.Background(), "pd", testModelName, hybridTestMessage, "req-pd", "")
	ctxPD.CacheSalt = &salt
	defer ctxPD.Delete()
	scorer, err := policy.Prepare(ctxPD, []*v1.Pod{pod}, ready)
	require.NoError(t, err)
	table.AddPrefix(scorer.PrefixHashes(), testModelName, podKey)

	pcMatched, _ := table.MatchPrefixScored(tokens, testModelName, salt, ready, nil)
	assert.Equal(t, map[string]int{podKey: 100}, pcMatched)
	pcMiss, _ := table.MatchPrefixScored(tokens, testModelName, "other-tenant", ready, nil)
	assert.Empty(t, pcMiss)
	pcUnsalted, _ := table.MatchPrefixScored(tokens, testModelName, "", ready, nil)
	assert.Empty(t, pcUnsalted)

	otherSalt := "tenant-from-pc"
	_, otherHashes := table.MatchPrefixScored(tokens, testModelName, otherSalt, nil, nil)
	otherPod := utils.GeneratePodKey(testNamespace, "pc-pod")
	table.AddPrefix(otherHashes, testModelName, otherPod)
	ctxOther := types.NewRoutingContext(context.Background(), "pd", testModelName, hybridTestMessage, "req-other", "")
	ctxOther.CacheSalt = &otherSalt
	defer ctxOther.Delete()
	matched, _, ok := seedPDPrefixMatch(ctxOther, tok, table, map[string]struct{}{podKey: {}, otherPod: {}})
	require.True(t, ok)
	assert.Equal(t, map[string]int{otherPod: 100}, matched)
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

	for _, sz := range []struct {
		name  string
		bytes int
	}{
		{"4KiB", 4 << 10},
		{"128KiB", 128 << 10},
		{"4MiB", 4 << 20},
	} {
		prefix := `{"model":"test-model","messages":[{"role":"user","content":"`
		suffix := `"}]}`
		padLen := sz.bytes - len(prefix) - len(suffix)
		body := []byte(prefix + strings.Repeat("a", padLen) + suffix)

		for _, mode := range []struct {
			name   string
			parsed *string
		}{
			{"gateway_parsed_empty", &noSalt},
			{"body_fallback_nil", nil},
		} {
			b.Run(fmt.Sprintf("%s/%s", sz.name, mode.name), func(b *testing.B) {
				ctx := types.NewRoutingContext(context.Background(), "pd", testModelName, prompt, "bench-pd", "")
				ctx.CacheSalt = mode.parsed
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
			})
		}
	}
}
