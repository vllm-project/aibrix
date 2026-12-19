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

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/telemetry"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestScanSSEChunkOutput_AllEndpointsAndEdgeCases(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		chunk   string
		wantGen bool
		wantVis bool
	}{
		// /v1/chat/completions
		{
			name:    "chat role-only empty content ignored",
			path:    PathChatCompletions,
			chunk:   "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"},\"finish_reason\":null}]}\n\n",
			wantGen: false,
			wantVis: false,
		},
		{
			name:    "chat role-only null content ignored",
			path:    PathChatCompletions,
			chunk:   "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":null},\"finish_reason\":null}]}\n\n",
			wantGen: false,
			wantVis: false,
		},
		{
			name:    "chat empty choices usage chunk ignored",
			path:    PathChatCompletions,
			chunk:   "data: {\"id\":\"1\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\ndata: [DONE]\n\n",
			wantGen: false,
			wantVis: false,
		},
		{
			name:    "chat visible content token with whitespace",
			path:    PathChatCompletions + "?foo=bar",
			chunk:   "data: { \"choices\" : [ { \"index\" : 0, \"delta\" : { \"content\" : \"Hello\" } } ] }\n\n",
			wantGen: true,
			wantVis: true,
		},
		{
			name:    "chat escaped quote content token",
			path:    PathChatCompletions,
			chunk:   "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"\\\"\"}}]}\n\n",
			wantGen: true,
			wantVis: true,
		},
		{
			name:    "chat reasoning_content token (generated but not visible)",
			path:    PathChatCompletions,
			chunk:   "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"Let me think\",\"content\":\"\"}}]}\n\n",
			wantGen: true,
			wantVis: false,
		},
		{
			name:    "chat reasoning alias token",
			path:    PathChatCompletions,
			chunk:   "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"step 1\"}}]}\n\n",
			wantGen: true,
			wantVis: false,
		},
		{
			name:    "chat non-empty tool_calls array",
			path:    PathChatCompletions,
			chunk:   "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"x\\\":1}\"}}]}}]}\n\n",
			wantGen: true,
			wantVis: false,
		},
		{
			name:    "chat empty tool_calls array ignored",
			path:    PathChatCompletions,
			chunk:   "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[]}}]}\n\n",
			wantGen: false,
			wantVis: false,
		},
		{
			name:    "chat refusal token (visible and generated)",
			path:    PathChatCompletions,
			chunk:   "data: {\"choices\":[{\"index\":0,\"delta\":{\"refusal\":\"I cannot\",\"content\":null}}]}\n\n",
			wantGen: true,
			wantVis: true,
		},
		{
			name:    "chat legacy function_call delta object",
			path:    PathChatCompletions,
			chunk:   "data: {\"choices\":[{\"index\":0,\"delta\":{\"function_call\":{\"arguments\":\"{\\\"x\\\":1}\"}}}]} \n\n",
			wantGen: true,
			wantVis: false,
		},
		{
			name:    "chat multi-line chunk role metadata followed by visible token",
			path:    PathChatCompletions,
			chunk:   "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\r\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hi\"}}]}\r\n\r\n",
			wantGen: true,
			wantVis: true,
		},
		{
			name:    "chat truncated mid-string TCP frame still detects content",
			path:    PathChatCompletions,
			chunk:   "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hel",
			wantGen: true,
			wantVis: true,
		},

		// /v1/completions
		{
			name:    "completions empty text ignored",
			path:    PathCompletions,
			chunk:   "data: {\"choices\":[{\"index\":0,\"text\":\"\",\"finish_reason\":\"stop\"}]}\n\n",
			wantGen: false,
			wantVis: false,
		},
		{
			name:    "completions non-empty text",
			path:    PathCompletions,
			chunk:   "data: {\"choices\":[{\"index\":0,\"text\":\"world\"}]}\n\n",
			wantGen: true,
			wantVis: true,
		},

		// /v1/responses
		{
			name:    "responses metadata events ignored",
			path:    PathResponses,
			chunk:   "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\"}}\n\nevent: response.output_item.added\ndata: {\"type\":\"response.output_item.added\"}\n\n",
			wantGen: false,
			wantVis: false,
		},
		{
			name:    "responses output_text.delta missing delta field ignored (partial line before delta)",
			path:    PathResponses,
			chunk:   "data: {\"type\":\"response.output_text.delta\",\"sequence_number\":1",
			wantGen: false,
			wantVis: false,
		},
		{
			name:    "responses output_text.delta truncated mid non-empty delta detected",
			path:    PathResponses,
			chunk:   "data: {\"type\":\"response.output_text.delta\",\"delta\":\"H",
			wantGen: true,
			wantVis: true,
		},
		{
			name:    "responses output_text.delta empty delta ignored",
			path:    PathResponses,
			chunk:   "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"\"}\n\n",
			wantGen: false,
			wantVis: false,
		},
		{
			name:    "responses output_text.delta non-empty (delta before type)",
			path:    PathResponses,
			chunk:   "data: {\"delta\":\"Hello\",\"type\":\"response.output_text.delta\"}\n\n",
			wantGen: true,
			wantVis: true,
		},
		{
			name:    "responses reasoning_text.delta (generated, not visible)",
			path:    PathResponses,
			chunk:   "data: {\"type\":\"response.reasoning_text.delta\",\"delta\":\"hmm\"}\n\n",
			wantGen: true,
			wantVis: false,
		},
		{
			name:    "responses function_call_arguments.delta",
			path:    PathResponses,
			chunk:   "data: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"{\\\"a\\\"\"}\n\n",
			wantGen: true,
			wantVis: false,
		},

		// /v1/messages (Anthropic)
		{
			name:    "messages metadata events ignored",
			path:    PathMessages,
			chunk:   "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\"}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0}\n\nevent: ping\ndata: {\"type\":\"ping\"}\n\n",
			wantGen: false,
			wantVis: false,
		},
		{
			name:    "messages content_block_delta text_delta",
			path:    PathMessages,
			chunk:   "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hi\"}}\n\n",
			wantGen: true,
			wantVis: true,
		},
		{
			name:    "messages content_block_delta thinking_delta",
			path:    PathMessages,
			chunk:   "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"ponder\"}}\n\n",
			wantGen: true,
			wantVis: false,
		},
		{
			name:    "messages content_block_delta input_json_delta",
			path:    PathMessages,
			chunk:   "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"k\\\":1}\"}}\n\n",
			wantGen: true,
			wantVis: false,
		},
		{
			name:    "messages empty text_delta ignored",
			path:    PathMessages,
			chunk:   "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"\"}}\n\n",
			wantGen: false,
			wantVis: false,
		},

		// Adversarial / malformed / non-generative
		{
			name:    "malformed array syntax terminates cleanly",
			path:    PathChatCompletions,
			chunk:   "data: {\"choices\":[}]}\n\ndata: {\"choices\":[,,,\"\\\"\n",
			wantGen: false,
			wantVis: false,
		},
		{
			name:    "malformed completions array terminates cleanly",
			path:    PathCompletions,
			chunk:   "data: {\"choices\":[}]}\n\n",
			wantGen: false,
			wantVis: false,
		},
		{
			name:    "non-generative endpoint ignored",
			path:    PathEmbeddings,
			chunk:   "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n",
			wantGen: false,
			wantVis: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gen, vis := scanSSEChunkOutput(tc.path, []byte(tc.chunk))
			require.Equal(t, tc.wantGen, gen, "hasGenerated mismatch")
			require.Equal(t, tc.wantVis, vis, "hasVisible mismatch")
		})
	}
}

// requireZeroAllocs asserts that fn allocates 0 objects per run.
// Because testing.AllocsPerRun reads process-wide runtime.MemStats.Mallocs,
// background goroutines left running by earlier tests in this package can
// occasionally allocate inside a single measurement window under -race and
// coverage instrumentation. Run once in the common case and retry only on a
// nonzero result (pausing briefly between retries so background bursts can
// finish), up to 5 samples total; a genuine per-call allocation fails every
// sample.
func requireZeroAllocs(t *testing.T, fn func(), msg string) {
	t.Helper()
	const (
		runs       = 1000
		maxSamples = 5
		retryDelay = 10 * time.Millisecond
	)
	var samples [maxSamples]float64
	for i := 0; i < maxSamples; i++ {
		if i > 0 {
			time.Sleep(retryDelay)
		}
		allocs := testing.AllocsPerRun(runs, fn)
		if allocs == 0 {
			return
		}
		samples[i] = allocs
	}
	require.Failf(t, "unexpected allocations", "%s (allocs/run samples: %v)", msg, samples)
}

func TestScanSSEChunkOutput_ZeroAllocs(t *testing.T) {
	chatChunk := []byte("data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello\"},\"finish_reason\":null}]}\n\n")
	respChunk := []byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Hello\"}\n\n")
	msgChunk := []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello\"}}\n\n")

	requireZeroAllocs(t, func() {
		g, v := scanSSEChunkOutput(PathChatCompletions, chatChunk)
		if !g || !v {
			panic("unexpected false")
		}
	}, "chat SSE scan must allocate 0 bytes")
	requireZeroAllocs(t, func() {
		g, v := scanSSEChunkOutput(PathResponses, respChunk)
		if !g || !v {
			panic("unexpected false")
		}
	}, "responses SSE scan must allocate 0 bytes")
	requireZeroAllocs(t, func() {
		g, v := scanSSEChunkOutput(PathMessages, msgChunk)
		if !g || !v {
			panic("unexpected false")
		}
	}, "messages SSE scan must allocate 0 bytes")

	// Unsampled steady-state short-circuit after first token must also do 0 allocs.
	s := &Server{}
	rctx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "req-alloc", "")
	defer rctx.Delete()
	rctx.ReqPath = PathChatCompletions
	perf := &perfState{
		firstGeneratedOutputTime: time.Now(),
		firstVisibleContentTime:  time.Now(),
		trackLastOutput:          false,
	}
	now := time.Now()
	requireZeroAllocs(t, func() {
		s.observePerfStreamingChunk(perf, rctx, chatChunk, false, now)
	}, "steady-state unsampled hook must allocate 0 bytes")
	// Active TrackLastOutput on newline-terminated chunks must also allocate 0 bytes (fast path).
	perfTracked := &perfState{
		firstGeneratedOutputTime: now,
		firstVisibleContentTime:  now,
		trackLastOutput:          true,
	}
	requireZeroAllocs(t, func() {
		s.observePerfStreamingChunk(perfTracked, rctx, chatChunk, false, now)
	}, "newline-terminated tracked SSE scan must allocate 0 bytes")
}

func TestObservePerfStreamingChunk_SplitLinesAcrossCallbacks(t *testing.T) {
	s := &Server{}
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(10 * time.Millisecond)
	t2 := t0.Add(30 * time.Millisecond)
	t3 := t0.Add(50 * time.Millisecond)

	t.Run("split before content field counts at second chunk arrival", func(t *testing.T) {
		rctx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "split-1", "")
		defer rctx.Delete()
		rctx.ReqPath = PathChatCompletions
		perf := &perfState{trackLastOutput: true}

		s.observePerfStreamingChunk(perf, rctx, []byte(`data: {"choices":[{"delta":{"role":"assistant"`), false, t1)
		require.True(t, perf.firstGeneratedOutputTime.IsZero())
		require.True(t, perf.lastGeneratedOutputTime.IsZero())

		s.observePerfStreamingChunk(perf, rctx, []byte(",\"content\":\"Hello\"}}]}\n\n"), false, t2)
		require.Equal(t, t2, perf.firstGeneratedOutputTime)
		require.Equal(t, t2, perf.firstVisibleContentTime)
		require.Equal(t, t2, perf.lastGeneratedOutputTime)
		require.Empty(t, perf.sseLineBuf)
	})

	t.Run("split inside data prefix counts at reassembled chunk arrival", func(t *testing.T) {
		rctx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "split-2", "")
		defer rctx.Delete()
		rctx.ReqPath = PathChatCompletions
		perf := &perfState{trackLastOutput: true}

		s.observePerfStreamingChunk(perf, rctx, []byte("da"), false, t1)
		require.True(t, perf.firstGeneratedOutputTime.IsZero())

		s.observePerfStreamingChunk(perf, rctx, []byte("ta: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n"), false, t2)
		require.Equal(t, t2, perf.firstGeneratedOutputTime)
		require.Equal(t, t2, perf.lastGeneratedOutputTime)
	})

	t.Run("carried partial line already containing output counts at first chunk arrival and does not shift on completion", func(t *testing.T) {
		rctx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "split-3", "")
		defer rctx.Delete()
		rctx.ReqPath = PathChatCompletions
		perf := &perfState{trackLastOutput: true}

		s.observePerfStreamingChunk(perf, rctx, []byte(`data: {"choices":[{"delta":{"content":"hel`), false, t1)
		require.Equal(t, t1, perf.firstGeneratedOutputTime)
		require.Equal(t, t1, perf.firstVisibleContentTime)
		require.Equal(t, t1, perf.lastGeneratedOutputTime)

		s.observePerfStreamingChunk(perf, rctx, []byte("lo\"}}]}\n"), false, t2)
		require.Equal(t, t1, perf.firstGeneratedOutputTime)
		require.Equal(t, t1, perf.lastGeneratedOutputTime, "completing already-detected partial line must not shift lastGeneratedOutputTime")
	})

	t.Run("three-chunk split counts on middle chunk where output arrives", func(t *testing.T) {
		rctx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "split-4", "")
		defer rctx.Delete()
		rctx.ReqPath = PathChatCompletions
		perf := &perfState{trackLastOutput: true}

		s.observePerfStreamingChunk(perf, rctx, []byte(`data: {"choices":[{"delta":{`), false, t1)
		require.True(t, perf.firstGeneratedOutputTime.IsZero())
		s.observePerfStreamingChunk(perf, rctx, []byte(`"content":"hi`), false, t2)
		require.Equal(t, t2, perf.firstGeneratedOutputTime)
		require.Equal(t, t2, perf.lastGeneratedOutputTime)
		s.observePerfStreamingChunk(perf, rctx, []byte("\"}}]}\n"), false, t3)
		require.Equal(t, t2, perf.lastGeneratedOutputTime)
	})

	t.Run("responses event split before delta waits for non-empty delta and ignores empty delta", func(t *testing.T) {
		rctx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "split-5", "")
		defer rctx.Delete()
		rctx.ReqPath = PathResponses
		perf := &perfState{trackLastOutput: true}

		// Split where second half has empty delta -> ignored.
		s.observePerfStreamingChunk(perf, rctx, []byte(`data: {"type":"response.output_text.delta"`), false, t1)
		require.True(t, perf.firstGeneratedOutputTime.IsZero())
		s.observePerfStreamingChunk(perf, rctx, []byte(",\"delta\":\"\"}\n"), false, t2)
		require.True(t, perf.firstGeneratedOutputTime.IsZero())

		// Split where second half has non-empty delta -> detected at t3.
		s.observePerfStreamingChunk(perf, rctx, []byte(`data: {"type":"response.output_text.delta"`), false, t2)
		require.True(t, perf.firstGeneratedOutputTime.IsZero())
		s.observePerfStreamingChunk(perf, rctx, []byte(",\"delta\":\"ok\"}\n"), false, t3)
		require.Equal(t, t3, perf.firstGeneratedOutputTime)
		require.Equal(t, t3, perf.firstVisibleContentTime)
		require.Equal(t, t3, perf.lastGeneratedOutputTime)
	})

	t.Run("oversized partial line drops cleanly and recovers on next line", func(t *testing.T) {
		rctx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "split-6", "")
		defer rctx.Delete()
		rctx.ReqPath = PathChatCompletions
		perf := &perfState{trackLastOutput: true}

		oversized := append([]byte("data: {\"pad\":\""), bytes.Repeat([]byte("a"), maxStreamBufferSize+64)...)
		s.observePerfStreamingChunk(perf, rctx, oversized, false, t1)
		require.True(t, perf.sseLineOverflow)
		require.True(t, perf.firstGeneratedOutputTime.IsZero())

		s.observePerfStreamingChunk(perf, rctx, []byte("\"}\ndata: {\"choices\":[{\"delta\":{\"content\":\"after\"}}]}\n"), false, t2)
		require.False(t, perf.sseLineOverflow)
		require.Equal(t, t2, perf.firstGeneratedOutputTime)
		require.Equal(t, t2, perf.lastGeneratedOutputTime)
	})

	t.Run("unsampled stream releases sseLineBuf once first token is observed", func(t *testing.T) {
		rctx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "split-7", "")
		defer rctx.Delete()
		rctx.ReqPath = PathChatCompletions
		perf := &perfState{trackLastOutput: false}

		s.observePerfStreamingChunk(perf, rctx, []byte(`data: {"choices":[{"delta":{"content":"first`), false, t1)
		require.Equal(t, t1, perf.firstGeneratedOutputTime)
		require.Equal(t, t1, perf.firstVisibleContentTime)
		require.Nil(t, perf.sseLineBuf, "unsampled stream must release carryover buffer once scanning stops")
	})

	t.Run("split line with reasoning in chunk 1 and visible content in chunk 2 keeps vis<=lastGen invariant", func(t *testing.T) {
		rctx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "split-8", "")
		defer rctx.Delete()
		rctx.ReqPath = PathChatCompletions
		perf := &perfState{trackLastOutput: true}

		s.observePerfStreamingChunk(perf, rctx, []byte(`data: {"choices":[{"delta":{"reasoning":"a","conten`), false, t1)
		require.Equal(t, t1, perf.firstGeneratedOutputTime)
		require.True(t, perf.firstVisibleContentTime.IsZero())
		require.Equal(t, t1, perf.lastGeneratedOutputTime)

		s.observePerfStreamingChunk(perf, rctx, []byte("t\":\"bbb\"}}]}\n"), false, t2)
		require.Equal(t, t1, perf.firstGeneratedOutputTime)
		require.Equal(t, t2, perf.firstVisibleContentTime)
		require.Equal(t, t2, perf.lastGeneratedOutputTime, "new visible content on carried line must also advance lastGeneratedOutputTime")
	})
}

func TestPerfRequestCountActive(t *testing.T) {
	require.False(t, perfRequestCountActive(nil, nil))

	rctx := types.NewRoutingContext(context.Background(), "queue", "m1", "hi", "req-stats", "")
	defer rctx.Delete()
	perf := &perfState{}

	// Initial state: neither routerCtx nor perf flag is active.
	require.False(t, perfRequestCountActive(perf, rctx))

	// MockCache path: recordPerfDispatch set perf.requestCountAdded without flipping routerCtx stats.
	perf.requestCountAdded = true
	require.True(t, perfRequestCountActive(perf, rctx))

	// queueRouter + 429 rejection path: AddRequestCount flipped routerCtx stats even though recordPerfDispatch was skipped.
	perf.requestCountAdded = false
	require.True(t, rctx.CanAddStats())
	require.True(t, perfRequestCountActive(perf, rctx))

	// After DoneRequestCount/DoneRequestTrace transitions stats to done, never double-subtract even if flag stayed true.
	perf.requestCountAdded = true
	require.True(t, rctx.CanDoneStats())
	require.False(t, perfRequestCountActive(perf, rctx))
}

func FuzzScanSSEChunkOutput(f *testing.F) {
	f.Add(uint8(0), uint16(32), []byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
	f.Add(uint8(0), uint16(20), []byte("data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n"))
	f.Add(uint8(0), uint16(50), []byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"hmm\",\"tool_calls\":[{\"id\":\"1\"}]}}]}\n"))
	f.Add(uint8(0), uint16(51), []byte("data: {\"choices\":[{\"delta\":{\"reasoning\":\"a\",\"content\":\"bbb\"}}]}\n"))
	f.Add(uint8(1), uint16(24), []byte("data: {\"choices\":[{\"text\":\"hello\"}]}\n"))
	f.Add(uint8(2), uint16(42), []byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"x\"}\n"))
	f.Add(uint8(3), uint16(36), []byte("data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"y\"}}\n"))
	f.Add(uint8(0), uint16(10), []byte("data: {\"choices\":[}]}\n"))
	f.Add(uint8(2), uint16(18), []byte("data: {\"type\":\"response.output_text.delta\""))

	paths := []string{PathChatCompletions, PathCompletions, PathResponses, PathMessages}
	f.Fuzz(func(t *testing.T, ep uint8, splitIdx uint16, data []byte) {
		path := paths[int(ep)%len(paths)]
		gen, vis := scanSSEChunkOutput(path, data)
		if vis && !gen {
			t.Fatalf("invariant violated: visible=true with generated=false for path=%s data=%q", path, data)
		}
		// Also fuzz split-chunk reassembly at an arbitrary fuzz-controlled boundary.
		if len(data) > 1 {
			cut := int(splitIdx)%(len(data)-1) + 1
			perf := &perfState{trackLastOutput: true}
			g1, v1 := scanPerfStreamingChunk(perf, path, data[:cut], false)
			if v1 && !g1 {
				t.Fatalf("split chunk 1 invariant violated for path=%s cut=%d data=%q", path, cut, data)
			}
			g2, v2 := scanPerfStreamingChunk(perf, path, data[cut:], true)
			if v2 && !g2 {
				t.Fatalf("split chunk 2 invariant violated for path=%s cut=%d data=%q", path, cut, data)
			}
		}
	})
}

func BenchmarkScanSSEChunkOutput_ChatCompletions(b *testing.B) {
	chunk := []byte("data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello\"},\"finish_reason\":null}]}\n\n")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		scanSSEChunkOutput(PathChatCompletions, chunk)
	}
}

func BenchmarkObservePerfStreamingChunk_SteadyStateShortCircuit(b *testing.B) {
	s := &Server{}
	rctx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "req-bench", "")
	defer rctx.Delete()
	rctx.ReqPath = PathChatCompletions
	perf := &perfState{
		firstGeneratedOutputTime: time.Now(),
		firstVisibleContentTime:  time.Now(),
	}
	chunk := []byte("data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello\"},\"finish_reason\":null}]}\n\n")
	now := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.observePerfStreamingChunk(perf, rctx, chunk, false, now)
	}
}

func TestServerProcess_PerformanceCollector_GatewayObservedAndJSONLSink(t *testing.T) {
	dir := t.TempDir()
	sinkPath := filepath.Join(dir, "perf_records.jsonl")

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-gw-obs-0",
			Namespace: "default",
			Labels: map[string]string{
				constants.ModelLabelName:   "m-stream",
				constants.ModelLabelEngine: "vllm",
			},
		},
		Spec: v1.PodSpec{
			NodeSelector: map[string]string{
				"nvidia.com/gpu.product": "NVIDIA-L4",
			},
			Containers: []v1.Container{{
				Name: "vllm",
				Args: []string{"-tp", "2"},
			}},
		},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			PodIP: "10.0.0.10",
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}
	store := cache.NewWithPodsForTest([]*v1.Pod{pod}, "m-stream")

	reg := prometheus.NewPedanticRegistry()
	pc := telemetry.NewPerformanceCollector(telemetry.Config{
		Enabled:              true,
		SampleRate:           1.0,
		PairedValidationMode: true,
		SinkPath:             sinkPath,
		SinkBufferSize:       64,
		Registerer:           reg,
	}, store)

	s := &Server{
		shutdownCh:          openShutdownCh(),
		cache:               store,
		requestCountTracker: map[string]int{},
		perfCollector:       pc,
		routerManager:       routing.NewRouterManagerWithCache(store),
	}
	s.routerManager.Init()

	makeReqHeaders := func(path string) *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{
						Headers: []*configPb.HeaderValue{
							{Key: ":path", RawValue: []byte(path)},
							{Key: ":method", RawValue: []byte("POST")},
							{Key: "routing-strategy", RawValue: []byte("random")},
						},
					},
				},
			},
		}
	}
	makeReqBody := func(body string) *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestBody{
				RequestBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: true},
			},
		}
	}
	makeRespHeaders := func() *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseHeaders{
				ResponseHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{
						Headers: []*configPb.HeaderValue{{Key: ":status", RawValue: []byte("200")}},
					},
				},
			},
		}
	}
	makeRespBody := func(body string, eos bool) *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: eos},
			},
		}
	}

	// Stream 1: No engine_native metrics -> gateway_observed TTFT & TPOT + Graph 4 concurrency counters.
	srv1 := &mockProcessServer{ctx: context.Background()}
	srv1.On("Recv").Return(makeReqHeaders(PathChatCompletions), nil).Once()
	srv1.On("Send", mock.Anything).Return(nil).Once()
	srv1.On("Recv").Return(makeReqBody(`{"model":"m-stream","stream":true,"messages":[{"role":"user","content":"secret-prompt-1"}]}`), nil).Once()
	srv1.On("Send", mock.Anything).Return(nil).Once()
	srv1.On("Recv").Return(makeRespHeaders(), nil).Once()
	srv1.On("Send", mock.Anything).Return(nil).Once()
	// Metadata role-only chunk must NOT trigger firstGeneratedOutputTime.
	srv1.On("Recv").Return(makeRespBody("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n", false), nil).Once()
	srv1.On("Send", mock.Anything).Return(nil).Once()
	// First generated output (reasoning) -> triggers FirstGeneratedOutputTime.
	srv1.On("Recv").Return(makeRespBody("data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"think\"}}]}\n\n", false), nil).Once()
	srv1.On("Send", mock.Anything).Return(nil).Once()
	// Pause >= 15ms before last visible token so generation span >= 10ms.
	srv1.On("Recv").Run(func(mock.Arguments) { time.Sleep(20 * time.Millisecond) }).
		Return(makeRespBody("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"}}]}\n\n", false), nil).Once()
	srv1.On("Send", mock.Anything).Return(nil).Once()
	// Terminal usage chunk with empty choices + [DONE].
	srv1.On("Recv").Return(makeRespBody("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":16,\"completion_tokens\":6,\"total_tokens\":22}}\n\ndata: [DONE]\n\n", true), nil).Once()
	srv1.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srv1))

	// Stream 2: Paired validation with BOTH engine_native and gateway_observed on the same stream.
	srv2 := &mockProcessServer{ctx: context.Background()}
	srv2.On("Recv").Return(makeReqHeaders(PathChatCompletions), nil).Once()
	srv2.On("Send", mock.Anything).Return(nil).Once()
	srv2.On("Recv").Return(makeReqBody(`{"model":"m-stream","stream":true,"messages":[{"role":"user","content":"secret-prompt-2"}]}`), nil).Once()
	srv2.On("Send", mock.Anything).Return(nil).Once()
	srv2.On("Recv").Return(makeRespHeaders(), nil).Once()
	srv2.On("Send", mock.Anything).Return(nil).Once()
	srv2.On("Recv").Return(makeRespBody("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"tok1\"}}]}\n\n", false), nil).Once()
	srv2.On("Send", mock.Anything).Return(nil).Once()
	srv2.On("Recv").Run(func(mock.Arguments) { time.Sleep(20 * time.Millisecond) }).
		Return(makeRespBody("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"tok2\"}}]}\n\n", false), nil).Once()
	srv2.On("Send", mock.Anything).Return(nil).Once()
	srv2.On("Recv").Return(makeRespBody("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":16,\"completion_tokens\":5,\"total_tokens\":21},\"metrics\":{\"queue_time_ms\":1.5,\"time_to_first_token_ms\":12.0,\"generation_time_ms\":20.0,\"mean_itl_ms\":5.0}}\n\ndata: [DONE]\n\n", true), nil).Once()
	srv2.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srv2))

	// Prometheus checks BEFORE Shutdown (which unregisters metrics after flushing sink).
	require.Equal(t, uint64(2), gatherPerfHistogramCountWithLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{
		"model": "m-stream", "source": "gateway_observed", "serving_config": "tp2", "gpu_type": "nvidia-l4",
	}))
	require.Equal(t, uint64(1), gatherPerfHistogramCountWithLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{
		"model": "m-stream", "source": "engine_native",
	}))
	require.Equal(t, uint64(2), gatherPerfHistogramCountWithLabels(t, reg, "aibrix_perf_tpot_ms", map[string]string{
		"model": "m-stream", "source": "gateway_observed",
	}))
	require.Equal(t, uint64(1), gatherPerfHistogramCountWithLabels(t, reg, "aibrix_perf_tpot_ms", map[string]string{
		"model": "m-stream", "source": "engine_native",
	}))
	// Graph 4 concurrency counters populated from real *cache.Store PodApproxRunningRequestsProvider (bucket "<=4", N=1).
	require.InDelta(t, 2.0, gatherPerfCounterSum(t, reg, "aibrix_perf_concurrency_ttft_count", map[string]string{
		"model": "m-stream", "source": "gateway_observed", "concurrency_bucket": "<=4",
	}), 1e-6)
	require.InDelta(t, 2.0, gatherPerfCounterSum(t, reg, "aibrix_perf_concurrency_tpot_count", map[string]string{
		"model": "m-stream", "source": "gateway_observed", "concurrency_bucket": "<=4",
	}), 1e-6)
	require.InDelta(t, 2.0, gatherPerfCounterSum(t, reg, "aibrix_perf_concurrency_running_sum", map[string]string{
		"model": "m-stream", "source": "gateway_observed", "concurrency_bucket": "<=4",
	}), 1e-6)

	// Shutdown flushes JSONL sink cleanly.
	s.Shutdown()

	raw, err := os.ReadFile(sinkPath)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	require.Len(t, lines, 2)
	require.NotContains(t, string(raw), "secret-prompt")

	var rec1, rec2 map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &rec1))
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &rec2))

	require.Equal(t, "gateway_observed", rec1["provenance"])
	require.Equal(t, "default/pod-gw-obs-0", rec1["pod_key"])
	require.Equal(t, float64(0), rec1["running_at_route"])
	require.Equal(t, float64(0), rec1["running_at_first_token"])
	require.Equal(t, float64(0), rec1["running_at_end"])
	require.NotNil(t, rec1["ttft_ms"])
	require.NotNil(t, rec1["visible_ttft_ms"])
	require.Greater(t, rec1["visible_ttft_ms"].(float64), rec1["ttft_ms"].(float64), "visible TTFT must follow reasoning TTFT")
	require.NotNil(t, rec1["tpot_ms"])

	require.Equal(t, "engine_native", rec2["provenance"])
	require.InDelta(t, 12.0, rec2["ttft_ms"].(float64), 1e-6)
	require.InDelta(t, 5.0, rec2["tpot_ms"].(float64), 1e-6)
	require.NotNil(t, rec2["gateway_observed_ttft_ms"])
	require.NotNil(t, rec2["gateway_observed_tpot_ms"])
}

func gatherPerfHistogramCountWithLabels(t *testing.T, reg *prometheus.Registry, metricName string, want map[string]string) uint64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	var count uint64
	for _, mf := range families {
		if mf.GetName() != metricName {
			continue
		}
		for _, m := range mf.GetMetric() {
			matched := true
			for k, v := range want {
				found := false
				for _, lp := range m.GetLabel() {
					if lp.GetName() == k && lp.GetValue() == v {
						found = true
						break
					}
				}
				if !found {
					matched = false
					break
				}
			}
			if matched {
				count += m.GetHistogram().GetSampleCount()
			}
		}
	}
	return count
}
