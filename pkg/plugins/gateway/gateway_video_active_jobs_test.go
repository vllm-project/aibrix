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
	"context"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	v1 "k8s.io/api/core/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	routingalgorithms "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/asyncjob"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/ratelimiter"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

func activeVideoJobs(t *testing.T, registry asyncjob.AsyncJobRegistry, pod *v1.Pod) int64 {
	t.Helper()
	counts, _, err := registry.ActiveJobCounts(context.Background(), []*v1.Pod{pod})
	require.NoError(t, err)
	return counts[utils.GeneratePodKey(pod.Namespace, pod.Name)]
}

// createVideoJob runs a create response with the given status through the
// response path and returns the public id the client got.
func createVideoJob(t *testing.T, s *Server, pod *v1.Pod, status string) string {
	t.Helper()
	ctx := context.Background()
	requestID := "req-create-" + status
	t.Cleanup(func() { requestBuffers.Delete(requestID) })
	routerCtx := types.NewRoutingContext(ctx, "", "wan2.1", "", requestID, "")
	routerCtx.ReqPath = PathVideos
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodPost}
	routerCtx.SetTargetPod(pod)

	body := fmt.Sprintf(`{"id":"video_gen_%s","status":%q}`, status, status)
	if status == "" {
		body = `{"id":"video_gen_none"}`
	}
	resp, _, handled := s.handleVideoJobResponseBody(ctx, requestID, routerCtx, &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: true},
	})
	require.True(t, handled)
	publicID := gjson.GetBytes(resp.GetResponseBody().GetResponse().GetBodyMutation().GetBody(), "id").String()
	require.NotEmpty(t, publicID)
	return publicID
}

// pinnedVideoContext is the routing context of a follow-up already pinned to pod.
func pinnedVideoContext(method, path string, pod *v1.Pod) *types.RoutingContext {
	routerCtx := types.NewRoutingContext(context.Background(), "", "wan2.1", "", "req-follow-up", "")
	routerCtx.ReqPath = path
	routerCtx.ReqHeaders = map[string]string{methodKey: method}
	routerCtx.AsyncJobBackendID = "video_gen_backend"
	routerCtx.SetTargetPod(pod)
	return routerCtx
}

func TestVideoCreate_HoldsOnlyAJobStillRunning(t *testing.T) {
	for status, want := range map[string]int64{
		videoJobStatusQueued:     1,
		videoJobStatusInProgress: 1,
		videoJobStatusCompleted:  0,
		videoJobStatusFailed:     0,
		"":                       0,
	} {
		t.Run("status="+status, func(t *testing.T) {
			s, _, registry := newTestVideoJobServer(t)
			pod := readyPod("pod-a", "ns-a", "10.0.0.5")
			createVideoJob(t, s, pod, status)
			assert.Equal(t, want, activeVideoJobs(t, registry, pod))
		})
	}
}

func TestVideoJobHoldDeadline(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	assert.Equal(t, now.Add(30*time.Minute), videoJobHoldDeadline(now, 30*time.Minute, now.Add(7*24*time.Hour)))
	assert.Equal(t, now.Add(time.Minute), videoJobHoldDeadline(now, 30*time.Minute, now.Add(time.Minute)),
		"a job that expires first can no longer be polled to release it")
	assert.Equal(t, now.Add(30*time.Minute), videoJobHoldDeadline(now, 30*time.Minute, time.Time{}))
}

func TestVideoStatusPoll_ReleasesHoldWhenJobEnds(t *testing.T) {
	for _, status := range []string{videoJobStatusCompleted, videoJobStatusFailed} {
		t.Run(status, func(t *testing.T) {
			s, _, registry := newTestVideoJobServer(t)
			pod := readyPod("pod-a", "ns-a", "10.0.0.5")
			publicID := createVideoJob(t, s, pod, videoJobStatusQueued)
			poll := func(body string) {
				t.Helper()
				routerCtx := pinnedVideoContext(http.MethodGet, PathVideos+"/"+publicID, pod)
				_, _, handled := s.handleVideoJobResponseBody(context.Background(), routerCtx.RequestID, routerCtx, &extProcPb.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: true},
				})
				require.True(t, handled)
			}

			poll(`{"id":"video_gen_backend","status":"in_progress","progress":40}`)
			assert.EqualValues(t, 1, activeVideoJobs(t, registry, pod), "a running job keeps its hold")

			poll(fmt.Sprintf(`{"id":"video_gen_backend","status":%q}`, status))
			assert.EqualValues(t, 0, activeVideoJobs(t, registry, pod))

			poll(fmt.Sprintf(`{"id":"video_gen_backend","status":%q}`, status))
			assert.EqualValues(t, 0, activeVideoJobs(t, registry, pod), "every later poll is a no-op")
		})
	}
}

func TestVideoFollowUpStatus_ReleasesHoldOnlyWhenTheJobIsGone(t *testing.T) {
	for _, tc := range []struct {
		method, suffix string
		status         int
		released       bool
	}{
		{http.MethodDelete, "", http.StatusOK, true},
		{http.MethodDelete, "", http.StatusNoContent, true},
		{http.MethodDelete, "", http.StatusNotFound, true},
		{http.MethodDelete, "", http.StatusInternalServerError, false},
		{http.MethodGet, "", http.StatusNotFound, true},
		{http.MethodGet, "", http.StatusInternalServerError, false},
		{http.MethodGet, "", http.StatusServiceUnavailable, false},
		// 2xx polls are released from the body, which carries the status.
		{http.MethodGet, "", http.StatusOK, false},
		// /content says nothing about whether generation is running.
		{http.MethodGet, "/content", http.StatusNotFound, false},
	} {
		t.Run(fmt.Sprintf("%s%s_%d", tc.method, tc.suffix, tc.status), func(t *testing.T) {
			s, _, registry := newTestVideoJobServer(t)
			pod := readyPod("pod-a", "ns-a", "10.0.0.5")
			publicID := createVideoJob(t, s, pod, videoJobStatusInProgress)

			routerCtx := pinnedVideoContext(tc.method, PathVideos+"/"+publicID+tc.suffix, pod)
			_, _, _ = s.HandleResponseHeaders(context.Background(), routerCtx, routerCtx.RequestID, "wan2.1",
				newVideoResponseHeadersRequest(strconv.Itoa(tc.status)))

			want := int64(1)
			if tc.released {
				want = 0
			}
			assert.Equal(t, want, activeVideoJobs(t, registry, pod))
		})
	}
}

// A request that was never pinned to a job (a create, or a follow-up the gateway
// answered itself) has no hold to release.
func TestVideoFollowUpStatus_IgnoresUnpinnedRequests(t *testing.T) {
	s, _, registry := newTestVideoJobServer(t)
	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	publicID := createVideoJob(t, s, pod, videoJobStatusQueued)

	routerCtx := pinnedVideoContext(http.MethodGet, PathVideos+"/"+publicID, pod)
	routerCtx.AsyncJobBackendID = ""
	s.maybeReleaseVideoJobHoldOnStatus(context.Background(), routerCtx, http.StatusNotFound)
	s.maybeReleaseVideoJobHoldOnStatus(context.Background(), nil, http.StatusNotFound)
	assert.EqualValues(t, 1, activeVideoJobs(t, registry, pod))
}

// A hold or release the store refuses never fails the client's request.
func TestVideoJobHolds_StoreFailureDoesNotFailTheRequest(t *testing.T) {
	s := &Server{asyncJobs: storeUnavailableAsyncJobRegistry{}}
	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	record := asyncjob.AsyncJobRecord{PublicJobID: "aibrixjob-x", ExpiresAt: time.Now().Add(time.Hour)}
	s.holdVideoJob(context.Background(), "req-1", nil, pod, record, []byte(`{"status":"queued"}`))
	s.maybeReleaseVideoJobHoldOnStatus(context.Background(), pinnedVideoContext(http.MethodDelete, PathVideos+"/aibrixjob-x", pod), http.StatusOK)

	routingCtx := types.NewRoutingContext(context.Background(), "", "wan2.1", "", "req-2", "")
	routingCtx.ActiveJobCounts = s.videoActiveJobCounts(context.Background(), routingCtx)
	assert.Zero(t, activeJobsOnPod(routingCtx, pod), "a failed count read admits as if there were no jobs")
}

// videoCreateRequest builds a POST /v1/videos request body and its routing context.
func videoCreateRequest(t *testing.T, requestID string) (*extProcPb.ProcessingRequest, *types.RoutingContext) {
	t.Helper()
	body, contentType := buildMultipartForm(t, map[string]string{"model": "wan2.1", "prompt": "a cat"})
	routingCtx := types.NewRoutingContext(context.Background(), "", "", "", requestID, "u")
	routingCtx.ReqPath = PathVideos
	routingCtx.ReqHeaders[contentTypeKey] = contentType
	routingCtx.ReqHeaders[methodKey] = http.MethodPost
	return &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{Body: body}},
	}, routingCtx
}

// With no open requests anywhere, a create must still avoid the pod that is busy
// generating earlier jobs. Before holds, both pods read 0 and least-request picked
// either. The gap is above least-request's tie band, so the pick is deterministic.
func TestHandleRequestBody_VideoCreateAvoidsPodBusyWithJobs(t *testing.T) {
	cache.InitForTest()
	routingalgorithms.Init()

	busy := readyPod("pod-busy", "ns-a", "10.0.0.1")
	idle := readyPod("pod-idle", "ns-a", "10.0.0.2")
	mockCache := &MockCache{Cache: cache.NewForTest()}
	mockCache.On("HasModel", "wan2.1").Return(true)
	mockCache.On("ListPodsByModel", "wan2.1").Return(&utils.PodArray{Pods: []*v1.Pod{busy, idle}}, nil)
	mockCache.On("GetPodsRunningRequests", mock.Anything).Return(map[string]int64{"ns-a/pod-busy": 0, "ns-a/pod-idle": 0}, nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "wan2.1").Return(int64(1))
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()
	registry := asyncjob.NewAsyncJobRegistryForClient(nil, mockCache)
	s := &Server{cache: mockCache, asyncJobs: registry, modelRateLimiter: ratelimiter.NewNoopRateLimiter()}

	for i := 0; i < 10; i++ {
		require.NoError(t, registry.HoldActiveJob(context.Background(), busy, fmt.Sprintf("aibrixjob-%d", i), time.Now().Add(time.Hour)))
	}

	for i := 0; i < 20; i++ {
		req, routingCtx := videoCreateRequest(t, fmt.Sprintf("req-%d", i))
		resp, _, _, _ := s.HandleRequestBody(context.Background(), routingCtx, routingCtx.RequestID, req, utils.User{Name: "u"})
		require.Nil(t, resp.GetImmediateResponse())
		assert.Equal(t, "pod-idle", routingCtx.TargetPod().Name, "request %d", i)
	}
}

// A pod whose active jobs fill its requestsInflight cap admits no more creates,
// though its running-request counter reads 0.
func TestHandleRequestBody_VideoCreateCountsJobsAgainstReplicaInflight(t *testing.T) {
	cache.InitForTest()
	routingalgorithms.Init()

	pod := podWithReplicaInflight("pod-a", 2)
	pod.UID = k8stypes.UID("uid-pod-a")
	mockCache := &MockCache{Cache: cache.NewForTest()}
	mockCache.On("HasModel", "wan2.1").Return(true)
	mockCache.On("ListPodsByModel", "wan2.1").Return(&utils.PodArray{Pods: []*v1.Pod{pod}}, nil)
	mockCache.On("GetPodsRunningRequests", mock.Anything).Return(map[string]int64{"ns/pod-a": 0}, nil)
	// One job leaves one slot, so admission runs with a limit of 1.
	mockCache.On("AdmitPodRunningRequest", "pod-a", "ns", int64(1)).Return(true, true, nil).Once()
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "wan2.1").Return(int64(1))
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()
	registry := asyncjob.NewAsyncJobRegistryForClient(nil, mockCache)
	s := &Server{cache: mockCache, asyncJobs: registry, modelRateLimiter: ratelimiter.NewNoopRateLimiter()}

	require.NoError(t, registry.HoldActiveJob(context.Background(), pod, "aibrixjob-1", time.Now().Add(time.Hour)))
	req, routingCtx := videoCreateRequest(t, "req-1")
	resp, _, _, _ := s.HandleRequestBody(context.Background(), routingCtx, "req-1", req, utils.User{Name: "u"})
	require.Nil(t, resp.GetImmediateResponse(), "one job leaves room for one more")

	require.NoError(t, registry.HoldActiveJob(context.Background(), pod, "aibrixjob-2", time.Now().Add(time.Hour)))
	req, routingCtx = videoCreateRequest(t, "req-2")
	resp, _, _, _ = s.HandleRequestBody(context.Background(), routingCtx, "req-2", req, utils.User{Name: "u"})
	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, resp.GetImmediateResponse().GetStatus().GetCode())
	mockCache.AssertExpectations(t)
}

// Admission subtracts the jobs right before the atomic admit, so a job held after
// the pre-filter read still counts.
func TestAdmitReplicaInflight_SubtractsActiveJobs(t *testing.T) {
	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	jobs := map[string]int64{"ns-a/pod-a": 2}
	routingCtx := types.NewRoutingContext(context.Background(), "", "wan2.1", "", "req-1", "")
	routingCtx.ActiveJobCounts = func([]*v1.Pod) (map[string]int64, error) { return jobs, nil }

	mockCache := &MockCache{}
	mockCache.On("AdmitPodRunningRequest", "pod-a", "ns-a", int64(1)).Return(true, true, nil).Once()
	s := &Server{cache: mockCache}
	assert.True(t, s.admitReplicaInflight(routingCtx, pod, 3))
	assert.False(t, s.admitReplicaInflight(routingCtx, pod, 2), "jobs alone fill the cap: no admit call")
	mockCache.AssertExpectations(t)

	// Without the hook (any request but a create) the limit is unchanged.
	routingCtx.ActiveJobCounts = nil
	mockCache.On("AdmitPodRunningRequest", "pod-a", "ns-a", int64(2)).Return(true, true, nil).Once()
	assert.True(t, s.admitReplicaInflight(routingCtx, pod, 2))
	mockCache.AssertExpectations(t)
}

// One job is one hold and, however often it is seen ending, one release.
func TestVideoJobHoldMetric_CountsEachJobOnce(t *testing.T) {
	counter, cleanup := metrics.SetupCounterMetricsForTest(metrics.GatewayAsyncVideoJobHoldTotal, []string{"model", "pod", "event", "reason"})
	t.Cleanup(cleanup)
	count := func(event, reason string) float64 {
		return testutil.ToFloat64(counter.WithLabelValues("wan2.1", "pod-a", event, reason))
	}

	s, _, _ := newTestVideoJobServer(t)
	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	publicID := createVideoJob(t, s, pod, videoJobStatusQueued)
	assert.Equal(t, 1.0, count("hold", videoJobStatusQueued))

	for i := 0; i < 2; i++ {
		routerCtx := pinnedVideoContext(http.MethodGet, PathVideos+"/"+publicID, pod)
		s.maybeReleaseVideoJobHoldOnBody(context.Background(), routerCtx.RequestID, routerCtx, []byte(`{"status":"completed"}`))
	}
	assert.Equal(t, 1.0, count("release", videoJobStatusCompleted))
}

// expiredHoldsRegistry answers a count read with holds found expired.
type expiredHoldsRegistry struct {
	asyncjob.AsyncJobRegistry
	expired map[string]int64
}

func (r expiredHoldsRegistry) ActiveJobCounts(context.Context, []*v1.Pod) (map[string]int64, map[string]int64, error) {
	return map[string]int64{"ns-a/pod-a": 1}, r.expired, nil
}

// Holds a count read finds expired are counted as releases, on their pod.
func TestVideoJobHoldMetric_CountsExpiredHoldsAsReleases(t *testing.T) {
	counter, cleanup := metrics.SetupCounterMetricsForTest(metrics.GatewayAsyncVideoJobHoldTotal, []string{"model", "pod", "event", "reason"})
	t.Cleanup(cleanup)

	podA, podB := readyPod("pod-a", "ns-a", "10.0.0.5"), readyPod("pod-b", "ns-a", "10.0.0.6")
	s := &Server{asyncJobs: expiredHoldsRegistry{expired: map[string]int64{"ns-a/pod-a": 2}}}
	routingCtx := types.NewRoutingContext(context.Background(), "", "wan2.1", "", "req-1", "")
	read := s.videoActiveJobCounts(context.Background(), routingCtx)

	active, err := read([]*v1.Pod{podA, nil, podB})
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{"ns-a/pod-a": 1}, active)
	assert.Equal(t, 2.0, testutil.ToFloat64(counter.WithLabelValues("wan2.1", "pod-a", "release", "expired")))
	assert.Zero(t, testutil.ToFloat64(counter.WithLabelValues("wan2.1", "pod-b", "release", "expired")))
}
