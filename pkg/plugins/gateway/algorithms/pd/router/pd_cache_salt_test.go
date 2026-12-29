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

package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPDCacheSaltIsolation(t *testing.T) {
	const model = "qwen-pd"
	prompt := strings.Repeat("shared system prompt template ", 8)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cmpl-1","choices":[{"text":"ok"}],"kv_transfer_params":{"do_remote_prefill":true,"remote_block_ids":[[1]],"remote_engine_id":"e0","remote_host":"127.0.0.1","remote_port":5600}}`))
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	port := u.Port()

	ready := []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
	makePod := func(rs, role, name, ip string) *v1.Pod {
		labels := map[string]string{PDRoleSetIdentifier: rs, PDRoleIdentifier: role, LLMEngineIdentifier: VLLMEngine}
		if role == PDRolePrefill {
			labels[constants.ModelLabelPort] = port
		}
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, Labels: labels},
			Status:     v1.PodStatus{Phase: v1.PodRunning, PodIP: ip, Conditions: ready},
		}
	}
	makePair := func(rs, pName, dName, dIP string) []*v1.Pod {
		return []*v1.Pod{makePod(rs, PDRolePrefill, pName, "127.0.0.1"), makePod(rs, PDRoleDecode, dName, dIP)}
	}
	newCtx := func(reqID, salt string) *types.RoutingContext {
		ctx := types.NewRoutingContext(context.Background(), RouterPD, model, prompt, reqID, "")
		ctx.Engine, ctx.ReqPath, ctx.PrefixMatchText, ctx.CacheSalt = VLLMEngine, "/v1/chat/completions", prompt, &salt
		ctx.ReqBody = []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"` + prompt + `"}],"cache_salt":"` + salt + `"}`)
		return ctx
	}

	tok := tokenizer.NewCharacterTokenizer()
	tokens, err := tok.TokenizeInputText(prompt)
	require.NoError(t, err)

	t.Run("cross_salt_steers_to_busy_prefill_and_writes_unsalted_hashes", func(t *testing.T) {
		table := prefixcacheindexer.NewPrefixHashTable()
		raw, err := NewPDRouterWithCacheAndPrefixIndexer(cache.NewForTest(), table)
		require.NoError(t, err)
		r := raw.(*pdRouter)

		rsA := makePair("rs-a", "prefill-a", "decode-a", "127.0.0.11")
		rsB := makePair("rs-b", "prefill-b", "decode-b", "127.0.0.12")

		ctxA := newCtx("req-a", "tenant-a")
		defer ctxA.Delete()
		_, err = r.Route(ctxA, &utils.PodArray{Pods: rsA})
		require.NoError(t, err)
		require.Eventually(t, func() bool { return table.Len() > 0 }, time.Second, 5*time.Millisecond)

		keyA := utils.GeneratePodKey("default", "prefill-a")
		r.prefillRequestTracker.AddPrefillRequest("inflight-a", keyA)
		defer r.prefillRequestTracker.RemovePrefillRequest("inflight-a")

		ctxB := newCtx("req-b", "tenant-b")
		defer ctxB.Delete()
		_, err = r.Route(ctxB, &utils.PodArray{Pods: append(append([]*v1.Pod{}, rsA...), rsB...)})
		require.NoError(t, err)

		unsalted, _ := table.MatchPrefixScored(tokens, model, "", map[string]struct{}{keyA: {}}, nil)
		saltedA, _ := table.MatchPrefixScored(tokens, model, "tenant-a", map[string]struct{}{keyA: {}}, nil)
		t.Logf("shared table on prefill-a after tenant-a PD route: unsalted=%d%% tenant-a=%d%%; tenant-b target=%s",
			unsalted[keyA], saltedA[keyA], ctxB.RespHeaders[HeaderPrefillTargetPod])

		require.Equal(t, 0, unsalted[keyA], "salted PD request wrote unsalted hashes into the shared table")
		require.Equal(t, 100, saltedA[keyA], "salted PD request did not record its own salt's hashes")
		require.Equal(t, "prefill-b", ctxB.RespHeaders[HeaderPrefillTargetPod], "tenant-b was steered to busy prefill-a")
	})

	t.Run("candidate_stage_scores_salted_roleset_at_zero", func(t *testing.T) {
		table := prefixcacheindexer.NewPrefixHashTable()
		raw, err := NewPDRouterWithCacheAndPrefixIndexer(cache.NewForTest(), table)
		require.NoError(t, err)
		r := raw.(*pdRouter)

		_, unsaltedHashes := table.MatchPrefixScored(tokens, model, "", nil, nil)
		_, tenantAHashes := table.MatchPrefixScored(tokens, model, "tenant-a", nil, nil)
		key0, key1, key2 := "default/prefill-0", "default/prefill-1", "default/prefill-2"
		table.AddPrefix(unsaltedHashes, model, key0)
		table.AddPrefix(unsaltedHashes, model, key1)
		table.AddPrefix(tenantAHashes, model, key2)

		fleet := append(append(
			makePair("rs-0", "prefill-0", "decode-0", "127.0.0.20"),
			makePair("rs-1", "prefill-1", "decode-1", "127.0.0.21")...),
			makePair("rs-2", "prefill-2", "decode-2", "127.0.0.22")...,
		)

		const trials = 20
		kept2 := 0
		var seeded0, seeded2 int
		for i := 0; i < trials; i++ {
			ctx := newCtx("req-cand", "tenant-a")
			kept, _ := r.SelectCandidates(ctx, fleet, 2)
			if i == 0 && ctx.SeededPrefixMatch() != nil {
				seeded0 = ctx.SeededPrefixMatch().Matches[key0]
				seeded2 = ctx.SeededPrefixMatch().Matches[key2]
			}
			for _, p := range kept {
				if p.Name == "prefill-2" {
					kept2++
					break
				}
			}
			ctx.Delete()
		}
		t.Logf("SeededPrefixMatch for tenant-a: unsalted prefill-0=%d%%, salted prefill-2=%d%%; prefill-2 kept in %d/%d calls",
			seeded0, seeded2, kept2, trials)
		require.Equal(t, 100, seeded2)
		require.Equal(t, trials, kept2)
	})
}
