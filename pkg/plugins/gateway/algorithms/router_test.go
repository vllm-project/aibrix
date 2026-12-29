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

package routingalgorithms

import (
	"context"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/internal/routingtest"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/least"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/prefixcache"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/routeutil"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/vtc"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

const testModelName = "test-model"

// The fixtures live in internal/routingtest so the tests of the least and prefixcache packages
// can use them too. These aliases keep the test bodies in this package unchanged.
type po2FakeCache = routingtest.FakeCache

const (
	po2TestModel = routingtest.TestModel
	po2Namespace = routingtest.Namespace
)

var (
	newPod         = routingtest.NewPod
	newMockPodList = routingtest.NewMockPodList
	po2TestPods    = routingtest.TestPods
	po2PodKey      = routingtest.PodKey
	newPo2PodList  = routingtest.NewPodListWithPorts
)

var (
	sameNamedPod         = routingtest.SameNamedPod
	defaultNamespaceKeys = routingtest.DefaultNamespaceKeys
	getReadyPods         = routingtest.ReadyPods
)

func TestParseMultiRouterConfig(t *testing.T) {
	tests := []struct {
		name      string
		routerStr string
		want      *MultiRouterConfig
		wantErr   bool
	}{
		{
			name:      "Single router",
			routerStr: "prefix-cache",
			want: &MultiRouterConfig{
				Items: []RouterItem{
					{Name: "prefix-cache", Coefficient: 1},
				},
			},
			wantErr: false,
		},
		{
			name:      "Multiple routers without weight coefficients (defaults to 1)",
			routerStr: "prefix-cache,least-latency",
			want: &MultiRouterConfig{
				Items: []RouterItem{
					{Name: "prefix-cache", Coefficient: 1},
					{Name: "least-latency", Coefficient: 1},
				},
			},
			wantErr: false,
		},
		{
			name:      "Multiple routers with explicit weight coefficients",
			routerStr: "prefix-cache:6,least-latency:4",
			want: &MultiRouterConfig{
				Items: []RouterItem{
					{Name: "prefix-cache", Coefficient: 6},
					{Name: "least-latency", Coefficient: 4},
				},
			},
			wantErr: false,
		},
		{
			name:      "Multiple routers mixed (with and without weight coefficients)",
			routerStr: "prefix-cache:3,least-latency", // least-latency defaults to 1
			want: &MultiRouterConfig{
				Items: []RouterItem{
					{Name: "prefix-cache", Coefficient: 3},
					{Name: "least-latency", Coefficient: 1},
				},
			},
			wantErr: false,
		},
		{
			name:      "Skip router with 0 weight coefficient",
			routerStr: "prefix-cache:0,least-latency:10",
			want: &MultiRouterConfig{
				Items: []RouterItem{
					{Name: "least-latency", Coefficient: 10},
				},
			},
			wantErr: false,
		},
		{
			name:      "Empty string",
			routerStr: "",
			want:      nil,
			wantErr:   true,
		},
		{
			name:      "Invalid format - empty item",
			routerStr: "prefix-cache,,least-latency",
			want:      nil,
			wantErr:   true,
		},
		{
			name:      "Invalid format - bad separator",
			routerStr: "prefix-cache:1:2",
			want:      nil,
			wantErr:   true,
		},
		{
			name:      "Invalid weight coefficient - float (Gateway API says int32)",
			routerStr: "prefix-cache:0.5,least-latency:0.5",
			want:      nil,
			wantErr:   true,
		},
		{
			name:      "Invalid weight coefficient - negative",
			routerStr: "prefix-cache:-1",
			want:      nil,
			wantErr:   true,
		},
		{
			name:      "Invalid weight coefficient - out of bounds",
			routerStr: "prefix-cache:1000001",
			want:      nil,
			wantErr:   true,
		},
		{
			name:      "All weight coefficients are 0",
			routerStr: "prefix-cache:0,least-latency:0",
			want:      nil,
			wantErr:   true,
		},
		{
			name:      "Exclusive strategy pd ignores others",
			routerStr: "least-request:2,pd:1,throughput:3",
			want: &MultiRouterConfig{
				Items: []RouterItem{
					{Name: "pd", Coefficient: 1},
				},
			},
			wantErr: false,
		},
		{
			name:      "Exclusive strategy slo ignores others",
			routerStr: "slo-least-load:1,least-latency:2",
			want: &MultiRouterConfig{
				Items: []RouterItem{
					{Name: "slo-least-load", Coefficient: 1},
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseMultiRouterConfig(tt.routerStr)
			if (err != nil) != tt.wantErr {
				t.Errorf("ParseMultiRouterConfig() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ParseMultiRouterConfig() = %v, want %v", got, tt.want)
			}
		})
	}
}

// simple wrapper to implement PodList for tests
type wrapper struct {
	pods []*v1.Pod
}

func (w wrapper) All() []*v1.Pod                     { return w.pods }
func (w wrapper) ListPortsForPod() map[string][]int  { return nil }
func (w wrapper) Indexes() []string                  { return nil }
func (w wrapper) ListByIndex(index string) []*v1.Pod { return nil }
func (w wrapper) Len() int                           { return len(w.pods) }

// Fake scorer for integration testing
type fakeScorer struct {
	scores   map[*v1.Pod]float64
	polarity types.Polarity
}

func (f *fakeScorer) ScoreAll(ctx *types.RoutingContext, readyPodList types.PodList) ([]float64, []bool, error) {
	pods := readyPodList.All()
	scores := make([]float64, len(pods))
	scored := make([]bool, len(pods))

	for i, pod := range pods {
		if val, ok := f.scores[pod]; ok {
			if math.IsNaN(val) {
				scored[i] = false
			} else {
				scores[i] = val
				scored[i] = true
			}
		} else {
			scored[i] = false
		}
	}
	return scores, scored, nil
}

func (f *fakeScorer) Polarity() types.Polarity {
	return f.polarity
}

type fakeScoreableRouter struct {
	fakeScorer
}

func (f *fakeScoreableRouter) Route(ctx *types.RoutingContext, readyPodList types.PodList) (string, error) {
	pod := readyPodList.All()[0]
	ctx.SetTargetPod(pod)
	return ctx.TargetAddress(), nil
}

type fakeScorerWithPostRoute struct {
	fakeScorer
	called          bool
	calledTargetPod *v1.Pod
	order           *[]string
	name            string
	err             error
}

func (f *fakeScorerWithPostRoute) PostRouteUpdate(_ *types.RoutingContext, _ types.PodList, targetPod *v1.Pod) error {
	f.called = true
	f.calledTargetPod = targetPod
	if f.order != nil {
		*f.order = append(*f.order, f.name)
	}
	return f.err
}

type portWrapper struct {
	pods  []*v1.Pod
	ports map[string][]int
}

func (w portWrapper) All() []*v1.Pod                     { return w.pods }
func (w portWrapper) ListPortsForPod() map[string][]int  { return w.ports }
func (w portWrapper) Indexes() []string                  { return nil }
func (w portWrapper) ListByIndex(index string) []*v1.Pod { return nil }
func (w portWrapper) Len() int                           { return len(w.pods) }

func TestScoreAndRank(t *testing.T) {
	podA := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "podA"}}
	podB := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "podB"}}
	podC := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "podC"}}

	readyPodList := wrapper{[]*v1.Pod{podA, podB, podC}}

	tests := []struct {
		name          string
		cfg           *MultiRouterConfig
		scorers       map[string]types.PodScorer
		expectedWin   string
		expectedScore map[string]float64
	}{
		{
			name: "1) Single Strategy, HigherIsBetter, normal distribution",
			cfg:  &MultiRouterConfig{Items: []RouterItem{{Name: "s1", Coefficient: 1}}},
			scorers: map[string]types.PodScorer{
				"s1": &fakeScorer{
					polarity: types.PolarityMost,
					scores:   map[*v1.Pod]float64{podA: 10, podB: 20, podC: 30}, // min=10, max=30
				},
			},
			expectedWin: "podC",
			expectedScore: map[string]float64{
				"podA": 0.0, // (10-10)/20
				"podB": 0.5, // (20-10)/20
				"podC": 1.0, // (30-10)/20
			},
		},
		{
			name: "2) Single Strategy, LowerIsBetter, normal distribution",
			cfg:  &MultiRouterConfig{Items: []RouterItem{{Name: "s1", Coefficient: 1}}},
			scorers: map[string]types.PodScorer{
				"s1": &fakeScorer{
					polarity: types.PolarityLeast,
					scores:   map[*v1.Pod]float64{podA: 10, podB: 20, podC: 30}, // min=10, max=30
				},
			},
			expectedWin: "podA",
			expectedScore: map[string]float64{
				"podA": 1.0, // (30-10)/20
				"podB": 0.5, // (30-20)/20
				"podC": 0.0, // (30-30)/20
			},
		},
		{
			name: "3) Multiple Strategies + different weight coefficients",
			cfg:  &MultiRouterConfig{Items: []RouterItem{{Name: "s1", Coefficient: 2}, {Name: "s2", Coefficient: 8}}},
			scorers: map[string]types.PodScorer{
				"s1": &fakeScorer{ // HigherIsBetter
					polarity: types.PolarityMost,
					scores:   map[*v1.Pod]float64{podA: 100, podB: 50, podC: 0}, // A=1.0, B=0.5, C=0.0
				},
				"s2": &fakeScorer{ // LowerIsBetter
					polarity: types.PolarityLeast,
					scores:   map[*v1.Pod]float64{podA: 30, podB: 20, podC: 10}, // A=0.0, B=0.5, C=1.0
				},
			},
			// Total weight = 10
			// A = 1.0*0.2 + 0.0*0.8 = 0.2
			// B = 0.5*0.2 + 0.5*0.8 = 0.5
			// C = 0.0*0.2 + 1.0*0.8 = 0.8
			expectedWin: "podC",
			expectedScore: map[string]float64{
				"podA": 0.2,
				"podB": 0.5,
				"podC": 0.8,
			},
		},
		{
			name: "4) Unscored pods have 0 normalized score, but still participate in other strategies",
			cfg:  &MultiRouterConfig{Items: []RouterItem{{Name: "s1", Coefficient: 1}, {Name: "s2", Coefficient: 1}}},
			scorers: map[string]types.PodScorer{
				"s1": &fakeScorer{ // HigherIsBetter
					polarity: types.PolarityMost,
					// podC is NaN -> scored=false
					scores: map[*v1.Pod]float64{podA: 100, podB: 50, podC: math.NaN()},
					// A=1.0, B=0.0, C=0.0 (penalty)
				},
				"s2": &fakeScorer{ // HigherIsBetter
					polarity: types.PolarityMost,
					scores:   map[*v1.Pod]float64{podA: 10, podB: 20, podC: 30},
					// A=0.0, B=0.5, C=1.0
				},
			},
			// Total weight = 2
			// A = 1.0*0.5 + 0.0*0.5 = 0.5
			// B = 0.0*0.5 + 0.5*0.5 = 0.25
			// C = 0.0*0.5 + 1.0*0.5 = 0.5
			// Tie break A and C, original order A is first -> win=A
			expectedWin: "podA",
			expectedScore: map[string]float64{
				"podA": 0.5,
				"podB": 0.25,
				"podC": 0.5,
			},
		},
		{
			name: "5) Strategy with all pods unscored contributes 0 to all pods",
			cfg:  &MultiRouterConfig{Items: []RouterItem{{Name: "s1", Coefficient: 1}, {Name: "s2", Coefficient: 1}}},
			scorers: map[string]types.PodScorer{
				"s1": &fakeScorer{ // HigherIsBetter
					polarity: types.PolarityMost,
					// All NaN -> scored=false for all -> all 0.0
					scores: map[*v1.Pod]float64{podA: math.NaN(), podB: math.NaN(), podC: math.NaN()},
				},
				"s2": &fakeScorer{ // HigherIsBetter
					polarity: types.PolarityMost,
					scores:   map[*v1.Pod]float64{podA: 10, podB: 30, podC: 20},
					// A=0.0, B=1.0, C=0.5
				},
			},
			// Total weight = 2
			// A = 0.0*0.5 + 0.0*0.5 = 0.0
			// B = 0.0*0.5 + 1.0*0.5 = 0.5
			// C = 0.0*0.5 + 0.5*0.5 = 0.25
			expectedWin: "podB",
			expectedScore: map[string]float64{
				"podA": 0.0,
				"podB": 0.5,
				"podC": 0.25,
			},
		},
		{
			name: "6) max==min gives normalized score 1.0 (for scored pods only)",
			cfg:  &MultiRouterConfig{Items: []RouterItem{{Name: "s1", Coefficient: 1}}},
			scorers: map[string]types.PodScorer{
				"s1": &fakeScorer{ // HigherIsBetter
					polarity: types.PolarityMost,
					// A,B are 10. C is NaN.
					scores: map[*v1.Pod]float64{podA: 10, podB: 10, podC: math.NaN()},
				},
			},
			// A=1.0, B=1.0, C=0.0
			expectedWin: "podA", // Tie break A, B -> A
			expectedScore: map[string]float64{
				"podA": 1.0,
				"podB": 1.0,
				"podC": 0.0,
			},
		},
		{
			name: "7) Default weight coefficient is 1", // Tested by parsing logic mainly, but we can verify it here if config is provided.
			cfg:  &MultiRouterConfig{Items: []RouterItem{{Name: "s1", Coefficient: 1}, {Name: "s2", Coefficient: 3}}},
			scorers: map[string]types.PodScorer{
				"s1": &fakeScorer{
					polarity: types.PolarityMost,
					scores:   map[*v1.Pod]float64{podA: 10, podB: 20, podC: 30}, // A=0, B=0.5, C=1.0
				},
				"s2": &fakeScorer{
					polarity: types.PolarityLeast,
					scores:   map[*v1.Pod]float64{podA: 10, podB: 20, podC: 30}, // A=1.0, B=0.5, C=0.0
				},
			},
			// s1 weight=1, s2 weight=3, total=4
			// A = 0.0*0.25 + 1.0*0.75 = 0.75
			// B = 0.5*0.25 + 0.5*0.75 = 0.5
			// C = 1.0*0.25 + 0.0*0.75 = 0.25
			expectedWin: "podA",
			expectedScore: map[string]float64{
				"podA": 0.75,
				"podB": 0.5,
				"podC": 0.25,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &multiStrategyRouter{
				config:  tt.cfg,
				scorers: tt.scorers,
			}

			topPod, scores, err := m.scoreAndRank(&types.RoutingContext{}, readyPodList)
			if err != nil {
				t.Fatalf("scoreAndRank error: %v", err)
			}

			if topPod.Name != tt.expectedWin {
				t.Errorf("Expected winner %s, got %s", tt.expectedWin, topPod.Name)
			}

			for podName, expectedScore := range tt.expectedScore {
				var actualScore float64
				for p, s := range scores {
					if p.Name == podName {
						actualScore = s
						break
					}
				}
				if math.Abs(actualScore-expectedScore) > 1e-9 {
					t.Errorf("Pod %s: expected score %v, got %v", podName, expectedScore, actualScore)
				}
			}
		})
	}
}

func TestNormalizeScoresArrayHandlesInfiniteValues(t *testing.T) {
	m := &multiStrategyRouter{}
	normScores := m.normalizeScoresArray(
		[]float64{math.Inf(1), 20, 10, math.Inf(-1)},
		[]bool{true, true, true, true},
		types.PolarityMost,
	)

	assert.Equal(t, 0.0, normScores[0])
	assert.InDelta(t, 1.0, normScores[1], 1e-9)
	assert.InDelta(t, 0.0, normScores[2], 1e-9)
	assert.Equal(t, 0.0, normScores[3])
}

// TestNormalizeScoresArrayWinsorizesOutlier is a regression test for a production incident:
// one pod's pending-time collapsed to an extreme, unrelated outlier (a broken drain-rate
// reading), which stretched plain min-max scaling's scale so far that a genuinely overloaded
// pod (3.7x the load of the healthiest one) was scored only marginally worse than it — the
// router kept sending that pod more traffic instead of avoiding it. Winsorizing the outlier
// before scaling should keep the two non-outlier pods clearly distinguished.
func TestNormalizeScoresArrayWinsorizesOutlier(t *testing.T) {
	m := &multiStrategyRouter{}
	// healthy=91 (best), overloaded=333 (3.7x healthy's load), brokenOutlier=4534.67
	// (unrelated pod whose drain-rate metric collapsed).
	normScores := m.normalizeScoresArray(
		[]float64{91, 333, 4534.67},
		[]bool{true, true, true},
		types.PolarityLeast,
	)

	healthy, overloaded, brokenOutlier := normScores[0], normScores[1], normScores[2]

	assert.InDelta(t, 1.0, healthy, 1e-9, "least-loaded pod should still score best")
	assert.Less(t, overloaded, 0.8, "overloaded pod must be visibly penalized relative to the healthy pod, not compressed near 1.0 by the outlier")
	assert.Less(t, brokenOutlier, overloaded, "the broken outlier should remain the worst score")
}

// TestNormalizeScoresArrayKeepsBestPodsApart is a regression test: winsorizeClip used to clamp
// both tails, so with most of the pool at similar load the least-loaded pods were pulled up onto
// the lower bound and tied at 1.0 with each other. Only the worse tail may be clamped.
func TestNormalizeScoresArrayKeepsBestPodsApart(t *testing.T) {
	m := &multiStrategyRouter{}
	all := []bool{true, true, true, true, true}

	// Running requests: the median is 49 and the MAD 2, so the clamp bounds are 43 and 55.
	least := m.normalizeScoresArray([]float64{20, 0, 49, 50, 51}, all, types.PolarityLeast)
	assert.InDelta(t, 1.0, least[1], 1e-9, "the idle pod scores best")
	assert.Less(t, least[0], least[1], "a pod with 20 running must not tie with the idle pod")
	assert.Greater(t, least[0], least[2], "and still beats the pods near 50")

	// The mirror case for a higher-is-better score such as a prefix match percentage.
	most := m.normalizeScoresArray([]float64{80, 100, 51, 50, 49}, all, types.PolarityMost)
	assert.InDelta(t, 1.0, most[1], 1e-9, "the full match scores best")
	assert.Less(t, most[0], most[1], "an 80% match must not tie with a full match")
	assert.Greater(t, most[0], most[2], "and still beats the matches near 50%")
	// The worse tail is still clamped. TestNormalizeScoresArrayWinsorizesOutlier covers it for
	// PolarityLeast; here a broken reading of 0 must not set the scale for the pods near 90.
	low := m.normalizeScoresArray([]float64{100, 90, 91, 92, 0}, all, types.PolarityMost)
	assert.InDelta(t, 1.0, low[0], 1e-9)
	assert.Less(t, low[1], 0.5, "90 must stay well below 100, not be compressed toward it by the outlier")
	assert.InDelta(t, 0.0, low[4], 1e-9, "the outlier is still the worst")
}

// TestScoreAndRankPicksIdlePodOverBusierPod checks the end-to-end effect: with the default
// least-request,load-balance blend shape, the idle pod must win whatever its name.
func TestScoreAndRankPicksIdlePodOverBusierPod(t *testing.T) {
	running := map[string]float64{"pod-a": 20, "pod-b": 0, "pod-c": 49, "pod-d": 50, "pod-e": 51}
	var pods []*v1.Pod
	counts := map[*v1.Pod]float64{}
	for _, name := range []string{"pod-a", "pod-b", "pod-c", "pod-d", "pod-e"} {
		pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}}
		pods = append(pods, pod)
		counts[pod] = running[name]
	}
	m := &multiStrategyRouter{
		config: &MultiRouterConfig{Items: []RouterItem{{Name: "least-request", Coefficient: 1}, {Name: "load-balance", Coefficient: 1}}},
		scorers: map[string]types.PodScorer{
			"least-request": &fakeScorer{polarity: types.PolarityLeast, scores: counts},
			"load-balance":  &fakeScorer{polarity: types.PolarityLeast, scores: counts},
		},
	}

	winner, scores, err := m.scoreAndRank(&types.RoutingContext{}, wrapper{pods: pods})
	assert.NoError(t, err)
	assert.Equal(t, "pod-b", winner.Name, "the idle pod wins, not the busier pod that sorts first")
	assert.Less(t, scores[pods[0]], scores[pods[1]])
}

func TestScoreAndRankWithDiagnosticLoggingDisabled(t *testing.T) {
	if klog.V(4).Enabled() {
		t.Skip("V(4) logging is enabled; this test specifically covers the no-diagnostic-allocation path")
	}

	podA := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "podA"}}
	podB := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "podB"}}
	m := &multiStrategyRouter{
		config: &MultiRouterConfig{Items: []RouterItem{{Name: "s1", Coefficient: 1}}},
		scorers: map[string]types.PodScorer{
			"s1": &fakeScorer{
				polarity: types.PolarityMost,
				scores:   map[*v1.Pod]float64{podA: 1, podB: 2},
			},
		},
	}

	winner, scores, err := m.scoreAndRank(&types.RoutingContext{}, wrapper{pods: []*v1.Pod{podA, podB}})

	assert.NoError(t, err)
	assert.Same(t, podB, winner)
	assert.InDelta(t, 0.0, scores[podA], 1e-9)
	assert.InDelta(t, 1.0, scores[podB], 1e-9)
}

// TestScoreAndRankTieBreakIsDeterministic is a regression test: readyPodList's pod order
// traces back to Go map iteration over the pod registry (pkg/utils/registry.go) and gets
// reshuffled whenever that cache is invalidated, including on ordinary pod-object update churn
// between requests. Before this fix, a tied score picked topPods[0] positionally, so a tie
// between the same two pods could flip its winner purely because the input slice order changed
// between calls — causing spurious reroutes/thrashing (observed as prefix-cache affinity
// ping-ponging every turn in a multi-turn conversation) even though load and cache affinity
// hadn't actually changed. The winner must depend only on the pod set, not on its order.
func TestScoreAndRankTieBreakIsDeterministic(t *testing.T) {
	podA := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "podA"}}
	podB := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "podB"}}
	m := &multiStrategyRouter{
		config: &MultiRouterConfig{Items: []RouterItem{{Name: "s1", Coefficient: 1}}},
		scorers: map[string]types.PodScorer{
			"s1": &fakeScorer{
				polarity: types.PolarityMost,
				scores:   map[*v1.Pod]float64{podA: 1, podB: 1}, // tied
			},
		},
	}

	winnerAB, _, err := m.scoreAndRank(&types.RoutingContext{}, wrapper{pods: []*v1.Pod{podA, podB}})
	assert.NoError(t, err)

	winnerBA, _, err := m.scoreAndRank(&types.RoutingContext{}, wrapper{pods: []*v1.Pod{podB, podA}})
	assert.NoError(t, err)

	assert.Same(t, winnerAB, winnerBA, "tie-break winner must not depend on input pod order")
}

// blendTieRouter is the least-request,load-balance:1 blend over two pods where the strategies
// disagree: least-request votes for pod-b (fewer running), load-balance for pod-a (its capacity
// estimate grew with the traffic it already received). Min-max makes each vote 0/1, so the
// blend ties.
func blendTieRouter(c *po2FakeCache) (*multiStrategyRouter, *v1.Pod, *v1.Pod) {
	busy := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-a", Namespace: "default"}}
	idle := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-b", Namespace: "default"}}
	m := &multiStrategyRouter{
		config: &MultiRouterConfig{Items: []RouterItem{{Name: "least-request", Coefficient: 1}, {Name: "load-balance", Coefficient: 1}}},
		scorers: map[string]types.PodScorer{
			"least-request": &fakeScorer{polarity: types.PolarityLeast, scores: map[*v1.Pod]float64{busy: 5, idle: 2}},
			"load-balance":  &fakeScorer{polarity: types.PolarityLeast, scores: map[*v1.Pod]float64{busy: 0.0183, idle: 0.0185}},
		},
	}
	if c != nil {
		m.cache = c
	}
	return m, busy, idle
}

// TestScoreAndRankTieBreakPrefersFewerRunning is a regression test for #3450: a name-only
// tie-break gave every disagreement tie to the pod whose name sorts first, even when it was the
// busier pod, which locked a post-rollout skew in place.
func TestScoreAndRankTieBreakPrefersFewerRunning(t *testing.T) {
	m, busy, idle := blendTieRouter(&po2FakeCache{Running: map[string]int64{"pod-a": 5, "pod-b": 2}})

	for _, order := range [][]*v1.Pod{{busy, idle}, {idle, busy}} {
		winner, scores, err := m.scoreAndRank(&types.RoutingContext{}, wrapper{pods: order})
		require.NoError(t, err)
		assert.InDelta(t, scores[busy], scores[idle], 1e-9, "the strategies disagree, so the blend ties")
		assert.Same(t, idle, winner, "the tie goes to the pod with fewer running requests, not the one whose name sorts first")
	}
}

// TestScoreAndRankTieBreakReadsTheDecisionSnapshot checks that the tie-break uses the counts the
// scorers already read in this routing decision, not a fresh read that could disagree with them.
func TestScoreAndRankTieBreakReadsTheDecisionSnapshot(t *testing.T) {
	c := &po2FakeCache{Running: map[string]int64{"pod-a": 5, "pod-b": 2}}
	m, busy, idle := blendTieRouter(c)
	ctx := &types.RoutingContext{}
	ctx.StartRunningRequestsSnapshot()
	defer ctx.StopRunningRequestsSnapshot()
	_, err := ctx.RunningRequests([]*v1.Pod{busy, idle}, c.GetPodsRunningRequests) // what a scorer reads first
	require.NoError(t, err)
	c.Running = map[string]int64{"pod-a": 0, "pod-b": 9} // live counts move on after that read

	winner, _, err := m.scoreAndRank(ctx, wrapper{pods: []*v1.Pod{busy, idle}})
	require.NoError(t, err)
	assert.Same(t, idle, winner, "the snapshot (5 vs 2) decides, not the later live read")
	assert.Len(t, c.Batches, 1, "the tie-break must not read the counts again")
}

// enableKlogV sets klog's verbosity to level for the rest of the test.
func enableKlogV(t *testing.T, level string) {
	t.Helper()
	fs := flag.NewFlagSet("klog-v", flag.ContinueOnError)
	klog.InitFlags(fs)
	v := fs.Lookup("v")
	require.NotNil(t, v)
	previous := v.Value.String()
	require.NoError(t, v.Value.Set(level))
	t.Cleanup(func() { require.NoError(t, v.Value.Set(previous)) })
}

// TestScoreAndRankDecisionLogReusesTheDecisionCounts: with V(4) on, the decision log used to read
// each candidate's count on its own, one Redis round trip per pod on every logged request. It
// must show the counts the decision already read, and otherwise read them all in one batch.
// FakeCache has no single-pod read, so a per-pod read would also fail the test.
func TestScoreAndRankDecisionLogReusesTheDecisionCounts(t *testing.T) {
	enableKlogV(t, "4")
	podA := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-a", Namespace: "default"}}
	podB := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-b", Namespace: "default"}}
	pods := []*v1.Pod{podA, podB}
	newRouter := func(c *po2FakeCache) *multiStrategyRouter {
		return &multiStrategyRouter{
			config: &MultiRouterConfig{Items: []RouterItem{{Name: "s1", Coefficient: 1}}},
			scorers: map[string]types.PodScorer{
				"s1": &fakeScorer{polarity: types.PolarityMost, scores: map[*v1.Pod]float64{podA: 2, podB: 1}}, // no tie
			},
			cache: c,
		}
	}

	t.Run("the scorers read the snapshot", func(t *testing.T) {
		c := &po2FakeCache{Running: map[string]int64{"pod-a": 1, "pod-b": 2}}
		ctx := &types.RoutingContext{}
		ctx.StartRunningRequestsSnapshot()
		defer ctx.StopRunningRequestsSnapshot()
		_, err := ctx.RunningRequests(pods, c.GetPodsRunningRequests)
		require.NoError(t, err)

		_, _, err = newRouter(c).scoreAndRank(ctx, wrapper{pods: pods})
		require.NoError(t, err)
		assert.Len(t, c.Batches, 1, "the log shows the snapshot and reads nothing more")
	})

	t.Run("no snapshot", func(t *testing.T) {
		c := &po2FakeCache{Running: map[string]int64{"pod-a": 1, "pod-b": 2}}
		_, _, err := newRouter(c).scoreAndRank(&types.RoutingContext{}, wrapper{pods: pods})
		require.NoError(t, err)
		assert.Equal(t, [][]string{{"pod-a", "pod-b"}}, c.Batches, "one batched read for every candidate")
	})
}

// TestScoreAndRankTieBreakFallsBackToName keeps the deterministic name order when the counts
// cannot help: no cache, a failed read, or partial counts.
func TestScoreAndRankTieBreakFallsBackToName(t *testing.T) {
	for name, c := range map[string]*po2FakeCache{
		"no cache":    nil,
		"read error":  {RunningErr: fmt.Errorf("redis down")},
		"missing pod": {Running: map[string]int64{"pod-a": 5}},
		"nil counts":  {NilCounts: true},
	} {
		t.Run(name, func(t *testing.T) {
			m, busy, idle := blendTieRouter(c)
			winner, _, err := m.scoreAndRank(&types.RoutingContext{}, wrapper{pods: []*v1.Pod{idle, busy}})
			require.NoError(t, err)
			assert.Same(t, busy, winner, "pod-a sorts first by name")
		})
	}
}

// TestScoreAndRankTieBreakSpreadsEqualRunningCounts is a regression test for #3597: requests
// that arrive together read the same pre-increment counts, so with equal counts a name-first
// tie-break hands the whole burst to the name-first pod. Like least-request-top-k, the tied
// pods with the fewest running requests must be picked uniformly at random instead.
func TestScoreAndRankTieBreakSpreadsEqualRunningCounts(t *testing.T) {
	m, busy, idle := blendTieRouter(&po2FakeCache{Running: map[string]int64{"pod-a": 3, "pod-b": 3}})

	winners := map[string]int{}
	for range 100 {
		winner, _, err := m.scoreAndRank(&types.RoutingContext{}, wrapper{pods: []*v1.Pod{idle, busy}})
		require.NoError(t, err)
		winners[winner.Name]++
	}
	assert.NotZero(t, winners[busy.Name], "the name-first pod must not win every equal-count tie")
	assert.NotZero(t, winners[idle.Name], "both equally loaded pods must be eligible")
}

// syncFakeCache serializes FakeCache's Batches bookkeeping so the concurrent burst test can
// share one cache across goroutines without racing on the fixture itself.
type syncFakeCache struct {
	*po2FakeCache
	mu sync.Mutex
}

func (c *syncFakeCache) GetPodsRunningRequests(pods []*v1.Pod) (map[string]int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.po2FakeCache.GetPodsRunningRequests(pods)
}

// TestScoreAndRankConcurrentBurstSpreadsEqualCounts reproduces the #3597 burst on the blend
// path: goroutines deciding concurrently all read the same zero counts, and their picks must
// spread across the tied pods instead of piling onto the name-first one.
func TestScoreAndRankConcurrentBurstSpreadsEqualCounts(t *testing.T) {
	m, busy, idle := blendTieRouter(nil)
	m.cache = &syncFakeCache{po2FakeCache: &po2FakeCache{Running: map[string]int64{"pod-a": 0, "pod-b": 0}}}

	const burst = 64
	winners := make(chan string, burst)
	var wg sync.WaitGroup
	for range burst {
		wg.Add(1)
		go func() {
			defer wg.Done()
			winner, _, err := m.scoreAndRank(&types.RoutingContext{}, wrapper{pods: []*v1.Pod{idle, busy}})
			if assert.NoError(t, err) {
				winners <- winner.Name
			}
		}()
	}
	wg.Wait()
	close(winners)

	counts := map[string]int{}
	for name := range winners {
		counts[name]++
	}
	assert.NotZero(t, counts[busy.Name])
	assert.NotZero(t, counts[idle.Name], "a concurrent burst reading identical counts must not all land on one pod")
}

// TestScoreAndRankTieBreakIgnoresPartialCounts: with a count for only some of three tied pods,
// comparing counts for one pair and names for the others is not a consistent order (a before b
// and b before c by name, c before a by count), so the winner would depend on the input order.
// The counts are used only when every tied pod has one.
func TestScoreAndRankTieBreakIgnoresPartialCounts(t *testing.T) {
	podA := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-a", Namespace: "default"}}
	podB := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-b", Namespace: "default"}}
	podC := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-c", Namespace: "default"}}
	m := &multiStrategyRouter{
		config: &MultiRouterConfig{Items: []RouterItem{{Name: "s1", Coefficient: 1}}},
		scorers: map[string]types.PodScorer{
			"s1": &fakeScorer{polarity: types.PolarityMost, scores: map[*v1.Pod]float64{podA: 1, podB: 1, podC: 1}},
		},
		cache: &po2FakeCache{Running: map[string]int64{"pod-a": 5, "pod-c": 2}}, // pod-b has no count
	}

	for _, order := range [][]*v1.Pod{
		{podA, podB, podC}, {podA, podC, podB}, {podB, podA, podC},
		{podB, podC, podA}, {podC, podA, podB}, {podC, podB, podA},
	} {
		winner, _, err := m.scoreAndRank(&types.RoutingContext{}, wrapper{pods: order})
		require.NoError(t, err)
		assert.Same(t, podA, winner, "the name decides, whatever the input order")
	}
}

// TestTieBreakCacheComesFromTheStrategies: the tie-break must read the cache its strategies
// score with, not the process-global one, or a manager built on its own cache
// (NewRouterManagerWithCache) would break ties with another cache's counts. The first strategy
// in config order that holds a cache decides.
func TestTieBreakCacheComesFromTheStrategies(t *testing.T) {
	leastCache, lbCache := &po2FakeCache{}, &po2FakeCache{}
	scorers := map[string]types.PodScorer{
		"least-request": least.NewLeastRequestTopKRouterWithCache(leastCache),
		"load-balance":  &loadBalanceRouter{cache: lbCache},
		"prefix-cache":  &fakeScorer{polarity: types.PolarityMost}, // holds no cache
	}
	items := func(names ...string) *MultiRouterConfig {
		cfg := &MultiRouterConfig{}
		for _, name := range names {
			cfg.Items = append(cfg.Items, RouterItem{Name: name, Coefficient: 1})
		}
		return cfg
	}

	assert.Same(t, leastCache, tieBreakCache(items("least-request", "load-balance"), scorers))
	assert.Same(t, lbCache, tieBreakCache(items("load-balance", "least-request"), scorers), "config order decides")
	assert.Same(t, lbCache, tieBreakCache(items("prefix-cache", "load-balance"), scorers),
		"the default prefix-cache blend has only load-balance to take the cache from")

	// Initialize the global cache here, so the fallback is checked whether or not an earlier
	// test in the package did.
	global := cache.InitForTest()
	assert.Same(t, global, tieBreakCache(items("prefix-cache"), scorers), "no strategy holds a cache: the global one")
}

// TestIsolatedManagerBlendRoutesDisagreementTieToIdlePod is #3450 end to end with the real
// strategies on a manager built on its own cache: p1 runs 6 at capacity 300 and p2 runs 2 at
// capacity 96, so least-request prefers p2 and load-balance p1 (6/300 < 2/96). The
// least-request,load-balance:1 blend ties, and the tie must go to the idle p2 on every request,
// read from the decision's running-requests snapshot as the gateway does.
func TestIsolatedManagerBlendRoutesDisagreementTieToIdlePod(t *testing.T) {
	pods := []*v1.Pod{makeLBPod("p1", "1.1.1.1"), makeLBPod("p2", "2.2.2.2")}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"p1": lbPodMetrics(6, 300, 0),
		"p2": lbPodMetrics(2, 96, 0),
	})
	rm := NewRouterManagerWithCache(c)
	rm.Init()

	for i := 0; i < 50; i++ {
		ctx := types.NewRoutingContext(context.Background(), RouterLeastRequest, "m1", "", fmt.Sprintf("r%d", i), "")
		router, err := rm.Select(ctx)
		require.NoError(t, err)
		require.Equal(t, "least-request,load-balance:1", ctx.ResolvedStrategy)

		ctx.StartRunningRequestsSnapshot()
		target, err := router.Route(ctx, podsFromCache(c))
		ctx.StopRunningRequestsSnapshot()
		require.NoError(t, err)
		require.Equal(t, "2.2.2.2:8000", target, "request %d went to the busy pod", i)
	}
}

// TestIsolatedManagerBlendBreaksTiesOnItsOwnCache covers the same through RouterManager.Select,
// for both auto-blends.
func TestIsolatedManagerBlendBreaksTiesOnItsOwnCache(t *testing.T) {
	pods := []*v1.Pod{newPod("p1", "1.1.1.1", true, nil), newPod("p2", "2.2.2.2", true, nil)}
	c := cache.NewWithPodsModelMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{})
	rm := NewRouterManagerWithCache(c)
	rm.Init()

	for _, strategy := range []string{"least-request", "prefix-cache"} {
		t.Run(strategy, func(t *testing.T) {
			ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(strategy), "m1", "", "r1", "")
			router, err := rm.Select(ctx)
			require.NoError(t, err)
			m, ok := router.(*multiStrategyRouter)
			require.True(t, ok, "expected the auto-blended router, got %T (%s)", router, ctx.ResolvedStrategy)
			assert.Same(t, c, m.cache)
		})
	}
}

func TestMultiStrategyRouterRoute_PostRouteUpdate(t *testing.T) {
	podA := newPod("pod-a", "1.1.1.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podB := newPod("pod-b", "2.2.2.2", true, map[string]string{"model.aibrix.ai/port": "8000"})
	postRouteScorer := &fakeScorerWithPostRoute{
		fakeScorer: fakeScorer{
			polarity: types.PolarityMost,
			scores:   map[*v1.Pod]float64{podA: 1, podB: 2},
		},
	}

	m := &multiStrategyRouter{
		config: &MultiRouterConfig{Items: []RouterItem{{Name: "post-route", Coefficient: 1}}},
		scorers: map[string]types.PodScorer{
			"post-route": postRouteScorer,
		},
	}

	ctx := types.NewRoutingContext(context.Background(), RouterNotSet, testModelName, "hello", "req-post-route", "")
	address, err := m.Route(ctx, wrapper{pods: []*v1.Pod{podA, podB}})
	assert.NoError(t, err)
	assert.Equal(t, "2.2.2.2:8000", address)
	assert.True(t, postRouteScorer.called)
	assert.Same(t, podB, postRouteScorer.calledTargetPod)
	assert.Equal(t, "pod-b", ctx.TargetPod().Name)
}

func TestMultiStrategyRouterRoute_PostRouteUpdateForSinglePod(t *testing.T) {
	pod := newPod("pod-a", "1.1.1.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	postRouteScorer := &fakeScorerWithPostRoute{
		fakeScorer: fakeScorer{polarity: types.PolarityMost},
	}
	m := &multiStrategyRouter{
		config: &MultiRouterConfig{Items: []RouterItem{{Name: "post-route", Coefficient: 1}}},
		scorers: map[string]types.PodScorer{
			"post-route": postRouteScorer,
		},
	}

	ctx := types.NewRoutingContext(context.Background(), RouterNotSet, testModelName, "hello", "req-single-post-route", "")
	address, err := m.Route(ctx, wrapper{pods: []*v1.Pod{pod}})

	assert.NoError(t, err)
	assert.Equal(t, "1.1.1.1:8000", address)
	assert.True(t, postRouteScorer.called)
	assert.Same(t, pod, postRouteScorer.calledTargetPod)
}

// A blend's post-route updates record state for its target (a prefix-cache entry, a
// session pin), so they run only once the target admitted the request. A target the
// gateway's requestsInflight cap rejects gets none of it.
func TestMultiStrategyRouterRoute_PostRouteUpdateOnlyForAdmittedTarget(t *testing.T) {
	podA := newPod("pod-a", "1.1.1.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podB := newPod("pod-b", "2.2.2.2", true, map[string]string{"model.aibrix.ai/port": "8000"})
	for name, pods := range map[string][]*v1.Pod{"scored": {podA, podB}, "single pod": {podA}} {
		t.Run(name, func(t *testing.T) {
			postRouteScorer := &fakeScorerWithPostRoute{
				fakeScorer: fakeScorer{polarity: types.PolarityMost, scores: map[*v1.Pod]float64{podA: 1, podB: 2}},
			}
			m := &multiStrategyRouter{
				config:  &MultiRouterConfig{Items: []RouterItem{{Name: "post-route", Coefficient: 1}}},
				scorers: map[string]types.PodScorer{"post-route": postRouteScorer},
			}
			ctx := types.NewRoutingContext(context.Background(), RouterNotSet, testModelName, "hello", "req-rejected", "")
			var admitted []*v1.Pod
			ctx.SetTargetAdmitter(func(pod *v1.Pod) error {
				admitted = append(admitted, pod)
				return types.ErrTargetReplicaInflightExceeded
			})

			_, err := m.Route(ctx, wrapper{pods: pods})
			assert.ErrorIs(t, err, types.ErrTargetReplicaInflightExceeded)
			assert.Equal(t, []*v1.Pod{pods[len(pods)-1]}, admitted, "the blend's winner is admitted once")
			assert.False(t, postRouteScorer.called, "a rejected target must not get post-route updates")
			assert.False(t, ctx.HasRouted())
		})
	}
}

func TestMultiStrategyRouterRoute_PostRouteUpdateOrderAndErrorHandling(t *testing.T) {
	podA := newPod("pod-a", "1.1.1.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podB := newPod("pod-b", "2.2.2.2", true, map[string]string{"model.aibrix.ai/port": "8000"})
	var order []string
	first := &fakeScorerWithPostRoute{
		fakeScorer: fakeScorer{polarity: types.PolarityMost, scores: map[*v1.Pod]float64{podA: 1, podB: 2}},
		order:      &order,
		name:       "first",
		err:        fmt.Errorf("post-route update failed"),
	}
	second := &fakeScorerWithPostRoute{
		fakeScorer: fakeScorer{polarity: types.PolarityMost, scores: map[*v1.Pod]float64{podA: 1, podB: 2}},
		order:      &order,
		name:       "second",
	}
	m := &multiStrategyRouter{
		config: &MultiRouterConfig{Items: []RouterItem{
			{Name: "first", Coefficient: 1},
			{Name: "second", Coefficient: 1},
		}},
		scorers: map[string]types.PodScorer{
			"second": second,
			"first":  first,
		},
	}

	ctx := types.NewRoutingContext(context.Background(), RouterNotSet, testModelName, "hello", "req-post-route-order", "")
	address, err := m.Route(ctx, wrapper{pods: []*v1.Pod{podA, podB}})

	assert.NoError(t, err)
	assert.Equal(t, "2.2.2.2:8000", address)
	assert.Equal(t, []string{"first", "second"}, order)
	assert.True(t, first.called)
	assert.True(t, second.called)
}

func TestMultiStrategyRouterRoute_SelectsLeastLoadedPortForMultiPortPod(t *testing.T) {
	model := testModelName
	podA := newPod("pod-a", "1.1.1.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podA.Spec.Containers = []v1.Container{{Env: []v1.EnvVar{{Name: "data-parallel-size", Value: "2"}}}}
	podB := newPod("pod-b", "2.2.2.2", true, map[string]string{"model.aibrix.ai/port": "8000"})
	c := cache.NewWithPodsMetricsForTest(
		[]*v1.Pod{podA, podB},
		model,
		map[string]map[string]metrics.MetricValue{
			"pod-a": {
				metrics.RealtimeNumRequestsRunning:           &metrics.SimpleMetricValue{Value: 0},
				metrics.RealtimeNumRequestsRunning + "/8000": &metrics.SimpleMetricValue{Value: 20},
				metrics.RealtimeNumRequestsRunning + "/8001": &metrics.SimpleMetricValue{Value: 1},
			},
			"pod-b": {
				metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 100},
			},
		})

	m := &multiStrategyRouter{
		config: &MultiRouterConfig{Items: []RouterItem{
			{Name: "fixed", Coefficient: 100},
			{Name: string(RouterLeastRequest), Coefficient: 1},
		}},
		scorers: map[string]types.PodScorer{
			"fixed":                    &fakeScorer{polarity: types.PolarityMost, scores: map[*v1.Pod]float64{podA: 1, podB: 0}},
			string(RouterLeastRequest): least.NewLeastRequestTopKRouterWithCache(c),
		},
	}
	ctx := types.NewRoutingContext(context.Background(), RouterNotSet, model, "hello", "req-multi-port", "")
	address, err := m.Route(ctx, portWrapper{
		pods: []*v1.Pod{podA, podB},
		ports: map[string][]int{
			utils.GeneratePodKey(podA.Namespace, podA.Name): {8000, 8001},
			utils.GeneratePodKey(podB.Namespace, podB.Name): {8000},
		},
	})

	assert.NoError(t, err)
	assert.Equal(t, "1.1.1.1:8001", address)
	assert.Equal(t, 8001, ctx.TargetPort())
}

// withAutoBlendWeights pins the auto-blend weights of the process default
// table for one test. The read sites resolve the weights through the request's
// routing overrides, so the default table, not the package variables, is the
// lever. The prefix-cache ratio keeps the environment values the tests assert
// against through the package variables.
func withAutoBlendWeights(t *testing.T, loadBalance, leastRequest int) {
	t.Helper()
	restore := types.DefaultRoutingOverrides()
	next := *restore
	next.AutoBlend = types.AutoBlendOverrides{
		LoadBalanceWeight:            loadBalance,
		LeastRequestWeight:           leastRequest,
		PrefixCacheWeight:            autoBlendPrefixCacheWeight,
		PrefixCacheLoadBalanceWeight: autoBlendPrefixCacheLoadBalanceWeight,
	}
	types.SetDefaultRoutingOverrides(&next)
	t.Cleanup(func() { types.SetDefaultRoutingOverrides(restore) })
}

func TestAppendLoadBalanceBlendAffinityRatio(t *testing.T) {
	withAutoBlendWeights(t, 1, 1)

	tests := []struct {
		name        string
		algStr      string
		wantBlended string
		wantOK      bool
	}{
		{
			name:   "bare prefix-cache uses 5:4 and skips least-request",
			algStr: "prefix-cache",
			wantBlended: fmt.Sprintf("%s:%d,%s:%d",
				RouterPrefixCache, autoBlendPrefixCacheWeight, RouterLoadBalance, autoBlendPrefixCacheLoadBalanceWeight),
			wantOK: true,
		},
		{
			name:        "bare session-affinity gets no auto-blend (binary scoring always wins the blend anyway)",
			algStr:      "session-affinity",
			wantBlended: "",
			wantOK:      false,
		},
		{
			name:        "other single strategy still gets the flat 1:1 blend plus least-request-top-k",
			algStr:      "least-latency",
			wantBlended: "least-latency,load-balance:1,least-request-top-k:1",
			wantOK:      true,
		},
		{
			name:        "explicit plain least-request is not given a second load-count scorer",
			algStr:      "least-latency,least-request",
			wantBlended: "least-latency,least-request,load-balance:1",
			wantOK:      true,
		},
		{
			name:        "explicit least-request-top-k is not duplicated",
			algStr:      "least-latency,least-request-top-k:2",
			wantBlended: "least-latency,least-request-top-k:2,load-balance:1",
			wantOK:      true,
		},
		{
			name:        "explicit session-affinity mix keeps caller weights and only appends load-balance",
			algStr:      "session-affinity:10,throughput:1",
			wantBlended: "session-affinity:10,throughput:1,load-balance:1",
			wantOK:      true,
		},
		{
			name:        "explicit load-balance:0 is not rewritten to the affinity ratio",
			algStr:      "session-affinity,load-balance:0",
			wantBlended: "",
			wantOK:      false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseMultiRouterConfig(tc.algStr)
			assert.NoError(t, err)
			blended, ok := appendLoadBalanceBlend(tc.algStr, cfg, effectiveAutoBlendWeights(nil))
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantBlended, blended)
		})
	}
}

func registerBlendScorers(rm *RouterManager) {
	rm.RegisterProvider(RouterLoadBalance, func(_ *types.RoutingContext) (types.Router, error) {
		return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityLeast}}, nil
	})
	// Both least-request names are registered: the blend appends least-request-top-k, and
	// registering plain least-request too makes "was not blended in" assertions meaningful.
	for _, name := range []types.RoutingAlgorithm{RouterLeastRequestTopK, RouterLeastRequest} {
		rm.RegisterProvider(name, func(_ *types.RoutingContext) (types.Router, error) {
			return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityLeast}}, nil
		})
	}
}

func TestSelectSingleStrategyUsesLegacyRouter(t *testing.T) {
	rm := NewRouterManager()
	expectedRouter := &fakeScoreableRouter{}
	rm.RegisterProvider(types.RoutingAlgorithm("scoreable-test-router"), func(_ *types.RoutingContext) (types.Router, error) {
		return expectedRouter, nil
	})

	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("scoreable-test-router"), testModelName, "hello", "req-select", "")
	router, err := rm.Select(ctx)
	assert.NoError(t, err)

	_, isMultiStrategy := router.(*multiStrategyRouter)
	assert.False(t, isMultiStrategy)
	actualRouter, ok := router.(*fakeScoreableRouter)
	assert.True(t, ok)
	assert.Same(t, expectedRouter, actualRouter)
}

func TestSelectSkipsAutoBlendForNonScorerPrimary(t *testing.T) {
	withAutoBlendWeights(t, 1, 1)
	rm := NewRouterManager()
	rm.RegisterProvider(RouterRandom, RandomRouterProviderFunc)
	registerBlendScorers(rm)

	for i := 0; i < 3; i++ {
		ctx := types.NewRoutingContext(context.Background(), RouterRandom, testModelName, "hello", fmt.Sprintf("req-random-%d", i), "")
		router, err := rm.Select(ctx)
		assert.NoError(t, err)
		_, isMulti := router.(*multiStrategyRouter)
		assert.False(t, isMulti, "random must not be silently blended")
		_, isRandom := router.(*randomRouter)
		assert.True(t, isRandom)
		assert.Equal(t, string(RouterRandom), ctx.ResolvedStrategy, "an unblended request resolves to the strategy it asked for")
	}

	rm.routerMu.RLock()
	_, logged := rm.unblendableLogged[string(RouterRandom)]
	rm.routerMu.RUnlock()
	assert.True(t, logged, "non-scorer skip should be recorded so it is logged only once")
}

func TestSelectRetriesAutoBlendAfterTransientConstructError(t *testing.T) {
	withAutoBlendWeights(t, 1, 1)
	rm := NewRouterManager()

	primary := &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}
	rm.RegisterProvider(types.RoutingAlgorithm("blendable-primary"), func(_ *types.RoutingContext) (types.Router, error) {
		return primary, nil
	})
	rm.RegisterProvider(RouterLeastRequestTopK, func(_ *types.RoutingContext) (types.Router, error) {
		return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityLeast}}, nil
	})

	lbCalls := 0
	rm.RegisterProvider(RouterLoadBalance, func(_ *types.RoutingContext) (types.Router, error) {
		lbCalls++
		if lbCalls == 1 {
			return nil, fmt.Errorf("cache unavailable")
		}
		return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityLeast}}, nil
	})

	ctx1 := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("blendable-primary"), testModelName, "hello", "req-transient-1", "")
	router1, err := rm.Select(ctx1)
	assert.NoError(t, err)
	_, isMulti := router1.(*multiStrategyRouter)
	assert.False(t, isMulti)
	assert.Same(t, primary, router1)
	assert.Equal(t, "blendable-primary", ctx1.ResolvedStrategy, "a failed blend routes the primary alone, so no blend is reported")

	ctx2 := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("blendable-primary"), testModelName, "hello", "req-transient-2", "")
	router2, err := rm.Select(ctx2)
	assert.NoError(t, err)
	_, isMulti = router2.(*multiStrategyRouter)
	assert.True(t, isMulti, "transient construct error must not be remembered")
	assert.Equal(t, "blendable-primary,load-balance:1,least-request-top-k:1", ctx2.ResolvedStrategy)
}

// Select must overwrite, not accumulate, the resolved strategy: a context that was blended once
// and is then routed unblended must not keep reporting the earlier blend.
func TestSelectResolvedStrategyReflectsLatestSelect(t *testing.T) {
	withAutoBlendWeights(t, 1, 1)
	rm := NewRouterManager()
	rm.RegisterProvider(types.RoutingAlgorithm("blendable-primary"), func(_ *types.RoutingContext) (types.Router, error) {
		return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}, nil
	})
	registerBlendScorers(rm)

	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("blendable-primary"), testModelName, "hello", "req-stale-blend", "")
	_, err := rm.Select(ctx)
	assert.NoError(t, err)
	assert.Equal(t, "blendable-primary,load-balance:1,least-request-top-k:1", ctx.ResolvedStrategy)

	ctx.Algorithm = types.RoutingAlgorithm("blendable-primary,load-balance:0,least-request-top-k:0")
	_, err = rm.Select(ctx)
	assert.NoError(t, err)
	assert.Equal(t, "blendable-primary", ctx.ResolvedStrategy)
}

// A multi-strategy request that already names every scorer the blend would add is routed as
// asked, so the resolved strategy is the caller's own string.
func TestSelectResolvedStrategyEqualsAlgorithmWhenNothingToBlend(t *testing.T) {
	withAutoBlendWeights(t, 1, 1)
	rm := NewRouterManager()
	rm.RegisterProvider(types.RoutingAlgorithm("blendable-primary"), func(_ *types.RoutingContext) (types.Router, error) {
		return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}, nil
	})
	registerBlendScorers(rm)

	const algStr = "blendable-primary:2,load-balance:1,least-request:1"
	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(algStr), testModelName, "hello", "req-resolved-multi", "")
	router, err := rm.Select(ctx)
	assert.NoError(t, err)
	_, isMulti := router.(*multiStrategyRouter)
	assert.True(t, isMulti)
	assert.Equal(t, algStr, ctx.ResolvedStrategy)
	assert.Equal(t, types.RoutingAlgorithm(algStr), ctx.Algorithm)
}

func TestSelectLeavesResolvedStrategyEmptyOnError(t *testing.T) {
	rm := NewRouterManager()
	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("no-such-strategy"), testModelName, "hello", "req-resolved-err", "")
	_, err := rm.Select(ctx)
	assert.Error(t, err)
	assert.Empty(t, ctx.ResolvedStrategy)
}

func TestSelectAutoBlendsWhenPrimaryIsPodScorer(t *testing.T) {
	withAutoBlendWeights(t, 1, 1)
	rm := NewRouterManager()
	primary := &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}
	rm.RegisterProvider(types.RoutingAlgorithm("blendable-primary"), func(_ *types.RoutingContext) (types.Router, error) {
		return primary, nil
	})
	registerBlendScorers(rm)

	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("blendable-primary"), testModelName, "hello", "req-blend-on", "")
	router, err := rm.Select(ctx)
	assert.NoError(t, err)
	multi, isMulti := router.(*multiStrategyRouter)
	assert.True(t, isMulti)
	assert.Contains(t, multi.scorers, string(RouterLoadBalance))
	assert.Contains(t, multi.scorers, string(RouterLeastRequestTopK))
	assert.NotContains(t, multi.scorers, string(RouterLeastRequest), "the blend uses least-request-top-k, not plain least-request")
	assert.Contains(t, multi.scorers, "blendable-primary")
	assert.Equal(t, "blendable-primary,load-balance:1,least-request-top-k:1", ctx.ResolvedStrategy)
	assert.Equal(t, types.RoutingAlgorithm("blendable-primary"), ctx.Algorithm, "the requested algorithm must stay untouched")
}

// The default auto-blend turns a bare vtc-basic into a multi-strategy blend,
// which scores vtc-basic through ScoreAll and never calls its Route. The
// request's tokens must still be charged to its user.
func TestSelectVTCBasicBlendChargesUserTokens(t *testing.T) {
	withAutoBlendWeights(t, 1, 1)
	cache.InitForTest()

	config := vtc.DefaultVTCConfig()
	tracker := vtc.NewInMemorySlidingWindowTokenTracker(&config)
	vtcRouter, err := vtc.NewBasicVTCRouter(tracker, vtc.NewSimpleTokenEstimator(), &config)
	require.NoError(t, err)

	rm := NewRouterManager()
	rm.RegisterProvider(vtc.RouterVTCBasic, func(_ *types.RoutingContext) (types.Router, error) {
		return vtcRouter, nil
	})
	registerBlendScorers(rm)

	pods := &utils.PodArray{Pods: []*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-a", Namespace: "default"},
			Status:     v1.PodStatus{PodIP: "10.0.0.1", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-b", Namespace: "default"},
			Status:     v1.PodStatus{PodIP: "10.0.0.2", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}},
		},
	}}

	for i := 0; i < 3; i++ {
		ctx := types.NewRoutingContext(context.Background(), vtc.RouterVTCBasic, testModelName,
			"please summarize this document", "req-vtc-blend", "bob")
		router, err := rm.Select(ctx)
		require.NoError(t, err)
		_, isMulti := router.(*multiStrategyRouter)
		require.True(t, isMulti, "a bare vtc-basic is auto-blended")
		_, err = router.Route(ctx, pods)
		require.NoError(t, err)
		ctx.Delete()
	}

	tokens, err := tracker.GetTokenCount(context.Background(), "bob")
	require.NoError(t, err)
	assert.Greater(t, tokens, 0.0, "every blended route charges the user's tokens")

	ctx := types.NewRoutingContext(context.Background(), vtc.RouterVTCBasic, testModelName,
		"please summarize this document", "req-vtc-direct", "alice")
	defer ctx.Delete()
	_, err = vtcRouter.Route(ctx, pods)
	require.NoError(t, err)
	perRequest, err := tracker.GetTokenCount(context.Background(), "alice")
	require.NoError(t, err)
	assert.InDelta(t, 3*perRequest, tokens, 1e-9, "the blend charges once per request, the same as a direct route")
}

// A strategy repeated in the string shares one scorer, so the request is
// charged once, not once per mention.
func TestSelectVTCBasicRepeatedStrategyChargesOnce(t *testing.T) {
	withAutoBlendWeights(t, 0, 0)
	cache.InitForTest()

	config := vtc.DefaultVTCConfig()
	tracker := vtc.NewInMemorySlidingWindowTokenTracker(&config)
	vtcRouter, err := vtc.NewBasicVTCRouter(tracker, vtc.NewSimpleTokenEstimator(), &config)
	require.NoError(t, err)
	rm := NewRouterManager()
	rm.RegisterProvider(vtc.RouterVTCBasic, func(_ *types.RoutingContext) (types.Router, error) {
		return vtcRouter, nil
	})
	pods := &utils.PodArray{Pods: []*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-a", Namespace: "default"},
			Status:     v1.PodStatus{PodIP: "10.0.0.1", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-b", Namespace: "default"},
			Status:     v1.PodStatus{PodIP: "10.0.0.2", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}},
		},
	}}

	route := func(algorithm, user string) float64 {
		ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(algorithm), testModelName,
			"please summarize this document", "req-"+user, user)
		defer ctx.Delete()
		router, err := rm.Select(ctx)
		require.NoError(t, err)
		_, err = router.Route(ctx, pods)
		require.NoError(t, err)
		tokens, err := tracker.GetTokenCount(context.Background(), user)
		require.NoError(t, err)
		return tokens
	}

	once := route("vtc-basic", "alice")
	require.Greater(t, once, 0.0)
	assert.InDelta(t, once, route("vtc-basic:1,vtc-basic:2,vtc-basic:3", "bob"), 1e-9,
		"three mentions of vtc-basic charge the same as one")
}

func TestSelectPrefixCacheBlendExcludesLeastRequest(t *testing.T) {
	withAutoBlendWeights(t, 1, 1)
	rm := NewRouterManager()
	rm.RegisterProvider(RouterPrefixCache, func(_ *types.RoutingContext) (types.Router, error) {
		return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}, nil
	})
	registerBlendScorers(rm)

	ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, testModelName, "hello", "req-blend-prefix-cache", "")
	router, err := rm.Select(ctx)
	assert.NoError(t, err)
	multi, isMulti := router.(*multiStrategyRouter)
	assert.True(t, isMulti)
	assert.Contains(t, multi.scorers, string(RouterPrefixCache))
	assert.Contains(t, multi.scorers, string(RouterLoadBalance))
	assert.NotContains(t, multi.scorers, string(RouterLeastRequestTopK), "prefix-cache already accounts for load via ApplyLoadImbalanceGate and its own stddev filtering, so least-request-top-k must not also dilute its cache-affinity signal")
	assert.NotContains(t, multi.scorers, string(RouterLeastRequest))
	assert.Equal(t, []RouterItem{
		{Name: string(RouterPrefixCache), Coefficient: autoBlendPrefixCacheWeight},
		{Name: string(RouterLoadBalance), Coefficient: autoBlendPrefixCacheLoadBalanceWeight},
	}, multi.config.Items)
	assert.Equal(t, fmt.Sprintf("prefix-cache:%d,load-balance:%d",
		autoBlendPrefixCacheWeight, autoBlendPrefixCacheLoadBalanceWeight), ctx.ResolvedStrategy)
	assert.Equal(t, RouterPrefixCache, ctx.Algorithm, "the requested algorithm must stay untouched")
}

func TestSelectSessionAffinityGetsNoAutoBlend(t *testing.T) {
	withAutoBlendWeights(t, 1, 1)
	rm := NewRouterManager()
	sessionAffinity := &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}
	rm.RegisterProvider(RouterSessionAffinity, func(_ *types.RoutingContext) (types.Router, error) {
		return sessionAffinity, nil
	})
	registerBlendScorers(rm)

	ctx := types.NewRoutingContext(context.Background(), RouterSessionAffinity, testModelName, "hello", "req-blend-session-affinity", "")
	router, err := rm.Select(ctx)
	assert.NoError(t, err)
	_, isMulti := router.(*multiStrategyRouter)
	assert.False(t, isMulti, "a bare session-affinity request must run its own Route()/ScoreAll() unblended: its binary scoring means any load-balance weight below its own would never change the outcome, so blending it in would be dead weight at best")
	assert.Same(t, sessionAffinity, router)
	assert.Equal(t, string(RouterSessionAffinity), ctx.ResolvedStrategy)
}

func TestLookupReturnsSessionAffinitySingleton(t *testing.T) {
	rm := NewRouterManager()
	rm.Register(RouterSessionAffinity, NewSessionAffinityRouter)
	rm.Init()

	a, err := rm.Lookup(RouterSessionAffinity)
	assert.NoError(t, err)
	b, err := rm.Lookup(RouterSessionAffinity)
	assert.NoError(t, err)
	assert.Same(t, a, b)
	_, ok := a.(RedisBackedRouter)
	assert.True(t, ok)
}

func TestSelectNonPrefixCacheBlendStillIncludesLeastRequest(t *testing.T) {
	withAutoBlendWeights(t, 1, 1)
	rm := NewRouterManager()
	rm.RegisterProvider(types.RoutingAlgorithm("blendable-primary"), func(_ *types.RoutingContext) (types.Router, error) {
		return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}, nil
	})
	registerBlendScorers(rm)

	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("blendable-primary"), testModelName, "hello", "req-blend-non-prefix-cache", "")
	router, err := rm.Select(ctx)
	assert.NoError(t, err)
	multi, isMulti := router.(*multiStrategyRouter)
	assert.True(t, isMulti)
	assert.Contains(t, multi.scorers, string(RouterLoadBalance))
	assert.Contains(t, multi.scorers, string(RouterLeastRequestTopK), "non-prefix-cache strategies should still get least-request-top-k blended in for multi-port support")
}

func TestSelectHonorsExplicitZeroWeightOptOutForLoadBalance(t *testing.T) {
	withAutoBlendWeights(t, 1, 1)
	rm := NewRouterManager()
	primary := &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}
	rm.RegisterProvider(types.RoutingAlgorithm("blendable-primary"), func(_ *types.RoutingContext) (types.Router, error) {
		return primary, nil
	})
	registerBlendScorers(rm)

	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("blendable-primary,load-balance:0"), testModelName, "hello", "req-optout-lb", "")
	router, err := rm.Select(ctx)
	assert.NoError(t, err)
	multi, isMulti := router.(*multiStrategyRouter)
	assert.True(t, isMulti)
	assert.NotContains(t, multi.scorers, string(RouterLoadBalance), "explicit load-balance:0 must not be silently re-added by auto-blend")
	assert.Contains(t, multi.scorers, string(RouterLeastRequestTopK))
	assert.Contains(t, multi.scorers, "blendable-primary")
}

func TestSelectHonorsExplicitZeroWeightOptOutForLeastRequest(t *testing.T) {
	for _, name := range []string{"least-request", "least-request-top-k"} {
		t.Run(name, func(t *testing.T) {
			withAutoBlendWeights(t, 1, 1)
			rm := NewRouterManager()
			primary := &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}
			rm.RegisterProvider(types.RoutingAlgorithm("blendable-primary"), func(_ *types.RoutingContext) (types.Router, error) {
				return primary, nil
			})
			registerBlendScorers(rm)

			ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("blendable-primary,"+name+":0"), testModelName, "hello", "req-optout-lr", "")
			router, err := rm.Select(ctx)
			assert.NoError(t, err)
			multi, isMulti := router.(*multiStrategyRouter)
			assert.True(t, isMulti)
			assert.NotContains(t, multi.scorers, string(RouterLeastRequestTopK), "explicit %s:0 must not be silently re-added by auto-blend", name)
			assert.NotContains(t, multi.scorers, string(RouterLeastRequest), "explicit %s:0 must not be silently re-added by auto-blend", name)
			assert.Contains(t, multi.scorers, string(RouterLoadBalance))
			assert.Contains(t, multi.scorers, "blendable-primary")
		})
	}
}

// A caller who explicitly asked for plain least-request already has a load-count scorer, so the
// blend must not layer least-request-top-k on top as a second, redundant one.
func TestSelectExplicitLeastRequestIsNotGivenTopKToo(t *testing.T) {
	withAutoBlendWeights(t, 1, 1)
	rm := NewRouterManager()
	rm.RegisterProvider(types.RoutingAlgorithm("blendable-primary"), func(_ *types.RoutingContext) (types.Router, error) {
		return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}, nil
	})
	registerBlendScorers(rm)

	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("blendable-primary,least-request"), testModelName, "hello", "req-explicit-lr", "")
	router, err := rm.Select(ctx)
	assert.NoError(t, err)
	multi, isMulti := router.(*multiStrategyRouter)
	assert.True(t, isMulti)
	assert.Contains(t, multi.scorers, string(RouterLeastRequest))
	assert.NotContains(t, multi.scorers, string(RouterLeastRequestTopK))
	assert.Contains(t, multi.scorers, string(RouterLoadBalance))
}

// The blend's port selection for multi-port pods reads the cache of whichever load-count scorer
// is configured (least-request-top-k, or its least-request alias), and prefers least-request-top-k,
// which is what the blend appends.
func TestMultiStrategyRouterPortSelectionCache(t *testing.T) {
	topKCache := &po2FakeCache{}
	leastRequestCache := &po2FakeCache{}
	topK := least.NewLeastRequestTopKRouterWithCache(topKCache)
	leastRequest := least.NewLeastRequestTopKRouterWithCache(leastRequestCache)

	tests := []struct {
		name    string
		scorers map[string]types.PodScorer
		want    cache.Cache
	}{
		{name: "top-k only", scorers: map[string]types.PodScorer{string(RouterLeastRequestTopK): topK}, want: topKCache},
		{name: "least-request only", scorers: map[string]types.PodScorer{string(RouterLeastRequest): leastRequest}, want: leastRequestCache},
		{name: "both prefers top-k", scorers: map[string]types.PodScorer{
			string(RouterLeastRequestTopK): topK, string(RouterLeastRequest): leastRequest,
		}, want: topKCache},
		{name: "neither", scorers: map[string]types.PodScorer{}, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &multiStrategyRouter{scorers: tt.scorers}

			assert.Equal(t, tt.want, m.portSelectionCache())
		})
	}
}

// With data-parallel pods the blend must still pick a port, via whichever load-count scorer it
// carries -- including least-request-top-k, which replaced least-request as the blend's scorer.
func TestMultiStrategyRouterSetsPortForMultiPortPods(t *testing.T) {
	pods := po2TestPods("pod1")
	pods[0].Spec.Containers = []v1.Container{{Env: []v1.EnvVar{{Name: "data-parallel-size", Value: "2"}}}}
	fake := &po2FakeCache{PortRunning: map[string]float64{"pod1/8000": 5, "pod1/8001": 1}}
	ports := map[string][]int{po2PodKey("pod1"): {8000, 8001}}
	assert.True(t, routeutil.IsMultiPortPods(pods), "fixture must be a data-parallel pod")

	m := &multiStrategyRouter{scorers: map[string]types.PodScorer{
		string(RouterLeastRequestTopK): least.NewLeastRequestTopKRouterWithCache(fake),
	}}
	ctx := types.NewRoutingContext(context.Background(), RouterLeastRequestTopK, testModelName, "", "req-port", "")

	m.setTargetPortIfNeeded(ctx, newPo2PodList(pods, ports), pods[0])

	assert.Equal(t, 8001, ctx.TargetPort(), "the least loaded port of the target pod is chosen")
}

func TestSelectAutoBlendFastPathSkipsReprobingOnCacheHit(t *testing.T) {
	withAutoBlendWeights(t, 1, 1)
	rm := NewRouterManager()
	primaryCalls := 0
	rm.RegisterProvider(types.RoutingAlgorithm("blendable-primary"), func(_ *types.RoutingContext) (types.Router, error) {
		primaryCalls++
		return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}, nil
	})
	registerBlendScorers(rm)

	firstCtx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("blendable-primary"), testModelName, "hello", "req-fastpath-0", "")
	_, err := rm.Select(firstCtx)
	assert.NoError(t, err)
	callsAfterFirst := primaryCalls
	assert.Positive(t, callsAfterFirst, "the first request must construct+probe the primary strategy")

	for i := 1; i < 5; i++ {
		ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("blendable-primary"), testModelName, "hello", fmt.Sprintf("req-fastpath-%d", i), "")
		router, err := rm.Select(ctx)
		assert.NoError(t, err)
		_, isMulti := router.(*multiStrategyRouter)
		assert.True(t, isMulti)
	}

	assert.Equal(t, callsAfterFirst, primaryCalls, "once the blended composite is cached, later requests must not reconstruct the primary strategy just to re-probe PodScorer support")
}

func TestGetOrCreateMultiStrategyRouterCapsCacheSize(t *testing.T) {
	oldMax := maxCachedAlgorithmStrings
	maxCachedAlgorithmStrings = 2
	t.Cleanup(func() { maxCachedAlgorithmStrings = oldMax })

	rm := NewRouterManager()
	rm.RegisterProvider(types.RoutingAlgorithm("cap-s1"), func(_ *types.RoutingContext) (types.Router, error) {
		return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}, nil
	})
	rm.RegisterProvider(types.RoutingAlgorithm("cap-s2"), func(_ *types.RoutingContext) (types.Router, error) {
		return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}, nil
	})

	for i := 0; i < 5; i++ {
		algStr := fmt.Sprintf("cap-s1:%d,cap-s2:1", i+1)
		cfg, err := ParseMultiRouterConfig(algStr)
		assert.NoError(t, err)
		ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(algStr), testModelName, "hello", fmt.Sprintf("req-cap-%d", i), "")
		_, err = rm.getOrCreateMultiStrategyRouter(algStr, cfg, ctx)
		assert.NoError(t, err)
	}

	rm.routerMu.RLock()
	cacheSize := len(rm.multiRouterCache)
	rm.routerMu.RUnlock()
	assert.LessOrEqual(t, cacheSize, 2, "multiRouterCache must stay bounded by maxCachedAlgorithmStrings regardless of how many distinct client-supplied strings are seen")
}

func TestSelectCachesMultiStrategyRouter(t *testing.T) {
	rm := NewRouterManager()
	providerCalls := 0
	registerScorer := func(name types.RoutingAlgorithm) {
		rm.RegisterProvider(name, func(_ *types.RoutingContext) (types.Router, error) {
			providerCalls++
			return &fakeScoreableRouter{
				fakeScorer: fakeScorer{polarity: types.PolarityMost},
			}, nil
		})
	}
	registerScorer(types.RoutingAlgorithm("cached-s1"))
	registerScorer(types.RoutingAlgorithm("cached-s2"))

	ctx1 := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("cached-s1,cached-s2"), testModelName, "hello", "req-cache-1", "")
	router1, err := rm.Select(ctx1)
	assert.NoError(t, err)

	ctx2 := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("cached-s1,cached-s2"), testModelName, "hello", "req-cache-2", "")
	router2, err := rm.Select(ctx2)
	assert.NoError(t, err)

	assert.Same(t, router1, router2)
	assert.Equal(t, 2, providerCalls)
}

func TestValidateRejectsNonScorerInMultiStrategy(t *testing.T) {
	rm := NewRouterManager()
	rm.RegisterProvider(types.RoutingAlgorithm("validate-scorer"), func(_ *types.RoutingContext) (types.Router, error) {
		return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}, nil
	})
	rm.RegisterProvider(types.RoutingAlgorithm("validate-non-scorer"), func(_ *types.RoutingContext) (types.Router, error) {
		return randomRouter{}, nil
	})

	algorithm, ok := rm.Validate("validate-scorer,validate-non-scorer")
	assert.False(t, ok)
	assert.Equal(t, types.RoutingAlgorithm(RouterNotSet), algorithm)

	algorithm, ok = rm.Validate("validate-non-scorer")
	assert.True(t, ok)
	assert.Equal(t, types.RoutingAlgorithm("validate-non-scorer"), algorithm)
}

func TestValidateRejectsNilProviderInMultiStrategy(t *testing.T) {
	rm := NewRouterManager()
	rm.RegisterProvider(types.RoutingAlgorithm("validate-scorer"), func(_ *types.RoutingContext) (types.Router, error) {
		return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}, nil
	})
	rm.routerMu.Lock()
	rm.routerFactory[types.RoutingAlgorithm("validate-nil-provider")] = nil
	rm.routerMu.Unlock()

	algorithm, ok := rm.Validate("validate-scorer,validate-nil-provider")
	assert.False(t, ok)
	assert.Equal(t, types.RoutingAlgorithm(RouterNotSet), algorithm)

	algorithm, ok = rm.Validate("validate-nil-provider")
	assert.False(t, ok)
	assert.Equal(t, types.RoutingAlgorithm(RouterNotSet), algorithm)
}

func podsFromCache(c *cache.Store) *utils.PodArray {
	return &utils.PodArray{Pods: c.ListPods()}
}

func requestContext(model string) *types.RoutingContext {
	return types.NewRoutingContext(context.Background(), RouterNotSet, model, "", "id", "")
}

func TestSetFallback(t *testing.T) {
	deployment := "deployment"
	store := cache.NewForTest()
	store = cache.InitWithModelRouterProvider(store, NewSLORouter)
	storeCh := cache.InitWithAsyncPods(store, []*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      deployment + "-replicaset-pod1",
				Namespace: "default",
				Labels: map[string]string{
					utils.DeploymentIdentifier: deployment,
				},
			},
			Status: v1.PodStatus{
				PodIP: "1.0.0.1",
				Conditions: []v1.PodCondition{
					{
						Type:   v1.PodReady,
						Status: v1.ConditionTrue,
					},
				},
			},
		},
	}, "test model")
	Init() // Required to initialize the router registry after store was initialized and before pods are added.
	store = <-storeCh

	_, err := store.GetRouter(RouterSLO.NewContext(context.Background(), "test model", "", "request id", ""))
	assert.Nil(t, err, "set fallback should wait router initialize")
}

func TestNoPods(t *testing.T) {
	c := cache.Store{}
	r1 := randomRouter{}
	model := ""
	targetPodIP, err := r1.Route(requestContext(model), podsFromCache(&c))
	assert.Empty(t, targetPodIP, "targetPodIP must be empty")
	assert.Error(t, err, "no pod has IP")

	r2 := least.NewLeastRequestTopKRouterWithCache(&c)
	targetPodIP, err = r2.Route(requestContext(model), podsFromCache(&c))
	assert.Empty(t, targetPodIP, "targetPodIP must be empty")
	assert.Error(t, err, "no pod has IP")

	r3 := throughputRouter{
		cache: &c,
	}
	targetPodIP, err = r3.Route(requestContext(model), podsFromCache(&c))
	assert.Empty(t, targetPodIP, "targetPodIP must be empty")
	assert.Error(t, err, "no pod has IP")
}

func TestWithNoIPPods(t *testing.T) {
	model := ""
	c := cache.NewWithPodsForTest([]*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "p1",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "p2",
			},
		},
	}, model)

	r1 := randomRouter{}
	targetPodIP, err := r1.Route(requestContext(model), podsFromCache(c))
	assert.Empty(t, targetPodIP, "targetPodIP must be empty")
	assert.Error(t, err, "no pod has IP")

	r3 := throughputRouter{
		cache: c,
	}
	targetPodIP, err = r3.Route(requestContext(model), podsFromCache(c))
	assert.Empty(t, targetPodIP, "targetPodIP must be empty")
	assert.Error(t, err, "no pod has IP")
}

func TestWithIPPods(t *testing.T) {
	// two case:
	// case 1: pod ready
	// case 2: pod ready & terminating -> we can send request at this moment.
	model := testModelName
	c := cache.NewWithPodsMetricsForTest(
		[]*v1.Pod{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "p1",
				},
				Status: v1.PodStatus{
					PodIP: "0.0.0.0",
					Conditions: []v1.PodCondition{
						{
							Type:   v1.PodReady,
							Status: v1.ConditionTrue,
						},
					},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "p2",
					DeletionTimestamp: &metav1.Time{Time: time.Now()},
				},
				Status: v1.PodStatus{
					PodIP: "1.0.0.0",
					Conditions: []v1.PodCondition{
						{
							Type:   v1.PodReady,
							Status: v1.ConditionTrue,
						},
					},
				},
			},
		},
		model,
		map[string]map[string]metrics.MetricValue{
			"p1": {
				metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 15},
				metrics.AvgPromptToksPerReq:        &metrics.SimpleMetricValue{Value: 20},
				metrics.AvgGenerationToksPerReq:    &metrics.SimpleMetricValue{Value: 20},
			},
			"p2": {
				metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 45},
				metrics.AvgPromptToksPerReq:        &metrics.SimpleMetricValue{Value: 15},
				metrics.AvgGenerationToksPerReq:    &metrics.SimpleMetricValue{Value: 2},
			},
		})

	pods := podsFromCache(c)
	assert.NotEqual(t, 0, pods.Len(), "No pods initiailized")

	r1 := randomRouter{}
	targetPodIP, err := r1.Route(requestContext(model), pods)
	assert.NoError(t, err)
	assert.NotEmpty(t, targetPodIP, "targetPodIP is not empty")

	r2 := least.NewLeastRequestTopKRouterWithCache(c)
	targetPodIP, err = r2.Route(requestContext(model), pods)
	assert.NoError(t, err)
	assert.NotEmpty(t, targetPodIP, "targetPodIP is not empty")

	r3 := throughputRouter{
		cache: c,
	}
	targetPodIP, err = r3.Route(requestContext(model), pods)
	assert.NoError(t, err)
	assert.NotEmpty(t, targetPodIP, "targetPodIP is not empty")
}

// TestSelectRandomPod tests the selectRandomPod function.
func TestSelectRandomPod(t *testing.T) {
	tests := []struct {
		name      string
		pods      []*v1.Pod
		expectErr bool
	}{
		{
			name: "Single ready pod",
			pods: []*v1.Pod{
				{
					Status: v1.PodStatus{
						PodIP: "10.0.0.1",
						Conditions: []v1.PodCondition{
							{
								Type:   v1.PodReady,
								Status: v1.ConditionTrue,
							},
						},
					},
				},
			},
			expectErr: false,
		},
		{
			name: "Multiple ready pods",
			pods: []*v1.Pod{
				{
					Status: v1.PodStatus{
						PodIP: "10.0.0.1",
						Conditions: []v1.PodCondition{
							{
								Type:   v1.PodReady,
								Status: v1.ConditionTrue,
							},
						},
					},
				},
				{
					Status: v1.PodStatus{
						PodIP: "10.0.0.2",
						Conditions: []v1.PodCondition{
							{
								Type:   v1.PodReady,
								Status: v1.ConditionTrue,
							},
						},
					},
				},
				{
					Status: v1.PodStatus{
						PodIP: "10.0.0.3",
						Conditions: []v1.PodCondition{
							{
								Type:   v1.PodReady,
								Status: v1.ConditionTrue,
							},
						},
					},
				},
			},
			expectErr: false,
		},
		{
			name:      "No pods",
			pods:      []*v1.Pod{},
			expectErr: true,
		},
		{
			name: "Pods without IP",
			pods: []*v1.Pod{
				{
					Status: v1.PodStatus{PodIP: ""},
				},
			},
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a new random generator with a fixed seed for consistent test results
			// Seed randomness for consistent results in tests
			r := rand.New(rand.NewSource(42))
			chosenPod, err := utils.SelectRandomPod(tt.pods, r.Intn)
			if tt.expectErr {
				if err == nil {
					t.Errorf("expected an error but got none")
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				podIP := chosenPod.Status.PodIP
				// Verify that the returned pod IP exists in the input map
				found := false
				for _, pod := range tt.pods {
					if pod.Status.PodIP == podIP {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("returned pod IP %v is not in the input pods", podIP)
				}
			}
		})
	}
}

func TestMultiStrategyRouter_Route(t *testing.T) {
	podA := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "podA"},
		Status: v1.PodStatus{
			PodIP: "1.1.1.1",
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}
	podB := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "podB"},
		Status: v1.PodStatus{
			PodIP: "2.2.2.2",
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}

	readyPodList := wrapper{[]*v1.Pod{podA, podB}}

	scorers := map[string]types.PodScorer{
		"strategy1": &fakeScorer{
			polarity: types.PolarityMost,
			scores: map[*v1.Pod]float64{
				podA: 100,
				podB: 50,
			},
		},
	}
	cfg := &MultiRouterConfig{
		Items: []RouterItem{
			{Name: "strategy1", Coefficient: 1},
		},
	}

	m := &multiStrategyRouter{
		config:  cfg,
		scorers: scorers,
	}

	ip, err := m.Route(types.NewRoutingContext(context.Background(), RouterNotSet, "model", "", "id", ""), readyPodList)
	if err != nil {
		t.Fatalf("Route error: %v", err)
	}
	if !strings.Contains(ip, "1.1.1.1") {
		t.Errorf("Expected podA IP to contain 1.1.1.1, got %v", ip)
	}

	// Test no ready pods
	emptyPodList := wrapper{[]*v1.Pod{}}
	_, err = m.Route(types.NewRoutingContext(context.Background(), RouterNotSet, "model", "", "id", ""), emptyPodList)
	if err == nil {
		t.Errorf("Expected error for empty pod list")
	}
}

func TestE2EMultiStrategyRouting(t *testing.T) {
	// Initialize cache with specific metrics for different pods to simulate real environment
	model := testModelName
	podA := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "podA", Namespace: "default"},
		Status: v1.PodStatus{
			PodIP: "1.1.1.1",
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}
	podB := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "podB", Namespace: "default"},
		Status: v1.PodStatus{
			PodIP: "2.2.2.2",
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}

	c := cache.NewWithPodsMetricsForTest(
		[]*v1.Pod{podA, podB},
		model,
		map[string]map[string]metrics.MetricValue{
			"podA": {
				// least-request wants lower running requests
				metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 10},
				// throughput wants higher throughput
				metrics.AvgPromptToksPerReq:     &metrics.SimpleMetricValue{Value: 100},
				metrics.AvgGenerationToksPerReq: &metrics.SimpleMetricValue{Value: 50},
			},
			"podB": {
				metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 2},  // B is better for least-request
				metrics.AvgPromptToksPerReq:        &metrics.SimpleMetricValue{Value: 10}, // B is worse for throughput
				metrics.AvgGenerationToksPerReq:    &metrics.SimpleMetricValue{Value: 5},
			},
		})

	pods := podsFromCache(c)
	assert.Equal(t, 2, pods.Len())

	// Force initialize router registry using our test cache
	// Normally `Init()` initializes routers using `cache.Get()`. We override the factory specifically for testing here.
	rm := NewRouterManager()

	// Register least-request (an alias for least-request-top-k) with the test cache
	rm.Register(RouterLeastRequest, func() (types.Router, error) {
		return least.NewLeastRequestTopKRouterWithCache(c), nil
	})

	// Register throughput with the test cache
	rm.Register(RouterThroughput, func() (types.Router, error) {
		return throughputRouter{cache: c}, nil
	})

	// Register session-affinity
	rm.Register(RouterSessionAffinity, func() (types.Router, error) {
		return NewSessionAffinityRouter()
	})

	// Register prefix-cache
	rm.Register(RouterPrefixCache, func() (types.Router, error) {
		return prefixcache.NewPrefixCacheRouterWithOptions(c, prefixcacheindexer.NewPrefixHashTable())
	})

	rm.Init()

	// 1. E2E Test: Least Request dominates (Weight 10 vs 1)
	t.Run("E2E_MultiStrategy_LeastRequest_Dominates", func(t *testing.T) {
		algString := "least-request:10,throughput:1"
		ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(algString), model, "", "req1", "")

		router, err := rm.Select(ctx)
		assert.NoError(t, err)

		_, isMulti := router.(*multiStrategyRouter)
		assert.True(t, isMulti, "Expected multiStrategyRouter")

		targetIP, err := router.Route(ctx, pods)
		assert.NoError(t, err)

		// podB should win because least-request has weight 10, and podB has 2 requests vs podA's 10.
		// Normalized scores:
		// least-request: podA=0.0, podB=1.0. Weight=10
		// throughput: podA=1.0, podB=0.0. Weight=1
		// Total: podA = 1, podB = 10 -> podB wins!
		assert.Contains(t, targetIP, "2.2.2.2")
	})

	// 2. E2E Test: Throughput dominates (Weight 10 vs 1)
	t.Run("E2E_MultiStrategy_Throughput_Dominates", func(t *testing.T) {
		algString := "least-request:1,throughput:10"
		ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(algString), model, "", "req2", "")

		router, err := rm.Select(ctx)
		assert.NoError(t, err)

		targetIP, err := router.Route(ctx, pods)
		assert.NoError(t, err)

		// Throughput now uses types.PolarityLeast (lower accumulated throughput is better)
		// podB has lower throughput scores than podA (10/5 vs 100/50), so podB is better for throughput.
		// Total: podA = 0, podB = 10 -> podB wins!
		assert.Contains(t, targetIP, "2.2.2.2")
	})

	// 4. E2E Test: 3 strategies, including one without coefficient (defaults to 1), and one with 0 (ignored)
	t.Run("E2E_MultiStrategy_Three_Strategies_With_Corner_Cases", func(t *testing.T) {
		// least-request has no weight (defaults to 1)
		// throughput has weight 2
		// least-latency has weight 0 (should be parsed out and completely ignored)
		algString := "least-request,throughput:2,least-latency:0"
		ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(algString), model, "", "req4", "")

		router, err := rm.Select(ctx)
		assert.NoError(t, err)

		targetIP, err := router.Route(ctx, pods)
		assert.NoError(t, err)

		// The active strategies are least-request (weight 1) and throughput (weight 2)
		// least-request: podA=0.0, podB=1.0. Weight=1. Score contribution: A=0, B=1
		// throughput: podA=0.0, podB=1.0. Weight=2. Score contribution: A=0, B=2
		// Total: podA = 0, podB = 3 -> podB wins
		assert.Contains(t, targetIP, "2.2.2.2")
	})

	// 5. E2E Test: Invalid configuration format fallback
	t.Run("E2E_MultiStrategy_Invalid_Format_Fallback", func(t *testing.T) {
		// "invalid-strategy:1" is not registered. It should return an error to preserve 400 Bad Request.
		algString := "least-request:1,invalid-strategy:1"
		ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(algString), model, "", "req5", "")

		router, err := rm.Select(ctx)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported router strategy")
		assert.Nil(t, router)
	})

	// 6. E2E Test: Session Affinity combined with Least Request
	t.Run("E2E_MultiStrategy_SessionAffinity_And_LeastRequest", func(t *testing.T) {
		// Session affinity is highly opinionated - either 1 or 0
		// Weight 10 for session affinity means it will heavily bias towards the session pod
		algString := "session-affinity:10,least-request:1"
		ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(algString), model, "", "req6", "")

		router, err := rm.Select(ctx)
		assert.NoError(t, err)

		targetIP, err := router.Route(ctx, pods)
		assert.NoError(t, err)

		// The active strategies are session-affinity (weight 10) and least-request (weight 1).
		// Request has no session header, so session-affinity gives 0 to all pods.
		// session-affinity: podA=0.0, podB=0.0. Weight=10. Score contribution: A=0.0, B=0.0
		// least-request: podA (1 req) = 0.0, podB (0 req) = 1.0. Weight=1. Score contribution: A=0.0, B=1.0
		// Total: podA = 0.0, podB = 1.0 -> podB wins
		assert.Contains(t, targetIP, "2.2.2.2")
	})

	// 7. E2E Test: Prefix Cache combined with Least Request
	t.Run("E2E_MultiStrategy_PrefixCache_And_LeastRequest", func(t *testing.T) {
		// Prefix cache is 1, least-request is 2
		algString := "prefix-cache:1,least-request:2"
		ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(algString), model, "input text", "req7", "")

		router, err := rm.Select(ctx)
		assert.NoError(t, err)

		targetIP, err := router.Route(ctx, pods)
		assert.NoError(t, err)

		// The active strategies are prefix-cache (weight 1) and least-request (weight 2).
		// We didn't seed any prefix cache, so prefix-cache gives 0.0 to all pods.
		// Min=0, Max=0, so normalizeScoresArray will give 1.0 to all scored pods.
		// prefix-cache: podA=1.0, podB=1.0. Weight=1. Score contribution: A=1.0, B=1.0
		// least-request: podA (10 req) = 0.0, podB (2 req) = 1.0. Weight=2. Score contribution: A=0.0, B=2.0
		// Total: podA = 1.0, podB = 3.0 -> podB wins
		assert.Contains(t, targetIP, "2.2.2.2")
	})

	// --- 8. E2E Test: Multi-Strategy vs Single Strategy Comparison Tests ---
	// Let's demonstrate how multi-strategy provides a more optimal solution than a single strategy.

	// Test 8a: Single Strategy (least-request) fails to consider throughput load
	t.Run("E2E_SingleStrategy_LeastRequest_Only", func(t *testing.T) {
		algString := "least-request"
		ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(algString), model, "test request", "req8a", "")

		router, err := rm.Select(ctx)
		assert.NoError(t, err)

		targetIP, err := router.Route(ctx, pods)
		assert.NoError(t, err)

		// Pod B has 2 requests, Pod A has 10 requests.
		// "least-request" purely looks at current active requests, so it picks Pod B.
		assert.Contains(t, targetIP, "2.2.2.2")
	})

	// Test 8b: Single Strategy (throughput) fails to consider current active requests
	t.Run("E2E_SingleStrategy_Throughput_Only", func(t *testing.T) {
		algString := "throughput"
		ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(algString), model, "test request", "req8b", "")

		router, err := rm.Select(ctx)
		assert.NoError(t, err)

		targetIP, err := router.Route(ctx, pods)
		assert.NoError(t, err)

		assert.Contains(t, targetIP, "2.2.2.2") // Throughput is polarity least: Pod B is best
	})

	// Let's modify the metrics temporarily to create a scenario where single strategies disagree,
	// but multi-strategy finds the sweet spot.
	podC := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "podC", Namespace: "default"},
		Status: v1.PodStatus{
			PodIP: "3.3.3.3",
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}

	// Re-initialize cache with 3 pods for the advanced comparison
	c3 := cache.NewWithPodsMetricsForTest(
		[]*v1.Pod{podA, podB, podC},
		model,
		map[string]map[string]metrics.MetricValue{
			"podA": {
				// Very low active requests, but historically massive throughput (very tired/hot)
				metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 1},
				metrics.AvgPromptToksPerReq:        &metrics.SimpleMetricValue{Value: 500},
				metrics.AvgGenerationToksPerReq:    &metrics.SimpleMetricValue{Value: 500},
				// throughput score = 1500 (Worst for throughput, best for least-request)
			},
			"podB": {
				// Historically barely used, but currently slammed with requests
				metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 50}, // Worst
				metrics.AvgPromptToksPerReq:        &metrics.SimpleMetricValue{Value: 5},
				metrics.AvgGenerationToksPerReq:    &metrics.SimpleMetricValue{Value: 5},
				// throughput score = 15 (Best for throughput, worst for least-request)
			},
			"podC": {
				// The "Sweet Spot": Medium active requests, medium historical throughput
				metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 10}, // Medium
				metrics.AvgPromptToksPerReq:        &metrics.SimpleMetricValue{Value: 50},
				metrics.AvgGenerationToksPerReq:    &metrics.SimpleMetricValue{Value: 50},
				// throughput score = 150 (Medium)
			},
		})
	pods3 := podsFromCache(c3)

	// Update router manager with the new 3-pod cache
	rm3 := NewRouterManager()
	rm3.Register(RouterLeastRequest, func() (types.Router, error) { return least.NewLeastRequestTopKRouterWithCache(c3), nil })
	rm3.Register(RouterThroughput, func() (types.Router, error) { return throughputRouter{cache: c3}, nil })
	rm3.Init()

	// Test 8c: Single Strategy (least-request) picks Pod A, ignoring that A is historically overloaded
	t.Run("E2E_Comparison_Single_LeastRequest", func(t *testing.T) {
		ctx := types.NewRoutingContext(context.Background(), "least-request", model, "", "req8c", "")
		router, _ := rm3.Select(ctx)
		targetIP, _ := router.Route(ctx, pods3)
		assert.Contains(t, targetIP, "1.1.1.1") // Picks Pod A
	})

	// Test 8d: Single Strategy (throughput) picks Pod B (historically least loaded)
	t.Run("E2E_Comparison_Single_Throughput", func(t *testing.T) {
		ctx := types.NewRoutingContext(context.Background(), "throughput", model, "", "req8d", "")
		router, _ := rm3.Select(ctx)
		targetIP, _ := router.Route(ctx, pods3)
		assert.Contains(t, targetIP, "2.2.2.2") // Picks Pod B
	})

	// Test 8e: Multi-Strategy (least-request:1, throughput:1) finds the balanced Pod C
	t.Run("E2E_Comparison_MultiStrategy_Balanced", func(t *testing.T) {
		// By combining both with equal weight, the router avoids the extremes and picks Pod C
		ctx := types.NewRoutingContext(context.Background(), "least-request:1,throughput:1", model, "", "req8e", "")
		router, _ := rm3.Select(ctx)
		targetIP, _ := router.Route(ctx, pods3)

		assert.Contains(t, targetIP, "3.3.3.3")
	})

	// 9. E2E Test: Reviewer's Benchmark Scenario (prefix-cache:0.75, least-request:0.125, throughput:0.125)
	// Converted to integer coefficients (x8): prefix-cache:6, least-request:1, throughput:1
	// If the user omits `:1` it uses default weight 1, so the config is `prefix-cache:6,least-request,throughput`
	t.Run("E2E_MultiStrategy_Reviewer_Benchmark_Simulation", func(t *testing.T) {
		algString := "prefix-cache:6,least-request,throughput"
		ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(algString), model, "another request", "req8", "")

		router, err := rm.Select(ctx)
		assert.NoError(t, err)

		targetIP, err := router.Route(ctx, pods)
		assert.NoError(t, err)

		// Expected Calculation:
		// 1. prefix-cache (weight 6): No cache match seeded. Min=0, Max=0. Both pods get normalized score 1.0.
		//    Weighted: A = 6.0, B = 6.0
		// 2. least-request (weight 1): Pod A=10, Pod B=2. (types.PolarityLeast). Max=10, Min=2.
		//    Pod A: (10-10)/8 = 0.0. Pod B: (10-2)/8 = 1.0.
		//    Weighted: A = 0.0, B = 1.0
		// 3. throughput (weight 1): Pod A=250, Pod B=25. (types.PolarityLeast). Max=250, Min=25.
		//    Pod A: (250-250)/225 = 0.0. Pod B: (250-25)/225 = 1.0.
		//    Weighted: A = 0.0, B = 1.0
		//
		// Total score A: 6.0 + 0.0 + 0.0 = 6.0
		// Total score B: 6.0 + 1.0 + 1.0 = 8.0 -> Pod B wins!
		assert.Contains(t, targetIP, "2.2.2.2")
	})
}

func TestLoadAutoBlendWeightsFromEnvAcceptsDocumentedZero(t *testing.T) {
	t.Setenv("AIBRIX_ROUTING_AUTO_BLEND_LOAD_BALANCE_WEIGHT", "0")
	t.Setenv("AIBRIX_ROUTING_AUTO_BLEND_LEAST_REQUEST_WEIGHT", "0")
	t.Setenv("AIBRIX_ROUTING_AUTO_BLEND_PREFIX_CACHE_LOAD_BALANCE_WEIGHT", "0")
	t.Setenv("AIBRIX_ROUTING_AUTO_BLEND_PREFIX_CACHE_WEIGHT", "0")

	weights := loadAutoBlendWeightsFromEnv()
	assert.Equal(t, 0, weights.loadBalance, "0 disables the auto-blend, as documented")
	assert.Equal(t, 0, weights.leastRequest, "0 omits least-request-top-k, as documented")
	assert.Equal(t, 0, weights.prefixCacheLoadBalance)
	assert.Equal(t, 5, weights.prefixCache, "prefix-cache must keep a positive weight, as the profile requires")

	cfg, err := ParseMultiRouterConfig("least-latency")
	assert.NoError(t, err)
	_, ok := appendLoadBalanceBlend("least-latency", cfg, weights)
	assert.False(t, ok, "a zero load-balance weight from the environment disables the blend")
}

func TestLoadAutoBlendWeightsFromEnvFallsBackOnInvalid(t *testing.T) {
	t.Setenv("AIBRIX_ROUTING_AUTO_BLEND_LOAD_BALANCE_WEIGHT", "-1")
	t.Setenv("AIBRIX_ROUTING_AUTO_BLEND_LEAST_REQUEST_WEIGHT", "x")

	weights := loadAutoBlendWeightsFromEnv()
	assert.Equal(t, 1, weights.loadBalance)
	assert.Equal(t, 1, weights.leastRequest)
	assert.Equal(t, 4, weights.prefixCacheLoadBalance)
}

// The package-level weights are read once at init, so t.Setenv cannot reach
// them. Re-run this test in a child process with the variables set and check
// the values every consumer actually reads.
func TestAutoBlendPackageWeightsReadZeroFromEnv(t *testing.T) {
	if os.Getenv("AIBRIX_TEST_AUTO_BLEND_CHILD") == "1" {
		assert.Equal(t, 0, autoBlendLoadBalanceWeight)
		assert.Equal(t, 0, autoBlendLeastRequestTopKWeight)
		assert.Equal(t, 0, autoBlendPrefixCacheLoadBalanceWeight)
		assert.Equal(t, 5, autoBlendPrefixCacheWeight)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestAutoBlendPackageWeightsReadZeroFromEnv$")
	cmd.Env = append(os.Environ(),
		"AIBRIX_TEST_AUTO_BLEND_CHILD=1",
		"AIBRIX_ROUTING_AUTO_BLEND_LOAD_BALANCE_WEIGHT=0",
		"AIBRIX_ROUTING_AUTO_BLEND_LEAST_REQUEST_WEIGHT=0",
		"AIBRIX_ROUTING_AUTO_BLEND_PREFIX_CACHE_WEIGHT=0",
		"AIBRIX_ROUTING_AUTO_BLEND_PREFIX_CACHE_LOAD_BALANCE_WEIGHT=0",
	)
	out, err := cmd.CombinedOutput()
	assert.NoError(t, err, "child test failed:\n%s", out)
}

// erroringScorer is a PodScorer whose ScoreAll always fails.
type erroringScorer struct{ fakeScoreableRouter }

func (e *erroringScorer) ScoreAll(*types.RoutingContext, types.PodList) ([]float64, []bool, error) {
	return nil, nil, fmt.Errorf("scorer unavailable")
}

// A strategy whose ScoreAll fails must drop out of the blend for that request, not fail the
// request: the remaining strategies decide, however heavily the failed one is weighted.
func TestScoreAndRankIgnoresFailingStrategy(t *testing.T) {
	podA := newPod("pod-a", "10.0.0.1", true, nil)
	podB := newPod("pod-b", "10.0.0.2", true, nil)
	m := &multiStrategyRouter{
		config: &MultiRouterConfig{Items: []RouterItem{{Name: "good", Coefficient: 1}, {Name: "bad", Coefficient: 5}}},
		scorers: map[string]types.PodScorer{
			"good": &fakeScorer{scores: map[*v1.Pod]float64{podA: 1, podB: 0}, polarity: types.PolarityMost},
			"bad":  &erroringScorer{},
		},
	}
	ctx := types.NewRoutingContext(context.Background(), "good:1,bad:5", testModelName, "", "req-failing-strategy", "")

	winner, scores, err := m.scoreAndRank(ctx, wrapper{pods: []*v1.Pod{podA, podB}})
	require.NoError(t, err)
	assert.Same(t, podA, winner)
	assert.InDelta(t, 1.0/6.0, scores[podA], 1e-9, "only the working strategy's share of the weight counts")
	assert.Zero(t, scores[podB])
}

func TestMultiStrategyRouterRejectsZeroTotalWeight(t *testing.T) {
	podA := newPod("pod-a", "10.0.0.1", true, nil)
	podB := newPod("pod-b", "10.0.0.2", true, nil)
	m := &multiStrategyRouter{
		config:  &MultiRouterConfig{Items: []RouterItem{{Name: "s", Coefficient: 0}}},
		scorers: map[string]types.PodScorer{"s": &fakeScorer{polarity: types.PolarityMost}},
	}
	ctx := types.NewRoutingContext(context.Background(), "s:0", testModelName, "", "req-zero-weight", "")

	_, _, err := m.scoreAndRank(ctx, wrapper{pods: []*v1.Pod{podA, podB}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "total weight")

	_, err = m.Route(ctx, wrapper{pods: []*v1.Pod{podA, podB}})
	require.Error(t, err, "Route must surface the ranking error instead of picking a pod")

	_, err = m.Route(ctx, wrapper{})
	require.EqualError(t, err, "empty pod list")
}

func TestNewMultiStrategyRouterRejectsUnregisteredStrategy(t *testing.T) {
	rm := NewRouterManager()
	cfg := &MultiRouterConfig{Items: []RouterItem{{Name: "not-registered", Coefficient: 1}}}
	ctx := types.NewRoutingContext(context.Background(), "not-registered", testModelName, "", "req-unregistered", "")

	_, err := newMultiStrategyRouter(cfg, rm, ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not registered")
}

// tryAutoBlend must route the primary alone, and remember that only once, when the blended
// configuration cannot be built.
func TestTryAutoBlendSkipsUnusableBlends(t *testing.T) {
	ctx := types.NewRoutingContext(context.Background(), "primary", testModelName, "", "req-blend", "")
	primaryCfg := &MultiRouterConfig{Items: []RouterItem{{Name: "primary", Coefficient: 1}}}

	t.Run("blend collapses to one strategy", func(t *testing.T) {
		rm := NewRouterManager()
		router, ok := rm.tryAutoBlend(ctx, "primary", primaryCfg, "primary")
		assert.False(t, ok)
		assert.Nil(t, router)
		assert.Contains(t, rm.unblendableLogged, "primary")
	})
	t.Run("blend does not parse", func(t *testing.T) {
		rm := NewRouterManager()
		_, ok := rm.tryAutoBlend(ctx, "primary", primaryCfg, "primary:abc,load-balance")
		assert.False(t, ok)
		assert.Contains(t, rm.unblendableLogged, "primary")
	})
	t.Run("blend strategy not registered", func(t *testing.T) {
		rm := NewRouterManager()
		rm.RegisterProvider("primary", func(*types.RoutingContext) (types.Router, error) {
			return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}, nil
		})
		_, ok := rm.tryAutoBlend(ctx, "primary", primaryCfg, "primary,load-balance")
		assert.False(t, ok)
		assert.Contains(t, rm.unblendableLogged, "primary")
	})
	t.Run("primary provider is nil", func(t *testing.T) {
		rm := NewRouterManager()
		rm.RegisterProvider("primary", nil)
		registerBlendScorers(rm)
		_, ok := rm.tryAutoBlend(ctx, "primary", primaryCfg, "primary,load-balance")
		assert.False(t, ok)
		assert.Contains(t, rm.unblendableLogged, "primary", "a nil provider is a permanent skip")
	})
}

func TestLookupRejectsUnknownOrUninitializedStrategy(t *testing.T) {
	rm := NewRouterManager()
	_, err := rm.Lookup("never-registered")
	require.Error(t, err)

	rm.RegisterProvider("failed-init", nil)
	_, err = rm.Lookup("failed-init")
	require.Error(t, err, "a strategy whose construction failed must not be looked up")
}

// fakeFallbackRouter records the fallback a manager hands it.
type fakeFallbackRouter struct {
	fakeScoreableRouter
	fallback types.RoutingAlgorithm
	provider types.RouterProviderFunc
}

func (f *fakeFallbackRouter) SetFallback(fallback types.RoutingAlgorithm, provider types.RouterProviderFunc) {
	f.fallback, f.provider = fallback, provider
}

func TestRouterManagerSetFallbackErrors(t *testing.T) {
	t.Run("router does not support fallback", func(t *testing.T) {
		rm := NewRouterManager()
		rm.routerDoneInit()
		assert.ErrorIs(t, rm.SetFallback(&fakeScoreableRouter{}, RouterLeastRequest), ErrFallbackNotSupported)
	})
	t.Run("fallback not registered", func(t *testing.T) {
		rm := NewRouterManager()
		rm.routerDoneInit()
		r := &fakeFallbackRouter{}
		assert.ErrorIs(t, rm.SetFallback(r, RouterLeastRequest), ErrFallbackNotRegistered)
		assert.Empty(t, r.fallback)
	})
	t.Run("initialization never finished", func(t *testing.T) {
		rm := NewRouterManager()
		ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
		t.Cleanup(cancel)
		rm.routerInited = ctx
		<-ctx.Done()
		err := rm.SetFallback(&fakeFallbackRouter{}, RouterLeastRequest)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "did not initialized")
	})
	t.Run("registered fallback is wired", func(t *testing.T) {
		rm := NewRouterManager()
		rm.RegisterProvider(RouterLeastRequest, func(*types.RoutingContext) (types.Router, error) {
			return &fakeScoreableRouter{}, nil
		})
		rm.routerDoneInit()
		r := &fakeFallbackRouter{}
		require.NoError(t, rm.SetFallback(r, RouterLeastRequest))
		assert.Equal(t, RouterLeastRequest, r.fallback)
		assert.NotNil(t, r.provider)
	})
}

// Concurrent first requests for the same multi-strategy string must all share one router, so
// per-router state (a strategy's own bookkeeping) is not split across copies.
func TestGetOrCreateMultiStrategyRouterIsSharedUnderConcurrency(t *testing.T) {
	rm := NewRouterManager()
	for _, name := range []types.RoutingAlgorithm{"conc-s1", "conc-s2"} {
		rm.RegisterProvider(name, func(*types.RoutingContext) (types.Router, error) {
			return &fakeScoreableRouter{fakeScorer: fakeScorer{polarity: types.PolarityMost}}, nil
		})
	}
	const algStr = "conc-s1,conc-s2"
	cfg, err := ParseMultiRouterConfig(algStr)
	require.NoError(t, err)

	const callers = 16
	routers := make([]*multiStrategyRouter, callers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ctx := types.NewRoutingContext(context.Background(), algStr, testModelName, "", fmt.Sprintf("req-conc-%d", i), "")
			r, err := rm.getOrCreateMultiStrategyRouter(algStr, cfg, ctx)
			assert.NoError(t, err)
			routers[i] = r
		}(i)
	}
	close(start)
	wg.Wait()

	for i := 1; i < callers; i++ {
		assert.Same(t, routers[0], routers[i])
	}
}

func TestRoutingAlgorithms(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "RoutingAlgorithms Suite")
}

type externalAdapterTestCache struct {
	cache.Cache
}

func (*externalAdapterTestCache) RegisterRequestTracker(cache.RequestTracker) {}

func TestExternalRouterInitializationValidatesFallback(t *testing.T) {
	for _, tt := range []struct {
		name      string
		fallback  types.RoutingAlgorithm
		exclusive bool
	}{
		{name: "missing", fallback: "missing-router"},
		{name: "pd", fallback: RouterPD, exclusive: true},
		{name: "slo", fallback: RouterSLOPackLoad, exclusive: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvExternalRouterEndpoint, "http://router.default.svc/v1alpha1/select")
			t.Setenv(EnvExternalRouterPolicyMode, "Advisory")
			t.Setenv(EnvExternalRouterFailureMode, "FailClosed")
			t.Setenv(EnvExternalRouterFallback, string(tt.fallback))
			manager := NewRouterManagerWithCache(&externalAdapterTestCache{})
			manager.Init()
			initErr := manager.InitializationError(RouterExternal)
			require.Error(t, initErr)
			if tt.exclusive {
				require.ErrorContains(t, initErr, "exclusive")
			}
			_, valid := manager.Validate(string(RouterExternal))
			require.False(t, valid)
		})
	}
}

// least-gpu-cache is a deprecated alias for least-kv-cache: the name must stay registered (existing
// routing-strategy headers and config profiles pass it) but must resolve to the kv-cache router,
// wired to the same cache the manager was built with.
func TestLeastGpuCache_IsAliasForLeastKvCache(t *testing.T) {
	t.Run("default manager registers the alias", func(t *testing.T) {
		defaultRM.routerMu.RLock()
		defer defaultRM.routerMu.RUnlock()
		assert.Contains(t, defaultRM.routerConstructor, RouterLeastGpuCache)
	})

	t.Run("isolated manager resolves it to the kv-cache router on its own cache", func(t *testing.T) {
		pods := []*v1.Pod{newPod("p1", "1.1.1.1", true, nil)}
		c := cache.NewWithPodsModelMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{})
		rm := NewRouterManagerWithCache(c)
		rm.Init()

		_, valid := rm.Validate(string(RouterLeastGpuCache))
		assert.True(t, valid, "least-gpu-cache must stay a valid routing strategy")

		router, err := rm.Lookup(RouterLeastGpuCache)
		require.NoError(t, err)
		// The router type is unexported by package least, so compare against what least-kv-cache
		// itself builds on the same cache: same dynamic type and same cache handle.
		want, err := least.NewLeastKvCacheRouterWithCache(c)
		require.NoError(t, err)
		assert.Equal(t, reflect.TypeOf(want), reflect.TypeOf(router), "least-gpu-cache must resolve to the kv-cache router")
		assert.Equal(t, want, router)
	})
}

// Through the alias, routing follows kv_cache_usage_perc, not the legacy gpu_cache_usage_perc the
// removed router scored: the two metrics disagree here, and the pod with the lower KV usage wins.
func TestLeastGpuCache_AliasRoutesByKvCacheUsage(t *testing.T) {
	pods := []*v1.Pod{
		newPod("p1", "1.1.1.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
		newPod("p2", "2.2.2.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
	}
	c := cache.NewWithPodsModelMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"p1": {
			metrics.KVCacheUsagePerc:  &metrics.SimpleMetricValue{Value: 0.9},
			metrics.GPUCacheUsagePerc: &metrics.SimpleMetricValue{Value: 0.1},
		},
		"p2": {
			metrics.KVCacheUsagePerc:  &metrics.SimpleMetricValue{Value: 0.1},
			metrics.GPUCacheUsagePerc: &metrics.SimpleMetricValue{Value: 0.9},
		},
	})
	rm := NewRouterManagerWithCache(c)
	rm.Init()
	router, err := rm.Lookup(RouterLeastGpuCache)
	require.NoError(t, err)

	for i := 0; i < 20; i++ {
		ctx := types.NewRoutingContext(context.Background(), RouterLeastGpuCache, "m1", "message", "req-alias", "user")
		address, err := router.Route(ctx, podsFromCache(c))
		require.NoError(t, err)
		assert.Equal(t, "2.2.2.2:8000", address)
	}
}

// least-request is a deprecated alias for least-request-top-k: the name must stay registered
// (existing routing-strategy headers and config profiles pass it) but must resolve to the top-k
// router, wired to the same cache the manager was built with.
func TestLeastRequest_IsAliasForLeastRequestTopK(t *testing.T) {
	t.Run("default manager registers the alias", func(t *testing.T) {
		defaultRM.routerMu.RLock()
		defer defaultRM.routerMu.RUnlock()
		assert.Contains(t, defaultRM.routerConstructor, RouterLeastRequest)
	})

	t.Run("isolated manager resolves it to the top-k router on its own cache", func(t *testing.T) {
		pods := []*v1.Pod{newPod("p1", "1.1.1.1", true, nil)}
		c := cache.NewWithPodsMetricsForTest(pods, po2TestModel, map[string]map[string]metrics.MetricValue{})
		rm := NewRouterManagerWithCache(c)
		rm.Init()

		_, valid := rm.Validate(string(RouterLeastRequest))
		assert.True(t, valid, "least-request must stay a valid routing strategy")

		router, err := rm.Lookup(RouterLeastRequest)
		require.NoError(t, err)
		topK, ok := router.(*least.LeastRequestTopKRouter)
		require.True(t, ok, "least-request must resolve to *LeastRequestTopKRouter, got %T", router)
		assert.Same(t, c, topK.Cache())
	})
}

// Through the alias, a request must still avoid a pod that is far busier than the rest of the fleet:
// only the least-loaded pods within the top-k/epsilon window (default K=5, epsilon=4) are eligible,
// so p4 never wins.
func TestLeastRequest_AliasNeverPicksHeavilyLoadedPod(t *testing.T) {
	pods := []*v1.Pod{
		newPod("p1", "1.1.1.1", true, nil),
		newPod("p2", "2.2.2.2", true, nil),
		newPod("p3", "3.3.3.3", true, nil),
		newPod("p4", "4.4.4.4", true, nil),
	}
	c := cache.NewWithPodsMetricsForTest(pods, po2TestModel, map[string]map[string]metrics.MetricValue{
		"p1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 1}},
		"p2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 2}},
		"p3": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 3}},
		"p4": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 9}},
	})
	rm := NewRouterManagerWithCache(c)
	rm.Init()
	router, err := rm.Lookup(RouterLeastRequest)
	require.NoError(t, err)

	for i := 0; i < 100; i++ {
		ctx := types.NewRoutingContext(context.Background(), RouterLeastRequest, po2TestModel, "hello", "req-alias", "")
		address, err := router.Route(ctx, podsFromCache(c))
		require.NoError(t, err)
		assert.Contains(t, []string{"1.1.1.1:8000", "2.2.2.2:8000", "3.3.3.3:8000"}, address)
	}
}

// TestLeastRequestSelection_SameNamedPodsInTwoNamespaces checks that the least-loaded pod
// is resolved by pod key, so the selected pod is the one whose count was lowest.
func TestLeastRequestSelection_SameNamedPodsInTwoNamespaces(t *testing.T) {
	teamA := sameNamedPod("team-a", "10.0.0.1")
	teamB := sameNamedPod("team-b", "10.0.0.2")
	pods := []*v1.Pod{teamB, teamA}
	counts := map[string]int{"team-a/worker-0": 0, "team-b/worker-0": 20}

	selected := routeutil.SelectTargetPodWithLeastRequestCountFromCounts(counts, pods)
	require.NotNil(t, selected)
	assert.Equal(t, "team-a", selected.Namespace)

	leastPods, _, _, imbalanced := getTargetPodListOnLoadImbalance(counts, pods, 2, 8)
	require.True(t, imbalanced)
	require.Len(t, leastPods, 1)
	assert.Equal(t, "team-a", leastPods[0].Namespace)
}

func TestLeastRequestSelection_MaxCountIsSelectable(t *testing.T) {
	pod := sameNamedPod("team-a", "10.0.0.1")
	counts := map[string]int{"team-a/worker-0": math.MaxInt}

	selected := routeutil.SelectTargetPodWithLeastRequestCountFromCounts(counts, []*v1.Pod{pod})
	require.Same(t, pod, selected)
}

// blendVideoRequest seeds a prefix-cache router so pods[0] holds a video request and pods[1] the
// same text with another video from the same host, then blends prefix-cache with a load scorer
// for a new question about pods[0]'s video. weightVideo 0 matches the video as text. It returns
// the winner, each pod's raw prefix score and each pod's blended score.
func blendVideoRequest(t *testing.T, pods []*v1.Pod, load map[*v1.Pod]float64, prefixWeight, loadWeight int, weightVideo float64) (*v1.Pod, map[string]float64, map[string]float64) {
	t.Helper()
	body := func(video, question string) []byte {
		return []byte(`{"model":"m1","messages":[{"role":"system","content":"You are a video assistant."},` +
			`{"role":"user","content":[{"type":"video_url","video_url":{"url":"https://cdn.example.com/videos/` + video + `.mp4"}},` +
			`{"type":"text","text":"` + question + `"}]}]}`)
	}
	cfg := util.DefaultPromptTextConfig()
	cfg.MediaPartWeights = map[string]float64{"video_url": weightVideo}
	builder := util.NewPromptTextBuilder(cfg)
	newCtx := func(id string, b []byte) *types.RoutingContext {
		p := builder.Build(id, b)
		ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", p.Plain, id, "")
		ctx.PrefixMatchText = p.Key
		ctx.SetPrefixMedia(p.Media)
		return ctx
	}

	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{})
	router, err := prefixcache.NewPrefixCacheRouterWithOptions(c, prefixcacheindexer.NewPrefixHashTable())
	require.NoError(t, err)
	_, err = router.Route(newCtx("seed-a", body("rabbit-4f1c", "Summarize the clip.")), routingtest.NewMockPodList(pods[:1], nil))
	require.NoError(t, err)
	_, err = router.Route(newCtx("seed-b", body("rabbit-9d27", "Summarize the clip.")), routingtest.NewMockPodList(pods[1:2], nil))
	require.NoError(t, err)

	m := &multiStrategyRouter{
		config: &MultiRouterConfig{Items: []RouterItem{{Name: "prefix-cache", Coefficient: prefixWeight}, {Name: "load", Coefficient: loadWeight}}},
		scorers: map[string]types.PodScorer{
			"prefix-cache": router.(types.PodScorer),
			"load":         &fakeScorer{scores: load, polarity: types.PolarityLeast},
		},
	}
	probe := newCtx("probe", body("rabbit-4f1c", "What happens at the end?"))
	prefixScores, _, err := router.(types.PodScorer).ScoreAll(probe, routingtest.NewMockPodList(pods, nil))
	require.NoError(t, err)
	top, blended, err := m.scoreAndRank(probe, routingtest.NewMockPodList(pods, nil))
	require.NoError(t, err)
	prefix := make(map[string]float64, len(pods))
	final := make(map[string]float64, len(pods))
	for i, pod := range pods {
		prefix[pod.Name] = prefixScores[i]
		final[pod.Name] = blended[pod]
	}
	return top, prefix, final
}

// TestMultiStrategy_PrefixCacheMediaWeighting blends prefix-cache with a load scorer over three
// pods and shows that media weighting changes the winner, though the blend min-max normalizes
// the prefix score. Pod A served the request's video, pod B another video from the same host
// after the same text, pod C nothing. Matched as text, B's shared URL host makes it nearly as
// good a match as A, and B's lighter load wins. With the video weighted, B earns nothing for a
// partial URL and A's matched video outweighs the load.
func TestMultiStrategy_PrefixCacheMediaWeighting(t *testing.T) {
	pods := routingtest.TestPods("pod-a", "pod-b", "pod-c")
	podA, podB, podC := pods[0], pods[1], pods[2]
	// Running requests: A is busier than B, C busiest.
	load := map[*v1.Pod]float64{podA: 6, podB: 0, podC: 10}

	// As text: A 81, B 73 (B shares "https://cdn.example.com/videos/rabbit-"), C 0. Normalized,
	// A 1.0 and B 0.9; with load (A 0.4, B 1.0, C 0) B wins, 0.95 to 0.70.
	plainTop, plain, _ := blendVideoRequest(t, pods, load, 1, 1, 0)
	assert.Equal(t, podB.Name, plainTop.Name)
	assert.Greater(t, plain[podB.Name], 0.8*plain[podA.Name], "as text, the shared URL host earns B most of A's score")

	// Weighted: A 91, B 16 (the text before the video only), C 0. Normalized, A 1.0 and B 0.18;
	// A wins, 0.70 to 0.59.
	weightedTop, weighted, _ := blendVideoRequest(t, pods, load, 1, 1, 0.75)
	assert.Equal(t, podA.Name, weightedTop.Name)
	assert.Greater(t, weighted[podA.Name], plain[podA.Name], "the matched video counts for 75%")
	assert.Less(t, weighted[podB.Name], 0.25*weighted[podA.Name], "a partial URL earns no media credit")
	assert.Zero(t, weighted[podC.Name])
}

// TestMultiStrategy_PrefixCacheMediaWeighting_TwoPods documents a limit of the blend's min-max
// normalization: with two pods it maps any two different prefix scores to 1 and 0, so how much
// better the holder's match is does not reach the blend. Weighting the video moves B's prefix
// score from most of A's to a sixth of it, yet the blended scores do not change. Only the order
// of the prefix scores counts here; an absolute prefix score would let the gap count.
func TestMultiStrategy_PrefixCacheMediaWeighting_TwoPods(t *testing.T) {
	pods := routingtest.TestPods("pod-a", "pod-b")
	podA, podB := pods[0], pods[1]
	load := map[*v1.Pod]float64{podA: 6, podB: 0} // A is busier

	plainTop, plain, plainFinal := blendVideoRequest(t, pods, load, 2, 1, 0)
	weightedTop, weighted, weightedFinal := blendVideoRequest(t, pods, load, 2, 1, 0.75)

	// The prefix scores differ a lot: B 73 of A's 81 as text, 16 of A's 91 weighted.
	assert.Greater(t, plain[podB.Name], 0.8*plain[podA.Name])
	assert.Less(t, weighted[podB.Name], 0.25*weighted[podA.Name])
	// The blend does not see it: A normalizes to 1 and B to 0 both times, so A wins with 2/3 and
	// B gets 1/3, from load alone.
	assert.Equal(t, podA.Name, plainTop.Name)
	assert.Equal(t, podA.Name, weightedTop.Name)
	for _, pod := range pods {
		assert.InDelta(t, plainFinal[pod.Name], weightedFinal[pod.Name], 1e-9, "pod %s", pod.Name)
	}
	assert.InDelta(t, 2.0/3, weightedFinal[podA.Name], 1e-9)
	assert.InDelta(t, 1.0/3, weightedFinal[podB.Name], 1e-9)
}
