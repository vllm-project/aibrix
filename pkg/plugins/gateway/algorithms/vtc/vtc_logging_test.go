/*
Copyright 2025 The Aibrix Team.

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
package vtc

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

const loggingTestUser = "alice@example.com"

// failingTracker makes every user-token call fail so the error logs run.
type failingTracker struct{ TokenTracker }

func (failingTracker) GetTokenCount(context.Context, string) (float64, error) {
	return 0, errors.New("tracker unavailable")
}

func (failingTracker) UpdateTokenCount(context.Context, string, float64, float64) error {
	return errors.New("tracker unavailable")
}

func newLoggingTestRouter(tracker TokenTracker, n int) (*BasicVTCRouter, *SimplePodList) {
	cfg := &VTCConfig{InputTokenWeight: 1, OutputTokenWeight: 1, Variant: RouterVTCBasic}
	c := NewSimpleCache()
	pods := make([]*v1.Pod, 0, n)
	for i := 0; i < n; i++ {
		p := &v1.Pod{}
		p.Name = fmt.Sprintf("pod%d", i)
		p.Labels = map[string]string{"model.aibrix.ai/port": "8000"}
		p.Status.PodIP = fmt.Sprintf("10.0.%d.%d", i/250, i%250+1)
		p.Status.Phase = v1.PodRunning
		p.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
		c.SetPodMetric(utils.GeneratePodKey("", p.Name), "m", metrics.NumRequestsRunning, 0)
		pods = append(pods, p)
	}
	if tracker == nil {
		tracker = NewInMemorySlidingWindowTokenTracker(cfg, WithWindowSize(100), WithTimeUnit(Milliseconds))
	}
	return &BasicVTCRouter{cache: c, tokenTracker: tracker, tokenEstimator: NewSimpleTokenEstimator(), config: cfg}, NewSimplePodList(pods)
}

// captureKlog sends klog output to a buffer at the given verbosity.
func captureKlog(t *testing.T, level string) func() string {
	t.Helper()
	fs := flag.NewFlagSet("klog-capture", flag.ContinueOnError)
	klog.InitFlags(fs)
	vFlag := fs.Lookup("v")
	require.NotNil(t, vFlag)
	previous := vFlag.Value.String()
	require.NoError(t, vFlag.Value.Set(level))

	var logs bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&logs)
	t.Cleanup(func() {
		klog.Flush()
		klog.SetOutput(io.Discard)
		klog.LogToStderr(true)
		require.NoError(t, vFlag.Value.Set(previous))
	})
	return func() string {
		klog.Flush()
		return logs.String()
	}
}

func routeOnce(t *testing.T, router *BasicVTCRouter, pods *SimplePodList) {
	t.Helper()
	ctx := types.NewRoutingContext(context.Background(), "vtc-basic", "m", "hello world", "req-1", loggingTestUser)
	_, err := router.Route(ctx, pods)
	require.NoError(t, err)
}

func TestVTCRouteLogsNothingRoutineAtDefaultVerbosity(t *testing.T) {
	for _, n := range []int{1, 16, 64, 256, 512} {
		t.Run(fmt.Sprintf("pods=%d", n), func(t *testing.T) {
			router, pods := newLoggingTestRouter(nil, n)
			logs := captureKlog(t, "0")
			routeOnce(t, router, pods)
			out := logs()
			assert.NotContains(t, out, "vtc_basic.go", "no routine VTC line at -v=0")
			assert.NotContains(t, out, loggingTestUser)
		})
	}
}

func TestVTCRouteDiagnosticsAtV4DoNotExposeUser(t *testing.T) {
	const n = 16
	router, pods := newLoggingTestRouter(nil, n)
	logs := captureKlog(t, "4")
	routeOnce(t, router, pods)
	out := logs()

	assert.Equal(t, n, strings.Count(out, "VTC hybrid pod selection"), "one selection line per pod")
	assert.Equal(t, 1, strings.Count(out, "VTC token normalization details"), "normalization is logged once per request")
	assert.Equal(t, 1, strings.Count(out, "VTC request token estimate"))
	assert.Contains(t, out, `requestID="req-1"`)
	assert.NotContains(t, out, loggingTestUser)
}

func TestVTCRouteErrorLogsDoNotExposeUser(t *testing.T) {
	inner := NewInMemorySlidingWindowTokenTracker(
		&VTCConfig{InputTokenWeight: 1, OutputTokenWeight: 1, Variant: RouterVTCBasic},
		WithWindowSize(100), WithTimeUnit(Milliseconds))
	router, pods := newLoggingTestRouter(failingTracker{TokenTracker: inner}, 4)
	logs := captureKlog(t, "0")
	routeOnce(t, router, pods)
	out := logs()

	assert.Contains(t, out, "failed to get user token count")
	assert.Contains(t, out, "failed to update user token count")
	assert.NotContains(t, out, loggingTestUser)
}

// BenchmarkBasicVTCRouteLogging measures one Route call at the default
// verbosity (-v=0) with klog output discarded, so the numbers cover klog's
// formatting and argument construction but not disk or terminal speed.
func BenchmarkBasicVTCRouteLogging(b *testing.B) {
	fs := flag.NewFlagSet("klog-bench", flag.ContinueOnError)
	klog.InitFlags(fs)
	_ = fs.Set("v", "0")
	klog.LogToStderr(false)
	klog.SetOutput(io.Discard)
	b.Cleanup(func() { klog.LogToStderr(true) })

	for _, n := range []int{16, 64, 256, 512} {
		b.Run(fmt.Sprintf("pods=%d", n), func(b *testing.B) {
			router, pods := newLoggingTestRouter(nil, n)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ctx := types.NewRoutingContext(context.Background(), "vtc-basic", "m", "hello world", "req", loggingTestUser)
				if _, err := router.Route(ctx, pods); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
