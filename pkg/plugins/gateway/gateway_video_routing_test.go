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
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/asyncjob"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/ratelimiter"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

func asyncVideoMetricLabels(counters []capturedCounter, name string) []map[string]string {
	var labels []map[string]string
	for _, counter := range counters {
		if counter.name == name {
			labels = append(labels, counter.labels)
		}
	}
	return labels
}

func requireAsyncVideoOutcome(t *testing.T, counters []capturedCounter, name, model, result string) {
	t.Helper()
	got := asyncVideoMetricLabels(counters, name)
	require.Len(t, got, 1)
	assert.Equal(t, map[string]string{
		"gateway_pod":  metrics.DefaultMetricLabels(nil, nil)["gateway_pod"],
		"model":        model,
		"lora_adapter": "",
		"result":       result,
	}, got[0])
}

func TestExtractVideoIDFromPath(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		wantID string
		wantOK bool
	}{
		{"base list/create path has no id", "/v1/videos", "", false},
		{"sync path is not an id", "/v1/videos/sync", "", false},
		{"status poll", "/v1/videos/video_gen_abc123", "video_gen_abc123", true},
		{"content download", "/v1/videos/video_gen_abc123/content", "video_gen_abc123", true},
		{"status poll with query", "/v1/videos/video_gen_abc123?foo=bar", "video_gen_abc123", true},
		{"content download with variant query", "/v1/videos/video_gen_abc123/content?variant=mp4", "video_gen_abc123", true},
		{"trailing slash is not a valid job path", "/v1/videos/", "", false},
		{"unrelated path", "/v1/chat/completions", "", false},
		{"unrelated path sharing prefix", "/v1/videosomethingelse", "", false},
		{"nested sub-path beyond content still extracts leading id", "/v1/videos/video_gen_abc123/content/extra", "video_gen_abc123", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotID, gotOK := extractVideoIDFromPath(tt.path)
			assert.Equal(t, tt.wantOK, gotOK)
			assert.Equal(t, tt.wantID, gotID)
		})
	}
}

// TestRewriteVideoPathID pins the one rewrite the gateway performs on a video
// follow-up: the public job id in the path becomes the backend's own id. Only
// that segment may change -- the /content suffix decides whether the response is
// JSON or a video stream, and the query string carries backend options the
// gateway does not understand.
func TestRewriteVideoPathID(t *testing.T) {
	tests := []struct {
		name      string
		path      string
		backendID string
		want      string
		wantOK    bool
	}{
		{"status path", "/v1/videos/aibrixjob-abc", "video_gen_1", "/v1/videos/video_gen_1", true},
		{"content path keeps its suffix", "/v1/videos/aibrixjob-abc/content", "video_gen_1", "/v1/videos/video_gen_1/content", true},
		{"query string is preserved", "/v1/videos/aibrixjob-abc?foo=bar", "video_gen_1", "/v1/videos/video_gen_1?foo=bar", true},
		{"content query string is preserved", "/v1/videos/aibrixjob-abc/content?variant=mp4", "video_gen_1", "/v1/videos/video_gen_1/content?variant=mp4", true},
		{"deeper sub-path is preserved", "/v1/videos/aibrixjob-abc/content/extra", "video_gen_1", "/v1/videos/video_gen_1/content/extra", true},
		{"trailing slash is refused", "/v1/videos/aibrixjob-abc/", "video_gen_1", "", false},
		{"list path has no id to rewrite", "/v1/videos", "video_gen_1", "", false},
		{"sync path has no id to rewrite", "/v1/videos/sync", "video_gen_1", "", false},
		{"empty backend id is refused", "/v1/videos/aibrixjob-abc", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := rewriteVideoPathID(tt.path, tt.backendID)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestAsyncJobOwnerFromRoutingContext covers scope derivation from the only
// identity the gateway actually has: the user request header. A request without
// one is shared scope, never a wildcard over other users' jobs.
func TestAsyncJobOwnerFromRoutingContext(t *testing.T) {
	assert.Equal(t, asyncjob.AsyncJobOwnerShared, asyncJobOwnerFromRoutingContext(nil))

	anonymous := types.NewRoutingContext(context.Background(), "", "", "", "req-1", "")
	assert.Equal(t, asyncjob.AsyncJobOwnerShared, asyncJobOwnerFromRoutingContext(anonymous))

	named := types.NewRoutingContext(context.Background(), "", "", "", "req-2", "alice")
	assert.Equal(t, "scope:user:alice", asyncJobOwnerFromRoutingContext(named))
}

// TestIsVideoListRequest verifies the public catalog is answered only for its
// exact, non-trailing-slash path. The query parameters are pagination controls,
// not a model selector.
func TestIsVideoListRequest(t *testing.T) {
	assert.True(t, isVideoListRequest(PathVideos, http.MethodGet))
	assert.True(t, isVideoListRequest(PathVideos+"?limit=20", http.MethodGet))
	assert.False(t, isVideoListRequest(PathVideos+"/", http.MethodGet))
	assert.False(t, isVideoListRequest(PathVideos+"/?limit=20", http.MethodGet))
	assert.False(t, isVideoListRequest(PathVideos, http.MethodPost))
	assert.False(t, isVideoListRequest(PathVideosSync, http.MethodGet))
	assert.False(t, isVideoListRequest(PathVideos+"/aibrixjob-abc", http.MethodGet))
	assert.False(t, isVideoListRequest(PathChatCompletions, http.MethodGet))
}

func TestParseVideoListOptions(t *testing.T) {
	tests := []struct {
		path    string
		want    asyncjob.AsyncJobListOptions
		wantErr bool
	}{
		{PathVideos, asyncjob.AsyncJobListOptions{Limit: 20, Order: "desc"}, false},
		{PathVideos + "?limit=100&order=asc&after=aibrixjob-cursor", asyncjob.AsyncJobListOptions{After: "aibrixjob-cursor", Limit: 100, Order: "asc"}, false},
		{PathVideos + "?limit=0", asyncjob.AsyncJobListOptions{}, true},
		{PathVideos + "?limit=101", asyncjob.AsyncJobListOptions{}, true},
		{PathVideos + "?order=newest", asyncjob.AsyncJobListOptions{}, true},
		{PathVideos + "?model=wan2.1", asyncjob.AsyncJobListOptions{}, true},
		{PathVideos + "?limit=1&limit=2", asyncjob.AsyncJobListOptions{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got, err := parseVideoListOptions(tt.path)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestVideoJobResponseNeedsBuffering fixes which responses the gateway is
// allowed to hold and mutate. Create, status, and delete can carry an id;
// /content is a video stream that must keep flowing through Envoy untouched.
func TestVideoJobResponseNeedsBuffering(t *testing.T) {
	assert.True(t, videoJobResponseNeedsBuffering(http.MethodPost, PathVideos))
	assert.False(t, videoJobResponseNeedsBuffering(http.MethodPost, PathVideos+"/"))
	assert.True(t, videoJobResponseNeedsBuffering(http.MethodGet, PathVideos+"/aibrixjob-abc"))
	assert.True(t, videoJobResponseNeedsBuffering(http.MethodGet, PathVideos+"/aibrixjob-abc?foo=bar"))
	assert.False(t, videoJobResponseNeedsBuffering(http.MethodGet, PathVideos+"/aibrixjob-abc/"))
	assert.False(t, videoJobResponseNeedsBuffering(http.MethodGet, PathVideos+"/aibrixjob-abc/content"))
	assert.False(t, videoJobResponseNeedsBuffering(http.MethodGet, PathVideos+"/aibrixjob-abc/content/"))
	assert.False(t, videoJobResponseNeedsBuffering(http.MethodGet, PathVideos))
	assert.True(t, videoJobResponseNeedsBuffering(http.MethodDelete, PathVideos+"/aibrixjob-abc"))
	assert.False(t, videoJobResponseNeedsBuffering(http.MethodDelete, PathVideos+"/aibrixjob-abc/"))
	assert.False(t, videoJobResponseNeedsBuffering(http.MethodPost, PathVideosSync))
	assert.False(t, videoJobResponseNeedsBuffering(http.MethodPost, PathChatCompletions))
}

// readyPod builds a routable pod. The UID matters as much as the name here:
// async job records pin a pod identity, and a pod recreated under the same name
// must not be mistaken for the one that holds the job's output.
func readyPod(name, namespace, ip string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: k8stypes.UID("uid-" + namespace + "-" + name)},
		Status: v1.PodStatus{
			PodIP:      ip,
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
}

// newTestVideoJobServer wires a Server to an in-memory-store registry so the
// Video layer is exercised against the real registry code (scope checks, UID
// verification, expiry) without a Redis dependency.
func newTestVideoJobServer(t *testing.T) (*Server, *MockCache, asyncjob.AsyncJobRegistry) {
	t.Helper()
	mockCache := new(MockCache)
	registry := asyncjob.NewAsyncJobRegistryForClient(nil, mockCache)
	return &Server{cache: mockCache, asyncJobs: registry}, mockCache, registry
}

func registerTestVideoJob(t *testing.T, registry asyncjob.AsyncJobRegistry, owner, model, backendJobID string, pod *v1.Pod) asyncjob.AsyncJobRecord {
	t.Helper()
	record, err := registry.Register(context.Background(), asyncjob.AsyncJobRegistration{
		JobType:      asyncjob.AsyncJobTypeVideo,
		Owner:        owner,
		Model:        model,
		BackendJobID: backendJobID,
		Pod:          pod,
	})
	require.NoError(t, err)
	return record
}

func videoJobRecordCount(t *testing.T, registry asyncjob.AsyncJobRegistry, owner string) int {
	t.Helper()
	records, err := listTestAsyncJobs(context.Background(), registry, owner, asyncjob.AsyncJobTypeVideo)
	require.NoError(t, err)
	return len(records)
}

// failingAsyncJobRegistry injects registry errors for the Video layer's HTTP mapping tests.
type failingAsyncJobRegistry struct {
	asyncjob.AsyncJobRegistry
	putErr    error
	deleteErr error
}

func (f *failingAsyncJobRegistry) Register(ctx context.Context, reg asyncjob.AsyncJobRegistration) (asyncjob.AsyncJobRecord, error) {
	if f.putErr != nil {
		return asyncjob.AsyncJobRecord{}, f.putErr
	}
	return f.AsyncJobRegistry.Register(ctx, reg)
}

func (f *failingAsyncJobRegistry) Delete(ctx context.Context, owner, publicJobID string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	return f.AsyncJobRegistry.Delete(ctx, owner, publicJobID)
}

func listTestAsyncJobs(ctx context.Context, registry asyncjob.AsyncJobRegistry, owner, jobType string) ([]asyncjob.AsyncJobRecord, error) {
	page, err := registry.List(ctx, owner, jobType, asyncjob.AsyncJobListOptions{Limit: 100, Order: "desc"})
	return page.Records, err
}

// TestHandleVideoJobSubResourceHeaders_PinsAndRewritesPath covers the whole
// point of the registry: an opaque public id sent by the client is resolved to
// the pod that owns the job, and the path is rewritten to the backend's own id
// so the engine still recognizes it. Bodyless GET/DELETE must be pinned here,
// at RequestHeaders, because ext_proc never sends a RequestBody message for a
// request with no body.
func TestHandleVideoJobSubResourceHeaders_PinsAndRewritesPath(t *testing.T) {
	counters := captureCounters(t)
	s, mockCache, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1-vace-1.3b", "video_gen_abc", pod)

	mockCache.On("GetPod", "pod-a", "ns-a").Return(pod, nil)
	mockCache.On("AddRequestCount", mock.Anything, "req-1", "wan2.1-vace-1.3b").Return(int64(7))

	routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-1", "")
	routingCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}
	requestPath := PathVideos + "/" + record.PublicJobID + "?variant=mp4"
	routingCtx.ReqPath = requestPath

	resp, term := s.handleVideoJobSubResourceHeaders(ctx, routingCtx, "req-1", requestPath, record.PublicJobID)

	require.NotNil(t, resp.GetRequestHeaders())
	assert.Nil(t, resp.GetImmediateResponse())
	assert.EqualValues(t, 7, term)

	headersResp := resp.GetRequestHeaders().GetResponse()
	assert.True(t, headersResp.GetClearRouteCache(), "must clear route cache so Envoy re-evaluates both the rewritten path and the routing-strategy header match")

	set := headersResp.GetHeaderMutation().GetSetHeaders()
	assertHeaderRawValue(t, set, HeaderRoutingStrategy, videoJobAffinityLabel)
	assertHeaderRawValue(t, set, HeaderTargetPod, "10.0.0.5:8000")
	assertHeaderRawValue(t, set, pathKey, PathVideos+"/video_gen_abc?variant=mp4")
	assert.Equal(t, "wan2.1-vace-1.3b", routingCtx.Model)
	requireAsyncVideoOutcome(t, counters(), metrics.GatewayAsyncVideoPinTotal, "wan2.1-vace-1.3b", "success")

	mockCache.AssertExpectations(t)
}

// TestHandleVideoJobSubResourceHeaders_CanaryStaysPinned covers the documented
// PR 1 behaviour for asynchronous video follow-ups: the canary header must not
// re-route the request to the canary list or turn it into a canary 503, because
// the generated artifact only exists on the pod that created the job.
func TestHandleVideoJobSubResourceHeaders_CanaryStaysPinned(t *testing.T) {
	s, mockCache, registry := newTestVideoJobServer(t)
	s.canaryRouting = true
	ctx := context.Background()

	pod := readyPod("prod-a", "ns-a", "10.0.0.5")
	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1-vace-1.3b", "video_gen_abc", pod)

	mockCache.On("GetPod", "prod-a", "ns-a").Return(pod, nil)
	mockCache.On("AddRequestCount", mock.Anything, "req-1", "wan2.1-vace-1.3b").Return(int64(1))

	routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-1", "")
	routingCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}
	requestPath := PathVideos + "/" + record.PublicJobID
	routingCtx.ReqPath = requestPath
	routingCtx.Canary = true

	resp, _ := s.handleVideoJobSubResourceHeaders(ctx, routingCtx, "req-1", requestPath, record.PublicJobID)

	require.NotNil(t, resp.GetRequestHeaders())
	assert.Nil(t, resp.GetImmediateResponse(), "a canary follow-up must not be rejected")
	headersResp := resp.GetRequestHeaders().GetResponse()
	assertHeaderRawValue(t, headersResp.GetHeaderMutation().GetSetHeaders(), HeaderTargetPod, "10.0.0.5:8000")
	assert.Contains(t, headersResp.GetHeaderMutation().GetRemoveHeaders(), HeaderCanary)

	mockCache.AssertExpectations(t)
}

// TestHandleVideoJobSubResource_PinsAndClearsRouteCache covers the RequestBody
// variant used when a video follow-up carries a body. The pin headers and path
// rewrite arrive after Envoy's initial route selection, so the response must
// explicitly request a rematch onto the ORIGINAL_DST route.
func TestHandleVideoJobSubResource_PinsAndClearsRouteCache(t *testing.T) {
	counters := captureCounters(t)
	s, mockCache, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1", "video_gen_abc", pod)

	mockCache.On("GetPod", "pod-a", "ns-a").Return(pod, nil)
	mockCache.On("AddRequestCount", mock.Anything, "req-1", "wan2.1").Return(int64(3))

	routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-1", "")
	routingCtx.ReqHeaders = map[string]string{methodKey: http.MethodDelete}
	requestPath := PathVideos + "/" + record.PublicJobID
	routingCtx.ReqPath = requestPath
	reqBody := []byte(`{"reason":"cleanup"}`)

	resp, model, stream, term := s.handleVideoJobSubResource(ctx, routingCtx, "req-1", requestPath, record.PublicJobID, reqBody)

	require.NotNil(t, resp.GetRequestBody())
	assert.Nil(t, resp.GetImmediateResponse())
	assert.Equal(t, "wan2.1", model)
	assert.False(t, stream)
	assert.EqualValues(t, 3, term)

	common := resp.GetRequestBody().GetResponse()
	assert.True(t, common.GetClearRouteCache(), "bodyful follow-up must rematch after applying its pin headers and rewritten path")
	assert.Nil(t, common.GetBodyMutation(), "unchanged follow-up body must pass through without a BodyMutation")
	assert.Equal(t, reqBody, routingCtx.ReqBody)
	set := common.GetHeaderMutation().GetSetHeaders()
	assertHeaderRawValue(t, set, HeaderRoutingStrategy, videoJobAffinityLabel)
	assertHeaderRawValue(t, set, HeaderTargetPod, "10.0.0.5:8000")
	assertHeaderRawValue(t, set, pathKey, PathVideos+"/video_gen_abc")
	assertHeaderRawValue(t, set, "content-length", strconv.Itoa(len(reqBody)))
	requireAsyncVideoOutcome(t, counters(), metrics.GatewayAsyncVideoPinTotal, "wan2.1", "success")

	mockCache.AssertExpectations(t)
}

// TestHandleVideoJobSubResourceHeaders_ContentPathStaysStreaming asserts a
// /content download is pinned and rewritten like any other follow-up but is not
// switched to a buffered response: the body is a video file, not JSON.
func TestHandleVideoJobSubResourceHeaders_ContentPathStaysStreaming(t *testing.T) {
	s, mockCache, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1", "video_gen_abc", pod)

	mockCache.On("GetPod", "pod-a", "ns-a").Return(pod, nil)
	mockCache.On("AddRequestCount", mock.Anything, "req-1", "wan2.1").Return(int64(1))

	routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-1", "")
	routingCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}
	requestPath := PathVideos + "/" + record.PublicJobID + "/content"
	routingCtx.ReqPath = requestPath

	resp, _ := s.handleVideoJobSubResourceHeaders(ctx, routingCtx, "req-1", requestPath, record.PublicJobID)

	require.NotNil(t, resp.GetRequestHeaders())
	assertHeaderRawValue(t, resp.GetRequestHeaders().GetResponse().GetHeaderMutation().GetSetHeaders(), pathKey, PathVideos+"/video_gen_abc/content")
	assert.Nil(t, resp.GetModeOverride(), "/content is routed to the streaming policy; nothing here may ask for buffering")

	mockCache.AssertExpectations(t)
}

// TestHandleVideoJobSubResourceHeaders_SendsNoModeOverride: the response body
// mode comes from the route's EnvoyExtensionPolicy (see
// TestGatewayPluginManifest_VideoJSONResponsesAreBuffered), not from the plugin.
// AIBrix leaves ext_proc's allow_mode_override disabled, so an override sent
// here would be ignored and would only look as if buffering had been arranged.
func TestHandleVideoJobSubResourceHeaders_SendsNoModeOverride(t *testing.T) {
	s, mockCache, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1", "video_gen_abc", pod)

	mockCache.On("GetPod", "pod-a", "ns-a").Return(pod, nil)
	mockCache.On("AddRequestCount", mock.Anything, "req-1", "wan2.1").Return(int64(1))

	routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-1", "")
	routingCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}
	requestPath := PathVideos + "/" + record.PublicJobID
	routingCtx.ReqPath = requestPath

	resp, _ := s.handleVideoJobSubResourceHeaders(ctx, routingCtx, "req-1", requestPath, record.PublicJobID)

	require.NotNil(t, resp.GetRequestHeaders())
	assert.Nil(t, resp.GetModeOverride(), "the response body mode is configured per route, not overridden per request")

	mockCache.AssertExpectations(t)
}

// TestHandleVideoJobSubResourceHeaders_UnknownPublicIDReturns404 verifies an
// unknown or expired public id gets a proper 404 rather than a hang or a bare
// route-not-found from Envoy.
func TestHandleVideoJobSubResourceHeaders_UnknownPublicIDReturns404(t *testing.T) {
	counters := captureCounters(t)
	s, _, _ := newTestVideoJobServer(t)
	ctx := context.Background()

	routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-1", "")
	routingCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}
	requestPath := PathVideos + "/aibrixjob-does-not-exist"
	routingCtx.ReqPath = requestPath

	resp, term := s.handleVideoJobSubResourceHeaders(ctx, routingCtx, "req-1", requestPath, "aibrixjob-does-not-exist")

	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_NotFound, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.EqualValues(t, 0, term)
	requireAsyncVideoOutcome(t, counters(), metrics.GatewayAsyncVideoPinTotal, "", "not_found")
}

// TestHandleVideoJobSubResourceHeaders_ForeignOwnerReturns404 is the scope
// isolation guarantee: another user's public id must be indistinguishable from
// one that never existed, so a 404 cannot be used to probe for valid ids.
func TestHandleVideoJobSubResourceHeaders_ForeignOwnerReturns404(t *testing.T) {
	s, mockCache, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	record := registerTestVideoJob(t, registry, "scope:user:alice", "wan2.1", "video_gen_abc", pod)

	// bob, not alice.
	routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-1", "bob")
	routingCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}
	requestPath := PathVideos + "/" + record.PublicJobID
	routingCtx.ReqPath = requestPath

	resp, _ := s.handleVideoJobSubResourceHeaders(ctx, routingCtx, "req-1", requestPath, record.PublicJobID)

	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_NotFound, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.Equal(t, 1, videoJobRecordCount(t, registry, "scope:user:alice"), "a foreign read must not touch the owner's record")

	mockCache.AssertNotCalled(t, "GetPod", mock.Anything, mock.Anything)
}

// TestHandleVideoJobSubResourceHeaders_SharedScopeIsNotAWildcard makes sure the
// fallback scope used by unauthenticated requests cannot read a named user's
// jobs.
func TestHandleVideoJobSubResourceHeaders_SharedScopeIsNotAWildcard(t *testing.T) {
	s, _, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	record := registerTestVideoJob(t, registry, "scope:user:alice", "wan2.1", "video_gen_abc", pod)

	routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-1", "")
	routingCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}
	requestPath := PathVideos + "/" + record.PublicJobID
	routingCtx.ReqPath = requestPath

	resp, _ := s.handleVideoJobSubResourceHeaders(ctx, routingCtx, "req-1", requestPath, record.PublicJobID)

	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_NotFound, resp.GetImmediateResponse().GetStatus().GetCode())
}

// TestHandleVideoJobSubResourceHeaders_ReplacedPodUIDReturns404 covers the
// reason the record stores a pod UID at all: a pod recreated under the same
// name is a different pod with an empty disk, so the job it used to hold is
// gone and the record must go with it.
func TestHandleVideoJobSubResourceHeaders_ReplacedPodUIDReturns404(t *testing.T) {
	s, mockCache, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1", "video_gen_abc", pod)

	replacement := readyPod("pod-a", "ns-a", "10.0.0.9")
	replacement.UID = k8stypes.UID("uid-recreated")
	mockCache.On("GetPod", "pod-a", "ns-a").Return(replacement, nil)

	routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-1", "")
	routingCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}
	requestPath := PathVideos + "/" + record.PublicJobID
	routingCtx.ReqPath = requestPath

	resp, _ := s.handleVideoJobSubResourceHeaders(ctx, routingCtx, "req-1", requestPath, record.PublicJobID)

	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_NotFound, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.Equal(t, 0, videoJobRecordCount(t, registry, asyncjob.AsyncJobOwnerShared), "a record pinned to a replaced pod is dead and must be dropped")
	assert.Equal(t, "wan2.1", routingCtx.Model, "the model must be attributed even on the failure path so the fail-metric is not silently dropped")

	mockCache.AssertExpectations(t)
}

// TestHandleVideoJobSubResourceHeaders_MissingPodReturns404AndDeletesRecord
// covers a pod that is not in the informer cache at all: as confirmed-gone as
// this gateway can observe.
func TestHandleVideoJobSubResourceHeaders_MissingPodReturns404AndDeletesRecord(t *testing.T) {
	s, mockCache, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1", "video_gen_abc", pod)

	mockCache.On("GetPod", "pod-a", "ns-a").Return((*v1.Pod)(nil), errors.New("pod not found"))

	routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-1", "")
	routingCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}
	requestPath := PathVideos + "/" + record.PublicJobID
	routingCtx.ReqPath = requestPath

	resp, _ := s.handleVideoJobSubResourceHeaders(ctx, routingCtx, "req-1", requestPath, record.PublicJobID)

	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_NotFound, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.Equal(t, 0, videoJobRecordCount(t, registry, asyncjob.AsyncJobOwnerShared))
	assert.Equal(t, "wan2.1", routingCtx.Model)

	mockCache.AssertExpectations(t)
}

// TestHandleVideoJobSubResourceHeaders_TerminatingPodReturns404AndDeletesRecord
// covers a pod confirmed going away (DeletionTimestamp set): it will not come
// back under this name, so the outcome is terminal like the cache miss above.
func TestHandleVideoJobSubResourceHeaders_TerminatingPodReturns404AndDeletesRecord(t *testing.T) {
	s, mockCache, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1", "video_gen_abc", pod)

	terminating := readyPod("pod-a", "ns-a", "10.0.0.5")
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	mockCache.On("GetPod", "pod-a", "ns-a").Return(terminating, nil)

	routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-1", "")
	routingCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}
	requestPath := PathVideos + "/" + record.PublicJobID
	routingCtx.ReqPath = requestPath

	resp, _ := s.handleVideoJobSubResourceHeaders(ctx, routingCtx, "req-1", requestPath, record.PublicJobID)

	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_NotFound, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.Equal(t, 0, videoJobRecordCount(t, registry, asyncjob.AsyncJobOwnerShared))

	mockCache.AssertExpectations(t)
}

// TestHandleVideoJobSubResourceHeaders_NotReadyPodReturns503AndKeepsRecord
// covers a transiently unavailable pod (readiness flap, restart, startup probe
// still pending). The generated video lives on that pod's disk, so the record
// must survive for a retry instead of collapsing into a permanent-looking 404.
func TestHandleVideoJobSubResourceHeaders_NotReadyPodReturns503AndKeepsRecord(t *testing.T) {
	counters := captureCounters(t)
	s, mockCache, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1-vace-1.3b", "video_gen_abc", pod)

	notReady := readyPod("pod-a", "ns-a", "10.0.0.5")
	notReady.Status.Conditions = nil
	mockCache.On("GetPod", "pod-a", "ns-a").Return(notReady, nil)

	routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-1", "")
	routingCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}
	requestPath := PathVideos + "/" + record.PublicJobID
	routingCtx.ReqPath = requestPath

	resp, term := s.handleVideoJobSubResourceHeaders(ctx, routingCtx, "req-1", requestPath, record.PublicJobID)

	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.EqualValues(t, 0, term)
	assert.Equal(t, 1, videoJobRecordCount(t, registry, asyncjob.AsyncJobOwnerShared), "record must survive a transient NotReady pod so a retry can still resolve it")
	assert.Equal(t, "wan2.1-vace-1.3b", routingCtx.Model)
	requireAsyncVideoOutcome(t, counters(), metrics.GatewayAsyncVideoPinTotal, "wan2.1-vace-1.3b", "pod_unavailable")

	mockCache.AssertExpectations(t)
}

// TestHandleVideoJobSubResourceHeaders_StoreUnavailableReturns503 asserts an
// exhausted-retry Redis failure surfaces as a retryable 503, not as a 404 that
// would tell the client its job is gone.
func TestHandleVideoJobSubResourceHeaders_StoreUnavailableReturns503(t *testing.T) {
	counters := captureCounters(t)
	mockCache := new(MockCache)
	store := &failingAsyncJobRegistry{AsyncJobRegistry: asyncjob.NewAsyncJobRegistryForClient(nil, mockCache)}
	s := &Server{cache: mockCache, asyncJobs: store}
	ctx := context.Background()

	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	record := registerTestVideoJob(t, s.asyncJobs, asyncjob.AsyncJobOwnerShared, "wan2.1", "video_gen_abc", pod)
	store.AsyncJobRegistry = storeUnavailableAsyncJobRegistry{}

	routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-1", "")
	routingCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}
	requestPath := PathVideos + "/" + record.PublicJobID
	routingCtx.ReqPath = requestPath

	resp, _ := s.handleVideoJobSubResourceHeaders(ctx, routingCtx, "req-1", requestPath, record.PublicJobID)

	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, resp.GetImmediateResponse().GetStatus().GetCode())
	requireAsyncVideoOutcome(t, counters(), metrics.GatewayAsyncVideoPinTotal, "", "store_unavailable")
}

// storeUnavailableAsyncJobRegistry reports an exhausted transient store failure.
type storeUnavailableAsyncJobRegistry struct{}

func (storeUnavailableAsyncJobRegistry) Register(context.Context, asyncjob.AsyncJobRegistration) (asyncjob.AsyncJobRecord, error) {
	return asyncjob.AsyncJobRecord{}, fmt.Errorf("%w: put", asyncjob.ErrAsyncJobStoreUnavailable)
}

func (storeUnavailableAsyncJobRegistry) Get(context.Context, string, string) (asyncjob.AsyncJobRecord, *v1.Pod, error) {
	return asyncjob.AsyncJobRecord{}, nil, fmt.Errorf("%w: get", asyncjob.ErrAsyncJobStoreUnavailable)
}

func (storeUnavailableAsyncJobRegistry) List(context.Context, string, string, asyncjob.AsyncJobListOptions) (asyncjob.AsyncJobListPage, error) {
	return asyncjob.AsyncJobListPage{}, fmt.Errorf("%w: list", asyncjob.ErrAsyncJobStoreUnavailable)
}

func (storeUnavailableAsyncJobRegistry) Delete(context.Context, string, string) error {
	return fmt.Errorf("%w: delete", asyncjob.ErrAsyncJobStoreUnavailable)
}

// TestHandleRequestHeaders_VideoStatusPoll_Bodyless drives the bodyless pin
// through the real entry point: EndOfStream=true is Envoy's signal that no body
// follows, so HandleRequestBody will never run for this request.
func TestHandleRequestHeaders_VideoStatusPoll_Bodyless(t *testing.T) {
	s, mockCache, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1-vace-1.3b", "video_gen_abc", pod)

	mockCache.On("GetPod", "pod-a", "ns-a").Return(pod, nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "wan2.1-vace-1.3b").Return(int64(1))

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extProcPb.HttpHeaders{
				Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
					{Key: pathKey, RawValue: []byte(PathVideos + "/" + record.PublicJobID)},
					{Key: methodKey, RawValue: []byte(http.MethodGet)},
				}},
				EndOfStream: true,
			},
		},
	}

	rootSpan := trace.SpanFromContext(ctx)
	resp, _, _, routingCtx, term := s.HandleRequestHeaders(ctx, "req-1", rootSpan, req)

	require.NotNil(t, resp.GetRequestHeaders(), "GET with no body must be pinned at the headers phase, not left for a body message that never arrives")
	assert.EqualValues(t, 1, term)
	set := resp.GetRequestHeaders().GetResponse().GetHeaderMutation().GetSetHeaders()
	assertHeaderRawValue(t, set, HeaderRoutingStrategy, videoJobAffinityLabel)
	assertHeaderRawValue(t, set, HeaderTargetPod, "10.0.0.5:8000")
	assertHeaderRawValue(t, set, pathKey, PathVideos+"/video_gen_abc")
	assert.Equal(t, "wan2.1-vace-1.3b", routingCtx.Model)

	mockCache.AssertExpectations(t)
}

// TestHandleRequestHeaders_VideoStatusPoll_WithBody ensures the EndOfStream-gated
// header-phase pin does not fire when a body IS coming: that case belongs to
// HandleRequestBody.
func TestHandleRequestHeaders_VideoStatusPoll_WithBody(t *testing.T) {
	s, mockCache, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1", "video_gen_abc", pod)

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extProcPb.HttpHeaders{
				Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
					{Key: pathKey, RawValue: []byte(PathVideos + "/" + record.PublicJobID)},
					{Key: methodKey, RawValue: []byte(http.MethodDelete)},
				}},
				EndOfStream: false,
			},
		},
	}

	rootSpan := trace.SpanFromContext(ctx)
	resp, _, _, routingCtx, term := s.HandleRequestHeaders(ctx, "req-1", rootSpan, req)

	require.NotNil(t, resp.GetRequestHeaders())
	assert.EqualValues(t, 0, term)
	set := resp.GetRequestHeaders().GetResponse().GetHeaderMutation().GetSetHeaders()
	for _, h := range set {
		assert.NotEqual(t, HeaderRoutingStrategy, h.GetHeader().GetKey(), "pinning must be deferred to the body phase when a body is coming")
		assert.NotEqual(t, HeaderTargetPod, h.GetHeader().GetKey())
		assert.NotEqual(t, pathKey, h.GetHeader().GetKey())
	}
	assert.Equal(t, "", routingCtx.Model)

	mockCache.AssertNotCalled(t, "GetPod", mock.Anything, mock.Anything)
}

func assertHeaderRawValue(t *testing.T, headers []*configPb.HeaderValueOption, key, want string) {
	t.Helper()
	for _, h := range headers {
		if h.GetHeader().GetKey() == key {
			assert.Equal(t, want, string(h.GetHeader().GetRawValue()))
			return
		}
	}
	t.Errorf("header %q not found in %v", key, headers)
}

// TestHandleVideoListHeaders_ReturnsOwnerScopedPublicCatalog replaces the old
// per-model HTTP fan-out: the catalog now comes from the registry, so it is
// scoped to the caller, contains only public ids, and never exposes where the
// job is running.
func TestHandleVideoListHeaders_ReturnsOwnerScopedPublicCatalog(t *testing.T) {
	s, _, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	mine := registerTestVideoJob(t, registry, "scope:user:alice", "wan2.1", "video_gen_mine", readyPod("pod-a", "ns-a", "10.0.0.5"))
	theirs := registerTestVideoJob(t, registry, "scope:user:bob", "wan2.1", "video_gen_theirs", readyPod("pod-b", "ns-a", "10.0.0.6"))

	resp := s.handleVideoListHeaders(ctx, "req-1", "scope:user:alice", asyncjob.AsyncJobListOptions{Limit: asyncjob.DefaultAsyncJobListLimit, Order: "desc"})

	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_OK, resp.GetImmediateResponse().GetStatus().GetCode())

	body := resp.GetImmediateResponse().GetBody()
	assert.Equal(t, "list", gjson.Get(body, "object").String())
	data := gjson.Get(body, "data").Array()
	require.Len(t, data, 1, "the catalog is scoped to its owner")
	assert.Equal(t, mine.PublicJobID, data[0].Get("id").String())
	assert.Equal(t, "wan2.1", data[0].Get("model").String())
	assert.Equal(t, mine.PublicJobID, gjson.Get(body, "first_id").String())
	assert.Equal(t, mine.PublicJobID, gjson.Get(body, "last_id").String())
	assert.False(t, gjson.Get(body, "has_more").Bool())

	assert.NotContains(t, body, "video_gen_mine", "backend job ids must never reach the client")
	assert.NotContains(t, body, theirs.PublicJobID)
	assert.NotContains(t, body, "pod-a", "routing-target details must never reach the client")
	assert.NotContains(t, body, "ns-a")
}

// TestHandleVideoListHeaders_StoreUnavailableReturns503 asserts the catalog
// reports a Redis outage as retryable rather than as an empty list, which a
// client would read as "all my jobs are gone".
func TestHandleVideoListHeaders_StoreUnavailableReturns503(t *testing.T) {
	mockCache := new(MockCache)
	s := &Server{cache: mockCache, asyncJobs: storeUnavailableAsyncJobRegistry{}}

	resp := s.handleVideoListHeaders(context.Background(), "req-1", asyncjob.AsyncJobOwnerShared, asyncjob.AsyncJobListOptions{Limit: asyncjob.DefaultAsyncJobListLimit, Order: "desc"})

	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, resp.GetImmediateResponse().GetStatus().GetCode())
}

// TestHandleRequestHeaders_VideoList_NoModelRequired covers the removal of the
// model query requirement: the registry knows the caller's jobs across models,
// so a bare GET /v1/videos is answered directly.
func TestHandleRequestHeaders_VideoList_NoModelRequired(t *testing.T) {
	s, _, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1", "video_gen_abc", readyPod("pod-a", "ns-a", "10.0.0.5"))

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extProcPb.HttpHeaders{
				Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
					{Key: pathKey, RawValue: []byte(PathVideos)},
					{Key: methodKey, RawValue: []byte(http.MethodGet)},
				}},
				EndOfStream: true,
			},
		},
	}

	resp, _, _, _, _ := s.HandleRequestHeaders(ctx, "req-1", trace.SpanFromContext(ctx), req)

	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_OK, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.Contains(t, resp.GetImmediateResponse().GetBody(), record.PublicJobID)
}

func TestHandleRequestHeaders_VideoListValidationDoesNotExposeInternalError(t *testing.T) {
	s, _, _ := newTestVideoJobServer(t)
	ctx := context.Background()
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extProcPb.HttpHeaders{
				Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
					{Key: pathKey, RawValue: []byte(PathVideos + "?limit=0")},
					{Key: methodKey, RawValue: []byte(http.MethodGet)},
				}},
				EndOfStream: true,
			},
		},
	}

	resp, _, _, _, _ := s.HandleRequestHeaders(ctx, "req-invalid-video-list", trace.SpanFromContext(ctx), req)

	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_BadRequest, resp.GetImmediateResponse().GetStatus().GetCode())
	body := resp.GetImmediateResponse().GetBody()
	assert.Contains(t, body, "list limit must be between 1 and 100")
	assert.NotContains(t, body, asyncjob.ErrAsyncJobInvalidRecord.Error())
}

func TestHandleRequestHeaders_RejectsVideoTrailingSlash(t *testing.T) {
	s, _, _ := newTestVideoJobServer(t)
	ctx := context.Background()
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extProcPb.HttpHeaders{
				Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
					{Key: pathKey, RawValue: []byte(PathVideos + "/")},
					{Key: methodKey, RawValue: []byte(http.MethodPost)},
				}},
			},
		},
	}

	resp, _, _, _, _ := s.HandleRequestHeaders(ctx, "req-video-trailing-slash", trace.SpanFromContext(ctx), req)
	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_NotFound, resp.GetImmediateResponse().GetStatus().GetCode())
}

// TestHandleVideoJobResponseBody_RegistersCreateAndRewritesID is the create
// contract: the backend id is recorded against the pod that produced it and
// replaced in the response by the opaque public id, so the client never learns
// the backend id in the first place.
func TestHandleVideoJobResponseBody_RegistersCreateAndRewritesID(t *testing.T) {
	counters := captureCounters(t)
	s, _, registry := newTestVideoJobServer(t)
	ctx := context.Background()
	requestID := "req-create-1"
	t.Cleanup(func() { requestBuffers.Delete(requestID) })

	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	routerCtx := types.NewRoutingContext(ctx, "", "wan2.1", "", requestID, "alice")
	routerCtx.ReqPath = PathVideos
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodPost}
	routerCtx.SetTargetPod(pod)

	full := `{"id":"video_gen_abc","status":"queued","model":"wan2.1"}`
	mid := len(full) / 2

	resp, complete, handled := s.handleVideoJobResponseBody(ctx, requestID, routerCtx, &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{Body: []byte(full[:mid])},
	})
	require.True(t, handled)
	assert.False(t, complete)
	assert.Empty(t, resp.GetResponseBody().GetResponse().GetBodyMutation().GetBody(), "a partial chunk must be held back, not forwarded with a backend id in it")
	assert.Equal(t, 0, videoJobRecordCount(t, registry, "scope:user:alice"), "nothing is registered until the whole body has arrived")
	assert.Empty(t, asyncVideoMetricLabels(counters(), metrics.GatewayAsyncVideoRegisterTotal))

	resp, complete, handled = s.handleVideoJobResponseBody(ctx, requestID, routerCtx, &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{Body: []byte(full[mid:]), EndOfStream: true},
	})
	require.True(t, handled)
	assert.True(t, complete)

	out := string(resp.GetResponseBody().GetResponse().GetBodyMutation().GetBody())
	assert.NotContains(t, out, "video_gen_abc", "the backend id must not survive into the client's response")
	publicID := gjson.Get(out, "id").String()
	assert.True(t, strings.HasPrefix(publicID, "aibrixjob-"), "public ids are minted by aibrix, not taken from the backend: %q", publicID)
	assert.Equal(t, "queued", gjson.Get(out, "status").String(), "the rest of the create response must pass through unchanged")

	records, err := listTestAsyncJobs(ctx, registry, "scope:user:alice", asyncjob.AsyncJobTypeVideo)
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Equal(t, publicID, records[0].PublicJobID)
	assert.Equal(t, "video_gen_abc", records[0].BackendJobID)
	assert.Equal(t, "pod", records[0].RoutingTarget.Kind)
	assert.Equal(t, "pod-a", records[0].RoutingTarget.Pod.Name)
	assert.Equal(t, "ns-a", records[0].RoutingTarget.Pod.Namespace)
	assert.EqualValues(t, pod.UID, records[0].RoutingTarget.Pod.UID)
	assert.False(t, HasRequestBuffers(requestID), "the buffer must be released once the body is complete")
	requireAsyncVideoOutcome(t, counters(), metrics.GatewayAsyncVideoRegisterTotal, "wan2.1", "success")
}

// TestHandleVideoJobResponseBody_AppliesBackendExpiry checks the backend's own
// expires_at wins over the default TTL, so aibrix never advertises a job for
// longer than the pod will keep it.
func TestHandleVideoJobResponseBody_AppliesBackendExpiry(t *testing.T) {
	s, _, registry := newTestVideoJobServer(t)
	ctx := context.Background()
	requestID := "req-create-expiry"
	t.Cleanup(func() { requestBuffers.Delete(requestID) })

	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	routerCtx := types.NewRoutingContext(ctx, "", "wan2.1", "", requestID, "")
	routerCtx.ReqPath = PathVideos
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodPost}
	routerCtx.SetTargetPod(pod)

	expires := time.Now().Add(2 * time.Hour).Unix()
	body := fmt.Sprintf(`{"id":"video_gen_abc","expires_at":%d}`, expires)

	_, _, handled := s.handleVideoJobResponseBody(ctx, requestID, routerCtx, &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: true},
	})
	require.True(t, handled)

	records, err := listTestAsyncJobs(ctx, registry, asyncjob.AsyncJobOwnerShared, asyncjob.AsyncJobTypeVideo)
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Equal(t, expires, records[0].ExpiresAt.Unix())
}

// TestHandleVideoJobResponseBody_RejectsElapsedBackendExpiry makes the
// create-response bridge preserve a supplied expiry even when it is invalid.
// Zero is an explicit Unix epoch, not the registry's absent-expiry sentinel.
func TestHandleVideoJobResponseBody_RejectsElapsedBackendExpiry(t *testing.T) {
	for _, expires := range []int64{0, time.Now().Add(-time.Hour).Unix()} {
		t.Run(fmt.Sprintf("expires_at_%d", expires), func(t *testing.T) {
			s, _, registry := newTestVideoJobServer(t)
			var deletePaths []string
			s.videoCompensatingDeleteClient = &http.Client{
				Transport: videoCompensatingRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodDelete {
						deletePaths = append(deletePaths, req.URL.Path)
					}
					return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
				}),
			}
			ctx := context.Background()
			requestID := fmt.Sprintf("req-create-expired-%d", expires)
			t.Cleanup(func() { requestBuffers.Delete(requestID) })

			routerCtx := types.NewRoutingContext(ctx, "", "wan2.1", "", requestID, "")
			routerCtx.ReqPath = PathVideos
			routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodPost}
			routerCtx.SetTargetPod(readyPod("pod-a", "ns-a", "10.0.0.5"))

			body := fmt.Sprintf(`{"id":"video_gen_abc","expires_at":%d}`, expires)
			resp, complete, handled := s.handleVideoJobResponseBody(ctx, requestID, routerCtx, &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: true},
			})

			require.True(t, handled)
			assert.True(t, complete)
			require.NotNil(t, resp.GetImmediateResponse())
			assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, resp.GetImmediateResponse().GetStatus().GetCode())
			assert.NotContains(t, resp.GetImmediateResponse().GetBody(), "video_gen_abc")
			assert.Empty(t, videoJobRecordCount(t, registry, asyncjob.AsyncJobOwnerShared), "an elapsed backend expiry must not fall back to the default TTL")
			assert.Equal(t, []string{PathVideos + "/video_gen_abc"}, deletePaths)
		})
	}
}

// TestHandleVideoJobResponseBody_ForwardsBodyWithoutIDUntouched keeps error and
// non-JSON create responses intact: there is nothing to register and nothing to
// rewrite, and corrupting them would hide the backend's own error from the client.
func TestHandleVideoJobResponseBody_ForwardsBodyWithoutIDUntouched(t *testing.T) {
	counters := captureCounters(t)
	s, _, registry := newTestVideoJobServer(t)
	ctx := context.Background()
	requestID := "req-create-err"
	t.Cleanup(func() { requestBuffers.Delete(requestID) })

	routerCtx := types.NewRoutingContext(ctx, "", "wan2.1", "", requestID, "")
	routerCtx.ReqPath = PathVideos
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodPost}
	routerCtx.SetTargetPod(readyPod("pod-a", "ns-a", "10.0.0.5"))

	body := `{"error":{"message":"prompt too long","type":"invalid_request_error"}}`
	resp, complete, handled := s.handleVideoJobResponseBody(ctx, requestID, routerCtx, &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: true},
	})

	require.True(t, handled)
	assert.True(t, complete)
	assert.Nil(t, resp.GetImmediateResponse())
	assert.Equal(t, body, string(resp.GetResponseBody().GetResponse().GetBodyMutation().GetBody()))
	assert.Equal(t, 0, videoJobRecordCount(t, registry, asyncjob.AsyncJobOwnerShared))
	assert.Empty(t, asyncVideoMetricLabels(counters(), metrics.GatewayAsyncVideoRegisterTotal))
}

func TestRewriteVideoJobErrorBody_CreateFailureWithoutPublicIDIsUnchanged(t *testing.T) {
	routerCtx := types.NewRoutingContext(context.Background(), "", "wan2.1", "", "req-create-error", "")
	routerCtx.ReqPath = PathVideos
	// Even if a future caller records the backend ID early, the create path has
	// no public ID that can safely replace it.
	routerCtx.AsyncJobBackendID = "video_gen_abc"
	body := []byte(`{"error":{"message":"Video video_gen_abc failed"}}`)

	assert.Equal(t, body, rewriteVideoJobErrorBody(routerCtx, body))
}

func TestRewriteVideoJobErrorBody_RewritesOnlyKnownJSONFields(t *testing.T) {
	routerCtx := types.NewRoutingContext(context.Background(), "", "wan2.1", "", "req-status-error", "")
	routerCtx.ReqPath = PathVideos + "/aibrixjob-public"
	routerCtx.AsyncJobBackendID = "video_gen_abc"
	body := []byte(`{
		"id":"video_gen_abc",
		"error":{
			"message":"Video video_gen_abc was not found",
			"param":"video_gen_abc",
			"details":{"id":"video_gen_abc"}
		},
		"trace_id":"trace-video_gen_abc",
		"extension":"video_gen_abc"
	}`)

	rewritten := rewriteVideoJobErrorBody(routerCtx, body)
	assert.Equal(t, "aibrixjob-public", gjson.GetBytes(rewritten, "id").String())
	assert.Equal(t, "Video aibrixjob-public was not found", gjson.GetBytes(rewritten, "error.message").String())
	assert.Equal(t, "aibrixjob-public", gjson.GetBytes(rewritten, "error.param").String())
	assert.Equal(t, "video_gen_abc", gjson.GetBytes(rewritten, "error.details.id").String())
	assert.Equal(t, "trace-video_gen_abc", gjson.GetBytes(rewritten, "trace_id").String())
	assert.Equal(t, "video_gen_abc", gjson.GetBytes(rewritten, "extension").String())

	plainText := []byte("Video video_gen_abc was not found")
	assert.Equal(t, plainText, rewriteVideoJobErrorBody(routerCtx, plainText))
}

// TestHandleVideoJobResponseBody_RegistrationFailureReturns503 covers the rule
// that there is no create success without a durable record: if the registry
// write cannot complete, the client gets a retryable 503 and -- crucially --
// not the backend id it would otherwise have to keep polling with.
func TestHandleVideoJobResponseBody_RegistrationFailureReturns503(t *testing.T) {
	counters := captureCounters(t)
	mockCache := new(MockCache)
	store := &failingAsyncJobRegistry{
		AsyncJobRegistry: asyncjob.NewAsyncJobRegistryForClient(nil, mockCache),
		putErr:           fmt.Errorf("%w: register", asyncjob.ErrAsyncJobStoreUnavailable),
	}
	var deleteMethods, deletePaths []string
	s := &Server{
		cache:     mockCache,
		asyncJobs: store,
		videoCompensatingDeleteClient: &http.Client{
			Transport: videoCompensatingRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				deleteMethods = append(deleteMethods, req.Method)
				deletePaths = append(deletePaths, req.URL.Path)
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
			}),
		},
	}
	ctx := context.Background()
	requestID := "req-create-fail"
	t.Cleanup(func() { requestBuffers.Delete(requestID) })

	routerCtx := types.NewRoutingContext(ctx, "", "wan2.1", "", requestID, "")
	routerCtx.ReqPath = PathVideos
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodPost}
	routerCtx.SetTargetPod(readyPod("pod-a", "ns-a", "10.0.0.5"))

	resp, complete, handled := s.handleVideoJobResponseBody(ctx, requestID, routerCtx, &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{Body: []byte(`{"id":"video_gen_abc","status":"queued"}`), EndOfStream: true},
	})

	require.True(t, handled)
	assert.True(t, complete)
	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.NotContains(t, resp.GetImmediateResponse().GetBody(), "video_gen_abc", "a failed registration must not leak the backend id the client could not otherwise use")
	assert.False(t, HasRequestBuffers(requestID))
	assert.Equal(t, []string{http.MethodDelete}, deleteMethods)
	assert.Equal(t, []string{PathVideos + "/video_gen_abc"}, deletePaths)
	requireAsyncVideoOutcome(t, counters(), metrics.GatewayAsyncVideoRegisterTotal, "wan2.1", "registry_error")
	requireAsyncVideoOutcome(t, counters(), metrics.GatewayAsyncVideoCompensatingDeleteTotal, "wan2.1", videoCompensatingDeleteResultSuccess)
}

func TestProcess_AsyncVideoHTTPMetrics(t *testing.T) {
	const model = "wan2.1"
	const job = "{id}"
	const metricName = metrics.GatewayAsyncVideoHTTPTimeBucketTotal
	tests := []struct {
		name, method, path, upstreamStatus string
		responseChunks                     []string
	}{
		{"create", http.MethodPost, PathVideos, "200", []string{`{"id":"new-job","status":"queued"}`}},
		{"list", http.MethodGet, PathVideos + "?limit=1", "", nil},
		{"status", http.MethodGet, PathVideos + "/" + job + "?variant=1", "200", []string{`{"id":"backend-job","status":"completed"}`}},
		{"content", http.MethodGet, PathVideos + "/" + job + "/content?variant=mp4", "200", []string{"chunk1", "chunk2"}},
		{"delete", http.MethodDelete, PathVideos + "/" + job, "204", nil},
		{"sync", http.MethodPost, PathVideosSync, "200", []string{"video"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			counters := captureCounters(t)
			pod := readyPod("pod-a", "ns-a", "10.0.0.5")
			s := &Server{cache: cache.NewWithPodsForTest([]*v1.Pod{pod}, model)}
			path := tt.path
			if strings.Contains(path, job) {
				record := registerTestVideoJob(t, s.asyncJobRegistry(), asyncjob.AsyncJobOwnerShared, model, "backend-job", pod)
				path = strings.Replace(path, job, record.PublicJobID, 1)
			}
			headers := &extProcPb.HttpHeaders{EndOfStream: tt.method != http.MethodPost, Headers: &configPb.HeaderMap{
				Headers: []*configPb.HeaderValue{
					{Key: pathKey, RawValue: []byte(path)},
					{Key: methodKey, RawValue: []byte(tt.method)},
				},
			}}
			request := &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_RequestHeaders{RequestHeaders: headers}}
			srv := &mockProcessServer{ctx: context.Background()}
			srv.On("Recv").Return(request, nil).Once()
			if !headers.EndOfStream {
				body, contentType := buildMultipartForm(t, map[string]string{"model": model})
				headers.Headers.Headers = append(headers.Headers.Headers,
					&configPb.HeaderValue{Key: contentTypeKey, RawValue: []byte(contentType)},
					&configPb.HeaderValue{Key: HeaderRoutingStrategy, RawValue: []byte("random")},
				)
				srv.On("Recv").Return(&extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_RequestBody{
					RequestBody: &extProcPb.HttpBody{Body: body, EndOfStream: true},
				}}, nil).Once()
			}
			if tt.upstreamStatus != "" {
				srv.On("Recv").Return(headersOnlyResponseHeaders(tt.upstreamStatus, len(tt.responseChunks) == 0), nil).Once()
				for i, body := range tt.responseChunks {
					chunk := responseBodyChunk(body)
					chunk.GetResponseBody().EndOfStream = i == len(tt.responseChunks)-1
					srv.On("Recv").Return(chunk, nil).Once()
				}
			} else {
				srv.On("Recv").Return((*extProcPb.ProcessingRequest)(nil), status.Error(codes.Canceled, "Envoy closed after gateway reply")).Once()
			}
			srv.On("Send", mock.Anything).Return(nil).Run(func(args mock.Arguments) {
				assert.Empty(t, asyncVideoMetricLabels(counters(), metricName), "wait for the final Send to succeed")
				reply := args.Get(0).(*extProcPb.ProcessingResponse).GetImmediateResponse()
				if tt.name == "list" {
					require.NotNil(t, reply)
					assert.Equal(t, envoyTypePb.StatusCode_OK, reply.GetStatus().GetCode())
				} else {
					assert.Nil(t, reply)
				}
			})

			err := s.Process(srv)
			if tt.name == "list" {
				require.Equal(t, codes.Canceled, status.Code(err))
			} else {
				require.NoError(t, err)
			}
			srv.AssertExpectations(t)
			got := asyncVideoMetricLabels(counters(), metricName)
			if tt.name == "sync" {
				assert.Empty(t, got)
				return
			}
			require.Len(t, got, 1)
			assert.Equal(t, tt.name, got[0]["operation"])
			assert.NotEmpty(t, got[0]["bucket"])
			if tt.name == "list" {
				assert.Empty(t, got[0]["model"], "the catalog has no model")
			}
		})
	}
}

// TestHandleVideoJobResponseBody_StatusRewritesIDBackToPublic closes the loop:
// the status body the backend produced names its own id, which has to become the
// public id again before the client sees it.
func TestHandleVideoJobResponseBody_StatusRewritesIDBackToPublic(t *testing.T) {
	s, _, registry := newTestVideoJobServer(t)
	ctx := context.Background()
	requestID := "req-status-1"
	t.Cleanup(func() { requestBuffers.Delete(requestID) })

	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1", "video_gen_abc", readyPod("pod-a", "ns-a", "10.0.0.5"))

	routerCtx := types.NewRoutingContext(ctx, "", "wan2.1", "", requestID, "")
	routerCtx.ReqPath = PathVideos + "/" + record.PublicJobID
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}

	resp, complete, handled := s.handleVideoJobResponseBody(ctx, requestID, routerCtx, &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{Body: []byte(`{"id":"video_gen_abc","status":"completed","progress":100}`), EndOfStream: true},
	})

	require.True(t, handled)
	assert.True(t, complete)
	out := string(resp.GetResponseBody().GetResponse().GetBodyMutation().GetBody())
	assert.Equal(t, record.PublicJobID, gjson.Get(out, "id").String())
	assert.NotContains(t, out, "video_gen_abc")
	assert.Equal(t, "completed", gjson.Get(out, "status").String())
	assert.EqualValues(t, 100, gjson.Get(out, "progress").Int())
}

func TestUnsupportedVideoTrailingSlash(t *testing.T) {
	for _, path := range []string{
		PathVideos + "/",
		PathVideos + "/aibrixjob-public/",
		PathVideos + "/aibrixjob-public/content/",
	} {
		assert.True(t, isUnsupportedVideoTrailingSlash(path), path)
	}
	assert.False(t, isUnsupportedVideoTrailingSlash(PathVideos))
	assert.False(t, isUnsupportedVideoTrailingSlash(PathVideos+"/aibrixjob-public/content"))
}

// TestHandleVideoJobResponseBody_ContentIsNotBuffered guarantees a video
// download is never held in gateway memory or rewritten: it keeps streaming
// through Envoy exactly as it arrived.
func TestHandleVideoJobResponseBody_ContentIsNotBuffered(t *testing.T) {
	s, _, _ := newTestVideoJobServer(t)
	ctx := context.Background()
	requestID := "req-content-1"

	routerCtx := types.NewRoutingContext(ctx, "", "wan2.1", "", requestID, "")
	routerCtx.ReqPath = PathVideos + "/aibrixjob-abc/content"
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}

	resp, complete, handled := s.handleVideoJobResponseBody(ctx, requestID, routerCtx, &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{Body: []byte{0x00, 0x01, 0x02}},
	})

	assert.False(t, handled, "binary content must not enter the buffer-and-mutate path")
	assert.Nil(t, resp)
	assert.False(t, complete)
	assert.False(t, HasRequestBuffers(requestID))
}

// TestMaybeDeleteVideoJobAfterDelete_DeletesOnBackendSuccessAndNotFound checks
// registry cleanup follows the backend: 2xx means it is gone, 404 means it was
// already gone, and both make the record garbage.
func TestMaybeDeleteVideoJobAfterDelete_DeletesOnBackendSuccessAndNotFound(t *testing.T) {
	for _, statusCode := range []int{http.StatusOK, http.StatusNoContent, http.StatusNotFound} {
		t.Run(fmt.Sprintf("status_%d", statusCode), func(t *testing.T) {
			s, _, registry := newTestVideoJobServer(t)
			ctx := context.Background()

			record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1", "video_gen_abc", readyPod("pod-a", "ns-a", "10.0.0.5"))

			routerCtx := types.NewRoutingContext(ctx, "", "wan2.1", "", "req-1", "")
			routerCtx.ReqPath = PathVideos + "/" + record.PublicJobID
			routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodDelete}

			resp := s.maybeDeleteVideoJobAfterDelete(ctx, routerCtx, statusCode)

			assert.Nil(t, resp)
			assert.Equal(t, 0, videoJobRecordCount(t, registry, asyncjob.AsyncJobOwnerShared))
		})
	}
}

// TestMaybeDeleteVideoJobAfterDelete_KeepsRecordOnBackendFailure leaves the
// record in place when the backend could not delete: the job may still exist on
// that pod, and the client needs the same sticky route to try again.
func TestMaybeDeleteVideoJobAfterDelete_KeepsRecordOnBackendFailure(t *testing.T) {
	s, _, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1", "video_gen_abc", readyPod("pod-a", "ns-a", "10.0.0.5"))

	routerCtx := types.NewRoutingContext(ctx, "", "wan2.1", "", "req-1", "")
	routerCtx.ReqPath = PathVideos + "/" + record.PublicJobID
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodDelete}

	resp := s.maybeDeleteVideoJobAfterDelete(ctx, routerCtx, http.StatusInternalServerError)

	assert.Nil(t, resp)
	assert.Equal(t, 1, videoJobRecordCount(t, registry, asyncjob.AsyncJobOwnerShared))
}

// TestMaybeDeleteVideoJobAfterDelete_IgnoresNonDeleteMethods makes sure a status
// poll that happens to return 404 cannot delete a live record.
func TestMaybeDeleteVideoJobAfterDelete_IgnoresNonDeleteMethods(t *testing.T) {
	s, _, registry := newTestVideoJobServer(t)
	ctx := context.Background()

	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1", "video_gen_abc", readyPod("pod-a", "ns-a", "10.0.0.5"))

	routerCtx := types.NewRoutingContext(ctx, "", "wan2.1", "", "req-1", "")
	routerCtx.ReqPath = PathVideos + "/" + record.PublicJobID
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}

	assert.Nil(t, s.maybeDeleteVideoJobAfterDelete(ctx, routerCtx, http.StatusNotFound))
	assert.Equal(t, 1, videoJobRecordCount(t, registry, asyncjob.AsyncJobOwnerShared))
}

// TestMaybeDeleteVideoJobAfterDelete_Returns503WhenCleanupFails covers the one
// case where the gateway overrides a successful backend delete: the record
// outlived its job, so the client is told to retry and finish the cleanup rather
// than being handed a 200 over a stale entry.
func TestMaybeDeleteVideoJobAfterDelete_Returns503WhenCleanupFails(t *testing.T) {
	mockCache := new(MockCache)
	store := &failingAsyncJobRegistry{AsyncJobRegistry: asyncjob.NewAsyncJobRegistryForClient(nil, mockCache)}
	s := &Server{cache: mockCache, asyncJobs: store}
	ctx := context.Background()

	record := registerTestVideoJob(t, s.asyncJobs, asyncjob.AsyncJobOwnerShared, "wan2.1", "video_gen_abc", readyPod("pod-a", "ns-a", "10.0.0.5"))
	store.deleteErr = fmt.Errorf("%w: delete", asyncjob.ErrAsyncJobStoreUnavailable)

	routerCtx := types.NewRoutingContext(ctx, "", "wan2.1", "", "req-1", "")
	routerCtx.ReqPath = PathVideos + "/" + record.PublicJobID
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodDelete}

	resp := s.maybeDeleteVideoJobAfterDelete(ctx, routerCtx, http.StatusNoContent)

	require.NotNil(t, resp)
	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, resp.GetImmediateResponse().GetStatus().GetCode())
}

func TestIsMultipartFormPath(t *testing.T) {
	assert.True(t, isMultipartFormPath(PathVideos))
	assert.True(t, isMultipartFormPath(PathVideos+"?foo=bar"))
	assert.True(t, isMultipartFormPath(PathVideosSync))
	assert.True(t, isMultipartFormPath(PathAudioTranscriptions))
	assert.True(t, isMultipartFormPath(PathImagesEdits))
	assert.True(t, isMultipartFormPath(PathImagesEdits+"?foo=bar"))
	assert.False(t, isMultipartFormPath(PathImagesGenerations), "image generations take a JSON body")
	assert.False(t, isMultipartFormPath(PathVideos+"/video-1"))
	assert.False(t, isMultipartFormPath(PathChatCompletions))
}

func newTestVideoJobServerWithRPS(t *testing.T, modelRL ratelimiter.RateLimiter) (*Server, *MockCache, asyncjob.AsyncJobRegistry) {
	t.Helper()
	cache.InitForTest()
	routing.Init()
	mockCache := &MockCache{Cache: cache.NewForTest()}
	registry := asyncjob.NewAsyncJobRegistryForClient(nil, mockCache)
	return &Server{cache: mockCache, asyncJobs: registry, modelRateLimiter: modelRL}, mockCache, registry
}

func readyPodWithConfig(name, namespace, ip, configJSON string) *v1.Pod {
	pod := readyPod(name, namespace, ip)
	pod.Annotations = map[string]string{constants.ModelAnnoConfig: configJSON}
	return pod
}

func assertHasHeaderKey(t *testing.T, headers []*configPb.HeaderValueOption, key string, wantPresent bool) {
	t.Helper()
	found := false
	for _, h := range headers {
		if h != nil && h.GetHeader() != nil && strings.EqualFold(h.GetHeader().GetKey(), key) {
			found = true
			break
		}
	}
	assert.Equal(t, wantPresent, found, "header %q presence mismatch", key)
}

// TestPinAsyncVideoJob_ExemptsModelRPS verifies that all async video follow-up
// paths (bodyless GET status, GET /content, DELETE, and bodyful DELETE) skip
// model-level RPS limiting while still resolving the model config profile.
func TestPinAsyncVideoJob_ExemptsModelRPS(t *testing.T) {
	const model = "wan2.1-vace-1.3b"
	const configJSON = `{"defaultProfile":"default","profiles":{"default":{"requestsPerSecond":1}}}`

	tests := []struct {
		name     string
		method   string
		suffix   string
		body     []byte
		wantPath string
	}{
		{
			name:     "bodyless GET status",
			method:   http.MethodGet,
			suffix:   "",
			wantPath: PathVideos + "/video_gen_abc",
		},
		{
			name:     "bodyless GET content",
			method:   http.MethodGet,
			suffix:   "/content",
			wantPath: PathVideos + "/video_gen_abc/content",
		},
		{
			name:     "bodyless DELETE",
			method:   http.MethodDelete,
			suffix:   "",
			wantPath: PathVideos + "/video_gen_abc",
		},
		{
			name:     "bodyful DELETE",
			method:   http.MethodDelete,
			suffix:   "",
			body:     []byte(`{"reason":"cleanup"}`),
			wantPath: PathVideos + "/video_gen_abc",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rl := &mockRateLimiter{}
			s, mockCache, registry := newTestVideoJobServerWithRPS(t, rl)
			ctx := context.Background()

			pod := readyPodWithConfig("pod-a", "ns-a", "10.0.0.5", configJSON)
			record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, model, "video_gen_abc", pod)

			mockCache.On("GetPod", "pod-a", "ns-a").Return(pod, nil)
			mockCache.On("AddRequestCount", mock.Anything, "req-1", model).Return(int64(1))

			requestPath := PathVideos + "/" + record.PublicJobID + tt.suffix
			if tt.body == nil {
				req := &extProcPb.ProcessingRequest{
					Request: &extProcPb.ProcessingRequest_RequestHeaders{
						RequestHeaders: &extProcPb.HttpHeaders{
							Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
								{Key: pathKey, RawValue: []byte(requestPath)},
								{Key: methodKey, RawValue: []byte(tt.method)},
							}},
							EndOfStream: true,
						},
					},
				}
				resp, _, _, routingCtx, term := s.HandleRequestHeaders(ctx, "req-1", trace.SpanFromContext(ctx), req)
				require.NotNil(t, resp)
				require.NotNil(t, resp.GetRequestHeaders())
				assert.Nil(t, resp.GetImmediateResponse())
				assert.EqualValues(t, 1, term)
				set := resp.GetRequestHeaders().GetResponse().GetHeaderMutation().GetSetHeaders()
				assertHeaderRawValue(t, set, HeaderTargetPod, "10.0.0.5:8000")
				assertHeaderRawValue(t, set, pathKey, tt.wantPath)
				require.NotNil(t, routingCtx.ConfigProfile)
				assert.Equal(t, int64(1), routingCtx.ConfigProfile.RequestsPerSecond)
			} else {
				routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-1", "")
				routingCtx.ReqPath = requestPath
				routingCtx.ReqHeaders = map[string]string{methodKey: tt.method}
				req := &extProcPb.ProcessingRequest{
					Request: &extProcPb.ProcessingRequest_RequestBody{
						RequestBody: &extProcPb.HttpBody{Body: tt.body},
					},
				}
				resp, gotModel, _, term := s.HandleRequestBody(ctx, routingCtx, "req-1", req, utils.User{})
				require.NotNil(t, resp)
				require.NotNil(t, resp.GetRequestBody())
				assert.Nil(t, resp.GetImmediateResponse())
				assert.Equal(t, model, gotModel)
				assert.EqualValues(t, 1, term)
				set := resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders()
				assertHeaderRawValue(t, set, HeaderTargetPod, "10.0.0.5:8000")
				assertHeaderRawValue(t, set, pathKey, tt.wantPath)
				require.NotNil(t, routingCtx.ConfigProfile)
				assert.Equal(t, int64(1), routingCtx.ConfigProfile.RequestsPerSecond)
			}

			rl.AssertNotCalled(t, "Incr", mock.Anything, mock.Anything, mock.Anything)
			mockCache.AssertExpectations(t)
		})
	}
}

// TestVideoFollowUps_UnaffectedWhenModelRPSExhausted exercises the real Redis
// rate limiter end to end: the three exempt follow-ups neither get 429'd when
// the model RPS budget is exhausted nor spend budget needed by subsequent
// creates, while non-exempt sub-resources (such as POST /v1/videos/{id}/remix),
// POST /v1/videos, and POST /v1/videos/sync remain subject to model RPS.
func TestVideoFollowUps_UnaffectedWhenModelRPSExhausted(t *testing.T) {
	const model = "wan2.1-vace-1.3b"
	const configJSON = `{"defaultProfile":"default","profiles":{"default":{"requestsPerSecond":1}}}`

	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	rl := ratelimiter.NewRedisAccountRateLimiter("aibrix_video_rps_test", client, time.Second)
	s, mockCache, registry := newTestVideoJobServerWithRPS(t, rl)
	ctx := context.Background()

	pod := readyPodWithConfig("pod-a", "ns-a", "10.0.0.5", configJSON)
	mockCache.On("HasModel", model).Return(true)
	mockCache.On("ListPodsByModel", model).Return(&utils.PodArray{Pods: []*v1.Pod{pod}}, nil)
	mockCache.On("GetPod", "pod-a", "ns-a").Return(pod, nil)
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, model).Return(int64(1))

	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, model, "video_gen_abc", pod)

	sendVideoCreate := func(reqID, path string, extraHeaders map[string]string) *extProcPb.ProcessingResponse {
		body, contentType := buildMultipartForm(t, map[string]string{"model": model, "prompt": "a cat"})
		req := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestBody{
				RequestBody: &extProcPb.HttpBody{Body: body},
			},
		}
		routingCtx := types.NewRoutingContext(ctx, "", "", "", reqID, "")
		routingCtx.ReqPath = path
		routingCtx.ReqHeaders = map[string]string{
			methodKey:      http.MethodPost,
			contentTypeKey: contentType,
		}
		for k, v := range extraHeaders {
			routingCtx.ReqHeaders[k] = v
		}
		resp, _, _, _ := s.HandleRequestBody(ctx, routingCtx, reqID, req, utils.User{})
		return resp
	}

	sendFollowUp := func(reqID, method, path string) *extProcPb.ProcessingResponse {
		req := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
						{Key: pathKey, RawValue: []byte(path)},
						{Key: methodKey, RawValue: []byte(method)},
					}},
					EndOfStream: true,
				},
			},
		}
		resp, _, _, _, _ := s.HandleRequestHeaders(ctx, reqID, trace.SpanFromContext(ctx), req)
		return resp
	}

	// 1. Exhaust the 1 RPS budget with a create request; a second create in the
	//    same window is rejected with 429.
	create1 := sendVideoCreate("req-create-1", PathVideos, nil)
	require.NotNil(t, create1)
	require.NotNil(t, create1.GetRequestBody())
	assert.Nil(t, create1.GetImmediateResponse())

	create2 := sendVideoCreate("req-create-2", PathVideos, nil)
	require.NotNil(t, create2)
	require.NotNil(t, create2.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, create2.GetImmediateResponse().GetStatus().GetCode())
	assertHasHeaderKey(t, create2.GetImmediateResponse().GetHeaders().GetSetHeaders(), HeaderErrorModelRPSExceeded, true)

	// 2. Within the exhausted window, status polls, /content download, and DELETE
	//    must still pin successfully without returning 429, while a non-exempt
	//    sub-resource (POST /v1/videos/{id}/remix) still gets 429.
	for i := 0; i < 3; i++ {
		pollResp := sendFollowUp(fmt.Sprintf("req-poll-%d", i), http.MethodGet, PathVideos+"/"+record.PublicJobID)
		require.NotNil(t, pollResp)
		require.NotNil(t, pollResp.GetRequestHeaders(), "status poll #%d must succeed even when model RPS is exhausted", i)
		assert.Nil(t, pollResp.GetImmediateResponse())
	}
	contentResp := sendFollowUp("req-content", http.MethodGet, PathVideos+"/"+record.PublicJobID+"/content")
	require.NotNil(t, contentResp)
	require.NotNil(t, contentResp.GetRequestHeaders())
	assert.Nil(t, contentResp.GetImmediateResponse())

	deleteResp := sendFollowUp("req-delete", http.MethodDelete, PathVideos+"/"+record.PublicJobID)
	require.NotNil(t, deleteResp)
	require.NotNil(t, deleteResp.GetRequestHeaders())
	assert.Nil(t, deleteResp.GetImmediateResponse())

	remixRoutingCtx := types.NewRoutingContext(ctx, "", "", "", "req-remix-429", "")
	remixRoutingCtx.ReqPath = PathVideos + "/" + record.PublicJobID + "/remix"
	remixRoutingCtx.ReqHeaders = map[string]string{methodKey: http.MethodPost}
	remixReq := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: []byte(`{"prompt":"remix"}`)},
		},
	}
	remixResp, _, _, _ := s.HandleRequestBody(ctx, remixRoutingCtx, "req-remix-429", remixReq, utils.User{})
	require.NotNil(t, remixResp)
	require.NotNil(t, remixResp.GetImmediateResponse(), "non-exempt POST /v1/videos/{id}/remix must still be rate-limited when model RPS is exhausted")
	assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, remixResp.GetImmediateResponse().GetStatus().GetCode())
	assertHasHeaderKey(t, remixResp.GetImmediateResponse().GetHeaders().GetSetHeaders(), HeaderErrorModelRPSExceeded, true)

	// 3. Advance into a fresh RPS window: repeated follow-ups first must NOT
	//    consume the model's RPS budget, so a subsequent create succeeds, while
	//    POST /v1/videos/sync in the same window still hits the 1 RPS limit.
	mr.FastForward(1100 * time.Millisecond)
	for i := 0; i < 5; i++ {
		pollResp := sendFollowUp(fmt.Sprintf("req-fresh-poll-%d", i), http.MethodGet, PathVideos+"/"+record.PublicJobID)
		require.NotNil(t, pollResp)
		require.NotNil(t, pollResp.GetRequestHeaders())
		assert.Nil(t, pollResp.GetImmediateResponse())
	}

	create3 := sendVideoCreate("req-create-3", PathVideos, nil)
	require.NotNil(t, create3)
	require.NotNil(t, create3.GetRequestBody(), "follow-ups must not spend model RPS budget needed by a new create")
	assert.Nil(t, create3.GetImmediateResponse())

	syncResp := sendVideoCreate("req-sync-429", PathVideosSync, map[string]string{
		HeaderRoutingStrategy: string(routing.RouterRandom),
	})
	require.NotNil(t, syncResp)
	require.NotNil(t, syncResp.GetImmediateResponse(), "POST /v1/videos/sync must still enforce model RPS")
	assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, syncResp.GetImmediateResponse().GetStatus().GetCode())
}

// TestPinAsyncVideoJob_PreservesAuthoritativeRoutingPolicy ensures retaining
// config-profile resolution on follow-ups keeps AuthoritativeRoutingPolicy
// active so HandleResponseHeaders still suppresses routing diagnostic headers.
func TestPinAsyncVideoJob_PreservesAuthoritativeRoutingPolicy(t *testing.T) {
	const model = "wan2.1-vace-1.3b"
	const configJSON = `{"authoritativeRoutingPolicy":true,"defaultProfile":"default","profiles":{"default":{"requestsPerSecond":1}}}`

	rl := &mockRateLimiter{}
	s, mockCache, registry := newTestVideoJobServerWithRPS(t, rl)
	ctx := context.Background()

	pod := readyPodWithConfig("pod-a", "ns-a", "10.0.0.5", configJSON)
	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, model, "video_gen_abc", pod)

	mockCache.On("GetPod", "pod-a", "ns-a").Return(pod, nil)
	mockCache.On("AddRequestCount", mock.Anything, "req-auth", model).Return(int64(1))

	routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-auth", "")
	routingCtx.ReqPath = PathVideos + "/" + record.PublicJobID
	routingCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}

	pinResp, term := s.handleVideoJobSubResourceHeaders(ctx, routingCtx, "req-auth", routingCtx.ReqPath, record.PublicJobID)
	require.NotNil(t, pinResp)
	require.NotNil(t, pinResp.GetRequestHeaders())
	assert.EqualValues(t, 1, term)
	require.NotNil(t, routingCtx.ConfigProfile)
	assert.True(t, routingCtx.ConfigProfile.AuthoritativeRoutingPolicy)
	rl.AssertNotCalled(t, "Incr", mock.Anything, mock.Anything, mock.Anything)

	rspReq := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseHeaders{
			ResponseHeaders: &extProcPb.HttpHeaders{
				Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
					{Key: ":status", RawValue: []byte("200")},
				}},
			},
		},
	}
	rspResp, isErr, _ := s.HandleResponseHeaders(ctx, routingCtx, "req-auth", model, rspReq)
	assert.False(t, isErr)
	require.NotNil(t, rspResp)
	require.NotNil(t, rspResp.GetResponseHeaders())
	set := rspResp.GetResponseHeaders().GetResponse().GetHeaderMutation().GetSetHeaders()
	assertHasHeaderKey(t, set, HeaderRoutingStrategy, false)
	assertHasHeaderKey(t, set, HeaderTargetPod, false)
	assertHasHeaderKey(t, set, HeaderTargetPodIP, false)
	mockCache.AssertExpectations(t)
}

func TestIsVideoFollowUpExemptFromModelRPS(t *testing.T) {
	tests := []struct {
		name   string
		method string
		path   string
		want   bool
	}{
		{name: "GET status", method: http.MethodGet, path: PathVideos + "/aibrixjob-123", want: true},
		{name: "GET status with query", method: http.MethodGet, path: PathVideos + "/aibrixjob-123?variant=mp4", want: true},
		{name: "GET content", method: http.MethodGet, path: PathVideos + "/aibrixjob-123/content", want: true},
		{name: "GET content with query", method: http.MethodGet, path: PathVideos + "/aibrixjob-123/content?variant=mp4", want: true},
		{name: "DELETE job", method: http.MethodDelete, path: PathVideos + "/aibrixjob-123", want: true},
		{name: "DELETE job with query", method: http.MethodDelete, path: PathVideos + "/aibrixjob-123?force=true", want: true},
		{name: "POST remix", method: http.MethodPost, path: PathVideos + "/aibrixjob-123/remix", want: false},
		{name: "POST remix with query", method: http.MethodPost, path: PathVideos + "/aibrixjob-123/remix?x=1", want: false},
		{name: "POST job id", method: http.MethodPost, path: PathVideos + "/aibrixjob-123", want: false},
		{name: "DELETE content", method: http.MethodDelete, path: PathVideos + "/aibrixjob-123/content", want: false},
		{name: "GET remix", method: http.MethodGet, path: PathVideos + "/aibrixjob-123/remix", want: false},
		{name: "GET nested content", method: http.MethodGet, path: PathVideos + "/aibrixjob-123/content/extra", want: false},
		{name: "POST create", method: http.MethodPost, path: PathVideos, want: false},
		{name: "POST sync", method: http.MethodPost, path: PathVideosSync, want: false},
		{name: "GET list", method: http.MethodGet, path: PathVideos, want: false},
		{name: "empty method", method: "", path: PathVideos + "/aibrixjob-123", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isVideoFollowUpExemptFromModelRPS(tt.method, tt.path))
		})
	}
}

// TestPinAsyncVideoJob_EnforcesModelRPSForNonExemptSubResources verifies that
// requests matched by extractVideoIDFromPath other than the three exempt
// follow-ups still invoke enforceModelRPS and reject with 429 when over limit.
func TestPinAsyncVideoJob_EnforcesModelRPSForNonExemptSubResources(t *testing.T) {
	const model = "wan2.1-vace-1.3b"
	const configJSON = `{"defaultProfile":"default","profiles":{"default":{"requestsPerSecond":1}}}`
	const rpsKey = model + "_MODEL_RPS_CURRENT:default"

	tests := []struct {
		name     string
		method   string
		suffix   string
		body     []byte
		wantPath string
	}{
		{
			name:     "bodyful POST remix",
			method:   http.MethodPost,
			suffix:   "/remix",
			body:     []byte(`{"prompt":"remix"}`),
			wantPath: PathVideos + "/video_gen_abc/remix",
		},
		{
			name:     "bodyless POST remix",
			method:   http.MethodPost,
			suffix:   "/remix",
			wantPath: PathVideos + "/video_gen_abc/remix",
		},
		{
			name:     "bodyless GET unknown sub-resource",
			method:   http.MethodGet,
			suffix:   "/other",
			wantPath: PathVideos + "/video_gen_abc/other",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name+"/allowed", func(t *testing.T) {
			rl := &mockRateLimiter{}
			s, mockCache, registry := newTestVideoJobServerWithRPS(t, rl)
			ctx := context.Background()

			pod := readyPodWithConfig("pod-a", "ns-a", "10.0.0.5", configJSON)
			record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, model, "video_gen_abc", pod)

			mockCache.On("GetPod", "pod-a", "ns-a").Return(pod, nil)
			mockCache.On("AddRequestCount", mock.Anything, "req-allow", model).Return(int64(1))
			rl.On("Incr", mock.Anything, rpsKey, int64(1)).Return(int64(1), nil).Once()

			requestPath := PathVideos + "/" + record.PublicJobID + tt.suffix
			if tt.body == nil {
				req := &extProcPb.ProcessingRequest{
					Request: &extProcPb.ProcessingRequest_RequestHeaders{
						RequestHeaders: &extProcPb.HttpHeaders{
							Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
								{Key: pathKey, RawValue: []byte(requestPath)},
								{Key: methodKey, RawValue: []byte(tt.method)},
							}},
							EndOfStream: true,
						},
					},
				}
				resp, _, _, _, term := s.HandleRequestHeaders(ctx, "req-allow", trace.SpanFromContext(ctx), req)
				require.NotNil(t, resp)
				require.NotNil(t, resp.GetRequestHeaders())
				assert.Nil(t, resp.GetImmediateResponse())
				assert.EqualValues(t, 1, term)
				set := resp.GetRequestHeaders().GetResponse().GetHeaderMutation().GetSetHeaders()
				assertHeaderRawValue(t, set, pathKey, tt.wantPath)
			} else {
				routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-allow", "")
				routingCtx.ReqPath = requestPath
				routingCtx.ReqHeaders = map[string]string{methodKey: tt.method}
				req := &extProcPb.ProcessingRequest{
					Request: &extProcPb.ProcessingRequest_RequestBody{
						RequestBody: &extProcPb.HttpBody{Body: tt.body},
					},
				}
				resp, gotModel, _, term := s.HandleRequestBody(ctx, routingCtx, "req-allow", req, utils.User{})
				require.NotNil(t, resp)
				require.NotNil(t, resp.GetRequestBody())
				assert.Nil(t, resp.GetImmediateResponse())
				assert.Equal(t, model, gotModel)
				assert.EqualValues(t, 1, term)
				set := resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders()
				assertHeaderRawValue(t, set, pathKey, tt.wantPath)
			}

			rl.AssertExpectations(t)
			mockCache.AssertExpectations(t)
		})

		t.Run(tt.name+"/rate_limited", func(t *testing.T) {
			counters := captureCounters(t)
			rl := &mockRateLimiter{}
			s, mockCache, registry := newTestVideoJobServerWithRPS(t, rl)
			ctx := context.Background()

			pod := readyPodWithConfig("pod-a", "ns-a", "10.0.0.5", configJSON)
			record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, model, "video_gen_abc", pod)

			mockCache.On("GetPod", "pod-a", "ns-a").Return(pod, nil)
			rl.On("Incr", mock.Anything, rpsKey, int64(1)).Return(int64(2), nil).Once()
			rl.On("Incr", mock.Anything, rpsKey, int64(-1)).Return(int64(1), nil).Once()

			requestPath := PathVideos + "/" + record.PublicJobID + tt.suffix
			var resp *extProcPb.ProcessingResponse
			if tt.body == nil {
				req := &extProcPb.ProcessingRequest{
					Request: &extProcPb.ProcessingRequest_RequestHeaders{
						RequestHeaders: &extProcPb.HttpHeaders{
							Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
								{Key: pathKey, RawValue: []byte(requestPath)},
								{Key: methodKey, RawValue: []byte(tt.method)},
							}},
							EndOfStream: true,
						},
					},
				}
				resp, _, _, _, _ = s.HandleRequestHeaders(ctx, "req-429", trace.SpanFromContext(ctx), req)
			} else {
				routingCtx := types.NewRoutingContext(ctx, "", "", "", "req-429", "")
				routingCtx.ReqPath = requestPath
				routingCtx.ReqHeaders = map[string]string{methodKey: tt.method}
				req := &extProcPb.ProcessingRequest{
					Request: &extProcPb.ProcessingRequest_RequestBody{
						RequestBody: &extProcPb.HttpBody{Body: tt.body},
					},
				}
				resp, _, _, _ = s.HandleRequestBody(ctx, routingCtx, "req-429", req, utils.User{})
			}

			require.NotNil(t, resp)
			require.NotNil(t, resp.GetImmediateResponse())
			assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, resp.GetImmediateResponse().GetStatus().GetCode())
			assertHasHeaderKey(t, resp.GetImmediateResponse().GetHeaders().GetSetHeaders(), HeaderErrorModelRPSExceeded, true)
			requireAsyncVideoOutcome(t, counters(), metrics.GatewayAsyncVideoPinTotal, model, "policy_rejected")
			mockCache.AssertNotCalled(t, "AddRequestCount", mock.Anything, mock.Anything, mock.Anything)
			rl.AssertExpectations(t)
			mockCache.AssertExpectations(t)
		})
	}
}

type videoCompensatingRoundTripFunc func(*http.Request) (*http.Response, error)

func (f videoCompensatingRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func readyPodForHTTPServer(t *testing.T, srv *httptest.Server) *v1.Pod {
	t.Helper()
	parsed, err := url.Parse(srv.URL)
	require.NoError(t, err)
	host, port, err := net.SplitHostPort(parsed.Host)
	require.NoError(t, err)
	pod := readyPod("pod-a", "ns-a", host)
	pod.Labels = map[string]string{"model.aibrix.ai/port": port}
	return pod
}

func captureVideoCompensatingDeleteMetric(t *testing.T) (*func() []string, func(model, result string) float64) {
	t.Helper()
	counter, cleanup := metrics.SetupCounterMetricsForTest(metrics.GatewayAsyncVideoCompensatingDeleteTotal, []string{"model", "result"})
	t.Cleanup(cleanup)

	var mu sync.Mutex
	var capturedNames []string
	inner := metrics.IncrementCounterMetricFnForTest
	metrics.IncrementCounterMetricFnForTest = func(name string, help string, value float64, gotNames []string, gotValues ...string) {
		if name == metrics.GatewayAsyncVideoCompensatingDeleteTotal {
			mu.Lock()
			capturedNames = append([]string(nil), gotNames...)
			mu.Unlock()
		}
		if inner != nil {
			inner(name, help, value, gotNames, gotValues...)
		}
	}

	getNames := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), capturedNames...)
	}
	getCount := func(model, result string) float64 {
		return testutil.ToFloat64(counter.WithLabelValues(model, result))
	}
	return &getNames, getCount
}

func TestRegisterVideoJobFromCreateResponse_CompensatingDeleteOutcomes(t *testing.T) {
	tests := []struct {
		name            string
		backendJobID    string
		statusCode      int
		hang            bool
		transportErr    error
		timeout         time.Duration
		wantResult      string
		wantHTTPRequest bool
		wantEscapedPath string
	}{
		{
			name:            "200 OK records success",
			backendJobID:    "video_gen_abc",
			statusCode:      http.StatusOK,
			wantResult:      videoCompensatingDeleteResultSuccess,
			wantHTTPRequest: true,
			wantEscapedPath: PathVideos + "/video_gen_abc",
		},
		{
			name:            "204 No Content records success",
			backendJobID:    "video_gen_abc",
			statusCode:      http.StatusNoContent,
			wantResult:      videoCompensatingDeleteResultSuccess,
			wantHTTPRequest: true,
			wantEscapedPath: PathVideos + "/video_gen_abc",
		},
		{
			name:            "404 Not Found records not_found",
			backendJobID:    "video_gen_abc",
			statusCode:      http.StatusNotFound,
			wantResult:      videoCompensatingDeleteResultNotFound,
			wantHTTPRequest: true,
			wantEscapedPath: PathVideos + "/video_gen_abc",
		},
		{
			name:            "500 Internal Server Error records error",
			backendJobID:    "video_gen_abc",
			statusCode:      http.StatusInternalServerError,
			wantResult:      videoCompensatingDeleteResultError,
			wantHTTPRequest: true,
			wantEscapedPath: PathVideos + "/video_gen_abc",
		},
		{
			name:            "timeout records timeout",
			backendJobID:    "video_gen_abc",
			hang:            true,
			timeout:         30 * time.Millisecond,
			wantResult:      videoCompensatingDeleteResultTimeout,
			wantHTTPRequest: true,
			wantEscapedPath: PathVideos + "/video_gen_abc",
		},
		{
			name:            "special chars in backend id are escaped",
			backendJobID:    "video/gen id",
			statusCode:      http.StatusOK,
			wantResult:      videoCompensatingDeleteResultSuccess,
			wantHTTPRequest: true,
			wantEscapedPath: PathVideos + "/video%2Fgen%20id",
		},
		{
			name:         "transport failure records error",
			backendJobID: "video_gen_abc",
			transportErr: errors.New("dial refused"),
			wantResult:   videoCompensatingDeleteResultError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getNames, getCount := captureVideoCompensatingDeleteMetric(t)

			var mu sync.Mutex
			var gotMethod, gotEscapedPath string
			var gotHeaders http.Header
			var requestCount int

			var pod *v1.Pod
			var client *http.Client
			if tt.transportErr != nil {
				pod = readyPod("pod-a", "ns-a", "127.0.0.1")
				client = &http.Client{
					Transport: videoCompensatingRoundTripFunc(func(req *http.Request) (*http.Response, error) {
						mu.Lock()
						requestCount++
						gotMethod = req.Method
						gotEscapedPath = req.URL.EscapedPath()
						gotHeaders = req.Header.Clone()
						mu.Unlock()
						return nil, tt.transportErr
					}),
				}
			} else {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					requestCount++
					gotMethod = r.Method
					gotEscapedPath = r.URL.EscapedPath()
					gotHeaders = r.Header.Clone()
					mu.Unlock()
					if tt.hang {
						select {
						case <-r.Context().Done():
						case <-time.After(2 * time.Second):
						}
						return
					}
					w.WriteHeader(tt.statusCode)
				}))
				defer srv.Close()
				pod = readyPodForHTTPServer(t, srv)
			}

			mockCache := new(MockCache)
			store := &failingAsyncJobRegistry{
				AsyncJobRegistry: asyncjob.NewAsyncJobRegistryForClient(nil, mockCache),
				putErr:           fmt.Errorf("%w: register", asyncjob.ErrAsyncJobStoreUnavailable),
			}
			s := &Server{
				cache:                          mockCache,
				asyncJobs:                      store,
				videoCompensatingDeleteClient:  client,
				videoCompensatingDeleteTimeout: tt.timeout,
			}

			ctx := context.Background()
			requestID := "req-compensate-outcomes"
			t.Cleanup(func() { requestBuffers.Delete(requestID) })

			routerCtx := types.NewRoutingContext(ctx, "", "wan2.1", "", requestID, "")
			routerCtx.ReqPath = PathVideos
			routerCtx.ReqHeaders = map[string]string{
				methodKey:         http.MethodPost,
				"authorization":   "Bearer secret-token",
				"x-custom-client": "val",
			}
			routerCtx.SetTargetPod(pod)

			respBody := fmt.Sprintf(`{"id":%q,"status":"queued"}`, tt.backendJobID)
			resp, complete, handled := s.handleVideoJobResponseBody(ctx, requestID, routerCtx, &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{Body: []byte(respBody), EndOfStream: true},
			})

			require.True(t, handled)
			assert.True(t, complete)
			require.NotNil(t, resp)
			require.NotNil(t, resp.GetImmediateResponse())
			assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, resp.GetImmediateResponse().GetStatus().GetCode())
			assert.NotContains(t, resp.GetImmediateResponse().GetBody(), tt.backendJobID)

			mu.Lock()
			assert.Equal(t, 1, requestCount)
			assert.Equal(t, http.MethodDelete, gotMethod)
			if tt.wantHTTPRequest {
				assert.Equal(t, tt.wantEscapedPath, gotEscapedPath)
			}
			assert.Empty(t, gotHeaders.Get("Authorization"))
			assert.Empty(t, gotHeaders.Get("X-Custom-Client"))
			mu.Unlock()

			assert.Equal(t, float64(1), getCount("wan2.1", tt.wantResult))
			emittedNames := (*getNames)()
			assert.Contains(t, emittedNames, "model")
			assert.Contains(t, emittedNames, "result")
			assert.NotContains(t, emittedNames, "pod")
			assert.NotContains(t, emittedNames, "namespace")
		})
	}
}

func TestRegisterVideoJobFromCreateResponse_CompensatingDeleteDetachesFromRequestCancel(t *testing.T) {
	_, getCount := captureVideoCompensatingDeleteMetric(t)

	var mu sync.Mutex
	var gotMethod, gotPath string
	var requestCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requestCount++
		gotMethod = r.Method
		gotPath = r.URL.Path
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	mockCache := new(MockCache)
	store := &failingAsyncJobRegistry{
		AsyncJobRegistry: asyncjob.NewAsyncJobRegistryForClient(nil, mockCache),
		putErr:           fmt.Errorf("%w: register", asyncjob.ErrAsyncJobStoreUnavailable),
	}
	s := &Server{cache: mockCache, asyncJobs: store}

	reqCtx, cancel := context.WithCancel(context.Background())
	cancel()

	requestID := "req-compensate-cancel"
	t.Cleanup(func() { requestBuffers.Delete(requestID) })
	routerCtx := types.NewRoutingContext(reqCtx, "", "wan2.1", "", requestID, "")
	routerCtx.ReqPath = PathVideos
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodPost}
	routerCtx.SetTargetPod(readyPodForHTTPServer(t, srv))

	resp, complete, handled := s.handleVideoJobResponseBody(reqCtx, requestID, routerCtx, &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{Body: []byte(`{"id":"video_gen_abc","status":"queued"}`), EndOfStream: true},
	})

	require.True(t, handled)
	assert.True(t, complete)
	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, resp.GetImmediateResponse().GetStatus().GetCode())

	mu.Lock()
	assert.Equal(t, 1, requestCount)
	assert.Equal(t, http.MethodDelete, gotMethod)
	assert.Equal(t, PathVideos+"/video_gen_abc", gotPath)
	mu.Unlock()
	assert.Equal(t, float64(1), getCount("wan2.1", videoCompensatingDeleteResultSuccess))
}

func TestRegisterVideoJobFromCreateResponse_CompensatingDeleteSkippedWithoutTargetAddress(t *testing.T) {
	_, getCount := captureVideoCompensatingDeleteMetric(t)

	roundTrips := 0
	mockCache := new(MockCache)
	store := &failingAsyncJobRegistry{
		AsyncJobRegistry: asyncjob.NewAsyncJobRegistryForClient(nil, mockCache),
		putErr:           fmt.Errorf("%w: register", asyncjob.ErrAsyncJobStoreUnavailable),
	}
	s := &Server{
		cache:     mockCache,
		asyncJobs: store,
		videoCompensatingDeleteClient: &http.Client{
			Transport: videoCompensatingRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				roundTrips++
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
			}),
		},
	}

	ctx := context.Background()
	requestID := "req-compensate-skip"
	t.Cleanup(func() { requestBuffers.Delete(requestID) })
	routerCtx := types.NewRoutingContext(ctx, "", "wan2.1", "", requestID, "")
	routerCtx.ReqPath = PathVideos
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodPost}
	routerCtx.SetTargetPod(readyPod("pod-a", "ns-a", ""))

	resp, complete, handled := s.handleVideoJobResponseBody(ctx, requestID, routerCtx, &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{Body: []byte(`{"id":"video_gen_abc","status":"queued"}`), EndOfStream: true},
	})

	require.True(t, handled)
	assert.True(t, complete)
	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.Equal(t, 0, roundTrips)
	assert.Equal(t, float64(1), getCount("wan2.1", videoCompensatingDeleteResultSkipped))
}

func TestRegisterVideoJobFromCreateResponse_RewriteFailureDropsRecordAndCompensatesDelete(t *testing.T) {
	_, getCount := captureVideoCompensatingDeleteMetric(t)

	origRewrite := setVideoCreateResponseID
	setVideoCreateResponseID = func([]byte, string) ([]byte, error) {
		return nil, errors.New("mock rewrite failure")
	}
	t.Cleanup(func() { setVideoCreateResponseID = origRewrite })

	var mu sync.Mutex
	var gotMethod, gotPath string
	var requestCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requestCount++
		gotMethod = r.Method
		gotPath = r.URL.Path
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	s, _, registry := newTestVideoJobServer(t)
	ctx := context.Background()
	requestID := "req-rewrite-fail"
	t.Cleanup(func() { requestBuffers.Delete(requestID) })

	routerCtx := types.NewRoutingContext(ctx, "", "wan2.1", "", requestID, "")
	routerCtx.ReqPath = PathVideos
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodPost}
	routerCtx.SetTargetPod(readyPodForHTTPServer(t, srv))

	resp, complete, handled := s.handleVideoJobResponseBody(ctx, requestID, routerCtx, &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{Body: []byte(`{"id":"video_gen_abc","status":"queued"}`), EndOfStream: true},
	})

	require.True(t, handled)
	assert.True(t, complete)
	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.NotContains(t, resp.GetImmediateResponse().GetBody(), "video_gen_abc")
	assert.Equal(t, 0, videoJobRecordCount(t, registry, asyncjob.AsyncJobOwnerShared))

	mu.Lock()
	assert.Equal(t, 1, requestCount)
	assert.Equal(t, http.MethodDelete, gotMethod)
	assert.Equal(t, PathVideos+"/video_gen_abc", gotPath)
	mu.Unlock()
	assert.Equal(t, float64(1), getCount("wan2.1", videoCompensatingDeleteResultSuccess))
}
