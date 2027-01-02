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

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alicebob/miniredis/v2"
	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	routingalgorithms "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/ratelimiter"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"go.opentelemetry.io/otel/trace"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// TestRouterAlgorithm is a dedicated routing algorithm for testing
const TestRouterAlgorithm types.RoutingAlgorithm = "test-router"
const RouterNotSet types.RoutingAlgorithm = "not-set"

// Test_handleRequestBody tests the HandleRequestBody function for various scenarios
func Test_handleRequestBody(t *testing.T) {
	// Initialize routing algorithms
	routingalgorithms.Init()

	// testResponse represents the expected response values from HandleRequestBody
	type testResponse struct {
		statusCode envoyTypePb.StatusCode
		headers    []*configPb.HeaderValueOption
		model      string
		routingCtx *types.RoutingContext
		stream     bool
		term       int64
	}

	// testCase represents a test case with its validation function
	type testCase struct {
		name        string
		requestBody string
		reqPath     string
		user        utils.User
		routingAlgo types.RoutingAlgorithm
		mockSetup   func(*MockCache, *mockRouter)
		expected    testResponse
		validate    func(*testing.T, *testCase, *extProcPb.ProcessingResponse, string, *types.RoutingContext, bool, int64)
	}

	// Define test cases for different routing and error scenarios
	tests := []testCase{
		{
			name:        "no routing strategy - should set model and content-length headers",
			requestBody: `{"model": "test-model", "messages": [{"role": "user", "content": "test"}]}`,
			user: utils.User{
				Name: "test-user",
			},
			routingAlgo: "", // No routing strategy
			mockSetup: func(mockCache *MockCache, _ *mockRouter) {
				mockCache.On("HasModel", "test-model").Return(true)
				podList := &utils.PodArray{
					Pods: []*v1.Pod{
						{
							Status: v1.PodStatus{
								PodIP:      "1.2.3.4",
								Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
							},
						},
						{
							Status: v1.PodStatus{
								PodIP:      "4.5.6.7",
								Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
							},
						},
					},
				}
				mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
				mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "test-model").Return(int64(1))
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_OK,
				headers: []*configPb.HeaderValueOption{
					{Header: &configPb.HeaderValue{Key: HeaderModel, RawValue: []byte("test-model")}},
					{Header: &configPb.HeaderValue{Key: "content-length", RawValue: []byte("74")}},
				},
				model:      "test-model",
				stream:     false,
				term:       1,
				routingCtx: &types.RoutingContext{},
			},
			validate: func(t *testing.T, tt *testCase, resp *extProcPb.ProcessingResponse, model string, routingCtx *types.RoutingContext, stream bool, term int64) {
				// Validate that only the model header is set and no routing headers are present
				assert.Equal(t, tt.expected.statusCode, envoyTypePb.StatusCode_OK)
				assert.Equal(t, tt.expected.headers, resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders())
				assert.Equal(t, tt.expected.model, model)
				assert.Equal(t, tt.expected.stream, stream)
				assert.Equal(t, tt.expected.term, term)
				assert.NotNil(t, routingCtx)
				assert.Equal(t, tt.expected.model, routingCtx.Model)
				assert.Equal(t, tt.routingAlgo, routingCtx.Algorithm)
				// Verify no routing headers are set
				for _, header := range resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders() {
					assert.NotEqual(t, HeaderRoutingStrategy, header.Header.Key)
					assert.NotEqual(t, HeaderTargetPod, header.Header.Key)
				}
			},
		},
		{
			name:        "model not in cache - should return error",
			requestBody: `{"model": "unknown-model", "messages": [{"role": "user", "content": "test"}]}`,
			user: utils.User{
				Name: "test-user",
			},
			routingAlgo: "", // No routing strategy needed for this test
			mockSetup: func(mockCache *MockCache, _ *mockRouter) {
				mockCache.On("HasModel", "unknown-model").Return(false)
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_BadRequest,
				headers: []*configPb.HeaderValueOption{
					{
						Header: &configPb.HeaderValue{
							Key:      HeaderErrorNoModelBackends,
							RawValue: []byte("unknown-model"),
						},
					},
					{
						Header: &configPb.HeaderValue{
							Key:      "Content-Type",
							RawValue: []byte("application/json"),
						},
					},
				},
				model:      "unknown-model",
				stream:     false,
				term:       0,
				routingCtx: nil,
			},
			validate: func(t *testing.T, tt *testCase, resp *extProcPb.ProcessingResponse, model string, routingCtx *types.RoutingContext, stream bool, term int64) {
				assert.Equal(t, tt.expected.statusCode, resp.GetImmediateResponse().GetStatus().GetCode())
				assert.Equal(t, tt.expected.headers, resp.GetImmediateResponse().GetHeaders().GetSetHeaders())
				assert.Equal(t, tt.expected.model, model)
				assert.Equal(t, tt.expected.stream, stream)
				assert.Equal(t, tt.expected.term, term)
			},
		},
		{
			name:        "valid routing strategy - should set both routing and target pod headers",
			requestBody: `{"model": "test-model", "messages": [{"role": "user", "content": "test"}]}`,
			user: utils.User{
				Name: "test-user",
			},
			routingAlgo: TestRouterAlgorithm,
			mockSetup: func(mockCache *MockCache, mockRouter *mockRouter) {
				// Register mock router for this test case if needed
				mockRouterProvider := func() (types.Router, error) {
					return mockRouter, nil
				}
				routingalgorithms.Register(TestRouterAlgorithm, mockRouterProvider)
				routingalgorithms.Init()

				podList := &utils.PodArray{
					Pods: []*v1.Pod{
						{
							Status: v1.PodStatus{
								PodIP: "1.2.3.4",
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
								PodIP: "4.5.6.7",
								Conditions: []v1.PodCondition{
									{
										Type:   v1.PodReady,
										Status: v1.ConditionTrue,
									},
								},
							},
						},
					},
				}
				mockCache.On("HasModel", "test-model").Return(true)
				mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
				mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "test-model").Return(int64(1))
				mockRouter.On("Route", mock.Anything, mock.Anything).Return("1.2.3.4:8000", nil).Once()
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_OK,
				headers: []*configPb.HeaderValueOption{
					{
						Header: &configPb.HeaderValue{
							Key:      HeaderRoutingStrategy,
							RawValue: []byte("test-router"),
						},
					},
					{
						Header: &configPb.HeaderValue{
							Key:      HeaderTargetPod,
							RawValue: []byte("1.2.3.4:8000"),
						},
					},
					{
						Header: &configPb.HeaderValue{
							Key:      "content-length",
							RawValue: []byte("74"),
						},
					},
					{
						Header: &configPb.HeaderValue{
							Key:      "X-Request-Id",
							RawValue: []byte("test-request-id"),
						},
					},
				},
				model:      "test-model",
				stream:     false,
				term:       1,
				routingCtx: &types.RoutingContext{RequestID: "test-request-id"},
			},
			validate: func(t *testing.T, tt *testCase, resp *extProcPb.ProcessingResponse, model string, routingCtx *types.RoutingContext, stream bool, term int64) {
				assert.Equal(t, tt.expected.statusCode, envoyTypePb.StatusCode_OK)
				assert.Equal(t, tt.expected.headers, resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders())
				assert.Equal(t, tt.expected.model, model)
				assert.Equal(t, tt.expected.stream, stream)
				assert.Equal(t, tt.expected.term, term)
				assert.NotNil(t, routingCtx)
				assert.Equal(t, tt.expected.model, routingCtx.Model)
				assert.Equal(t, tt.routingAlgo, routingCtx.Algorithm)
				// Verify both routing headers are set
				foundRoutingStrategy := false
				foundTargetPod := false
				for _, header := range resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders() {
					if header.Header.Key == HeaderRoutingStrategy {
						foundRoutingStrategy = true
						assert.Equal(t, "test-router", string(header.Header.RawValue))
					}
					if header.Header.Key == HeaderTargetPod {
						foundTargetPod = true
						assert.Equal(t, "1.2.3.4:8000", string(header.Header.RawValue))
					}
				}
				assert.True(t, foundRoutingStrategy, "HeaderRoutingStrategy not found")
				assert.True(t, foundTargetPod, "HeaderTargetPod not found")
			},
		},
		{
			name:        "invalid multi-routing strategy - should return 400 BadRequest",
			requestBody: `{"model": "test-model", "messages": [{"role": "user", "content": "test"}]}`,
			user: utils.User{
				Name: "test-user",
			},
			routingAlgo: "least-request:1,invalid-strategy:2",
			mockSetup: func(mockCache *MockCache, _ *mockRouter) {
				mockCache.On("HasModel", "test-model").Return(true)
				podList := &utils.PodArray{
					Pods: []*v1.Pod{
						{
							ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: "default"},
							Status: v1.PodStatus{
								PodIP:      "1.2.3.4",
								Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
							},
						},
					},
				}
				mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_BadRequest,
				model:      "test-model",
				stream:     false,
				term:       0,
				routingCtx: &types.RoutingContext{},
			},
			validate: func(t *testing.T, tt *testCase, resp *extProcPb.ProcessingResponse, model string, routingCtx *types.RoutingContext, stream bool, term int64) {
				assert.Equal(t, tt.expected.statusCode, resp.GetImmediateResponse().GetStatus().GetCode())
				// util.BuildErrorResponse returns x-error-routing: true alongside Content-Type
				headers := resp.GetImmediateResponse().GetHeaders().GetSetHeaders()
				assert.GreaterOrEqual(t, len(headers), 1)
				foundErrorRouting := false
				for _, h := range headers {
					if h.Header.Key == HeaderErrorRouting && string(h.Header.RawValue) == "true" {
						foundErrorRouting = true
						break
					}
				}
				assert.True(t, foundErrorRouting, "expected x-error-routing header")
				assert.Equal(t, tt.expected.model, model)
				assert.Equal(t, tt.expected.stream, stream)
				assert.Equal(t, tt.expected.term, term)
				assert.NotNil(t, routingCtx)
			},
		},
		{
			name:        "invalid routing strategy from Context Profile - should return 400 BadRequest",
			requestBody: `{"model": "test-model", "messages": [{"role": "user", "content": "test"}]}`,
			user: utils.User{
				Name: "test-user",
			},
			routingAlgo: "invalid-router", // Invalid routing strategy
			mockSetup: func(mockCache *MockCache, _ *mockRouter) {
				mockCache.On("HasModel", "test-model").Return(true)
				podList := &utils.PodArray{
					Pods: []*v1.Pod{
						{
							ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: "default"},
							Status: v1.PodStatus{
								PodIP:      "1.2.3.4",
								Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
							},
						},
					},
				}
				mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_BadRequest,
				model:      "test-model",
				stream:     false,
				term:       0,
				routingCtx: &types.RoutingContext{},
			},
			validate: func(t *testing.T, tt *testCase, resp *extProcPb.ProcessingResponse, model string, routingCtx *types.RoutingContext, stream bool, term int64) {
				assert.Equal(t, tt.expected.statusCode, resp.GetImmediateResponse().GetStatus().GetCode())
				// util.BuildErrorResponse returns x-error-routing: true alongside Content-Type
				headers := resp.GetImmediateResponse().GetHeaders().GetSetHeaders()
				assert.GreaterOrEqual(t, len(headers), 1)
				foundErrorRouting := false
				for _, h := range headers {
					if h.Header.Key == HeaderErrorRouting && string(h.Header.RawValue) == "true" {
						foundErrorRouting = true
						break
					}
				}
				assert.True(t, foundErrorRouting, "expected x-error-routing header")
				assert.Equal(t, tt.expected.model, model)
				assert.Equal(t, tt.expected.stream, stream)
				assert.Equal(t, tt.expected.term, term)
				assert.NotNil(t, routingCtx)
			},
		},
		{
			name:        "no routable pods available - should return ServiceUnavailable",
			requestBody: `{"model": "test-model", "messages": [{"role": "user", "content": "test"}]}`,
			user: utils.User{
				Name: "test-user",
			},
			routingAlgo: "", // No routing strategy needed for this test
			mockSetup: func(mockCache *MockCache, _ *mockRouter) {
				mockCache.On("HasModel", "test-model").Return(true)
				// Create pods that exist but are not routable (not ready)
				podList := &utils.PodArray{
					Pods: []*v1.Pod{
						{
							Status: v1.PodStatus{
								PodIP: "1.2.3.4",
								Conditions: []v1.PodCondition{
									{
										Type:   v1.PodReady,
										Status: v1.ConditionFalse, // Not ready
									},
								},
							},
						},
						{
							Status: v1.PodStatus{
								PodIP: "5.6.7.8",
								Conditions: []v1.PodCondition{
									{
										Type:   v1.PodReady,
										Status: v1.ConditionFalse, // Not ready
									},
								},
							},
						},
					},
				}
				mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
				// No AddRequestCount expectation since the function should return early with error
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_ServiceUnavailable,
				headers: []*configPb.HeaderValueOption{
					{
						Header: &configPb.HeaderValue{
							Key:      HeaderErrorNoModelBackends,
							RawValue: []byte("true"),
						},
					},
					{
						Header: &configPb.HeaderValue{
							Key:      "Content-Type",
							RawValue: []byte("application/json"),
						},
					},
				},
				model:      "test-model",
				stream:     false,
				term:       0,
				routingCtx: nil,
			},
			validate: func(t *testing.T, tt *testCase, resp *extProcPb.ProcessingResponse, model string, routingCtx *types.RoutingContext, stream bool, term int64) {
				assert.Equal(t, tt.expected.statusCode, resp.GetImmediateResponse().GetStatus().GetCode())
				assert.Equal(t, tt.expected.headers, resp.GetImmediateResponse().GetHeaders().GetSetHeaders())
				assert.Equal(t, tt.expected.model, model)
				assert.Equal(t, tt.expected.stream, stream)
				assert.Equal(t, tt.expected.term, term)
			},
		},
		{
			name:        "empty pods list - should return ServiceUnavailable",
			requestBody: `{"model": "test-model", "messages": [{"role": "user", "content": "test"}]}`,
			user: utils.User{
				Name: "test-user",
			},
			routingAlgo: "", // No routing strategy needed for this test
			mockSetup: func(mockCache *MockCache, _ *mockRouter) {
				mockCache.On("HasModel", "test-model").Return(true)
				// Create pods that exist but are not routable (not ready)
				podList := &utils.PodArray{
					Pods: []*v1.Pod{},
				}
				mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
				// No AddRequestCount expectation since the function should return early with error
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_ServiceUnavailable,
				headers: []*configPb.HeaderValueOption{
					{
						Header: &configPb.HeaderValue{
							Key:      HeaderErrorNoModelBackends,
							RawValue: []byte("true"),
						},
					},
					{
						Header: &configPb.HeaderValue{
							Key:      "Content-Type",
							RawValue: []byte("application/json"),
						},
					},
				},
				model:      "test-model",
				stream:     false,
				term:       0,
				routingCtx: nil,
			},
			validate: func(t *testing.T, tt *testCase, resp *extProcPb.ProcessingResponse, model string, routingCtx *types.RoutingContext, stream bool, term int64) {
				assert.Equal(t, tt.expected.statusCode, resp.GetImmediateResponse().GetStatus().GetCode())
				assert.Equal(t, tt.expected.headers, resp.GetImmediateResponse().GetHeaders().GetSetHeaders())
				assert.Equal(t, tt.expected.model, model)
				assert.Equal(t, tt.expected.stream, stream)
				assert.Equal(t, tt.expected.term, term)
			},
		},
		{
			name:        "single pod in termination - should return ServiceUnavailable",
			requestBody: `{"model": "test-model", "messages": [{"role": "user", "content": "test"}]}`,
			user: utils.User{
				Name: "test-user",
			},
			routingAlgo: "", // No routing strategy needed for this test
			mockSetup: func(mockCache *MockCache, _ *mockRouter) {
				mockCache.On("HasModel", "test-model").Return(true)
				// Create pods that exist but are not routable (not ready)
				podList := &utils.PodArray{
					Pods: []*v1.Pod{
						{
							Status: v1.PodStatus{
								PodIP: "1.2.3.4",
								Conditions: []v1.PodCondition{
									{
										Type:   v1.PodReady,
										Status: v1.ConditionTrue, // Intentionaly set as ready for ensuring it's being filtered out due to the deletion timestamp existence.
									},
								},
							},
							ObjectMeta: metav1.ObjectMeta{
								DeletionTimestamp: &metav1.Time{Time: time.Now()},
							},
						},
					},
				}
				mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
				// No AddRequestCount expectation since the function should return early with error
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_ServiceUnavailable,
				headers: []*configPb.HeaderValueOption{
					{
						Header: &configPb.HeaderValue{
							Key:      HeaderErrorNoModelBackends,
							RawValue: []byte("true"),
						},
					},
					{
						Header: &configPb.HeaderValue{
							Key:      "Content-Type",
							RawValue: []byte("application/json"),
						},
					},
				},
				model:      "test-model",
				stream:     false,
				term:       0,
				routingCtx: nil,
			},
			validate: func(t *testing.T, tt *testCase, resp *extProcPb.ProcessingResponse, model string, routingCtx *types.RoutingContext, stream bool, term int64) {
				assert.Equal(t, tt.expected.statusCode, resp.GetImmediateResponse().GetStatus().GetCode())
				assert.Equal(t, tt.expected.headers, resp.GetImmediateResponse().GetHeaders().GetSetHeaders())
				assert.Equal(t, tt.expected.model, model)
				assert.Equal(t, tt.expected.stream, stream)
				assert.Equal(t, tt.expected.term, term)
			},
		},
		{
			name:        "routable pod without IP - should return ServiceUnavailable",
			requestBody: `{"model": "test-model", "messages": [{"role": "user", "content": "test"}]}`,
			user: utils.User{
				Name: "test-user",
			},
			routingAlgo: "", // No routing strategy needed for this test
			mockSetup: func(mockCache *MockCache, _ *mockRouter) {
				mockCache.On("HasModel", "test-model").Return(true)
				// Create pods that exist but are not routable (not ready)
				podList := &utils.PodArray{
					Pods: []*v1.Pod{
						{
							Status: v1.PodStatus{
								PodIP: "",
								Conditions: []v1.PodCondition{
									{
										Type:   v1.PodReady,
										Status: v1.ConditionTrue, // Not ready
									},
								},
							},
						},
					},
				}
				mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
				// No AddRequestCount expectation since the function should return early with error
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_ServiceUnavailable,
				headers: []*configPb.HeaderValueOption{
					{
						Header: &configPb.HeaderValue{
							Key:      HeaderErrorNoModelBackends,
							RawValue: []byte("true"),
						},
					},
					{
						Header: &configPb.HeaderValue{
							Key:      "Content-Type",
							RawValue: []byte("application/json"),
						},
					},
				},
				model:      "test-model",
				stream:     false,
				term:       0,
				routingCtx: nil,
			},
			validate: func(t *testing.T, tt *testCase, resp *extProcPb.ProcessingResponse, model string, routingCtx *types.RoutingContext, stream bool, term int64) {
				assert.Equal(t, tt.expected.statusCode, resp.GetImmediateResponse().GetStatus().GetCode())
				assert.Equal(t, tt.expected.headers, resp.GetImmediateResponse().GetHeaders().GetSetHeaders())
				assert.Equal(t, tt.expected.model, model)
				assert.Equal(t, tt.expected.stream, stream)
				assert.Equal(t, tt.expected.term, term)
			},
		},
		{
			name:        "request /v1/completions with stream header - should get the true value of stream",
			reqPath:     "/v1/completions",
			requestBody: `{"model": "test-model", "prompt": "test", "stream": true}`,
			user: utils.User{
				Name: "test-user",
			},
			routingAlgo: "",
			mockSetup: func(mockCache *MockCache, _ *mockRouter) {
				mockCache.On("HasModel", "test-model").Return(true)
				podList := &utils.PodArray{
					Pods: []*v1.Pod{
						{
							Status: v1.PodStatus{
								PodIP:      "1.2.3.4",
								Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
							},
						},
						{
							Status: v1.PodStatus{
								PodIP:      "4.5.6.7",
								Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
							},
						},
					},
				}
				mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
				mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "test-model").Return(int64(1))
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_OK,
				model:      "test-model",
				stream:     true,
				routingCtx: &types.RoutingContext{RequestID: "test-request-id"},
			},
			validate: func(t *testing.T, tt *testCase, resp *extProcPb.ProcessingResponse, model string, routingCtx *types.RoutingContext, stream bool, term int64) {
				assert.Equal(t, tt.expected.statusCode, envoyTypePb.StatusCode_OK)
				assert.Equal(t, tt.expected.stream, stream)
				assert.NotNil(t, routingCtx)
			},
		},
	}

	for _, tt := range tests {
		// Run each test case as a subtest
		t.Run(tt.name, func(subtest *testing.T) {
			subtest.Parallel()
			// Add panic recovery for subtests too
			subtest.Cleanup(func() {
				if r := recover(); r != nil {
					subtest.Errorf("Subtest %v panicked: %v", tt.name, r)
					subtest.FailNow()
				}
			})

			// Initialize mock cache and router for each test
			mockCache := &MockCache{Cache: cache.NewForTest()}
			// selectTargetPod now applies the load-imbalance gate ahead of every non-PD
			// strategy, which reads running-request counts via GetMetricValueByPod. Stub a
			// harmless default (0 requests, gate never fires) so test cases that don't care
			// about this don't need to mock it themselves; individual test cases are free to
			// override with a more specific expectation.
			mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
				Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()
			mockRouter := new(mockRouter)
			if tt.mockSetup != nil {
				tt.mockSetup(mockCache, mockRouter)
			}

			mockGW := &MockGatewayClient{}
			mockGWv1 := &MockGatewayV1Client{}
			mockHTTP := &MockHTTPRouteClient{}

			mockGW.On("GatewayV1").Return(mockGWv1)
			mockGWv1.On("HTTPRoutes", "aibrix-system").Return(mockHTTP)

			route := &gatewayv1.HTTPRoute{
				Status: gatewayv1.HTTPRouteStatus{
					RouteStatus: gatewayv1.RouteStatus{
						Parents: []gatewayv1.RouteParentStatus{{
							Conditions: []metav1.Condition{{
								Type:   string(gatewayv1.RouteConditionAccepted),
								Reason: string(gatewayv1.RouteReasonAccepted),
								Status: metav1.ConditionTrue,
							}, {
								Type:   string(gatewayv1.RouteConditionResolvedRefs),
								Reason: string(gatewayv1.RouteReasonResolvedRefs),
								Status: metav1.ConditionTrue,
							}},
						}},
					},
				},
			}
			mockHTTP.On("Get", mock.Anything, "test-model-router", mock.Anything).Return(route, nil)

			// Create server with mock cache
			server := &Server{
				cache:            mockCache,
				gatewayClient:    mockGW,
				gatewayNamespace: "aibrix-system",
			}

			// Create request for the test case
			req := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_RequestBody{
					RequestBody: &extProcPb.HttpBody{
						Body: []byte(tt.requestBody),
					},
				},
			}

			// Call HandleRequestBody and validate the response
			routingCtx := types.NewRoutingContext(context.Background(), tt.routingAlgo, tt.expected.model, "", "test-request-id", tt.user.Name)
			routingCtx.ReqPath = PathChatCompletions
			if tt.reqPath != "" {
				routingCtx.ReqPath = tt.reqPath
			}
			// deriveRoutingStrategyFromContext reads from ReqHeaders, not Algorithm
			if tt.routingAlgo != "" {
				if routingCtx.ReqHeaders == nil {
					routingCtx.ReqHeaders = make(map[string]string)
				}
				routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(tt.routingAlgo)
			}
			resp, model, stream, term := server.HandleRequestBody(
				context.Background(),
				routingCtx,
				"test-request-id",
				req,
				tt.user,
			)

			// Validate response using test-specific validation function
			tt.validate(subtest, &tt, resp, model, routingCtx, stream, term)

			// Verify all mock expectations were met
			mockCache.AssertExpectations(subtest)
			mockRouter.AssertExpectations(subtest)
		})
	}
}

func TestValidateModelAvailabilityReturnsRetryableResponseForSleepingModelClaim(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "warm-1", Namespace: "default"},
		Status:     v1.PodStatus{PodIP: "10.0.0.1"},
	}
	mockCache := &MockCache{modelClaimBindings: map[string]mockModelClaimBinding{
		"qwen": {pod: pod, state: constants.ModelClaimRoutingStateSleeping},
	}}
	mockCache.On("HasModel", "qwen").Return(false)
	wakeRequester := &recordingModelWakeRequester{}
	server := &Server{cache: mockCache, wakeRequester: wakeRequester}

	pods, response := server.validateModelAvailability("request-1", "qwen")

	assert.Nil(t, pods)
	require.NotNil(t, response)
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, response.GetImmediateResponse().GetStatus().GetCode())
	assert.Equal(t, "3", responseHeader(response, "Retry-After"))
	require.Len(t, wakeRequester.calls, 1)
	assert.Equal(t, "qwen", wakeRequester.calls[0].model)
	assert.Equal(t, pod.Name, wakeRequester.calls[0].pod.Name)
}

func TestValidateModelAvailabilitySkipsTerminatingModelClaimPod(t *testing.T) {
	for _, terminating := range []bool{false, true} {
		t.Run(fmt.Sprintf("terminating=%t", terminating), func(t *testing.T) {
			sleeping := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "a-sleeping", Namespace: "default",
					Annotations: map[string]string{
						constants.ModelClaimPodAnnotationPrefix + "claim": `{"model":"qwen","port":0,"state":"sleeping","wakeByRequest":true}`,
					},
				},
				Status: v1.PodStatus{PodIP: "10.0.0.1", Phase: v1.PodRunning},
			}
			activating := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "z-activating", Namespace: "default",
					Annotations: map[string]string{
						constants.ModelClaimPodAnnotationPrefix + "claim": `{"model":"qwen","port":0,"state":"activating"}`,
					},
				},
				Status: v1.PodStatus{PodIP: "10.0.0.2", Phase: v1.PodRunning},
			}
			if terminating {
				now := metav1.Now()
				activating.DeletionTimestamp = &now
			}
			store := cache.NewWithPodsForTest([]*v1.Pod{sleeping, activating}, "runtime")
			require.False(t, store.HasModel("qwen"))
			wakeRequester := &recordingModelWakeRequester{}
			server := &Server{cache: store, wakeRequester: wakeRequester}

			pods, response := server.validateModelAvailability("request-1", "qwen")

			assert.Nil(t, pods)
			require.NotNil(t, response)
			assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, response.GetImmediateResponse().GetStatus().GetCode())
			if terminating {
				assert.Contains(t, response.GetImmediateResponse().GetBody(), "model qwen is sleeping")
				require.Len(t, wakeRequester.calls, 1)
				assert.Equal(t, sleeping.Name, wakeRequester.calls[0].pod.Name)
				assert.Equal(t, "qwen", wakeRequester.calls[0].model)
			} else {
				assert.Contains(t, response.GetImmediateResponse().GetBody(), "model qwen is activating")
				assert.Empty(t, wakeRequester.calls)
			}
		})
	}
}

func TestValidateModelAvailabilityWakesASleepingClaimThatAlsoHasARecord(t *testing.T) {
	// A sleeping claim's pod advertises it, and the claim object is known too.
	// The pod's answer wins, since only it can wake the engine.
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "warm-1", Namespace: "default"},
		Status:     v1.PodStatus{PodIP: "10.0.0.1"},
	}
	mockCache := &MockCache{
		modelClaimBindings: map[string]mockModelClaimBinding{
			"qwen": {pod: pod, state: constants.ModelClaimRoutingStateSleeping},
		},
		modelClaimStatuses: map[string]mockModelClaimStatus{
			"qwen": {phase: "Sleeping", reason: "EngineSleeping"},
		},
	}
	mockCache.On("HasModel", "qwen").Return(false)
	wakeRequester := &recordingModelWakeRequester{}
	server := &Server{cache: mockCache, wakeRequester: wakeRequester}

	_, response := server.validateModelAvailability("request-1", "qwen")

	require.NotNil(t, response)
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, response.GetImmediateResponse().GetStatus().GetCode())
	assert.Equal(t, "3", responseHeader(response, "Retry-After"))
	require.Len(t, wakeRequester.calls, 1)
	assert.Equal(t, pod.Name, wakeRequester.calls[0].pod.Name)
	assert.NotContains(t, response.GetImmediateResponse().GetBody(), "EngineSleeping")
}

func TestValidateModelAvailabilityDoesNotWakeNonSleepingModelClaim(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "warm-1", Namespace: "default"},
		Status:     v1.PodStatus{PodIP: "10.0.0.1"},
	}
	for _, state := range []string{
		constants.ModelClaimRoutingStateActivating,
		constants.ModelClaimRoutingStateFailed,
	} {
		t.Run(state, func(t *testing.T) {
			mockCache := &MockCache{modelClaimBindings: map[string]mockModelClaimBinding{
				"qwen": {pod: pod, state: state},
			}}
			mockCache.On("HasModel", "qwen").Return(false)
			wakeRequester := &recordingModelWakeRequester{}
			server := &Server{cache: mockCache, wakeRequester: wakeRequester}

			_, response := server.validateModelAvailability("request-1", "qwen")

			require.NotNil(t, response)
			assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, response.GetImmediateResponse().GetStatus().GetCode())
			assert.Empty(t, wakeRequester.calls)
			assert.Equal(t, "10", responseHeader(response, "Retry-After"))
		})
	}
}

func TestValidateModelAvailabilityAsksToRetryForAClaimNotPlacedYet(t *testing.T) {
	mockCache := &MockCache{modelClaimStatuses: map[string]mockModelClaimStatus{
		"qwen": {phase: "Pending", reason: "NoMatchingPods"},
	}}
	mockCache.On("HasModel", "qwen").Return(false)
	server := &Server{cache: mockCache}

	pods, response := server.validateModelAvailability("request-1", "qwen")

	assert.Nil(t, pods)
	require.NotNil(t, response)
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, response.GetImmediateResponse().GetStatus().GetCode())
	assert.Equal(t, "10", responseHeader(response, "Retry-After"))
	assert.Contains(t, response.GetImmediateResponse().GetBody(),
		"model qwen is pending (NoMatchingPods); retry shortly")
}

func TestValidateModelAvailabilityAsksToRetryAfterAFailedActivation(t *testing.T) {
	// The controller tries a claim whose activation failed again by itself.
	mockCache := &MockCache{modelClaimStatuses: map[string]mockModelClaimStatus{
		"qwen": {phase: "Failed", reason: "ActivateFailed"},
	}}
	mockCache.On("HasModel", "qwen").Return(false)
	server := &Server{cache: mockCache}

	_, response := server.validateModelAvailability("request-1", "qwen")

	require.NotNil(t, response)
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, response.GetImmediateResponse().GetStatus().GetCode())
	assert.Equal(t, "10", responseHeader(response, "Retry-After"))
	assert.Contains(t, response.GetImmediateResponse().GetBody(), "model qwen is failed (ActivateFailed); retry shortly")
}

// The controller moves a claim whose engine failed for good to another pod
// once one can take it. So its client is asked to retry, whether the pod of the
// failed engine still carries the claim or no pod does.
func TestValidateModelAvailabilityAsksToWaitLongerForTheReasonTheControllerGives(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "warm-1", Namespace: "default"},
		Status:     v1.PodStatus{PodIP: "10.0.0.1"},
	}
	for name, tc := range map[string]struct {
		cache           *MockCache
		retryAfter      string
		says            string
		noWakeRequester bool
	}{
		"a wake that waits for room, on the route": {
			cache: &MockCache{modelClaimBindings: map[string]mockModelClaimBinding{
				"qwen": {pod: pod, state: constants.ModelClaimRoutingStateSleeping, reason: "WaitingForRoom"},
			}},
			retryAfter: "20",
			says:       "model qwen is sleeping (WaitingForRoom)",
		},
		"a claim that moves, off any route": {
			cache: &MockCache{modelClaimStatuses: map[string]mockModelClaimStatus{
				"qwen": {phase: "Failed", reason: "Moving"},
			}},
			retryAfter: "30",
			says:       "(Moving)",
		},
		"a claim that room is made for, off any route": {
			cache: &MockCache{modelClaimStatuses: map[string]mockModelClaimStatus{
				"qwen": {phase: "Pending", reason: "MakingRoom"},
			}},
			retryAfter: "20",
			says:       "(MakingRoom)",
		},
		"a sleeping model with no reason, which is being woken": {
			cache: &MockCache{modelClaimBindings: map[string]mockModelClaimBinding{
				"qwen": {pod: pod, state: constants.ModelClaimRoutingStateSleeping},
			}},
			retryAfter: "3",
			says:       "model qwen is sleeping; retry shortly",
		},
		"a sleeping model with an unlisted reason": {
			cache: &MockCache{modelClaimBindings: map[string]mockModelClaimBinding{
				"qwen": {pod: pod, state: constants.ModelClaimRoutingStateSleeping, reason: "OtherReason"},
			}},
			retryAfter: "10",
			says:       "model qwen is sleeping (OtherReason); retry shortly",
		},
		"a sleeping claim known only from its status, with no reason": {
			cache: &MockCache{modelClaimStatuses: map[string]mockModelClaimStatus{
				"qwen": {phase: "Sleeping"},
			}},
			retryAfter: "10",
			says:       "model qwen is sleeping; retry shortly",
		},
		"a sleeping model with no wake requester": {
			cache: &MockCache{modelClaimBindings: map[string]mockModelClaimBinding{
				"qwen": {pod: pod, state: constants.ModelClaimRoutingStateSleeping},
			}},
			retryAfter:      "10",
			says:            "model qwen is sleeping; retry shortly",
			noWakeRequester: true,
		},
		"an activating model with no reason, which starts from scratch": {
			cache: &MockCache{modelClaimBindings: map[string]mockModelClaimBinding{
				"qwen": {pod: pod, state: constants.ModelClaimRoutingStateActivating},
			}},
			retryAfter: "10",
			says:       "model qwen is activating; retry shortly",
		},
	} {
		t.Run(name, func(t *testing.T) {
			tc.cache.On("HasModel", "qwen").Return(false)
			server := &Server{cache: tc.cache, wakeRequester: &recordingModelWakeRequester{}}
			if tc.noWakeRequester {
				server.wakeRequester = nil
			}

			_, response := server.validateModelAvailability("request-1", "qwen")

			require.NotNil(t, response)
			assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, response.GetImmediateResponse().GetStatus().GetCode())
			assert.Equal(t, tc.retryAfter, responseHeader(response, "Retry-After"))
			assert.Contains(t, response.GetImmediateResponse().GetBody(), tc.says)
		})
	}
}

func TestValidateModelAvailabilityAsksToRetryForAnEngineThatFailedForGood(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "warm-1", Namespace: "default"},
		Status:     v1.PodStatus{PodIP: "10.0.0.1"},
	}
	for name, mockCache := range map[string]*MockCache{
		"carried": {modelClaimBindings: map[string]mockModelClaimBinding{
			"qwen": {pod: pod, state: constants.ModelClaimRoutingStateFailed},
		}},
		"not carried": {modelClaimStatuses: map[string]mockModelClaimStatus{
			"qwen": {phase: "Failed", reason: "EngineFailed"},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			mockCache.On("HasModel", "qwen").Return(false)
			server := &Server{cache: mockCache}

			_, response := server.validateModelAvailability("request-1", "qwen")

			require.NotNil(t, response)
			assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, response.GetImmediateResponse().GetStatus().GetCode())
			assert.Equal(t, "10", responseHeader(response, "Retry-After"))
			assert.Contains(t, response.GetImmediateResponse().GetBody(), "model qwen is failed")
			assert.Contains(t, response.GetImmediateResponse().GetBody(), "retry shortly")
		})
	}
}

func TestValidateModelAvailabilityDoesNotAskToRetryWhenWaitingDoesNotHelp(t *testing.T) {
	for _, status := range []mockModelClaimStatus{
		{phase: "Failed", reason: "InvalidEngineConfig"},
		{phase: "Pending", reason: "InvalidPerGPU"},
		// No card in the pool can hold the model, until the pool or the claim
		// is changed.
		{phase: "Pending", reason: "TooLargeForAnyCard"},
	} {
		t.Run(status.reason, func(t *testing.T) {
			mockCache := &MockCache{modelClaimStatuses: map[string]mockModelClaimStatus{"qwen": status}}
			mockCache.On("HasModel", "qwen").Return(false)
			server := &Server{cache: mockCache}

			_, response := server.validateModelAvailability("request-1", "qwen")

			require.NotNil(t, response)
			assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, response.GetImmediateResponse().GetStatus().GetCode())
			assert.Empty(t, responseHeader(response, "Retry-After"))
			body := response.GetImmediateResponse().GetBody()
			assert.Contains(t, body, "("+status.reason+")")
			assert.NotContains(t, body, "retry shortly")
		})
	}
}

func TestValidateModelAvailabilityStillRejectsAModelNoClaimServes(t *testing.T) {
	mockCache := &MockCache{modelClaimStatuses: map[string]mockModelClaimStatus{}}
	mockCache.On("HasModel", "qwen").Return(false)
	server := &Server{cache: mockCache}

	_, response := server.validateModelAvailability("request-1", "qwen")

	require.NotNil(t, response)
	assert.Equal(t, envoyTypePb.StatusCode_BadRequest, response.GetImmediateResponse().GetStatus().GetCode())
	assert.Contains(t, response.GetImmediateResponse().GetBody(), "model qwen does not exist")
}

func responseHeader(response *extProcPb.ProcessingResponse, key string) string {
	for _, option := range response.GetImmediateResponse().GetHeaders().GetSetHeaders() {
		if option.GetHeader().GetKey() == key {
			if len(option.GetHeader().GetRawValue()) > 0 {
				return string(option.GetHeader().GetRawValue())
			}
			return option.GetHeader().GetValue()
		}
	}
	return ""
}

func TestHandleRequestBody_ModelRPSNotConsumedOnRoutingFailure(t *testing.T) {
	mockCache := &MockCache{Cache: cache.NewForTest()}
	mockRouter := new(mockRouter)
	mockModelRL := &mockRateLimiter{}

	registerTestRouter(mockRouter)

	// Config profile enables model RPS checks.
	profileJSON := `{"defaultProfile":"rps-limited","profiles":{"rps-limited":{"requestsPerSecond":5}}}`
	podList := &utils.PodArray{
		Pods: []*v1.Pod{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "pod-a",
					Annotations: map[string]string{
						constants.ModelAnnoConfig: profileJSON,
					},
				},
				Status: v1.PodStatus{
					PodIP:      "1.2.3.4",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "pod-b",
					Annotations: map[string]string{
						constants.ModelAnnoConfig: profileJSON,
					},
				},
				Status: v1.PodStatus{
					PodIP:      "4.5.6.7",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
				},
			},
		},
	}

	mockCache.On("HasModel", "test-model").Return(true).Once()
	mockCache.On("ListPodsByModel", "test-model").Return(podList, nil).Once()
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()

	// enforceModelRPS atomically pre-charges (+1); routing then fails so the deferred
	// compensation refunds (-1). Both hit the counter of the resolved profile.
	mockModelRL.On("Incr", mock.Anything, "test-model_MODEL_RPS_CURRENT:rps-limited", int64(1)).Return(int64(1), nil).Once()
	mockModelRL.On("Incr", mock.Anything, "test-model_MODEL_RPS_CURRENT:rps-limited", int64(-1)).Return(int64(0), nil).Once()
	mockRouter.On("Route", mock.Anything, mock.Anything).Return("", errors.New("route selection failed")).Once()

	server := &Server{
		cache:            mockCache,
		modelRateLimiter: mockModelRL,
		gatewayClient:    nil, // not used for explicit routing strategy path
	}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{
				Body: []byte(`{"model":"test-model","messages":[{"role":"user","content":"test"}]}`),
			},
		},
	}

	routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
	routingCtx.ReqPath = PathChatCompletions
	routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(TestRouterAlgorithm)

	resp, _, _, term := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})

	assert.NotNil(t, resp)
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.Equal(t, int64(0), term, "failed routing path should not add request trace term")
	mockCache.AssertNotCalled(t, "AddRequestCount", mock.Anything, mock.Anything, mock.Anything)
	mockCache.AssertExpectations(t)
	mockRouter.AssertExpectations(t)
	mockModelRL.AssertExpectations(t)
}

// TestHandleRequestBody_ModelRPSCountedPerProfile checks that each config profile's
// requestsPerSecond counts only the requests that resolved to that profile.
func TestHandleRequestBody_ModelRPSCountedPerProfile(t *testing.T) {
	// The two-profile example from docs/source/production/model-deployment.rst,
	// without routingStrategy so that no router is needed.
	twoProfiles := `{"defaultProfile":"default","profiles":{` +
		`"default":{"requestsPerSecond":100},"batch":{"requestsPerSecond":20}}}`
	newServer := func(t *testing.T, profileJSON string) (*Server, *miniredis.Miniredis) {
		podList := &utils.PodArray{Pods: []*v1.Pod{{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "pod-a",
				Annotations: map[string]string{constants.ModelAnnoConfig: profileJSON},
			},
			Status: v1.PodStatus{
				PodIP:      "1.2.3.4",
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		}}}
		mockCache := &MockCache{Cache: cache.NewForTest()}
		mockCache.On("HasModel", "test-model").Return(true)
		mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
		mockCache.On("AddRequestCount", mock.Anything, mock.Anything, mock.Anything).Return(int64(1))
		// miniredis does not advance its clock by itself, so every request lands in
		// the same 1 s window.
		mr := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = client.Close() })
		return &Server{
			cache:            mockCache,
			modelRateLimiter: ratelimiter.NewRedisAccountRateLimiter("aibrix_model", client, time.Second),
		}, mr
	}
	// send sends one request with the config-profile header set to profile.
	send := func(s *Server, profile, requestID string) *extProcPb.ProcessingResponse {
		routingCtx := types.NewRoutingContext(context.Background(), "", "", "", requestID, "")
		routingCtx.ReqPath = PathChatCompletions
		routingCtx.ReqConfigProfile = profile
		req := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestBody{
				RequestBody: &extProcPb.HttpBody{
					Body:        []byte(`{"model":"test-model","messages":[{"role":"user","content":"test"}]}`),
					EndOfStream: true,
				},
			},
		}
		resp, _, _, _ := s.HandleRequestBody(context.Background(), routingCtx, requestID, req, utils.User{})
		return resp
	}
	// admitted sends n requests with the config-profile header set to profile and
	// returns how many were admitted.
	admitted := func(s *Server, profile string, n int) int {
		ok := 0
		for i := 0; i < n; i++ {
			if send(s, profile, fmt.Sprintf("%s-%d", profile, i)).GetImmediateResponse() == nil {
				ok++
			}
		}
		return ok
	}
	// refusedProfile sends one request that must be refused and returns the
	// x-aibrix-config-profile header of the response, or "" if it has none.
	refusedProfile := func(t *testing.T, s *Server, profile string) string {
		refused := send(s, profile, profile+"-refused").GetImmediateResponse()
		require.NotNil(t, refused)
		for _, h := range refused.GetHeaders().GetSetHeaders() {
			if h.GetHeader().GetKey() == HeaderAIBrixConfigProfile {
				return string(h.GetHeader().GetRawValue())
			}
		}
		return ""
	}

	t.Run("default traffic does not use up batch's limit", func(t *testing.T) {
		s, _ := newServer(t, twoProfiles)
		assert.Equal(t, 20, admitted(s, "default", 20))
		assert.Equal(t, 20, admitted(s, "batch", 20))
		assert.Equal(t, "", refusedProfile(t, s, "batch"))
	})
	t.Run("batch traffic does not use up default's limit", func(t *testing.T) {
		s, _ := newServer(t, twoProfiles)
		assert.Equal(t, 20, admitted(s, "batch", 20))
		assert.Equal(t, 100, admitted(s, "default", 100))
		assert.Equal(t, 0, admitted(s, "default", 1))
	})
	t.Run("unknown profile header counts against the default profile", func(t *testing.T) {
		s, mr := newServer(t, twoProfiles)
		assert.Equal(t, 100, admitted(s, "no-such-profile", 100))
		assert.Equal(t, 0, admitted(s, "default", 1))
		assert.Equal(t, []string{"aibrix_model:test-model_MODEL_RPS_CURRENT:default:1000:counter"}, mr.Keys())
	})
	t.Run("authoritative policy counts a profile header against the default profile", func(t *testing.T) {
		s, mr := newServer(t, `{"authoritativeRoutingPolicy":true,"defaultProfile":"default","profiles":{`+
			`"default":{"requestsPerSecond":100},"batch":{"requestsPerSecond":20}}}`)
		assert.Equal(t, 100, admitted(s, "batch", 100))
		assert.Equal(t, "", refusedProfile(t, s, "batch"))
		assert.Equal(t, []string{"aibrix_model:test-model_MODEL_RPS_CURRENT:default:1000:counter"}, mr.Keys())
	})
	t.Run("auto counts against the profile it selects", func(t *testing.T) {
		s, mr := newServer(t, `{"defaultProfile":"default","profiles":{"default":{"requestsPerSecond":100},`+
			`"batch":{"requestsPerSecond":20,"routingConfig":{"promptTokensGte":1}}}}`)
		assert.Equal(t, 20, admitted(s, "auto", 20))
		assert.Equal(t, "batch", refusedProfile(t, s, "auto"))
		assert.Equal(t, []string{"aibrix_model:test-model_MODEL_RPS_CURRENT:batch:1000:counter"}, mr.Keys())
	})
}

// TestHandleRequestBody_AsyncVideoJobWithoutRoutingStrategyGetsPinned guards against a
// regression where POST /v1/videos submitted without a routing-strategy header (the
// out-of-the-box default, and what the async example in docs/source/features/gateway-routing/omni-video.rst
// uses) fell into the RouterNotSet branch, which never calls SetTargetPod. That left
// registerVideoJobFromCreateResponse's routerCtx.TargetPod() call (see
// gateway_video_routing.go) blocking until the request's context was done, and the job
// never registered -- breaking all follow-up GET/DELETE calls for that job.
func TestHandleRequestBody_AsyncVideoJobWithoutRoutingStrategyGetsPinned(t *testing.T) {
	checkDefaultVideoRouting(t, PathVideos)
}

func TestHandleRequestBody_SyncVideoWithoutRoutingStrategyGetsPinned(t *testing.T) {
	checkDefaultVideoRouting(t, PathVideosSync)
}

func checkDefaultVideoRouting(t *testing.T, path string) {
	t.Helper()
	cache.InitForTest()
	routingalgorithms.Init()

	mockCache := &MockCache{Cache: cache.NewForTest()}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod-a", Namespace: "ns-a"},
		Status: v1.PodStatus{
			PodIP:      "1.2.3.4",
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
	podList := &utils.PodArray{Pods: []*v1.Pod{pod}}

	mockCache.On("HasModel", "wan2.1").Return(true)
	mockCache.On("ListPodsByModel", "wan2.1").Return(podList, nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "wan2.1").Return(int64(1))
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()

	server := &Server{cache: mockCache}

	body, contentType := buildMultipartForm(t, map[string]string{"model": "wan2.1", "prompt": "a cat"})
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: body},
		},
	}

	routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
	routingCtx.ReqPath = path
	routingCtx.ReqHeaders[contentTypeKey] = contentType
	// Deliberately no routing-strategy header: this is the RouterNotSet default.

	resp, model, stream, term := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})

	require.NotNil(t, resp)
	require.Nil(t, resp.GetImmediateResponse(), "video request must not be rejected")
	assert.Equal(t, "wan2.1", model)
	assert.False(t, stream)
	assert.Equal(t, int64(1), term)
	assert.Equal(t, routingalgorithms.RouterLeastRequest, routingCtx.Algorithm,
		"video requests must not stay on RouterNotSet's HTTPRoute passthrough")

	// TargetPod() must already be set -- it must not need to wait on ctx.Done() to unblock.
	done := make(chan *v1.Pod, 1)
	go func() { done <- routingCtx.TargetPod() }()
	select {
	case targetPod := <-done:
		require.NotNil(t, targetPod)
		assert.Equal(t, "pod-a", targetPod.Name)
	case <-time.After(time.Second):
		t.Fatal("TargetPod() blocked: the video request was never pinned to a pod")
	}

	foundTargetPod := false
	for _, h := range resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders() {
		if h.Header.Key == HeaderTargetPod {
			foundTargetPod = true
		}
	}
	assert.True(t, foundTargetPod, "HeaderTargetPod must be set so envoy pins the request to the recorded pod")
}

// TestHandleRequestBody_AsyncVideoJobSendsNoModeOverride: the create response has
// to be held whole so its backend id can be replaced, but that is arranged by the
// Videos route's EnvoyExtensionPolicy (response body Buffered). AIBrix leaves
// ext_proc's allow_mode_override disabled, so an override sent from here would
// be ignored and would only look as if buffering had been arranged.
func TestHandleRequestBody_AsyncVideoJobSendsNoModeOverride(t *testing.T) {
	cache.InitForTest()
	routingalgorithms.Init()

	mockCache := &MockCache{Cache: cache.NewForTest()}
	pod := readyPod("pod-a", "ns-a", "1.2.3.4")
	mockCache.On("HasModel", "wan2.1").Return(true)
	mockCache.On("ListPodsByModel", "wan2.1").Return(&utils.PodArray{Pods: []*v1.Pod{pod}}, nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "wan2.1").Return(int64(1))
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()

	server := &Server{cache: mockCache}

	body, contentType := buildMultipartForm(t, map[string]string{"model": "wan2.1", "prompt": "a cat"})
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: body},
		},
	}

	routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
	routingCtx.ReqPath = PathVideos
	routingCtx.ReqHeaders[contentTypeKey] = contentType
	routingCtx.ReqHeaders[methodKey] = http.MethodPost

	resp, _, _, _ := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})

	assert.Nil(t, resp.GetModeOverride())
}

// TestHandleRequestBody_LanguageRequestKeepsConfiguredResponseMode: a chat
// completion's response mode is the shared route's Streamed, and nothing in the
// request path may override it - buffering an SSE stream would hold every chunk
// back until the stream ended.
func TestHandleRequestBody_LanguageRequestKeepsConfiguredResponseMode(t *testing.T) {
	cache.InitForTest()
	routingalgorithms.Init()

	mockCache := &MockCache{Cache: cache.NewForTest()}
	pod := readyPod("pod-a", "ns-a", "1.2.3.4")
	mockCache.On("HasModel", "llama").Return(true)
	mockCache.On("ListPodsByModel", "llama").Return(&utils.PodArray{Pods: []*v1.Pod{pod}}, nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "llama").Return(int64(1))
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()

	server := &Server{cache: mockCache}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: []byte(`{"model":"llama","messages":[{"role":"user","content":"hi"}]}`)},
		},
	}

	routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
	routingCtx.ReqPath = PathChatCompletions
	routingCtx.ReqHeaders[methodKey] = http.MethodPost

	resp, _, _, _ := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})

	assert.Nil(t, resp.GetModeOverride())
}

// TestHandleRequestBody_MessagesAndAudioReachABackendPod is the request half of
// the reserved routes for these endpoints: once Envoy hands their bodies to
// ext_proc, the model has to come out of the right parser and select a pod. The
// query-string variants matter because HTTP/2 :path carries the query.
func TestHandleRequestBody_MessagesAndAudioReachABackendPod(t *testing.T) {
	audioBody, audioContentType := buildMultipartForm(t, map[string]string{"model": "llama"})
	imageEditBody, imageEditContentType := buildMultipartFormWithFile(t,
		map[string]string{"model": "llama", "prompt": "add a hat"}, "image", "cat.png", []byte("\x89PNG not a real image"))
	messagesBody := []byte(`{"model":"llama","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)

	tests := []struct {
		name        string
		path        string
		body        []byte
		contentType string
	}{
		{"messages", PathMessages, messagesBody, "application/json"},
		{"messages with query string", PathMessages + "?beta=true", messagesBody, "application/json"},
		{"audio transcriptions", PathAudioTranscriptions, audioBody, audioContentType},
		{"audio transcriptions with query string", PathAudioTranscriptions + "?foo=bar", audioBody, audioContentType},
		{"audio translations", PathAudioTranslations, audioBody, audioContentType},
		{"audio translations with query string", PathAudioTranslations + "?foo=bar", audioBody, audioContentType},
		{"image edits", PathImagesEdits, imageEditBody, imageEditContentType},
		{"image edits with query string", PathImagesEdits + "?foo=bar", imageEditBody, imageEditContentType},
	}

	cache.InitForTest()
	routingalgorithms.Init()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCache := &MockCache{Cache: cache.NewForTest()}
			pod := readyPod("pod-a", "ns-a", "1.2.3.4")
			mockCache.On("HasModel", "llama").Return(true)
			mockCache.On("ListPodsByModel", "llama").Return(&utils.PodArray{Pods: []*v1.Pod{pod}}, nil)
			mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "llama").Return(int64(1))
			mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
				Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()

			server := &Server{cache: mockCache}

			req := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_RequestBody{
					RequestBody: &extProcPb.HttpBody{Body: tt.body},
				},
			}

			routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
			routingCtx.ReqPath = tt.path
			routingCtx.ReqHeaders[contentTypeKey] = tt.contentType
			routingCtx.ReqHeaders[methodKey] = http.MethodPost
			routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(routingalgorithms.RouterLeastRequest)

			resp, model, _, _ := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})

			require.NotNil(t, resp)
			require.Nil(t, resp.GetImmediateResponse(), "the request must not be rejected")
			assert.Equal(t, "llama", model)

			var targetPod string
			for _, h := range resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders() {
				if h.Header.Key == HeaderTargetPod {
					targetPod = string(h.Header.RawValue)
				}
			}
			assert.Equal(t, "1.2.3.4:8000", targetPod)
		})
	}
}

// TestHandleRequestBody_ToolChoiceShapesThePromptTextOnSGLang: SGLang renders no tools for
// tool_choice "none" and only the named tool for a named choice, so the gateway applies the same
// rule when the model's pods are SGLang. vLLM renders every tool, so its prompt text keeps them.
func TestHandleRequestBody_ToolChoiceShapesThePromptTextOnSGLang(t *testing.T) {
	cache.InitForTest()
	routingalgorithms.Init()

	const (
		tools    = `"tools":[{"type":"function","function":{"name":"f"}},{"type":"function","function":{"name":"g"}}]`
		messages = `"messages":[{"role":"user","content":"A"}]`
	)
	for _, tc := range []struct {
		name, engine, choice string
		wantTools            string // the tools the prompt text keeps; "" for none
	}{
		{"sglang none", "sglang", `"none"`, ""},
		{"sglang named", "sglang", `{"type":"function","function":{"name":"g"}}`, `"tools":[{"function":{"name":"g"},"type":"function"}]`},
		{"sglang auto", "sglang", `"auto"`, `"tools":[{"function":{"name":"f"},"type":"function"},{"function":{"name":"g"},"type":"function"}]`},
		{"vllm none", "vllm", `"none"`, `"tools":[{"function":{"name":"f"},"type":"function"},{"function":{"name":"g"},"type":"function"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockCache := &MockCache{Cache: cache.NewForTest()}
			pod := readyPod("pod-a", "ns-a", "1.2.3.4")
			pod.Labels = map[string]string{constants.ModelLabelEngine: tc.engine}
			mockCache.On("HasModel", "chat").Return(true)
			mockCache.On("ListPodsByModel", "chat").Return(&utils.PodArray{Pods: []*v1.Pod{pod}}, nil)
			mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "chat").Return(int64(1))
			mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
				Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()
			server := &Server{cache: mockCache}

			body := []byte(`{"model":"chat",` + messages + `,` + tools + `,"tool_choice":` + tc.choice + `}`)
			req := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{Body: body}},
			}
			routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
			routingCtx.ReqPath = PathChatCompletions
			routingCtx.ReqHeaders[contentTypeKey] = "application/json"
			routingCtx.ReqHeaders[methodKey] = http.MethodPost
			routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(routingalgorithms.RouterLeastRequest)

			resp, _, _, _ := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})
			require.NotNil(t, resp)
			require.Nil(t, resp.GetImmediateResponse(), "the request must not be rejected")
			assert.Equal(t, tc.engine, routingCtx.Engine)

			want := `"messages":[{"content":"A","role":"user"}`
			if tc.wantTools != "" {
				want = tc.wantTools + "," + want
			}
			assert.Equal(t, want, routingCtx.PrefixMatchText)
		})
	}
}

// TestHandleRequestBody_ScoreReachesABackendPodUnchanged: a /v1/score request is routed
// on its model like any other, and the body is forwarded byte for byte, so SGLang's
// scoring options and any field the gateway does not know reach the engine.
func TestHandleRequestBody_ScoreReachesABackendPodUnchanged(t *testing.T) {
	cache.InitForTest()
	routingalgorithms.Init()

	mockCache := &MockCache{Cache: cache.NewForTest()}
	pod := readyPod("pod-a", "ns-a", "1.2.3.4")
	mockCache.On("HasModel", "scorer").Return(true)
	mockCache.On("ListPodsByModel", "scorer").Return(&utils.PodArray{Pods: []*v1.Pod{pod}}, nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "scorer").Return(int64(1))
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()

	server := &Server{cache: mockCache}

	body := []byte(`{"model":"scorer","query":"rank these","items":["a<sep>b<sep>"],"score_extraction_token":"<sep>","label_token_ids":[[9454],[2753]],"x_future_option":{"k":1}}`)
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: body},
		},
	}

	routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
	routingCtx.ReqPath = PathScore + "?api-version=1"
	routingCtx.ReqHeaders[contentTypeKey] = "application/json"
	routingCtx.ReqHeaders[methodKey] = http.MethodPost
	routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(routingalgorithms.RouterLeastRequest)

	resp, model, stream, _ := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})

	require.NotNil(t, resp)
	require.Nil(t, resp.GetImmediateResponse(), "the request must not be rejected")
	assert.Equal(t, "scorer", model)
	assert.False(t, stream)
	// The plain prompt text holds every string and number of the prompt fields, in key order.
	// "label_token_ids" is a parameter (the tokens whose logits are read), not prompt text.
	assert.Equal(t, "rank these\na<sep>b<sep>", routingCtx.Message)

	common := resp.GetRequestBody().GetResponse()
	assert.Nil(t, common.GetBodyMutation(), "unchanged body must pass through without a BodyMutation")
	assert.Equal(t, body, routingCtx.ReqBody)
	var targetPod string
	for _, h := range common.GetHeaderMutation().GetSetHeaders() {
		if h.Header.Key == HeaderTargetPod {
			targetPod = string(h.Header.RawValue)
		}
	}
	assert.Equal(t, "1.2.3.4:8000", targetPod)
}

// TestHandleRequestBody_AudioSpeechReachesABackendPodUnchanged: a /v1/audio/speech request is
// routed on its model like any other JSON request, and the body is forwarded byte for byte, so
// the engine's speech options and any field the gateway does not know reach the engine.
func TestHandleRequestBody_AudioSpeechReachesABackendPodUnchanged(t *testing.T) {
	cache.InitForTest()
	routingalgorithms.Init()

	mockCache := &MockCache{Cache: cache.NewForTest()}
	pod := readyPod("pod-a", "ns-a", "1.2.3.4")
	mockCache.On("HasModel", "tts-1").Return(true)
	mockCache.On("ListPodsByModel", "tts-1").Return(&utils.PodArray{Pods: []*v1.Pod{pod}}, nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "tts-1").Return(int64(1))
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()

	server := &Server{cache: mockCache}

	body := []byte(`{"model":"tts-1","input":"Hello world","voice":"alloy","response_format":"wav","instructions":"excited","x_future_option":{"k":1}}`)
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: body},
		},
	}

	routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
	routingCtx.ReqPath = PathAudioSpeech + "?api-version=1"
	routingCtx.ReqHeaders[contentTypeKey] = "application/json"
	routingCtx.ReqHeaders[methodKey] = http.MethodPost
	routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(routingalgorithms.RouterLeastRequest)

	resp, model, stream, _ := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})

	require.NotNil(t, resp)
	require.Nil(t, resp.GetImmediateResponse(), "the request must not be rejected")
	assert.Equal(t, "tts-1", model)
	assert.False(t, stream)
	assert.Equal(t, "excited\nHello world", routingCtx.Message)

	common := resp.GetRequestBody().GetResponse()
	assert.Nil(t, common.GetBodyMutation(), "unchanged body must pass through without a BodyMutation")
	assert.Equal(t, body, routingCtx.ReqBody)
	var targetPod string
	for _, h := range common.GetHeaderMutation().GetSetHeaders() {
		if h.Header.Key == HeaderTargetPod {
			targetPod = string(h.Header.RawValue)
		}
	}
	assert.Equal(t, "1.2.3.4:8000", targetPod)
}

// TestHandleRequestBody_AudioGenerateReachesABackendPodUnchanged: a /v1/audio/generate request is
// routed on its model like a speech request, and the body is forwarded byte for byte, so the
// generation options and any field the gateway does not know reach the engine.
func TestHandleRequestBody_AudioGenerateReachesABackendPodUnchanged(t *testing.T) {
	cache.InitForTest()
	routingalgorithms.Init()

	mockCache := &MockCache{Cache: cache.NewForTest()}
	pod := readyPod("pod-a", "ns-a", "1.2.3.4")
	mockCache.On("HasModel", "stable-audio").Return(true)
	mockCache.On("ListPodsByModel", "stable-audio").Return(&utils.PodArray{Pods: []*v1.Pod{pod}}, nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "stable-audio").Return(int64(1))
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()

	server := &Server{cache: mockCache}

	body := []byte(`{"model":"stable-audio","input":"The sound of rain","audio_length":10,"negative_prompt":"low quality","seed":42,"x_future_option":{"k":1}}`)
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: body},
		},
	}

	routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
	routingCtx.ReqPath = PathAudioGenerate + "?api-version=1"
	routingCtx.ReqHeaders[contentTypeKey] = "application/json"
	routingCtx.ReqHeaders[methodKey] = http.MethodPost
	routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(routingalgorithms.RouterLeastRequest)

	resp, model, stream, _ := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})

	require.NotNil(t, resp)
	require.Nil(t, resp.GetImmediateResponse(), "the request must not be rejected")
	assert.Equal(t, "stable-audio", model)
	assert.False(t, stream)
	assert.Equal(t, "The sound of rain", routingCtx.Message)

	common := resp.GetRequestBody().GetResponse()
	assert.Nil(t, common.GetBodyMutation(), "unchanged body must pass through without a BodyMutation")
	assert.Equal(t, body, routingCtx.ReqBody)
	var targetPod string
	for _, h := range common.GetHeaderMutation().GetSetHeaders() {
		if h.Header.Key == HeaderTargetPod {
			targetPod = string(h.Header.RawValue)
		}
	}
	assert.Equal(t, "1.2.3.4:8000", targetPod)
}

// TestHandleRequestBody_AudioSpeechBatchReachesABackendPodUnchanged: a /v1/audio/speech/batch
// request is routed on its top-level model, and the body is forwarded byte for byte, so the
// shared defaults, per-item overrides and reference clips all reach the engine as sent.
func TestHandleRequestBody_AudioSpeechBatchReachesABackendPodUnchanged(t *testing.T) {
	cache.InitForTest()
	routingalgorithms.Init()

	mockCache := &MockCache{Cache: cache.NewForTest()}
	pod := readyPod("pod-a", "ns-a", "1.2.3.4")
	mockCache.On("HasModel", "tts-1").Return(true)
	mockCache.On("ListPodsByModel", "tts-1").Return(&utils.PodArray{Pods: []*v1.Pod{pod}}, nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "tts-1").Return(int64(1))
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()

	server := &Server{cache: mockCache}

	body := []byte(`{"model":"tts-1","voice":"default","response_format":"wav","items":[{"input":"First sentence."},{"input":"Second sentence.","speed":1.1},{"input":"Use a reference clip.","ref_audio":"https://example.com/prompt.wav","ref_text":"We asked twenty people."}]}`)
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: body},
		},
	}

	routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
	routingCtx.ReqPath = PathAudioSpeechBatch + "?api-version=1"
	routingCtx.ReqHeaders[contentTypeKey] = "application/json"
	routingCtx.ReqHeaders[methodKey] = http.MethodPost
	routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(routingalgorithms.RouterLeastRequest)

	resp, model, stream, _ := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})

	require.NotNil(t, resp)
	require.Nil(t, resp.GetImmediateResponse(), "the request must not be rejected")
	assert.Equal(t, "tts-1", model)
	assert.False(t, stream)
	assert.Equal(t, "First sentence.\nSecond sentence.\n1.1\nUse a reference clip.\nhttps://example.com/prompt.wav\nWe asked twenty people.", routingCtx.Message)

	common := resp.GetRequestBody().GetResponse()
	assert.Nil(t, common.GetBodyMutation(), "unchanged body must pass through without a BodyMutation")
	assert.Equal(t, body, routingCtx.ReqBody)
	var targetPod string
	for _, h := range common.GetHeaderMutation().GetSetHeaders() {
		if h.Header.Key == HeaderTargetPod {
			targetPod = string(h.Header.RawValue)
		}
	}
	assert.Equal(t, "1.2.3.4:8000", targetPod)
}

// TestHandleRequestBody_ChatCompletionsBatchReachesABackendPodUnchanged: a
// /v1/chat/completions/batch request is routed on its top-level model, and the body is forwarded
// byte for byte, so every conversation and sampling option reaches the engine as sent.
func TestHandleRequestBody_ChatCompletionsBatchReachesABackendPodUnchanged(t *testing.T) {
	cache.InitForTest()
	routingalgorithms.Init()

	mockCache := &MockCache{Cache: cache.NewForTest()}
	pod := readyPod("pod-a", "ns-a", "1.2.3.4")
	mockCache.On("HasModel", "chat-model").Return(true)
	mockCache.On("ListPodsByModel", "chat-model").Return(&utils.PodArray{Pods: []*v1.Pod{pod}}, nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "chat-model").Return(int64(1))
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()

	server := &Server{cache: mockCache}

	body := []byte(`{"model":"chat-model","max_tokens":32,"temperature":0,"messages":[[{"role":"user","content":"What is the capital of France?"}],[{"role":"system","content":"Be brief."},{"role":"user","content":"What is the capital of Japan?"}]]}`)
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: body},
		},
	}

	routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
	routingCtx.ReqPath = PathChatCompletionsBatch + "?api-version=1"
	routingCtx.ReqHeaders[contentTypeKey] = "application/json"
	routingCtx.ReqHeaders[methodKey] = http.MethodPost
	routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(routingalgorithms.RouterLeastRequest)

	resp, model, stream, _ := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})

	require.NotNil(t, resp)
	require.Nil(t, resp.GetImmediateResponse(), "the request must not be rejected")
	assert.Equal(t, "chat-model", model)
	assert.False(t, stream)
	assert.Equal(t, "What is the capital of France?\nuser\nBe brief.\nsystem\nWhat is the capital of Japan?\nuser", routingCtx.Message)

	common := resp.GetRequestBody().GetResponse()
	assert.Nil(t, common.GetBodyMutation(), "unchanged body must pass through without a BodyMutation")
	assert.Equal(t, body, routingCtx.ReqBody)
	var targetPod string
	for _, h := range common.GetHeaderMutation().GetSetHeaders() {
		if h.Header.Key == HeaderTargetPod {
			targetPod = string(h.Header.RawValue)
		}
	}
	assert.Equal(t, "1.2.3.4:8000", targetPod)
}

// TestHandleRequestBody_ChatCompletionsBatchRejectsPDRouting: the PD router rewrites a single
// conversation's messages into a prefill and a decode request, which a list of conversations
// cannot go through, so the strategy is refused instead of producing a malformed prefill body.
func TestHandleRequestBody_ChatCompletionsBatchRejectsPDRouting(t *testing.T) {
	cache.InitForTest()
	routingalgorithms.Init()

	mockCache := &MockCache{Cache: cache.NewForTest()}
	pod := readyPod("pod-a", "ns-a", "1.2.3.4")
	mockCache.On("HasModel", "chat-model").Return(true)
	mockCache.On("ListPodsByModel", "chat-model").Return(&utils.PodArray{Pods: []*v1.Pod{pod}}, nil)

	server := &Server{cache: mockCache}

	body := []byte(`{"model":"chat-model","messages":[[{"role":"user","content":"Hi"}]]}`)
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: body},
		},
	}

	routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
	routingCtx.ReqPath = PathChatCompletionsBatch
	routingCtx.ReqHeaders[contentTypeKey] = "application/json"
	routingCtx.ReqHeaders[methodKey] = http.MethodPost
	routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(routingalgorithms.RouterPD)

	resp, _, _, _ := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})

	require.NotNil(t, resp)
	require.NotNil(t, resp.GetImmediateResponse(), "the request must be rejected")
	assert.Equal(t, envoyTypePb.StatusCode_BadRequest, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.Contains(t, resp.GetImmediateResponse().GetBody(), "is not supported for endpoint '/v1/chat/completions/batch'")
}

// registerTestRouter registers the shared TestRouterAlgorithm mock router so a
// request can be routed with it. Idempotent across tests.
func registerTestRouter(mockRouter *mockRouter) {
	mockRouterProvider := func() (types.Router, error) {
		return mockRouter, nil
	}
	routingalgorithms.Register(TestRouterAlgorithm, mockRouterProvider)
	routingalgorithms.Init()
}

// routingStrategyHeaderFromResponse reads the routing-strategy from the
// request-header mutation that HandleRequestBody sets on the upstream request.
// The gateway propagates the resolved strategy to the backend via a request-header
// mutation (not an HTTP response header), which is why it is read from RequestBody.
func routingStrategyHeaderFromResponse(resp *extProcPb.ProcessingResponse) string {
	headers := resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders()
	for _, h := range headers {
		if h.Header.Key == HeaderRoutingStrategy {
			return string(h.Header.RawValue)
		}
	}
	return ""
}

// configProfilePods builds two ready pods carrying the given model.aibrix.ai/config
// annotation. Two pods are used so selectTargetPod goes through the routing
// algorithm instead of the single-pod shortcut.
func configProfilePods(anno string) []*v1.Pod {
	return []*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "pod-a",
				Namespace:   "default",
				Labels:      map[string]string{"environment": "online"},
				Annotations: map[string]string{constants.ModelAnnoConfig: anno},
			},
			Status: v1.PodStatus{
				PodIP:      "1.2.3.4",
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "pod-b",
				Namespace:   "default",
				Labels:      map[string]string{"environment": "online"},
				Annotations: map[string]string{constants.ModelAnnoConfig: anno},
			},
			Status: v1.PodStatus{
				PodIP:      "4.5.6.7",
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		},
	}
}

// TestHandleRequestBody_LockedRoutingStrategy verifies the routing-strategy
// precedence chain end to end: a model-wide lockedRoutingStrategy wins over the
// routing-strategy header; an invalid locked value is rejected; and the header
// still wins over the profile when no lock is set.
func TestHandleRequestBody_LockedRoutingStrategy(t *testing.T) {
	tests := []struct {
		name           string
		profileJSON    string
		headerValue    string
		configProfile  string
		externalFilter string
		wantStrategy   string // expected routing-strategy response header; empty when routing is expected to fail
		wantStatus     envoyTypePb.StatusCode
	}{
		{
			name:         "locked strategy wins over header",
			profileJSON:  `{"lockedRoutingStrategy":"test-router","defaultProfile":"default","profiles":{"default":{"routingStrategy":"least-request"}}}`,
			headerValue:  "least-request",
			wantStrategy: "test-router",
			wantStatus:   envoyTypePb.StatusCode_OK,
		},
		{
			name:         "locked strategy applies without a resolvable profile",
			profileJSON:  `{"lockedRoutingStrategy":"test-router","profiles":{"burst":{"routingStrategy":"least-request"}}}`,
			headerValue:  "least-request",
			wantStrategy: "test-router",
			wantStatus:   envoyTypePb.StatusCode_OK,
		},
		{
			name:        "invalid locked strategy is rejected",
			profileJSON: `{"lockedRoutingStrategy":"invalid-strategy","profiles":{"default":{"routingStrategy":"test-router"}}}`,
			headerValue: string(TestRouterAlgorithm),
			wantStatus:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			name:         "header wins without a locked strategy",
			profileJSON:  `{"profiles":{"default":{"routingStrategy":"least-request"}}}`,
			headerValue:  string(TestRouterAlgorithm),
			wantStrategy: "test-router",
			wantStatus:   envoyTypePb.StatusCode_OK,
		},
		{
			name:           "authoritative policy ignores named profile and external filter",
			profileJSON:    `{"authoritativeRoutingPolicy":true,"defaultProfile":"default","profiles":{"default":{"routingStrategy":"test-router"},"batch":{"routingStrategy":"least-request"}}}`,
			headerValue:    "least-request",
			configProfile:  "batch",
			externalFilter: "environment=batch",
			wantStrategy:   "test-router",
			wantStatus:     envoyTypePb.StatusCode_OK,
		},
		{
			name:           "authoritative policy ignores auto profile and external filter",
			profileJSON:    `{"authoritativeRoutingPolicy":true,"defaultProfile":"default","profiles":{"default":{"routingStrategy":"test-router"},"batch":{"routingStrategy":"least-request","routingConfig":{"promptTokensGte":1}}}}`,
			headerValue:    "least-request",
			configProfile:  "auto",
			externalFilter: "environment=batch",
			wantStrategy:   "test-router",
			wantStatus:     envoyTypePb.StatusCode_OK,
		},
		{
			name:           "authoritative policy preserves locked strategy precedence",
			profileJSON:    `{"authoritativeRoutingPolicy":true,"lockedRoutingStrategy":"test-router","defaultProfile":"default","profiles":{"default":{"routingStrategy":"least-request"},"batch":{"routingStrategy":"random"}}}`,
			headerValue:    "least-request",
			configProfile:  "batch",
			externalFilter: "environment=batch",
			wantStrategy:   "test-router",
			wantStatus:     envoyTypePb.StatusCode_OK,
		},
		{
			name:           "external filter still applies when request overrides are enabled",
			profileJSON:    `{"defaultProfile":"default","profiles":{"default":{"routingStrategy":"test-router"}}}`,
			headerValue:    "test-router",
			externalFilter: "environment=batch",
			wantStatus:     envoyTypePb.StatusCode_ServiceUnavailable,
		},
		{
			name:           "matching external filter is preserved when request overrides are enabled",
			profileJSON:    `{"defaultProfile":"default","profiles":{"default":{"routingStrategy":"test-router"}}}`,
			headerValue:    "test-router",
			externalFilter: "environment=online",
			wantStrategy:   "test-router",
			wantStatus:     envoyTypePb.StatusCode_OK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCache := &MockCache{Cache: cache.NewForTest()}
			mockRouter := new(mockRouter)
			registerTestRouter(mockRouter)

			podList := &utils.PodArray{Pods: configProfilePods(tt.profileJSON)}

			mockCache.On("HasModel", "test-model").Return(true)
			mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
			mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
				Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()
			if tt.wantStatus == envoyTypePb.StatusCode_OK {
				mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "test-model").Return(int64(1))
				mockRouter.On("Route", mock.Anything, mock.Anything).Return("1.2.3.4:8000", nil).Once()
			}

			server := &Server{cache: mockCache}

			req := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_RequestBody{
					RequestBody: &extProcPb.HttpBody{
						Body: []byte(`{"model":"test-model","messages":[{"role":"user","content":"test"}]}`),
					},
				},
			}

			routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
			routingCtx.ReqPath = PathChatCompletions
			routingCtx.ReqHeaders[HeaderRoutingStrategy] = tt.headerValue
			routingCtx.ReqHeaders[HeaderExternalFilter] = tt.externalFilter
			routingCtx.ReqConfigProfile = tt.configProfile

			resp, _, _, term := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})

			require.NotNil(t, resp)
			if tt.wantStatus == envoyTypePb.StatusCode_OK {
				assert.Nil(t, resp.GetImmediateResponse(), "successful routing should not return an immediate response")
				assert.Equal(t, tt.wantStrategy, routingStrategyHeaderFromResponse(resp))
				mockRouter.AssertCalled(t, "Route", mock.Anything, mock.Anything)
			} else {
				assert.Equal(t, tt.wantStatus, resp.GetImmediateResponse().GetStatus().GetCode())
				assert.Equal(t, int64(0), term)
				mockRouter.AssertNotCalled(t, "Route", mock.Anything, mock.Anything)
			}
			mockCache.AssertExpectations(t)
			mockRouter.AssertExpectations(t)
		})
	}
}

func immediateHeaderFromResponse(resp *extProcPb.ProcessingResponse, key string) string {
	if imm := resp.GetImmediateResponse(); imm != nil && imm.GetHeaders() != nil {
		for _, h := range imm.GetHeaders().GetSetHeaders() {
			if h.Header != nil && strings.EqualFold(h.Header.Key, key) {
				return string(h.Header.RawValue)
			}
		}
	}
	return ""
}

func TestHandleRequestBody_RejectPDRouting(t *testing.T) {
	mockPDRouter := new(mockRouter)
	routingalgorithms.Register(routingalgorithms.RouterPD, func() (types.Router, error) {
		return mockPDRouter, nil
	})
	routingalgorithms.Init()

	tests := []struct {
		name          string
		reqPath       string
		requestBody   string
		headerValue   string
		ingressEngine string
		configProfile string
		profileJSON   string
		wantReject    bool
		wantErrCode   string
		wantErrType   string
		wantErrMsg    string
	}{
		{
			name:        "responses with pd header and default engine is accepted",
			reqPath:     PathResponses,
			requestBody: `{"model":"test-model","input":"test"}`,
			headerValue: "pd",
			wantReject:  false,
		},
		{
			name:          "responses with pd header and sglang engine is accepted",
			reqPath:       PathResponses,
			requestBody:   `{"model":"test-model","input":"test"}`,
			headerValue:   "pd",
			ingressEngine: EngineSGLang,
			wantReject:    false,
		},
		{
			name:          "responses with pd header and trtllm engine is rejected",
			reqPath:       PathResponses,
			requestBody:   `{"model":"test-model","input":"test"}`,
			headerValue:   "pd",
			ingressEngine: EngineTRTLLM,
			wantReject:    true,
			wantErrCode:   ErrorCodeUnsupportedRoutingStrategy,
			wantErrType:   util.ErrorTypeInvalidRequest,
			wantErrMsg:    "routing strategy 'pd' is not supported for endpoint '/v1/responses' with engine 'trtllm'",
		},
		{
			name:        "messages with pd header is rejected",
			reqPath:     PathMessages,
			requestBody: `{"model":"test-model","messages":[{"role":"user","content":"test"}]}`,
			headerValue: "pd",
			wantReject:  true,
			wantErrCode: ErrorCodeUnsupportedRoutingStrategy,
			wantErrType: util.ErrorTypeInvalidRequest,
			wantErrMsg:  "routing strategy 'pd' is not supported for endpoint '/v1/messages'",
		},
		{
			name:        "embeddings with pd header is rejected",
			reqPath:     PathEmbeddings,
			requestBody: `{"model":"test-model","input":"test"}`,
			headerValue: "pd",
			wantReject:  true,
			wantErrCode: ErrorCodeUnsupportedRoutingStrategy,
			wantErrType: util.ErrorTypeInvalidRequest,
			wantErrMsg:  "routing strategy 'pd' is not supported for endpoint '/v1/embeddings'",
		},
		{
			name:        "responses with query string and pd header is accepted",
			reqPath:     PathResponses + "?stream=true",
			requestBody: `{"model":"test-model","input":"test"}`,
			headerValue: "pd",
			wantReject:  false,
		},
		{
			name:          "embeddings with pd from model profile is rejected",
			reqPath:       PathEmbeddings,
			requestBody:   `{"model":"test-model","input":"test"}`,
			configProfile: "pd-profile",
			profileJSON:   `{"defaultProfile":"default","profiles":{"pd-profile":{"routingStrategy":"pd"},"default":{"routingStrategy":"test-router"}}}`,
			wantReject:    true,
			wantErrCode:   ErrorCodeUnsupportedRoutingStrategy,
			wantErrType:   util.ErrorTypeInvalidRequest,
			wantErrMsg:    "routing strategy 'pd' is not supported for endpoint '/v1/embeddings'",
		},
		{
			name:        "rerank with locked pd profile is rejected",
			reqPath:     PathRerank,
			requestBody: `{"model":"test-model","query":"q","documents":["d1"]}`,
			headerValue: "test-router", // locked profile should take precedence
			profileJSON: `{"lockedRoutingStrategy":"pd","defaultProfile":"default","profiles":{"default":{"routingStrategy":"test-router"}}}`,
			wantReject:  true,
			wantErrCode: ErrorCodeUnsupportedRoutingStrategy,
			wantErrType: util.ErrorTypeInvalidRequest,
			wantErrMsg:  "routing strategy 'pd' is not supported for endpoint '/v1/rerank'",
		},
		{
			name:        "chat completions with pd header is accepted",
			reqPath:     PathChatCompletions,
			requestBody: `{"model":"test-model","messages":[{"role":"user","content":"test"}]}`,
			headerValue: "pd",
			wantReject:  false,
		},
		{
			name:        "completions with pd header is accepted",
			reqPath:     PathCompletions,
			requestBody: `{"model":"test-model","prompt":"test"}`,
			headerValue: "pd",
			wantReject:  false,
		},
		{
			name:        "responses with non-pd test-router is accepted",
			reqPath:     PathResponses,
			requestBody: `{"model":"test-model","input":"test"}`,
			headerValue: "test-router",
			wantReject:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCache := &MockCache{Cache: cache.NewForTest()}
			mockRouter := new(mockRouter)
			registerTestRouter(mockRouter)
			routingalgorithms.Register(routingalgorithms.RouterPD, func() (types.Router, error) {
				return mockRouter, nil
			})
			routingalgorithms.Init()

			profileJSON := tt.profileJSON
			if profileJSON == "" {
				profileJSON = `{"defaultProfile":"default","profiles":{"default":{"routingStrategy":"test-router"}}}`
			}
			pods := configProfilePods(profileJSON)
			if tt.ingressEngine != "" {
				for _, pod := range pods {
					pod.Labels[constants.ModelLabelEngine] = tt.ingressEngine
				}
			}
			podList := &utils.PodArray{Pods: pods}

			mockCache.On("HasModel", "test-model").Return(true)
			mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
			mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
				Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()

			if !tt.wantReject {
				mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "test-model").Return(int64(1)).Maybe()
				mockRouter.On("Route", mock.Anything, mock.Anything).Return("1.2.3.4:8000", nil).Maybe()
			}

			server := &Server{cache: mockCache}

			req := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_RequestBody{
					RequestBody: &extProcPb.HttpBody{
						Body: []byte(tt.requestBody),
					},
				},
			}

			routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
			routingCtx.ReqPath = tt.reqPath
			if tt.headerValue != "" {
				routingCtx.ReqHeaders[HeaderRoutingStrategy] = tt.headerValue
			}
			routingCtx.ReqConfigProfile = tt.configProfile

			resp, _, _, term := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})

			require.NotNil(t, resp)
			if tt.wantReject {
				imm := resp.GetImmediateResponse()
				require.NotNil(t, imm, "rejected request must return an immediate response")
				assert.Equal(t, envoyTypePb.StatusCode_BadRequest, imm.GetStatus().GetCode())
				assert.Equal(t, int64(0), term)

				var errResp map[string]map[string]interface{}
				require.NoError(t, json.Unmarshal([]byte(imm.GetBody()), &errResp))
				errObj, ok := errResp["error"]
				require.True(t, ok)
				assert.Equal(t, tt.wantErrCode, errObj["code"])
				assert.Equal(t, tt.wantErrType, errObj["type"])
				assert.Equal(t, tt.wantErrMsg, errObj["message"])

				assert.Equal(t, "true", immediateHeaderFromResponse(resp, HeaderErrorRouting))

				mockRouter.AssertNotCalled(t, "Route", mock.Anything, mock.Anything)
				mockCache.AssertNotCalled(t, "AddRequestCount", mock.Anything, mock.Anything, mock.Anything)
			} else {
				if resp.GetImmediateResponse() != nil {
					assert.NotEqual(t, envoyTypePb.StatusCode_BadRequest, resp.GetImmediateResponse().GetStatus().GetCode(),
						"accepted request must not be rejected with 400: %s", resp.GetImmediateResponse().GetBody())
				}
			}
		})
	}
}

// The routing time of a PD request ends when its prefill leg starts, because the PD router
// sends that leg from inside Route. A weighted strategy that resolves to pd must be timed
// the same way as the bare strategy. Any other strategy keeps the plain routing delay, even
// with PrefillStartTime set, which only the PD router does.
func TestHandleRequestBody_PDRoutingTimeEndsAtPrefillStart(t *testing.T) {
	const prefillOffset = 10 * time.Millisecond

	for _, tt := range []struct {
		strategy  string
		algorithm types.RoutingAlgorithm
	}{
		{strategy: "pd", algorithm: routingalgorithms.RouterPD},
		{strategy: "pd:1,least-request:1", algorithm: routingalgorithms.RouterPD},
		{strategy: string(routingalgorithms.RouterSLOLeastLoad), algorithm: routingalgorithms.RouterSLOLeastLoad},
	} {
		t.Run(tt.strategy, func(t *testing.T) {
			mockCache := &MockCache{Cache: cache.NewForTest()}
			strategyRouter := new(mockRouter)
			routingalgorithms.Register(tt.algorithm, func() (types.Router, error) {
				return strategyRouter, nil
			})
			routingalgorithms.Init()
			logs := captureKlog(t, "0")

			pods := []*v1.Pod{readyPod("pod-a", "ns-a", "1.2.3.4")}
			mockCache.On("HasModel", "test-model").Return(true)
			mockCache.On("ListPodsByModel", "test-model").Return(&utils.PodArray{Pods: pods}, nil)
			mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
				Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()
			mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "test-model").Return(int64(1))
			strategyRouter.On("Route", mock.Anything, mock.Anything).Return("1.2.3.4:8000", nil).
				Run(func(args mock.Arguments) {
					ctx := args.Get(0).(*types.RoutingContext)
					ctx.PrefillStartTime = ctx.RequestTime.Add(prefillOffset)
					ctx.SetTargetPod(pods[0])
				})

			server := &Server{cache: mockCache}
			req := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_RequestBody{
					RequestBody: &extProcPb.HttpBody{Body: []byte(`{"model":"test-model","prompt":"hi"}`)},
				},
			}
			routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
			routingCtx.ReqPath = PathCompletions
			routingCtx.ReqHeaders[HeaderRoutingStrategy] = tt.strategy

			resp, _, _, _ := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})

			require.NotNil(t, resp)
			require.Nil(t, resp.GetImmediateResponse(), "the request must be routed")
			want := prefillOffset
			if tt.algorithm != routingalgorithms.RouterPD {
				want = routingCtx.GetRoutingDelay()
			}
			assert.Contains(t, logs(), `routing_time_taken="`+want.String()+`"`)
		})
	}
}

type modelWakeCall struct {
	pod     *v1.Pod
	model   string
	binding utils.ModelClaimBinding
}

type recordingModelWakeRequester struct {
	calls []modelWakeCall
}

func (r *recordingModelWakeRequester) RequestWake(pod *v1.Pod, binding utils.ModelClaimBinding) bool {
	r.calls = append(r.calls, modelWakeCall{pod: pod, model: binding.Model, binding: binding})
	return true
}

// buildMultipartForm encodes fields as a multipart/form-data body and returns
// the body along with the Content-Type header (including boundary).
func buildMultipartForm(t *testing.T, fields map[string]string) (body []byte, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		require.NoError(t, w.WriteField(k, v))
	}
	require.NoError(t, w.Close())
	return buf.Bytes(), w.FormDataContentType()
}

// buildMultipartFormWithFile is buildMultipartForm plus one file part, as an image edit
// request carries its source image.
func buildMultipartFormWithFile(t *testing.T, fields map[string]string, fileField, fileName string, content []byte) (body []byte, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		require.NoError(t, w.WriteField(k, v))
	}
	part, err := w.CreateFormFile(fileField, fileName)
	require.NoError(t, err)
	_, err = part.Write(content)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes(), w.FormDataContentType()
}

func TestParseMultipartFormData_MissingModel(t *testing.T) {
	body, contentType := buildMultipartFormWithFile(t, nil, "file", "audio.wav", []byte("data"))
	for _, path := range []string{PathAudioTranscriptions, PathImagesEdits, PathVideos} {
		t.Run(path, func(t *testing.T) {
			_, _, resp := parseMultipartFormData("req-1", path, contentType, body)
			immediate := resp.GetImmediateResponse()
			require.NotNil(t, immediate)
			assert.Equal(t, envoyTypePb.StatusCode_BadRequest, immediate.GetStatus().GetCode())
			assert.JSONEq(t, `{"error":{"message":"'model' is a required property","type":"invalid_request_error","code":null,"param":"model"}}`, immediate.GetBody())
			headers := make(map[string]string)
			for _, h := range immediate.GetHeaders().GetSetHeaders() {
				headers[h.GetHeader().GetKey()] = string(h.GetHeader().GetRawValue())
			}
			assert.Equal(t, "application/json", headers["Content-Type"])
			assert.Equal(t, "true", headers[HeaderErrorMultipartParsing])
		})
	}
}

// TestParseMultipartFormData_IgnoresStreamForVideoPaths guards against a
// client (or an SDK reusing a generic multipart helper across audio/video
// calls) sending stream=true on the async, never-streamed Videos API. If that
// field were honored, HandleResponseBody would take the SSE branch instead of
// calling handleVideoJobResponseBody, and the job would never be registered --
// breaking follow-up GET/DELETE calls with a spurious "video not found".
func TestParseMultipartFormData_IgnoresStreamForVideoPaths(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		wantStream bool
	}{
		{"videos create ignores stream field", PathVideos, false},
		{"videos sync create ignores stream field", PathVideosSync, false},
		{"videos create with query string still ignores stream field", PathVideos + "?foo=bar", false},
		{"audio transcription honors stream field", PathAudioTranscriptions, true},
		// Multi-stage image edit pipelines answer stream=true with SSE, so the flag has to
		// reach HandleResponseBody.
		{"image edits honors stream field", PathImagesEdits, true},
		{"image edits with query string honors stream field", PathImagesEdits + "?foo=bar", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, contentType := buildMultipartForm(t, map[string]string{
				"model":  "test-model",
				"stream": "true",
			})

			model, stream, errRes := parseMultipartFormData("req-1", tt.path, contentType, body)

			assert.Nil(t, errRes)
			assert.Equal(t, "test-model", model)
			assert.Equal(t, tt.wantStream, stream)
		})
	}
}

// captureKlog raises klog's -v to level and collects its output for one test,
// restoring both in t.Cleanup. Verbosity and output are process-wide, so a test
// using this must not run in parallel. The returned func flushes and returns what
// was logged so far.
func captureKlog(t *testing.T, level string) func() string {
	t.Helper()

	fs := flag.NewFlagSet("klog-capture", flag.ContinueOnError)
	klog.InitFlags(fs)
	vFlag := fs.Lookup("v")
	require.NotNil(t, vFlag)
	previous := vFlag.Value.String()
	require.NoError(t, vFlag.Value.Set(level))
	t.Cleanup(func() {
		require.NoError(t, vFlag.Value.Set(previous))
	})

	// Goroutines left running by earlier tests can log at any time, so the
	// buffer needs the lock captureKlogOutput puts around it.
	return captureKlogOutput(t)
}

// requestLogSecret sits next to the syntax error, inside the excerpt sonic quotes.
const requestLogSecret = "SECRET-PROMPT"

const unparsableRequestBody = `{"model":"m","prompt":"` + requestLogSecret + `" "oops":1}`

// Every JSON validator keeps the body out of the normal log levels, including out
// of the parse error text, which quotes the bytes around the failure.
func TestValidateRequestBody_ParseFailureLogsMetadataOnly(t *testing.T) {
	for _, path := range []string{
		PathChatCompletions, PathMessages, PathResponses, PathCompletions, PathEmbeddings,
		PathImagesGenerations, PathVideoGenerations, PathRerank, PathClassify,
		PathDecisions, PathSystemOne, PathTokenize, PathPooling, PathNativeClassify, PathMessagesCountTokens,
	} {
		t.Run(path, func(t *testing.T) {
			logs := captureKlog(t, "0")

			_, _, errRes := validateRequestBody("req-log", path, []byte(unparsableRequestBody), utils.User{})

			require.NotNil(t, errRes)
			assert.Equal(t, envoyTypePb.StatusCode_BadRequest, errRes.GetImmediateResponse().GetStatus().GetCode())
			assert.Contains(t, errRes.GetImmediateResponse().GetBody(), "error processing request body")

			out := logs()
			assert.Contains(t, out, `requestID="req-log"`)
			assert.Contains(t, out, `endpoint="`+path+`"`)
			assert.Contains(t, out, "requestBodyBytes=")
			assert.NotContains(t, out, requestLogSecret)
		})
	}
}

func TestValidateRequestBody_ParseFailureBodyOnlyAtV6(t *testing.T) {
	logs := captureKlog(t, "6")

	_, _, errRes := validateRequestBody("req-log", PathChatCompletions, []byte(unparsableRequestBody), utils.User{})

	require.NotNil(t, errRes)
	out := logs()
	assert.Contains(t, out, requestLogSecret)
	assert.Contains(t, out, "requestBodyTruncated=false")
}

func TestValidateRequestBody_ParseFailureBodyIsCappedAtV6(t *testing.T) {
	logs := captureKlog(t, "6")
	const tail = "TAIL-PAST-THE-CAP"
	body := `{"model":"m","prompt":"` + strings.Repeat("a", maxLoggedRequestBytes) + `" "oops":"` + tail + `"}`

	validateRequestBody("req-log", PathChatCompletions, []byte(body), utils.User{})

	out := logs()
	assert.Contains(t, out, "requestBodyTruncated=true")
	assert.NotContains(t, out, tail)
}

func TestTruncateForLog_CutsOnARuneBoundary(t *testing.T) {
	b := append(bytes.Repeat([]byte("a"), maxLoggedRequestBytes-1), "é"...)

	text, truncated := truncateForLog(b)

	assert.True(t, truncated)
	assert.Len(t, text, maxLoggedRequestBytes-1)
	assert.True(t, utf8.ValidString(text))
}

// The parsed prompt is customer text too: its size is logged at V(4), the text
// only at V(6).
func TestValidateRequestBody_PromptOnlyAtV6(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + requestLogSecret + `"}]}`)

	logPrompt := func(body []byte) {
		_, _, errRes := validateRequestBody("req-log", PathChatCompletions, body, utils.User{})
		require.Nil(t, errRes)
		logRequestPrompt("req-log", util.BuildPromptText("req-log", body).Plain)
	}

	t.Run("v4", func(t *testing.T) {
		logs := captureKlog(t, "4")
		logPrompt(body)

		out := logs()
		assert.Contains(t, out, "messageBytes=")
		assert.Contains(t, out, "requestBodyBytes=")
		assert.NotContains(t, out, requestLogSecret)
	})

	t.Run("v6", func(t *testing.T) {
		logs := captureKlog(t, "6")
		logPrompt(body)

		out := logs()
		assert.Contains(t, out, requestLogSecret)
		assert.Contains(t, out, "messageTruncated=false")
	})

	t.Run("v6 capped", func(t *testing.T) {
		logs := captureKlog(t, "6")
		const tail = "TAIL-PAST-THE-CAP"
		long := []byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("a", maxLoggedRequestBytes) + tail + `"}]}`)
		logPrompt(long)

		out := logs()
		assert.Contains(t, out, "messageTruncated=true")
		assert.NotContains(t, out, tail)
	})
}

// buildMultipartUpload encodes an audio-style upload: a model field, a form value
// and a file part, each carrying its own marker.
func buildMultipartUpload(t *testing.T) (body []byte, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	require.NoError(t, w.WriteField("model", "m"))
	require.NoError(t, w.WriteField("language", "SECRET-FORM-VALUE"))
	part, err := w.CreateFormFile("file", "SECRET-FILENAME.wav")
	require.NoError(t, err)
	_, err = part.Write([]byte("SECRET-FILE-CONTENT"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes(), w.FormDataContentType()
}

func TestMultipartContentsAreNeverLogged(t *testing.T) {
	body, contentType := buildMultipartUpload(t)
	secrets := []string{"SECRET-FORM-VALUE", "SECRET-FILENAME", "SECRET-FILE-CONTENT"}

	t.Run("multipart parser", func(t *testing.T) {
		logs := captureKlog(t, "6")
		model, _, errRes := parseMultipartFormData("req-log", PathAudioTranscriptions, contentType, body)
		require.Nil(t, errRes)
		assert.Equal(t, "m", model)

		out := logs()
		for _, secret := range secrets {
			assert.NotContains(t, out, secret)
		}
	})

	// A multipart upload sent to a JSON endpoint fails JSON parsing, which must not
	// turn the verbose parse-failure diagnostics into a dump of the upload.
	t.Run("sent to a JSON endpoint", func(t *testing.T) {
		logs := captureKlog(t, "6")
		_, _, errRes := validateRequestBody("req-log", PathChatCompletions, body, utils.User{})
		require.NotNil(t, errRes)

		out := logs()
		assert.Contains(t, out, "requestBodyBytes=")
		for _, secret := range secrets {
			assert.NotContains(t, out, secret)
		}
	})
}

// liveHeapBytes returns the heap still reachable after a full collection.
func liveHeapBytes() int64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.HeapAlloc)
}

// TestValidateRequestBody_ModelDoesNotPinRequestBody guards a production memory
// leak. sonic.Unmarshal copies the whole request body into a private string and,
// with its default config, decodes strings as slices of that copy. The model name
// outlives the request (routing context, in-flight gauges, log fields), so if it
// still pointed into the copy, every request that left its model behind would pin
// a full request body -- hundreds of KB for agent traffic.
//
// The body carries a large unknown field so the only thing that can keep the
// copy reachable is the returned model.
func TestValidateRequestBody_ModelDoesNotPinRequestBody(t *testing.T) {
	const paddingBytes = 8 << 20
	padding := strings.Repeat("x", paddingBytes)

	tests := []struct {
		name string
		path string
		body string
	}{
		{"responses", PathResponses, `{"model":"m","input":"hi","padding":"` + padding + `"}`},
		{"chat completions", PathChatCompletions, `{"model":"m","messages":[{"role":"user","content":"hi"}],"padding":"` + padding + `"}`},
		{"messages", PathMessages, `{"model":"m","messages":[{"role":"user","content":"hi"}],"padding":"` + padding + `"}`},
		{"completions", PathCompletions, `{"model":"m","prompt":"hi","padding":"` + padding + `"}`},
		{"embeddings", PathEmbeddings, `{"model":"m","input":"hi","padding":"` + padding + `"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(tt.body)
			before := liveHeapBytes()

			model, _, errRes := validateRequestBody("test-request-id", tt.path, body, utils.User{})
			require.Nil(t, errRes)
			require.Equal(t, "m", model)

			// Holding model must not hold the decoder's copy of the body.
			retained := liveHeapBytes() - before
			runtime.KeepAlive(model)
			runtime.KeepAlive(body)
			require.Less(t, retained, int64(paddingBytes/4),
				"model keeps %d bytes of the %d-byte request body reachable", retained, paddingBytes)
		})
	}
}

func TestHandleRequestBody_ConditionalBodyMutation(t *testing.T) {
	cache.InitForTest()
	routingalgorithms.Init()

	podList := &utils.PodArray{
		Pods: []*v1.Pod{
			readyPod("pod-a", "default", "1.2.3.4"),
			readyPod("pod-b", "default", "4.5.6.7"),
		},
	}

	t.Run("unchanged routed request omits BodyMutation and keeps content-length", func(t *testing.T) {
		mockCache := &MockCache{Cache: cache.NewForTest()}
		mockCache.On("HasModel", "test-model").Return(true)
		mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
		mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "test-model").Return(int64(1))
		mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
			Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()

		server := &Server{cache: mockCache, modelRateLimiter: ratelimiter.NewNoopRateLimiter()}
		body := []byte(`{"model":"test-model","messages":[{"role":"user","content":"hello"}]}`)
		req := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestBody{
				RequestBody: &extProcPb.HttpBody{Body: body},
			},
		}
		routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "req-unchanged", "u")
		routingCtx.ReqPath = PathChatCompletions
		routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(routingalgorithms.RouterRandom)

		resp, _, _, _ := server.HandleRequestBody(context.Background(), routingCtx, "req-unchanged", req, utils.User{Name: "u"})
		require.Nil(t, resp.GetImmediateResponse())
		common := resp.GetRequestBody().GetResponse()
		assert.Nil(t, common.GetBodyMutation())
		assert.False(t, routingCtx.ReqBodyMutated())
		assertHeaderRawValue(t, common.GetHeaderMutation().GetSetHeaders(), "content-length", strconv.Itoa(len(body)))
	})

	t.Run("router calling SetReqBody emits BodyMutation even for same-length in-place edit", func(t *testing.T) {
		mockCache := &MockCache{Cache: cache.NewForTest()}
		mockCache.On("HasModel", "test-model").Return(true)
		mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
		mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "test-model").Return(int64(1))
		mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
			Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()

		mr := new(mockRouter)
		mr.On("Route", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			rc := args.Get(0).(*types.RoutingContext)
			// Mutate in place (same backing array and length) and signal via SetReqBody.
			idx := bytes.Index(rc.ReqBody, []byte("hello"))
			require.GreaterOrEqual(t, idx, 0)
			copy(rc.ReqBody[idx:idx+5], "world")
			rc.SetReqBody(rc.ReqBody)
		}).Return("1.2.3.4:8000", nil).Once()
		registerTestRouter(mr)

		server := &Server{cache: mockCache, modelRateLimiter: ratelimiter.NewNoopRateLimiter()}
		body := []byte(`{"model":"test-model","messages":[{"role":"user","content":"hello"}]}`)
		req := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestBody{
				RequestBody: &extProcPb.HttpBody{Body: body},
			},
		}
		routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "req-mutated", "u")
		routingCtx.ReqPath = PathChatCompletions
		routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(TestRouterAlgorithm)

		resp, _, _, _ := server.HandleRequestBody(context.Background(), routingCtx, "req-mutated", req, utils.User{Name: "u"})
		require.Nil(t, resp.GetImmediateResponse())
		common := resp.GetRequestBody().GetResponse()
		require.NotNil(t, common.GetBodyMutation())
		assert.Contains(t, string(common.GetBodyMutation().GetBody()), `"world"`)
		assert.True(t, routingCtx.ReqBodyMutated())
		assertHeaderRawValue(t, common.GetHeaderMutation().GetSetHeaders(), "content-length", strconv.Itoa(len(common.GetBodyMutation().GetBody())))
	})
}

// TestNoDirectReqBodyAssignment guards the InitReqBody/SetReqBody contract
// across pkg/ (outside pkg/types): assigning to .ReqBody directly would leave
// reqBodyMutated false and cause HandleRequestBody to omit BodyMutation.
func TestNoDirectReqBodyAssignment(t *testing.T) {
	findDirectReqBodyWrites := func(fset *token.FileSet, file *ast.File) []string {
		var violations []string
		isReqBodySelector := func(expr ast.Expr) bool {
			sel, ok := expr.(*ast.SelectorExpr)
			return ok && sel.Sel.Name == "ReqBody"
		}
		ast.Inspect(file, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for _, lhs := range assign.Lhs {
				if isReqBodySelector(lhs) {
					violations = append(violations, fset.Position(lhs.Pos()).String())
					continue
				}
				if idx, ok := lhs.(*ast.IndexExpr); ok && isReqBodySelector(idx.X) {
					violations = append(violations, fset.Position(lhs.Pos()).String())
				}
			}
			return true
		})
		return violations
	}

	// Sanity check that the AST matcher actually flags direct writes.
	probeFset := token.NewFileSet()
	probeSrc := `package p
func f(ctx *C, b []byte) {
	ctx.ReqBody = b
	ctx.ReqBody[0] = 'x'
}
`
	probeFile, err := parser.ParseFile(probeFset, "probe.go", probeSrc, 0)
	require.NoError(t, err)
	require.Len(t, findDirectReqBodyWrites(probeFset, probeFile), 2)

	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(repoRoot, "go.mod"))
	require.NoError(t, err, "expected repo root containing go.mod at %s", repoRoot)

	pkgDir := filepath.Join(repoRoot, "pkg")
	typesDir := filepath.Join(pkgDir, "types")
	fset := token.NewFileSet()
	var violations []string
	var scanned int

	err = filepath.WalkDir(pkgDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path == typesDir {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return parseErr
		}
		scanned++
		violations = append(violations, findDirectReqBodyWrites(fset, file)...)
		return nil
	})
	require.NoError(t, err)
	require.Greater(t, scanned, 100, "guard must scan non-test files under pkg/")
	assert.Empty(t, violations,
		"non-test files outside pkg/types must use InitReqBody/SetReqBody instead of assigning .ReqBody directly")
}

const headerModelName = "tts-1"

func sendWithModelHeader(t *testing.T, server *Server, path, body, headerModel string, user utils.User, extra ...*configPb.HeaderValue) (*extProcPb.ProcessingResponse, *types.RoutingContext, bool) {
	t.Helper()
	if headerModel != "" {
		extra = append(extra, &configPb.HeaderValue{Key: HeaderModel, RawValue: []byte(headerModel)})
	}
	ctx := context.Background()
	resp, _, _, routingCtx, _ := server.HandleRequestHeaders(ctx, "req-header", trace.SpanFromContext(ctx),
		voiceHeadersRequest(http.MethodPost, path, false, extra...))
	require.Nil(t, resp.GetImmediateResponse())
	resp, _, stream, _ := server.HandleRequestBody(ctx, routingCtx, "req-header", &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: true},
		},
	}, user)
	return resp, routingCtx, stream
}

func rejectionCode(resp *extProcPb.ProcessingResponse) envoyTypePb.StatusCode {
	return resp.GetImmediateResponse().GetStatus().GetCode()
}

func TestHandleRequestBody_CustomPathPassesThrough(t *testing.T) {
	for name, tt := range map[string]struct{ path, body string }{
		"JSON with model":  {"/score", `{"model":"tts-1","text_1":"a","text_2":"b"}`},
		"JSON no model":    {"/score", `{"messages":[{"role":"user","content":"skip prompt"}]}`},
		"plain text":       {"/score", `plain text`},
		"trailing slash":   {"/score/", `{}`},
		"generate":         {"/generate", `{}`},
		"chat render":      {PathChatCompletions + "/render", `{}`},
		"responses cancel": {PathResponses + "/resp_1/cancel", `{}`},
	} {
		t.Run(name, func(t *testing.T) {
			server, mockCache := newVoicesServer(t)
			resp, routingCtx, stream := sendWithModelHeader(t, server, tt.path, tt.body, headerModelName, utils.User{})
			require.Nil(t, resp.GetImmediateResponse())
			assert.True(t, routingCtx.PassThrough)
			assert.False(t, stream)
			assert.Equal(t, headerModelName, routingCtx.Model)
			assert.Empty(t, routingCtx.Message)
			assert.Empty(t, routingCtx.PrefixMatchText)
			assert.Nil(t, resp.GetRequestBody().GetResponse().GetBodyMutation())
			assert.Equal(t, tt.body, string(routingCtx.ReqBody))
			for _, h := range resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders() {
				assert.NotEqual(t, HeaderTargetPod, h.GetHeader().GetKey())
			}
			mockCache.AssertNumberOfCalls(t, "AddRequestCount", 1)
		})
	}
}

func TestHandleRequestBody_CustomPathIsRejected(t *testing.T) {
	for name, tt := range map[string]struct{ path, model string }{
		"no model header":         {"/score", ""},
		"percent-encoded":         {"/v1/completions%20?a=b", headerModelName},
		"known trailing slash":    {PathCompletions + "/", headerModelName},
		"known trailing + query":  {PathChatCompletions + "/?a=b", headerModelName},
		"known double slash":      {"/v1//completions", headerModelName},
		"known dot segment":       {"/v1/./chat/completions", headerModelName},
		"known prefix without id": {PathChatCompletions + "/render", ""},
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := newVoicesServer(t)
			resp, routingCtx, _ := sendWithModelHeader(t, server, tt.path, `{"model":"tts-1"}`, tt.model, utils.User{})
			assert.Equal(t, envoyTypePb.StatusCode_NotImplemented, rejectionCode(resp))
			assert.False(t, routingCtx.PassThrough)
		})
	}
}

func TestHandleRequestBody_CustomPathRoutingAndPrompt(t *testing.T) {
	oldStrategy, oldEnabled := defaultRoutingStrategy, defaultRoutingStrategyEnabled
	t.Cleanup(func() { defaultRoutingStrategy, defaultRoutingStrategyEnabled = oldStrategy, oldEnabled })
	defaultRoutingStrategy, defaultRoutingStrategyEnabled = string(routingalgorithms.RouterPD), true

	body := `{"messages":[{"role":"user","content":"prompt text"}]}`
	server, _ := newVoicesServer(t)
	resp, routingCtx, _ := sendWithModelHeader(t, server, "/score", body, headerModelName, utils.User{})
	require.Nil(t, resp.GetImmediateResponse())
	assert.Empty(t, routingCtx.Message)

	resp, routingCtx, _ = sendWithModelHeader(t, server, "/score", body, headerModelName, utils.User{},
		&configPb.HeaderValue{Key: HeaderRoutingStrategy, RawValue: []byte(routingalgorithms.RouterLeastRequest)})
	require.Nil(t, resp.GetImmediateResponse())
	assert.Empty(t, routingCtx.Message)
	assertHeaderRawValue(t, resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders(), HeaderTargetPod, "1.2.3.4:8000")

	resp, routingCtx, _ = sendWithModelHeader(t, server, "/score", body, headerModelName, utils.User{},
		&configPb.HeaderValue{Key: HeaderRoutingStrategy, RawValue: []byte(routingalgorithms.RouterPrefixCache)})
	require.Nil(t, resp.GetImmediateResponse())
	assert.NotEmpty(t, routingCtx.Message)

	resp, routingCtx, _ = sendWithModelHeader(t, server, "/score", body, headerModelName, utils.User{},
		&configPb.HeaderValue{Key: HeaderConfigProfile, RawValue: []byte("auto")})
	require.Nil(t, resp.GetImmediateResponse())
	assert.NotEmpty(t, routingCtx.Message)
}

func TestHandleRequestBody_ModelOnlyInHeader(t *testing.T) {
	const form = "--B\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\nhi\r\n--B--\r\n"
	for name, tt := range map[string]struct{ path, body, contentType string }{
		"chat":         {PathChatCompletions, `{"messages":[{"role":"user","content":"hi"}]}`, "application/json"},
		"null model":   {PathChatCompletions, `{"model":null,"messages":[{"role":"user","content":"hi"}]}`, "application/json"},
		"empty model":  {PathCompletions, `{"model":"","prompt":"hi"}`, "application/json"},
		"responses":    {PathResponses, `{"input":"hi"}`, "application/json"},
		"embeddings":   {PathEmbeddings, `{"input":"hi"}`, "application/json"},
		"rerank":       {PathRerank, `{"query":"q","documents":["d1"]}`, "application/json"},
		"score":        {PathScore, `{"items":["a"]}`, "application/json"},
		"audio speech": {PathAudioSpeech, `{"input":"hello"}`, "application/json"},
		"multipart":    {PathAudioTranscriptions, form, "multipart/form-data; boundary=B"},
		"voices":       {PathAudioVoices, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := newVoicesServer(t)
			resp, routingCtx, _ := sendWithModelHeader(t, server, tt.path, tt.body, headerModelName, utils.User{},
				&configPb.HeaderValue{Key: contentTypeKey, RawValue: []byte(tt.contentType)})
			require.Nil(t, resp.GetImmediateResponse())
			assert.Equal(t, headerModelName, routingCtx.Model)
			assert.False(t, routingCtx.PassThrough)
			assert.Nil(t, resp.GetRequestBody().GetResponse().GetBodyMutation())
		})
	}
}

func TestHandleRequestBody_ModelHeaderValidationAndMismatch(t *testing.T) {
	const form = "--B\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\ntts-1\r\n--B--\r\n"
	limited := utils.User{Name: "u", Tpm: 100}
	for name, tt := range map[string]struct {
		path, body, contentType, headerModel string
		user                                 utils.User
	}{
		"stream without include_usage": {PathChatCompletions, `{"messages":[{"role":"user","content":"hi"}],"stream":true}`, "application/json", headerModelName, limited},
		"invalid JSON":                 {PathChatCompletions, `{"messages":`, "application/json", headerModelName, limited},
		"wrong model type":             {PathChatCompletions, `{"model":1,"messages":[{"role":"user","content":"hi"}]}`, "application/json", headerModelName, limited},
		"JSON videos":                  {PathVideos, `{"prompt":"cat"}`, "application/json", headerModelName, utils.User{}},
		"JSON videos sync":             {PathVideosSync, `{"prompt":"cat"}`, "application/json", headerModelName, utils.User{}},
		"chat mismatch":                {PathChatCompletions, `{"model":"tts-1","messages":[{"role":"user","content":"hi"}]}`, "application/json", "other-model", utils.User{}},
		"responses mismatch":           {PathResponses, `{"model":"tts-1","input":"hi"}`, "application/json", "other-model", utils.User{}},
		"multipart mismatch":           {PathAudioTranscriptions, form, "multipart/form-data; boundary=B", "other-model", utils.User{}},
		"voices query mismatch":        {PathAudioVoices + "?model=tts-1", "", "", "other-model", utils.User{}},
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := newVoicesServer(t)
			resp, routingCtx, _ := sendWithModelHeader(t, server, tt.path, tt.body, tt.headerModel, tt.user,
				&configPb.HeaderValue{Key: contentTypeKey, RawValue: []byte(tt.contentType)})
			assert.Equal(t, envoyTypePb.StatusCode_BadRequest, rejectionCode(resp))
			assert.False(t, routingCtx.PassThrough)
		})
	}
}
