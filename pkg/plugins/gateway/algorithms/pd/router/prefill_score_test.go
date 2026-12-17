/*
Copyright 2024 The Aibrix Team.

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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/prefill"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/selector"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/configprofiles"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

// scorePrefillWithDefaultPolicy runs scorePrefillPods using the router's configured prefill policy (tests / benchmarks).
func scorePrefillWithDefaultPolicy(r *pdRouter, ctx *types.RoutingContext, pods []*v1.Pod) (map[string]*Scores, float64, []uint64) {
	return r.scorePrefillPods(ctx, pods, r.prefillPolicy)
}

func TestScorePrefillPods(t *testing.T) {
	tests := []struct {
		name         string
		pods         []*v1.Pod
		message      string
		expectScores int // number of scores expected
	}{
		{
			name: "basic scoring with pods",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Labels: map[string]string{PDRoleSetIdentifier: "roleset1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2", Labels: map[string]string{PDRoleSetIdentifier: "roleset2"}}},
			},
			message:      "test message",
			expectScores: 2,
		},
		{
			name: "multiple pods same roleset",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Labels: map[string]string{PDRoleSetIdentifier: "roleset1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2", Labels: map[string]string{PDRoleSetIdentifier: "roleset1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod3", Labels: map[string]string{PDRoleSetIdentifier: "roleset2"}}},
			},
			message:      "test message",
			expectScores: 2, // Should have 2 rolesets
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create router with real dependencies
			r := &pdRouter{
				prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
				prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
				prefillRequestTracker: pd.NewPrefillRequestTracker(),
			}

			// Create routing context
			ctx := &types.RoutingContext{
				Message: tt.message,
			}

			// Call the function
			scores, maxScore, prefixHashes := scorePrefillWithDefaultPolicy(r, ctx, tt.pods)

			// Verify basic functionality
			assert.Equal(t, tt.expectScores, len(scores), "number of scores should match")
			assert.GreaterOrEqual(t, maxScore, 0.0, "max score should be non-negative")
			assert.NotNil(t, prefixHashes, "prefix hashes should not be nil")
		})
	}
}

type errorPrefillPolicy struct {
	err error
}

func (p *errorPrefillPolicy) Prepare(_ *types.RoutingContext, _ []*v1.Pod, _ map[string]struct{}) (pd.PrefillScorer, error) {
	return nil, p.err
}

func (p *errorPrefillPolicy) Name() string { return "error_policy" }

func TestScorePrefillPods_PrefixCachePolicy(t *testing.T) {
	ctx := types.NewRoutingContext(context.Background(), "pd", "model", "hello world", "req-1", "user")

	pod := func(name, roleset string) *v1.Pod { return makePDPod(name, roleset, "", nil) }

	t.Run("pod with higher prefix match wins within roleset", func(t *testing.T) {
		tbl := prefixcacheindexer.NewPrefixHashTable()
		tracker := pd.NewPrefillRequestTracker()

		// Seed pod1 using the same token representation that prepare() uses (character tokenizer).
		tok := tokenizer.NewCharacterTokenizer()
		tokens, err := tok.TokenizeInputText(ctx.Message)
		assert.NoError(t, err)
		_, hashes := tbl.MatchPrefix(tokens, ctx.Model, nil)
		tbl.AddPrefix(hashes, ctx.Model, utils.GeneratePodKey("", "pod1"))

		r := &pdRouter{
			prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), tbl),
			prefixCacheIndexer:    tbl,
			prefillRequestTracker: tracker,
		}

		scores, _, _ := scorePrefillWithDefaultPolicy(r, ctx, []*v1.Pod{pod("pod1", "rs1"), pod("pod2", "rs1")})
		assert.Len(t, scores, 1, "one roleset")
		assert.Equal(t, "pod1", scores["rs1"].Pod.Name, "pod1 has higher cache match and should win")
	})

	t.Run("prefix match is not credited to a same-named pod in another namespace", func(t *testing.T) {
		tbl := prefixcacheindexer.NewPrefixHashTable()
		tok := tokenizer.NewCharacterTokenizer()
		tokens, err := tok.TokenizeInputText(ctx.Message)
		assert.NoError(t, err)
		_, hashes := tbl.MatchPrefix(tokens, ctx.Model, nil)
		tbl.AddPrefix(hashes, ctx.Model, utils.GeneratePodKey("ns-a", "pod1"))

		r := &pdRouter{
			prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), tbl),
			prefixCacheIndexer:    tbl,
			prefillRequestTracker: pd.NewPrefillRequestTracker(),
		}

		inNamespace := func(namespace string) *v1.Pod {
			p := pod("pod1", "rs1")
			p.Namespace = namespace
			return p
		}
		// Candidates are shuffled before scoring and a tie keeps the first one seen, so
		// repeat to make sure ns-a wins on its match rather than on the shuffle.
		for i := 0; i < 20; i++ {
			scores, _, _ := scorePrefillWithDefaultPolicy(r, ctx, []*v1.Pod{inNamespace("ns-b"), inNamespace("ns-a")})
			require.Len(t, scores, 1)
			require.Equal(t, "ns-a", scores["rs1"].Pod.Namespace, "only ns-a/pod1 holds the prefix")
		}
	})

	t.Run("pod with fewer requests wins when cache matches are equal", func(t *testing.T) {
		tbl := prefixcacheindexer.NewPrefixHashTable()
		tracker := pd.NewPrefillRequestTracker()
		addRequests(tracker, "pod2", 5)

		r := &pdRouter{
			prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), tbl),
			prefixCacheIndexer:    tbl,
			prefillRequestTracker: tracker,
		}

		scores, _, _ := scorePrefillWithDefaultPolicy(r, ctx, []*v1.Pod{pod("pod1", "rs1"), pod("pod2", "rs1")})
		assert.Len(t, scores, 1)
		assert.Equal(t, "pod1", scores["rs1"].Pod.Name, "pod1 has fewer requests and should win")
	})

	t.Run("stddev filter skips pods with too many requests", func(t *testing.T) {
		tbl := prefixcacheindexer.NewPrefixHashTable()
		tracker := pd.NewPrefillRequestTracker()
		// pod1: 0 requests, pod2: 1000 requests — pod2 should be well above mean+k*stddev
		addRequests(tracker, "pod2", 1000)

		r := &pdRouter{
			prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), tbl),
			prefixCacheIndexer:    tbl,
			prefillRequestTracker: tracker,
		}

		scores, _, _ := scorePrefillWithDefaultPolicy(r, ctx, []*v1.Pod{pod("pod1", "rs1"), pod("pod2", "rs1")})
		assert.Len(t, scores, 1)
		assert.Equal(t, "pod1", scores["rs1"].Pod.Name, "pod2 filtered by stddev, pod1 should win")
	})

	t.Run("multiple rolesets return one winner per roleset", func(t *testing.T) {
		tbl := prefixcacheindexer.NewPrefixHashTable()
		r := &pdRouter{
			prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), tbl),
			prefixCacheIndexer:    tbl,
			prefillRequestTracker: pd.NewPrefillRequestTracker(),
		}

		pods := []*v1.Pod{pod("p1", "rs1"), pod("p2", "rs1"), pod("p3", "rs2")}
		scores, _, _ := scorePrefillWithDefaultPolicy(r, ctx, pods)
		assert.Len(t, scores, 2, "two rolesets")
		assert.Contains(t, scores, "rs1")
		assert.Contains(t, scores, "rs2")
	})

	t.Run("prefix hashes are returned", func(t *testing.T) {
		tbl := prefixcacheindexer.NewPrefixHashTable()
		r := &pdRouter{
			prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), tbl),
			prefixCacheIndexer:    tbl,
			prefillRequestTracker: pd.NewPrefillRequestTracker(),
		}

		_, _, hashes := scorePrefillWithDefaultPolicy(r, ctx, []*v1.Pod{pod("pod1", "rs1")})
		assert.NotNil(t, hashes, "prefix cache policy should return prefix hashes")
	})

	t.Run("empty pod list returns empty scores", func(t *testing.T) {
		tbl := prefixcacheindexer.NewPrefixHashTable()
		r := &pdRouter{
			prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), tbl),
			prefixCacheIndexer:    tbl,
			prefillRequestTracker: pd.NewPrefillRequestTracker(),
		}

		scores, maxScore, _ := scorePrefillWithDefaultPolicy(r, ctx, []*v1.Pod{})
		assert.Empty(t, scores)
		assert.Equal(t, float64(1), maxScore)
	})

	t.Run("prepare error is logged and scoring returns no result", func(t *testing.T) {
		var logs bytes.Buffer
		klog.LogToStderr(false)
		klog.SetOutput(&logs)
		defer func() {
			klog.Flush()
			klog.SetOutput(io.Discard)
			klog.LogToStderr(true)
		}()

		prepareErr := errors.New("tokenization failed")
		r := &pdRouter{
			prefillPolicy:         &errorPrefillPolicy{err: prepareErr},
			prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
			prefillRequestTracker: pd.NewPrefillRequestTracker(),
		}

		scores, maxScore, hashes := scorePrefillWithDefaultPolicy(r, ctx, []*v1.Pod{pod("pod1", "rs1")})
		klog.Flush()

		assert.Nil(t, scores)
		assert.Zero(t, maxScore)
		assert.Nil(t, hashes)
		assert.Contains(t, logs.String(), "prefill scorer preparation failed")
		assert.Contains(t, logs.String(), "request_id")
		assert.Contains(t, logs.String(), ctx.RequestID)
		assert.Contains(t, logs.String(), "policy")
		assert.Contains(t, logs.String(), "error_policy")
		assert.Contains(t, logs.String(), prepareErr.Error())
	})
}

func TestScorePrefillPods_NilPolicyFallback(t *testing.T) {
	ctx := types.NewRoutingContext(context.Background(), "pd", "model", "hello world", "req-1", "user")
	pod := func(name, roleset string) *v1.Pod { return makePDPod(name, roleset, "", nil) }

	t.Run("falls back to router prefill policy", func(t *testing.T) {
		tracker := pd.NewPrefillRequestTracker()
		addRequests(tracker, "pod2", 5)

		r := &pdRouter{
			prefillPolicy:         pd.NewLeastRequestPrefillPolicy(),
			prefillRequestTracker: tracker,
		}

		scores, _, _ := r.scorePrefillPods(ctx, []*v1.Pod{pod("pod1", "rs1"), pod("pod2", "rs1")}, nil)
		assert.Len(t, scores, 1)
		assert.Equal(t, "pod1", scores["rs1"].Pod.Name)
	})

	t.Run("falls back to prefix_cache when router policy is nil", func(t *testing.T) {
		tracker := pd.NewPrefillRequestTracker()
		addRequests(tracker, "pod2", 5)

		r := &pdRouter{prefillRequestTracker: tracker}

		scores, _, _ := r.scorePrefillPods(ctx, []*v1.Pod{pod("pod1", "rs1"), pod("pod2", "rs1")}, nil)
		assert.Len(t, scores, 1)
		assert.Equal(t, "pod1", scores["rs1"].Pod.Name)
	})
}

func TestScorePrefillPods_LeastRequestPolicy(t *testing.T) {
	ctx := types.NewRoutingContext(context.Background(), "pd", "model", "hello world", "req-1", "user")

	pod := func(name, roleset string) *v1.Pod { return makePDPod(name, roleset, "", nil) }

	makeRouter := func(tracker *pd.PrefillRequestTracker) *pdRouter {
		return &pdRouter{
			prefillPolicy:         pd.NewLeastRequestPrefillPolicy(),
			prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
			prefillRequestTracker: tracker,
		}
	}

	t.Run("pod with fewer requests wins within roleset", func(t *testing.T) {
		tracker := pd.NewPrefillRequestTracker()
		addRequests(tracker, "pod2", 5)

		scores, _, _ := scorePrefillWithDefaultPolicy(makeRouter(tracker), ctx, []*v1.Pod{pod("pod1", "rs1"), pod("pod2", "rs1")})
		assert.Len(t, scores, 1)
		assert.Equal(t, "pod1", scores["rs1"].Pod.Name, "pod1 (0 reqs) should beat pod2 (5 reqs)")
	})

	t.Run("multiple rolesets each pick their least-loaded pod", func(t *testing.T) {
		tracker := pd.NewPrefillRequestTracker()
		addRequests(tracker, "pod2", 3) // rs1: pod1=0, pod2=3 → pod1 wins
		addRequests(tracker, "pod3", 1) // rs2: pod3=1, pod4=0 → pod4 wins

		pods := []*v1.Pod{pod("pod1", "rs1"), pod("pod2", "rs1"), pod("pod3", "rs2"), pod("pod4", "rs2")}
		scores, _, _ := scorePrefillWithDefaultPolicy(makeRouter(tracker), ctx, pods)
		assert.Len(t, scores, 2)
		assert.Equal(t, "pod1", scores["rs1"].Pod.Name)
		assert.Equal(t, "pod4", scores["rs2"].Pod.Name)
	})

	t.Run("stddev filter skips pods with too many requests", func(t *testing.T) {
		tracker := pd.NewPrefillRequestTracker()
		addRequests(tracker, "pod2", 1000)

		scores, _, _ := scorePrefillWithDefaultPolicy(makeRouter(tracker), ctx, []*v1.Pod{pod("pod1", "rs1"), pod("pod2", "rs1")})
		assert.Len(t, scores, 1)
		assert.Equal(t, "pod1", scores["rs1"].Pod.Name, "pod2 filtered by stddev")
	})

	t.Run("prefix hashes are nil", func(t *testing.T) {
		_, _, hashes := scorePrefillWithDefaultPolicy(makeRouter(pd.NewPrefillRequestTracker()), ctx, []*v1.Pod{pod("pod1", "rs1")})
		assert.Nil(t, hashes, "least_request policy should not return prefix hashes")
	})

	t.Run("single pod is always selected", func(t *testing.T) {
		scores, _, _ := scorePrefillWithDefaultPolicy(makeRouter(pd.NewPrefillRequestTracker()), ctx, []*v1.Pod{pod("solo", "rs1")})
		assert.Len(t, scores, 1)
		assert.Equal(t, "solo", scores["rs1"].Pod.Name)
	})

	t.Run("empty pod list returns empty scores", func(t *testing.T) {
		scores, maxScore, hashes := scorePrefillWithDefaultPolicy(makeRouter(pd.NewPrefillRequestTracker()), ctx, []*v1.Pod{})
		assert.Empty(t, scores)
		assert.Equal(t, float64(1), maxScore)
		assert.Nil(t, hashes)
	})

	t.Run("score equals raw request count", func(t *testing.T) {
		tracker := pd.NewPrefillRequestTracker()
		addRequests(tracker, "pod1", 3)
		addRequests(tracker, "pod2", 7)

		scores, maxScore, _ := scorePrefillWithDefaultPolicy(makeRouter(tracker), ctx,
			[]*v1.Pod{pod("pod1", "rs1"), pod("pod2", "rs2")})
		assert.Equal(t, float64(3), scores["rs1"].Score)
		assert.Equal(t, float64(7), scores["rs2"].Score)
		assert.Equal(t, float64(7), maxScore)
	})
}

func TestLoadImbalanceSelectPrefillPod(t *testing.T) {
	tests := []struct {
		name              string
		readyPods         []*v1.Pod
		podRequestCount   map[string]int32
		expectImbalance   bool
		expectTargetPod   string
		expectTargetInSet []string // For cases where multiple pods have same min count
	}{
		{
			name: "no imbalance - equal request counts",
			readyPods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod3"}},
			},
			podRequestCount: map[string]int32{
				"pod1": 5,
				"pod2": 5,
				"pod3": 5,
			},
			expectImbalance: false,
			expectTargetPod: "",
		},
		{
			name: "no imbalance - difference within threshold",
			readyPods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod3"}},
			},
			podRequestCount: map[string]int32{
				"pod1": 10,
				"pod2": 15,
				"pod3": 20,
			},
			expectImbalance: false,
			expectTargetPod: "",
		},
		{
			name: "imbalance detected - difference exceeds threshold",
			readyPods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod3"}},
			},
			podRequestCount: map[string]int32{
				"pod1": 5,
				"pod2": 40,
				"pod3": 45,
			},
			expectImbalance: true,
			expectTargetPod: "pod1",
		},
		{
			name: "imbalance with multiple pods at minimum",
			readyPods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod3"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod4"}},
			},
			podRequestCount: map[string]int32{
				"pod1": 2,
				"pod2": 2,
				"pod3": 50,
				"pod4": 45,
			},
			expectImbalance:   true,
			expectTargetInSet: []string{"pod1", "pod2"},
		},
		{
			name: "empty pod request count",
			readyPods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}},
			},
			podRequestCount: map[string]int32{},
			expectImbalance: false,
			expectTargetPod: "",
		},
		{
			name: "single pod",
			readyPods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}},
			},
			podRequestCount: map[string]int32{
				"pod1": 10,
			},
			expectImbalance: false,
			expectTargetPod: "",
		},
		{
			name: "zero requests vs high requests",
			readyPods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}},
			},
			podRequestCount: map[string]int32{
				"pod1": 0,
				"pod2": 50,
			},
			expectImbalance: true,
			expectTargetPod: "pod1",
		},
	}

	r := &pdRouter{}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			targetPod, imbalance := r.loadImbalanceSelectPrefillPod(tt.readyPods, byPodKey(tt.readyPods, tt.podRequestCount), aibrixPrefillLoadImbalanceMinSpread)

			assert.Equal(t, tt.expectImbalance, imbalance, "imbalance detection should match expected")

			if tt.expectImbalance {
				assert.NotNil(t, targetPod, "target pod should not be nil when imbalance is detected")
				if tt.expectTargetPod != "" {
					assert.Equal(t, tt.expectTargetPod, targetPod.Name, "target pod should match expected")
				} else if len(tt.expectTargetInSet) > 0 {
					assert.Contains(t, tt.expectTargetInSet, targetPod.Name, "target pod should be one of the expected pods")
				}
			} else {
				assert.Nil(t, targetPod, "target pod should be nil when no imbalance is detected")
			}
		})
	}
}

// tokenLoadTestConfig has no fixed per-request cost, so a text-only request's
// charge is exactly len(body)/4 and the assertions below can be read off the bodies.
var tokenLoadTestConfig = pd.TokenLoadConfig{KVWeight: 0.5, RequestCost: 0, TTL: 0}

// newTokenLoadTestRouter builds a pd router on the token_load policy whose
// prefill calls go through client, mirroring NewPDRouter's wiring of the
// tracker into the policy and the executor.
func newTokenLoadTestRouter(t *testing.T, client *http.Client) (*pdRouter, *pd.TokenLoadTracker) {
	t.Helper()
	return newTokenLoadTestRouterWithConfig(t, client, tokenLoadTestConfig)
}

func newTokenLoadTestRouterWithConfig(t *testing.T, client *http.Client, cfg pd.TokenLoadConfig) (*pdRouter, *pd.TokenLoadTracker) {
	t.Helper()
	installTokenLoadDefaults(t, cfg)
	tokenLoad := pd.NewTokenLoadTrackerWithConfig(cfg)
	tracker := pd.NewPrefillRequestTracker()
	r := &pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewTokenLoadPrefillPolicy(tokenLoad),
		decodePolicy:          pd.LoadBalancingDecodePolicy{},
		prefillRequestTracker: tracker,
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		tokenLoadTracker:      tokenLoad,
		httpClient:            client,
		prefixUpdateCh:        make(chan prefixUpdateJob, 1024),
		selectionCounts:       map[string]int64{},
	}
	r.podSelector = selector.NewDefaultSelector(r.filterPrefillDecodePods)
	r.prefillExecutor = prefill.NewDefaultExecutor(client, tracker, prefill.WithTokenLoadTracker(tokenLoad))
	return r, tokenLoad
}

// installTokenLoadDefaults mirrors a tracker configuration into the PD half of
// the process default table. In production the environment supplies both; the
// token_load fixtures configure the tracker directly, so the request-side
// defaults have to follow it for the charge to match the fixture.
func installTokenLoadDefaults(t *testing.T, cfg pd.TokenLoadConfig) {
	t.Helper()
	restore := types.DefaultRoutingOverrides()
	next := *restore
	next.PD.TokenLoad = types.PDTokenLoadOverrides{
		KVWeight:    cfg.KVWeight,
		RequestCost: cfg.RequestCost,
		TTL:         cfg.TTL,
		SessionTTL:  cfg.SessionTTL,
	}
	types.SetDefaultRoutingOverrides(&next)
	t.Cleanup(func() { types.SetDefaultRoutingOverrides(restore) })
}

// tokenLoadRequest builds a vLLM chat request whose body is padded to exactly
// bodyBytes bytes, i.e. bodyBytes/4 estimated prompt tokens.
func tokenLoadRequest(t *testing.T, requestID string, bodyBytes int) *types.RoutingContext {
	t.Helper()
	const frame = `{"messages":[{"role":"user","content":""}],"stream":true}`
	require.Greater(t, bodyBytes, len(frame))
	body := strings.Replace(frame, `"content":""`, `"content":"`+strings.Repeat("x", bodyBytes-len(frame))+`"`, 1)
	require.Len(t, body, bodyBytes)

	ctx := types.NewRoutingContext(context.Background(), "pd", "token-load-model", "x", requestID, "user")
	ctx.Engine = "vllm"
	ctx.ReqPath = testChatCompletionsPath
	ctx.ReqBody = []byte(body)
	return ctx
}

// TestPDRouter_TokenLoadChargesMediaAwareEstimate pins the call site: the
// prefill ledger must use the media-aware prompt estimate rather than charging
// an inline image by its base64 size (#3092).
func TestPDRouter_TokenLoadChargesMediaAwareEstimate(t *testing.T) {
	r, tokenLoad := newTokenLoadTestRouter(t, &http.Client{})
	payload := "data:image/png;base64," + strings.Repeat("A", 64*1024)
	body := []byte(`{"model":"token-load-model","messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"` + payload + `"}}]}],"stream":true}`)

	ctx := types.NewRoutingContext(context.Background(), "pd", "token-load-model", "hi", "media", "user")
	t.Cleanup(ctx.Delete)
	ctx.Engine = "vllm"
	ctx.ReqPath = testChatCompletionsPath
	ctx.ReqBody = body
	pod := burstPod("prefill-media", "prefill", "127.0.0.1")

	r.chargeTokenLoad(ctx, pod, r.prefillPolicy, nil)

	want := float64(pd.EstimatePromptTokens(body))
	active, _ := tokenLoad.GetLoad(utils.GeneratePodKey(pod.Namespace, pod.Name))
	assert.Equal(t, want, active)
	assert.Less(t, active, float64(len(body)/4), "base64 payload must not dominate the charge")
}

// TestPDRouter_TokenLoadChargesResponsesMediaAwareEstimate pins the same call
// site for Responses API input_image parts (#3641).
func TestPDRouter_TokenLoadChargesResponsesMediaAwareEstimate(t *testing.T) {
	r, tokenLoad := newTokenLoadTestRouter(t, &http.Client{})
	payload := "data:image/png;base64," + strings.Repeat("A", 64*1024)
	body := []byte(`{"model":"token-load-model","input":[{"role":"user","content":[{"type":"input_image","image_url":"` + payload + `"}]}],"stream":true}`)

	ctx := types.NewRoutingContext(context.Background(), "pd", "token-load-model", "hi", "responses-media", "user")
	t.Cleanup(ctx.Delete)
	ctx.Engine = "vllm"
	ctx.ReqPath = pd.ResponsesPath
	ctx.ReqBody = body
	pod := burstPod("prefill-responses-media", "prefill", "127.0.0.1")

	r.chargeTokenLoad(ctx, pod, r.prefillPolicy, nil)

	want := float64(pd.EstimatePromptTokens(body))
	active, _ := tokenLoad.GetLoad(utils.GeneratePodKey(pod.Namespace, pod.Name))
	assert.Equal(t, want, active)
	assert.Less(t, active, float64(len(body)/4), "Responses base64 payload must not dominate the charge")
}

// TestPDRouter_TokenLoadChargesResponsesFileMediaAwareEstimate pins the call
// site for Responses API input_file parts (#3662).
func TestPDRouter_TokenLoadChargesResponsesFileMediaAwareEstimate(t *testing.T) {
	r, tokenLoad := newTokenLoadTestRouter(t, &http.Client{})
	payload := "data:application/pdf;base64," + strings.Repeat("A", 64*1024)
	body := []byte(`{"model":"token-load-model","input":[{"role":"user","content":[{"type":"input_file","file_data":"` + payload + `"}]}],"stream":true}`)

	ctx := types.NewRoutingContext(context.Background(), "pd", "token-load-model", "hi", "responses-file", "user")
	t.Cleanup(ctx.Delete)
	ctx.Engine = "vllm"
	ctx.ReqPath = pd.ResponsesPath
	ctx.ReqBody = body
	pod := burstPod("prefill-responses-file", "prefill", "127.0.0.1")

	r.chargeTokenLoad(ctx, pod, r.prefillPolicy, nil)

	want := float64(pd.EstimatePromptTokens(body))
	active, _ := tokenLoad.GetLoad(utils.GeneratePodKey(pod.Namespace, pod.Name))
	assert.Equal(t, want, active)
	assert.Less(t, active, float64(len(body)/4), "Responses file payload must not dominate the charge")
}

// waitForActiveTokens polls until the sum of active tokens over pods equals
// want, i.e. until the in-flight prefills charged so far are all visible.
func waitForActiveTokens(t *testing.T, tracker *pd.TokenLoadTracker, pods []*v1.Pod, want float64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		total := 0.0
		for _, pod := range pods {
			active, _ := tracker.GetLoad(utils.GeneratePodKey(pod.Namespace, pod.Name))
			total += active
		}
		if total == want {
			return
		}
		require.Truef(t, time.Now().Before(deadline), "active tokens stuck at %g, want %g", total, want)
		time.Sleep(2 * time.Millisecond)
	}
}

// TestPDRouter_TokenLoadSpreadsByPromptCost holds one long prefill open and
// then routes two short prompts. Under least_request the second short prompt
// would go to the pod holding the long one (both pods have one request);
// under token_load both short prompts go to the other pod because two short
// prompts cost far less than one long one. The test then walks the charge
// through its lifecycle: prefill return releases the active part, request
// completion (the cache.RequestTracker callback) releases the resident KV.
func TestPDRouter_TokenLoadSpreadsByPromptCost(t *testing.T) {
	const (
		longBytes  = 40_000 // 10_000 tokens
		shortBytes = 400    // 100 tokens
	)
	prefillPods := []*v1.Pod{
		burstPod("prefill-0", "prefill", "127.0.0.1"),
		burstPod("prefill-1", "prefill", "127.0.0.2"),
	}
	decodePod := burstPod("decode-0", "decode", "127.0.0.100")
	podList := &utils.PodArray{Pods: append(append([]*v1.Pod{}, prefillPods...), decodePod)}

	gate := make(chan struct{})
	r, tokenLoad := newTokenLoadTestRouter(t, &http.Client{Transport: &gatedTransport{gate: gate}})

	longCtx := tokenLoadRequest(t, "long", longBytes)
	shortCtxs := []*types.RoutingContext{
		tokenLoadRequest(t, "short-0", shortBytes),
		tokenLoadRequest(t, "short-1", shortBytes),
	}

	errs := make(chan error, 3)
	go func() { _, err := r.Route(longCtx, podList); errs <- err }()
	waitForActiveTokens(t, tokenLoad, prefillPods, longBytes/4)

	for i, ctx := range shortCtxs {
		go func(ctx *types.RoutingContext) { _, err := r.Route(ctx, podList); errs <- err }(ctx)
		waitForActiveTokens(t, tokenLoad, prefillPods, longBytes/4+float64(i+1)*shortBytes/4)
	}

	// While everything is held: the long prompt is alone on its pod and both
	// short prompts share the other one. (The routing contexts are still owned
	// by the parked Route calls, so the ledger is what is inspected here.)
	longPod, shortPod := prefillPods[0].Name, prefillPods[1].Name
	if active, _ := tokenLoad.GetLoad(burstPodKey(longPod)); active != longBytes/4 {
		longPod, shortPod = shortPod, longPod
	}
	active, kv := tokenLoad.GetLoad(burstPodKey(longPod))
	assert.Equal(t, float64(longBytes/4), active)
	assert.Equal(t, float64(longBytes/4), kv)
	active, kv = tokenLoad.GetLoad(burstPodKey(shortPod))
	assert.Equal(t, float64(2*shortBytes/4), active)
	assert.Equal(t, float64(2*shortBytes/4), kv)

	// Prefill calls return: active charges drop, KV stays resident.
	close(gate)
	for i := 0; i < 3; i++ {
		require.NoError(t, <-errs)
	}
	assert.Equal(t, longPod, longCtx.RespHeaders[HeaderPrefillTargetPod])
	for _, ctx := range shortCtxs {
		assert.Equalf(t, shortPod, ctx.RespHeaders[HeaderPrefillTargetPod], "%s must avoid the pod holding the long prompt", ctx.RequestID)
	}
	for _, pod := range prefillPods {
		active, kv := tokenLoad.GetLoad(utils.GeneratePodKey(pod.Namespace, pod.Name))
		assert.Equalf(t, float64(0), active, "%s active tokens after prefill returned", pod.Name)
		assert.Greaterf(t, kv, float64(0), "%s kv tokens must stay resident until completion", pod.Name)
	}
	assert.Equal(t, float64(0.5*longBytes/4), tokenLoad.GetPriority(burstPodKey(longPod)), "only weighted KV is left")

	// Request completion via the cache.RequestTracker callbacks clears the KV charge. Completion
	// carries the request's routing context (as the gateway does) so the release matches the
	// charge's TrackerKey; an unknown request id with a nil context is still a harmless no-op.
	r.DoneRequestCount(longCtx, longCtx.RequestID, longCtx.Model, 0)
	r.DoneRequestTrace(shortCtxs[0], shortCtxs[0].RequestID, longCtx.Model, 0, 0, 0)
	r.DoneRequestCount(nil, "never-routed", longCtx.Model, 0)
	_, kv = tokenLoad.GetLoad(burstPodKey(longPod))
	assert.Equal(t, float64(0), kv)
	_, kv = tokenLoad.GetLoad(burstPodKey(shortPod))
	assert.Equal(t, float64(shortBytes/4), kv, "short-1 has not completed yet")

	r.DoneRequestCount(shortCtxs[1], shortCtxs[1].RequestID, longCtx.Model, 0)
	_, kv = tokenLoad.GetLoad(burstPodKey(shortPod))
	assert.Equal(t, float64(0), kv)
	assert.Equal(t, int64(0), r.AddRequestCount(longCtx, "long", longCtx.Model))
}

// failingTransport fails every prefill call.
type failingTransport struct{}

func (failingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, errors.New("prefill pod unreachable")
}

// TestPDRouter_TokenLoadReleasedOnPrefillFailure checks that a failed prefill
// leaves nothing charged: the executor releases the active part when the
// call returns and Route's error path releases the rest.
func TestPDRouter_TokenLoadReleasedOnPrefillFailure(t *testing.T) {
	prefillPod := burstPod("prefill-0", "prefill", "127.0.0.1")
	podList := &utils.PodArray{Pods: []*v1.Pod{prefillPod, burstPod("decode-0", "decode", "127.0.0.100")}}
	r, tokenLoad := newTokenLoadTestRouter(t, &http.Client{Transport: failingTransport{}})

	_, err := r.Route(tokenLoadRequest(t, "doomed", 4000), podList)
	require.Error(t, err)

	active, kv := tokenLoad.GetLoad(utils.GeneratePodKey(prefillPod.Namespace, prefillPod.Name))
	assert.Equal(t, float64(0), active)
	assert.Equal(t, float64(0), kv)
	assert.Equal(t, 0, r.prefillRequestTracker.GetPrefillRequestCountsForPod(utils.GeneratePodKey(prefillPod.Namespace, prefillPod.Name)))
}

// TestPDRouter_TokenLoadChargedOnlyForTokenLoadPolicy checks that the tracker
// is left alone when another policy scores the request, and that
// routingConfig can switch a request to token_load on a router whose env
// default is a different policy.
func TestPDRouter_TokenLoadChargedOnlyForTokenLoadPolicy(t *testing.T) {
	prefillPod := burstPod("prefill-0", "prefill", "127.0.0.1")
	decodePod := burstPod("decode-0", "decode", "127.0.0.100")
	readyPods := []*v1.Pod{prefillPod, decodePod}

	gate := make(chan struct{})
	close(gate) // prefill returns immediately
	r, tokenLoad := newTokenLoadTestRouter(t, &http.Client{Transport: &gatedTransport{gate: gate}})
	r.prefillPolicy = pd.NewLeastRequestPrefillPolicy()

	_, _, err := r.filterPrefillDecodePods(tokenLoadRequest(t, "least-request", 4000), readyPods)
	require.NoError(t, err)
	active, kv := tokenLoad.GetLoad(utils.GeneratePodKey(prefillPod.Namespace, prefillPod.Name))
	assert.Equal(t, float64(0), active, "least_request must not charge the token-load tracker")
	assert.Equal(t, float64(0), kv)

	ctx := tokenLoadRequest(t, "via-routing-config", 4000)
	ctx.ConfigProfile = &types.ResolvedConfigProfile{
		RoutingConfig: json.RawMessage(fmt.Sprintf(`{"prefillScorePolicy":%q}`, pd.PrefillScorePolicyTokenLoad)),
		Routing:       configprofiles.ParseRoutingConfig(json.RawMessage(fmt.Sprintf(`{"prefillScorePolicy":%q}`, pd.PrefillScorePolicyTokenLoad))),
	}
	pre, _, err := r.effectiveScorePolicies(ctx)
	require.NoError(t, err)
	assert.Equal(t, pd.PrefillScorePolicyTokenLoad, pre.Name())

	_, _, err = r.filterPrefillDecodePods(ctx, readyPods)
	require.NoError(t, err)
	active, kv = tokenLoad.GetLoad(utils.GeneratePodKey(prefillPod.Namespace, prefillPod.Name))
	assert.Equal(t, float64(1000), active, "token_load selected through routingConfig charges the tracker")
	assert.Equal(t, float64(1000), kv)
}

// hybridTestMessage is 40 characters, i.e. 10 prefix blocks under the
// character tokenizer and the default 4-byte block, so a pod seeded with the
// first n blocks reports a 10·n % match.
const hybridTestMessage = "0123456789abcdefghijklmnopqrstuvwxyzABCD"

// hybridTokenLoadTestConfig is tokenLoadTestConfig with session tracking on.
var hybridTokenLoadTestConfig = pd.TokenLoadConfig{KVWeight: 0.5, RequestCost: 0, TTL: 0, SessionTTL: 30 * time.Minute}

// newHybridCacheLoadTestRouter is newTokenLoadTestRouter on the
// hybrid_cache_load policy over a private prefix table. Nothing drains
// prefixUpdateCh, so the table only ever holds what a test seeds into it.
// The policy reads the discount factor and the minimum match from the
// request's resolved overrides, so the fixture installs them as the process
// defaults for the duration of the test.
func newHybridCacheLoadTestRouter(t *testing.T, client *http.Client, cfg pd.HybridCacheLoadConfig) (*pdRouter, *pd.TokenLoadTracker, *prefixcacheindexer.PrefixHashTable) {
	t.Helper()
	installTokenLoadDefaults(t, hybridTokenLoadTestConfig)
	restore := types.DefaultRoutingOverrides()
	next := *restore
	next.PD.HybridCacheLoadFactor = cfg.Factor
	next.PD.MinMatchPct = cfg.MinMatchPct
	types.SetDefaultRoutingOverrides(&next)
	t.Cleanup(func() { types.SetDefaultRoutingOverrides(restore) })

	r, tokenLoad := newTokenLoadTestRouterWithConfig(t, client, hybridTokenLoadTestConfig)
	table := prefixcacheindexer.NewPrefixHashTable()
	r.prefixCacheIndexer = table
	r.prefillPolicy = pd.NewHybridCacheLoadPrefillPolicy(tokenizer.NewCharacterTokenizer(), table, tokenLoad)
	return r, tokenLoad, table
}

// seedHybridPrefix records the first matchPct percent of hybridTestMessage
// as resident on the burst pod named pod for model.
func seedHybridPrefix(t *testing.T, table *prefixcacheindexer.PrefixHashTable, model, pod string, matchPct int) {
	t.Helper()
	_, hashes := table.MatchPrefix([]byte(hybridTestMessage), model, nil)
	require.Len(t, hashes, 10)
	table.AddPrefix(hashes[:len(hashes)*matchPct/100], model, burstPodKey(pod))
}

// hybridRequest is tokenLoadRequest with the prefix-matchable message and an
// optional session header.
func hybridRequest(t *testing.T, requestID string, bodyBytes int, sessionID string) *types.RoutingContext {
	t.Helper()
	ctx := tokenLoadRequest(t, requestID, bodyBytes)
	ctx.Message = hybridTestMessage
	if sessionID != "" {
		ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: sessionID}
	}
	return ctx
}

func openGateClient() *http.Client {
	gate := make(chan struct{})
	close(gate)
	return &http.Client{Transport: &gatedTransport{gate: gate}}
}

// TestPDRouter_HybridCacheLoadFollowsPrefixOnIdlePods: both pods idle, one
// holds half the prompt. The request goes there and is charged only for the
// half the pod has to compute.
func TestPDRouter_HybridCacheLoadFollowsPrefixOnIdlePods(t *testing.T) {
	prefillPods := []*v1.Pod{
		burstPod("prefill-0", "prefill", "127.0.0.1"),
		burstPod("prefill-1", "prefill", "127.0.0.2"),
	}
	podList := &utils.PodArray{Pods: append(append([]*v1.Pod{}, prefillPods...), burstPod("decode-0", "decode", "127.0.0.100"))}
	r, tokenLoad, table := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5})

	ctx := hybridRequest(t, "warm", 4000, "") // 1000 estimated prompt tokens
	seedHybridPrefix(t, table, ctx.Model, "prefill-1", 50)

	_, err := r.Route(ctx, podList)
	require.NoError(t, err)
	assert.Equal(t, "prefill-1", ctx.RespHeaders[HeaderPrefillTargetPod])
	active, kv := tokenLoad.GetLoad(burstPodKey("prefill-1"))
	assert.Equal(t, float64(0), active, "prefill has returned")
	assert.Equal(t, float64(500), kv, "only the uncached half of the prompt is charged")
	_, kv = tokenLoad.GetLoad(burstPodKey("prefill-0"))
	assert.Equal(t, float64(0), kv)
}

// TestPDRouter_HybridCacheLoadLoadOutweighsPrefix: the pod holding the whole
// prompt is also holding a long prefill, so the idle pod wins and is charged
// the full prompt.
func TestPDRouter_HybridCacheLoadLoadOutweighsPrefix(t *testing.T) {
	prefillPods := []*v1.Pod{
		burstPod("prefill-0", "prefill", "127.0.0.1"),
		burstPod("prefill-1", "prefill", "127.0.0.2"),
	}
	podList := &utils.PodArray{Pods: append(append([]*v1.Pod{}, prefillPods...), burstPod("decode-0", "decode", "127.0.0.100"))}
	r, tokenLoad, table := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5})

	ctx := hybridRequest(t, "cold", 4000, "")
	seedHybridPrefix(t, table, ctx.Model, "prefill-1", 100)
	tokenLoad.AcquirePrefill("long", burstPodKey("prefill-1"), 10000)

	_, err := r.Route(ctx, podList)
	require.NoError(t, err)
	assert.Equal(t, "prefill-0", ctx.RespHeaders[HeaderPrefillTargetPod])
	_, kv := tokenLoad.GetLoad(burstPodKey("prefill-0"))
	assert.Equal(t, float64(1000), kv)
}

// TestPDRouter_HybridCacheLoadSessionDelta: consecutive turns of one session
// are charged for their growth only; another session pays for its whole
// prompt.
func TestPDRouter_HybridCacheLoadSessionDelta(t *testing.T) {
	prefillPod := burstPod("prefill-0", "prefill", "127.0.0.1")
	podList := &utils.PodArray{Pods: []*v1.Pod{prefillPod, burstPod("decode-0", "decode", "127.0.0.100")}}
	r, tokenLoad, _ := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5})

	steps := []struct {
		requestID string
		bodyBytes int
		sessionID string
		wantKV    float64 // cumulative resident KV on the pod
		why       string
	}{
		{"s1-turn-1", 4000, "s1", 1000, "first turn: whole prompt"},
		{"s1-turn-2", 6000, "s1", 1500, "second turn: 500 new tokens"},
		{"s1-turn-3", 6400, "s1", 1600, "third turn: 100 new tokens"},
		{"s2-turn-1", 4000, "s2", 2600, "another session: whole prompt"},
		{"anonymous", 4000, "", 3600, "no session header: whole prompt"},
	}
	for _, step := range steps {
		_, err := r.Route(hybridRequest(t, step.requestID, step.bodyBytes, step.sessionID), podList)
		require.NoError(t, err)
		_, kv := tokenLoad.GetLoad(utils.GeneratePodKey(prefillPod.Namespace, prefillPod.Name))
		assert.Equalf(t, step.wantKV, kv, "%s: %s", step.requestID, step.why)
	}
}

// TestPDRouter_HybridCacheLoadMinMatch: a 30 % match is treated as no match
// once AIBRIX_MIN_MATCH_PCT-style threshold is above it, so the charge is
// the whole prompt whichever pod wins; without the threshold the matching
// pod wins and pays for 70 %.
func TestPDRouter_HybridCacheLoadMinMatch(t *testing.T) {
	prefillPods := []*v1.Pod{
		burstPod("prefill-0", "prefill", "127.0.0.1"),
		burstPod("prefill-1", "prefill", "127.0.0.2"),
	}
	podList := &utils.PodArray{Pods: append(append([]*v1.Pod{}, prefillPods...), burstPod("decode-0", "decode", "127.0.0.100"))}

	for _, tc := range []struct {
		name    string
		minPct  float64
		wantPod string // "" when either pod may win
		wantKV  float64
	}{
		{"weak match counts by default", 0, "prefill-1", 700},
		{"weak match ignored above the threshold", 60, "", 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, tokenLoad, table := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5, MinMatchPct: tc.minPct})
			ctx := hybridRequest(t, "req", 4000, "")
			seedHybridPrefix(t, table, ctx.Model, "prefill-1", 30)

			_, err := r.Route(ctx, podList)
			require.NoError(t, err)
			selected := ctx.RespHeaders[HeaderPrefillTargetPod]
			if tc.wantPod != "" {
				assert.Equal(t, tc.wantPod, selected)
			}
			_, kv := tokenLoad.GetLoad(burstPodKey(selected))
			assert.Equal(t, tc.wantKV, kv)
		})
	}
}

// TestPDRouter_HybridCacheLoadViaRoutingConfig: a routingConfig switches a
// request on a token_load router to hybrid_cache_load, which charges too.
func TestPDRouter_HybridCacheLoadViaRoutingConfig(t *testing.T) {
	prefillPod := burstPod("prefill-0", "prefill", "127.0.0.1")
	readyPods := []*v1.Pod{prefillPod, burstPod("decode-0", "decode", "127.0.0.100")}
	r, tokenLoad := newTokenLoadTestRouter(t, openGateClient())
	r.prefixCacheIndexer = prefixcacheindexer.NewPrefixHashTable()

	ctx := hybridRequest(t, "via-routing-config", 4000, "")
	ctx.ConfigProfile = &types.ResolvedConfigProfile{
		RoutingConfig: json.RawMessage(fmt.Sprintf(`{"prefillScorePolicy":%q}`, pd.PrefillScorePolicyHybridCacheLoad)),
		Routing:       configprofiles.ParseRoutingConfig(json.RawMessage(fmt.Sprintf(`{"prefillScorePolicy":%q}`, pd.PrefillScorePolicyHybridCacheLoad))),
	}
	pre, _, err := r.effectiveScorePolicies(ctx)
	require.NoError(t, err)
	assert.Equal(t, pd.PrefillScorePolicyHybridCacheLoad, pre.Name())

	_, _, err = r.filterPrefillDecodePods(ctx, readyPods)
	require.NoError(t, err)
	active, kv := tokenLoad.GetLoad(utils.GeneratePodKey(prefillPod.Namespace, prefillPod.Name))
	assert.Equal(t, float64(1000), active)
	assert.Equal(t, float64(1000), kv)
}

// prefillCandidates scores one prefill pod per roleset with the given in-flight
// counts at the shipped sigma of 2 and returns the names of the pods kept.
func prefillCandidates(t *testing.T, counts []int) map[string]bool {
	t.Helper()
	ctx := types.NewRoutingContext(context.Background(), RouterPD, "model", "hello world", "req-load-cap", "user")
	t.Cleanup(ctx.Delete)
	ctx.SetRoutingOverrides(&types.RoutingOverrides{PrefixCache: types.PrefixCacheOverrides{StandardDeviationFactor: 2}})

	tracker := pd.NewPrefillRequestTracker()
	pods := make([]*v1.Pod, 0, len(counts))
	for i, cnt := range counts {
		name := fmt.Sprintf("prefill-%d", i)
		pods = append(pods, makePDPod(name, fmt.Sprintf("roleset-%d", i), "", nil))
		addRequests(tracker, name, cnt)
	}
	r := &pdRouter{
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefillRequestTracker: tracker,
	}
	scores, _, _ := r.scorePrefillPods(ctx, pods, nil)
	kept := map[string]bool{}
	for _, score := range scores {
		kept[score.Pod.Name] = true
	}
	return kept
}

func TestScorePrefillPods_LoadCapSkipsHotPodInSmallPool(t *testing.T) {
	// [12,0,0,0]: mean 3, sample stddev 6, so the stddev threshold is 15 and can
	// never be reached by 4 pods. The cap is 1.5×(3+1) = 6.
	kept := prefillCandidates(t, []int{12, 0, 0, 0})
	assert.False(t, kept["prefill-0"], "a pod far above the others is skipped")
	assert.Len(t, kept, 3)

	// Two pods, where the stddev filter can never fire: [6,0] has cap 6 and keeps
	// both, [7,0] has cap 6.75 and skips the busy pod.
	assert.Len(t, prefillCandidates(t, []int{6, 0}), 2, "a lead at the cap is not skipped")
	kept = prefillCandidates(t, []int{7, 0})
	assert.False(t, kept["prefill-0"], "the cap works for a two-pod pool")
	assert.Len(t, kept, 1)
}

func TestScorePrefillPods_LoadCapKeepsIdleAndEvenPools(t *testing.T) {
	assert.Len(t, prefillCandidates(t, []int{0, 0, 0, 0}), 4, "an idle pool keeps every pod")
	assert.Len(t, prefillCandidates(t, []int{1, 0, 0, 0}), 4, "the +1 keeps a single in-flight prefill from tripping the cap")
	assert.Len(t, prefillCandidates(t, []int{6, 2, 2, 2}), 4, "a moderate lead stays within the cap of 6")
	assert.Len(t, prefillCandidates(t, []int{6, 6, 6, 6}), 4, "an evenly loaded pool keeps every pod")
}

func TestScorePrefillPods_LoadCapFactorIsConfigurable(t *testing.T) {
	defer func(f float64) { aibrixPrefillLoadCapFactor = f }(aibrixPrefillLoadCapFactor)

	aibrixPrefillLoadCapFactor = 4 // cap 4×(3+1) = 16
	assert.Len(t, prefillCandidates(t, []int{12, 0, 0, 0}), 4, "a looser cap keeps the busy pod")

	aibrixPrefillLoadCapFactor = 1.25 // cap 1.25×(3+1) = 5
	kept := prefillCandidates(t, []int{6, 2, 2, 2})
	assert.False(t, kept["prefill-0"], "a tighter cap skips a smaller lead")
	assert.Len(t, kept, 3)
}

// The factor is read from the environment once at package init, so the wiring is
// checked in a child test binary started with the variable set.
func TestPrefillLoadCapFactorReadFromEnv(t *testing.T) {
	if os.Getenv("AIBRIX_TEST_PREFILL_LOAD_CAP_CHILD") == "1" {
		assert.Equal(t, 3.0, aibrixPrefillLoadCapFactor)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPrefillLoadCapFactorReadFromEnv$")
	cmd.Env = append(os.Environ(),
		"AIBRIX_TEST_PREFILL_LOAD_CAP_CHILD=1",
		"AIBRIX_PREFILL_LOAD_CAP_FACTOR=3",
	)
	out, err := cmd.CombinedOutput()
	assert.NoError(t, err, "child test failed:\n%s", out)
}

// TestPDPrefillImbalance_SameNamedPodsInTwoNamespaces checks that in-flight prefill
// requests on one pod are not merged with a same-named pod in another namespace, so
// the load-imbalance check still sees the idle pod and selects it.
func TestPDPrefillImbalance_SameNamedPodsInTwoNamespaces(t *testing.T) {
	teamA := sameNamedPDPod("team-a", "10.0.0.1", "rs-a")
	teamB := sameNamedPDPod("team-b", "10.0.0.2", "rs-b")
	pods := []*v1.Pod{teamB, teamA}

	tracker := pd.NewPrefillRequestTracker()
	busy := int(aibrixPrefillLoadImbalanceMinSpread) + 1
	for i := 0; i < busy; i++ {
		tracker.AddPrefillRequest(fmt.Sprintf("req-%d", i), utils.GeneratePodKey(teamB.Namespace, teamB.Name))
	}

	r := &pdRouter{}
	targetPod, imbalanced := r.loadImbalanceSelectPrefillPod(pods,
		tracker.GetPrefillRequestCountsForPods(pods), aibrixPrefillLoadImbalanceMinSpread)
	require.True(t, imbalanced, "team-b/worker-0 is busy and team-a/worker-0 is idle")
	require.NotNil(t, targetPod)
	assert.Equal(t, "team-a", targetPod.Namespace)
}
