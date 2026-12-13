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
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/stretchr/testify/assert"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/engine"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/prefill"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestDoPrefillRequest(t *testing.T) {
	// Common test data
	createPrefillPod := func(name, engine string) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
				Labels: map[string]string{
					LLMEngineIdentifier: engine,
					PDRoleIdentifier:    "prefill",
				},
			},
			Status: v1.PodStatus{
				PodIP: "127.0.0.1",
				Conditions: []v1.PodCondition{
					{
						Type:   v1.PodReady,
						Status: v1.ConditionTrue,
					},
				},
			},
		}
	}

	createRoutingCtx := func() *types.RoutingContext {
		return &types.RoutingContext{
			RequestID: "test-request",
			Model:     "test-model",
			ReqPath:   testChatCompletionsPath,
			ReqBody:   []byte(`{"messages":[{"role":"user","content":"test"}],"stream":true}`),
			ReqHeaders: map[string]string{
				"Authorization": "Bearer test-1234",
			},
			Context: context.Background(),
		}
	}

	createRouter := func(pods []*v1.Pod, metricsMap map[string]map[string]metrics.MetricValue) *pdRouter {
		c := cache.NewWithPodsMetricsForTest(pods, "m1", metricsMap)
		tbl := prefixcacheindexer.NewPrefixHashTable()
		tracker := pd.NewPrefillRequestTracker()
		client := &http.Client{}
		r := &pdRouter{
			prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), tbl),
			prefixCacheIndexer:    tbl,
			cache:                 c,
			prefillRequestTracker: tracker,
			httpClient:            client,
		}
		r.prefillExecutor = prefill.NewDefaultExecutor(client, tracker)
		return r
	}

	tests := []struct {
		name             string
		serverCode       int
		serverResp       string
		llmEngine        string
		expectError      bool
		errorMsg         string
		podMetrics       map[string]map[string]metrics.MetricValue
		expectedPodNames []string
	}{
		{
			name:        "successful vllm prefill request",
			serverCode:  http.StatusOK,
			llmEngine:   "vllm",
			expectError: false,
		},
		{
			name:        "failed prefill request",
			serverCode:  http.StatusInternalServerError,
			serverResp:  "server error",
			llmEngine:   "vllm",
			expectError: true,
			errorMsg:    "http prefill request failed with status 500",
		},
		{
			name:        "async sglang prefill request",
			serverCode:  http.StatusOK,
			llmEngine:   "sglang",
			expectError: false,
		},
		{
			name:        "sync tensorrt prefill request",
			serverCode:  http.StatusOK,
			llmEngine:   TensorRTLLM,
			expectError: false,
		},
		{
			name:        "sync tensorrt prefill request - server error",
			serverCode:  http.StatusInternalServerError,
			serverResp:  "trt server error",
			llmEngine:   TensorRTLLM,
			expectError: true,
			errorMsg:    "http prefill request failed with status 500",
		},
		{
			name:        "async vllm prefill request, with imbalance load request",
			serverCode:  http.StatusOK,
			llmEngine:   "vllm",
			expectError: false,
			podMetrics: map[string]map[string]metrics.MetricValue{
				"p1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 1}},
				"p2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 10}},
				"p3": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 6}},
				"p4": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 12}},
			},
			expectedPodNames: []string{"p1"},
		},
		{
			name:        "async sglang prefill request, with imbalance load request",
			serverCode:  http.StatusOK,
			llmEngine:   "sglang",
			expectError: false,
			podMetrics: map[string]map[string]metrics.MetricValue{
				"p1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 10}},
				"p2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 1}},
				"p3": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 4}},
				"p4": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 3}},
			},
			expectedPodNames: []string{"p2"},
		},
		{
			name:        "async vllm prefill request, with no imbalance load request",
			serverCode:  http.StatusOK,
			llmEngine:   "vllm",
			expectError: false,
			podMetrics: map[string]map[string]metrics.MetricValue{
				"p1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 9}},
				"p2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 10}},
				"p3": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 8}},
				"p4": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 12}},
			},
			expectedPodNames: []string{"p1", "p2", "p3", "p4"},
		},
		{
			name:        "async sglang prefill request, with no imbalance load request",
			serverCode:  http.StatusOK,
			llmEngine:   "sglang",
			expectError: false,
			podMetrics: map[string]map[string]metrics.MetricValue{
				"p1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 6}},
				"p2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 1}},
				"p3": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 4}},
				"p4": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 3}},
			},
			expectedPodNames: []string{"p1", "p2", "p3", "p4"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, prefillPort := setupTestServer(t, tt.serverCode, tt.serverResp, tt.llmEngine)
			defer ts.Close()

			prefillPods := []*v1.Pod{
				createPrefillPod("p1", tt.llmEngine),
				createPrefillPod("p2", tt.llmEngine),
				createPrefillPod("p3", tt.llmEngine),
				createPrefillPod("p4", tt.llmEngine),
			}
			for _, pod := range prefillPods {
				pod.Labels[constants.ModelLabelPort] = prefillPort
			}

			routingCtx := createRoutingCtx()
			router := createRouter(prefillPods, tt.podMetrics)

			router.prefillRequestTracker.AddPrefillRequest(routingCtx.RequestID, utils.GeneratePodKey(prefillPods[0].Namespace, prefillPods[0].Name))
			err := router.doPrefillRequest(routingCtx, prefillPods[0], engine.Resolve(tt.llmEngine))
			if tt.expectError {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.errorMsg)
			} else {
				assert.NoError(t, err)
				if tt.llmEngine == "sglang" {
					time.Sleep(100 * time.Millisecond) // Wait for async goroutine
				}
			}
		})
	}
}

func TestPreparePrefillPayload(t *testing.T) {
	// Save original value to restore after test
	originalKVConnectorType := aibrixKVConnectorType
	defer func() { aibrixKVConnectorType = originalKVConnectorType }()

	tests := []struct {
		name            string
		llmEngine       string
		kvConnectorType string
		reqBody         string
		checkKV         bool
		description     string
	}{
		{
			name:            "vllm engine with SHFS adds kv_transfer_params",
			llmEngine:       VLLMEngine,
			kvConnectorType: KVConnectorTypeSHFS,
			reqBody:         `{"messages":[{"role":"user","content":"test"}],"stream":true}`,
			checkKV:         true,
			description:     "backward compatibility: vLLM + SHFS should add kv_transfer_params",
		},
		{
			name:            "vllm engine with NIXL no kv_transfer_params",
			llmEngine:       VLLMEngine,
			kvConnectorType: KVConnectorTypeNIXL,
			reqBody:         `{"messages":[{"role":"user","content":"test"}],"stream":true}`,
			checkKV:         false,
			description:     "vLLM + NIXL should NOT add kv_transfer_params (handled by backend)",
		},
		{
			name:            "sglang engine with SHFS no kv_transfer_params",
			llmEngine:       SGLangEngine,
			kvConnectorType: KVConnectorTypeSHFS,
			reqBody:         `{"messages":[{"role":"user","content":"test"}],"stream":true}`,
			checkKV:         false,
			description:     "SGLang uses bootstrap mechanism, not kv_transfer_params",
		},
		{
			name:            "sglang engine with NIXL no kv_transfer_params",
			llmEngine:       SGLangEngine,
			kvConnectorType: KVConnectorTypeNIXL,
			reqBody:         `{"messages":[{"role":"user","content":"test"}],"stream":true}`,
			checkKV:         false,
			description:     "SGLang uses bootstrap mechanism regardless of connector type",
		},
		{
			name:            "other engine with SHFS no kv_transfer_params",
			llmEngine:       "other",
			kvConnectorType: KVConnectorTypeSHFS,
			reqBody:         `{"messages":[{"role":"user","content":"test"}],"stream":true}`,
			checkKV:         false,
			description:     "unknown engines should not add kv_transfer_params",
		},
		{
			name:            "other engine with NIXL no kv_transfer_params",
			llmEngine:       "other",
			kvConnectorType: KVConnectorTypeNIXL,
			reqBody:         `{"messages":[{"role":"user","content":"test"}],"stream":true}`,
			checkKV:         false,
			description:     "unknown engines should not add kv_transfer_params",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set the connector type for this test
			aibrixKVConnectorType = tt.kvConnectorType

			router := &pdRouter{}
			pod := &v1.Pod{
				Status: v1.PodStatus{PodIP: "127.0.0.1"},
			}
			routingCtx := &types.RoutingContext{
				ReqBody: []byte(tt.reqBody),
				Context: context.Background(),
			}

			payload, err := router.preparePrefillPayload(routingCtx, pod, tt.llmEngine, engine.Resolve(tt.llmEngine))
			assert.NoError(t, err, tt.description)

			var result map[string]any
			err = sonic.Unmarshal(payload, &result)
			assert.NoError(t, err)

			// Check basic prefill parameters (always set)
			assert.Equal(t, float64(1), result["max_tokens"], "max_tokens should be 1 for prefill")
			assert.Equal(t, float64(1), result["max_completion_tokens"], "max_completion_tokens should be 1 for prefill")
			assert.Equal(t, false, result["stream"], "stream should be false for prefill")
			_, exists := result["stream_options"]
			assert.False(t, exists, "stream_options should be removed")

			// Check KV transfer params based on engine and connector type
			kvParams, hasKV := result["kv_transfer_params"]
			if tt.checkKV {
				assert.True(t, hasKV, "%s: should have kv_transfer_params", tt.description)
				kvMap := kvParams.(map[string]any)
				assert.Equal(t, true, kvMap["do_remote_decode"])
				assert.Equal(t, false, kvMap["do_remote_prefill"])
			} else {
				assert.False(t, hasKV, "%s: should NOT have kv_transfer_params", tt.description)
			}
		})
	}
}

func TestPreparePrefillPayloadBackwardCompatibility(t *testing.T) {
	// This test specifically validates backward compatibility:
	// - kv_transfer_params is ONLY added when BOTH conditions are true:
	//   1. llmEngine == VLLMEngine
	//   2. aibrixKVConnectorType == KVConnectorTypeSHFS
	//
	// This ensures the original behavior is preserved for existing GPU/SHFS deployments

	originalKVConnectorType := aibrixKVConnectorType
	defer func() { aibrixKVConnectorType = originalKVConnectorType }()

	testCases := []struct {
		engine        string
		connectorType string
		expectKV      bool
	}{
		// Original behavior (backward compatible)
		{VLLMEngine, KVConnectorTypeSHFS, true},

		// New NIXL support (no kv_transfer_params, backend handles it)
		{VLLMEngine, KVConnectorTypeNIXL, false},

		// Other engines never get kv_transfer_params
		{SGLangEngine, KVConnectorTypeSHFS, false},
		{SGLangEngine, KVConnectorTypeNIXL, false},
		{"unknown", KVConnectorTypeSHFS, false},
		{"unknown", KVConnectorTypeNIXL, false},
	}

	for _, tc := range testCases {
		name := tc.engine + "_" + tc.connectorType
		t.Run(name, func(t *testing.T) {
			aibrixKVConnectorType = tc.connectorType

			router := &pdRouter{}
			pod := &v1.Pod{Status: v1.PodStatus{PodIP: "127.0.0.1"}}
			routingCtx := &types.RoutingContext{
				ReqBody: []byte(`{"messages":[{"role":"user","content":"test"}]}`),
				Context: context.Background(),
			}

			payload, err := router.preparePrefillPayload(routingCtx, pod, tc.engine, engine.Resolve(tc.engine))
			assert.NoError(t, err)

			var result map[string]any
			err = sonic.Unmarshal(payload, &result)
			assert.NoError(t, err)

			_, hasKV := result["kv_transfer_params"]
			assert.Equal(t, tc.expectKV, hasKV,
				"engine=%s, connector=%s: kv_transfer_params expected=%v, got=%v",
				tc.engine, tc.connectorType, tc.expectKV, hasKV)
		})
	}
}

func TestUpdateRoutingContextWithKVTransferParams(t *testing.T) {
	// Save original value to restore after test
	originalKVConnectorType := aibrixKVConnectorType
	defer func() { aibrixKVConnectorType = originalKVConnectorType }()

	tests := []struct {
		name            string
		kvConnectorType string
		responseData    map[string]any
		originalBody    string
		expectError     bool
		expectKV        bool
		expectDisagg    bool // For NIXL mode: expect disagg_prefill_resp wrapper
		description     string
	}{
		// SHFS mode tests (default - backward compatible)
		{
			name:            "SHFS mode - successful kv params update",
			kvConnectorType: KVConnectorTypeSHFS,
			responseData: map[string]any{
				"kv_transfer_params": map[string]any{
					"remote_engine_id": "engine123",
					"remote_block_ids": []string{"block1", "block2"},
				},
			},
			originalBody: `{"messages":[{"role":"user","content":"test"}]}`,
			expectError:  false,
			expectKV:     true,
			expectDisagg: false,
			description:  "SHFS mode uses kv_transfer_params with remote_host",
		},
		{
			name:            "SHFS mode - no kv params in response",
			kvConnectorType: KVConnectorTypeSHFS,
			responseData:    map[string]any{"other": "data"},
			originalBody:    `{"messages":[{"role":"user","content":"test"}]}`,
			expectError:     false,
			expectKV:        false,
			expectDisagg:    false,
			description:     "SHFS mode without kv_transfer_params in response",
		},
		{
			name:            "SHFS mode - invalid json body",
			kvConnectorType: KVConnectorTypeSHFS,
			responseData:    map[string]any{"kv_transfer_params": map[string]any{}},
			originalBody:    `invalid json`,
			expectError:     true,
			expectKV:        false,
			expectDisagg:    false,
			description:     "SHFS mode with invalid JSON body",
		},
		// NIXL mode tests (Neuron)
		{
			name:            "NIXL mode - wraps response in disagg_prefill_resp",
			kvConnectorType: KVConnectorTypeNIXL,
			responseData: map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{"content": "test response"},
				}},
				"kv_transfer_params": map[string]any{
					"remote_engine_id": "neuron-engine-1",
				},
			},
			originalBody: `{"messages":[{"role":"user","content":"test"}]}`,
			expectError:  false,
			expectKV:     false,
			expectDisagg: true,
			description:  "NIXL mode wraps entire prefill response in disagg_prefill_resp",
		},
		{
			name:            "NIXL mode - response without kv_transfer_params",
			kvConnectorType: KVConnectorTypeNIXL,
			responseData: map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{"content": "test response"},
				}},
			},
			originalBody: `{"messages":[{"role":"user","content":"test"}]}`,
			expectError:  false,
			expectKV:     false,
			expectDisagg: true,
			description:  "NIXL mode still wraps response even without kv_transfer_params",
		},
		{
			name:            "NIXL mode - invalid json body",
			kvConnectorType: KVConnectorTypeNIXL,
			responseData:    map[string]any{"data": "value"},
			originalBody:    `invalid json`,
			expectError:     true,
			expectKV:        false,
			expectDisagg:    false,
			description:     "NIXL mode with invalid JSON body should error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set the connector type for this test
			aibrixKVConnectorType = tt.kvConnectorType

			router := &pdRouter{}
			pod := &v1.Pod{
				Status: v1.PodStatus{PodIP: "192.168.1.100"},
			}
			routingCtx := &types.RoutingContext{
				RequestID: "test-request",
				ReqBody:   []byte(tt.originalBody),
				Context:   context.Background(),
			}

			err := router.updateRoutingContextWithKVTransferParams(routingCtx, mustMarshalJSON(t, tt.responseData), pod)

			if tt.expectError {
				assert.Error(t, err, tt.description)
				return
			}

			assert.NoError(t, err, tt.description)

			// Parse updated request body
			var updatedRequest map[string]any
			err = sonic.Unmarshal(routingCtx.ReqBody, &updatedRequest)
			assert.NoError(t, err)

			if tt.expectKV {
				// SHFS mode: Check kv_transfer_params were added with remote_host
				kvParams, exists := updatedRequest["kv_transfer_params"]
				assert.True(t, exists, "%s: should have kv_transfer_params", tt.description)

				kvMap := kvParams.(map[string]any)
				assert.Equal(t, "192.168.1.100", kvMap["remote_host"], "remote_host should be set to pod IP")
			}

			if tt.expectDisagg {
				// NIXL mode: Check disagg_prefill_resp wrapper
				disaggResp, exists := updatedRequest["disagg_prefill_resp"]
				assert.True(t, exists, "%s: should have disagg_prefill_resp", tt.description)
				assert.NotNil(t, disaggResp, "disagg_prefill_resp should contain the prefill response")

				// Verify the response data is wrapped correctly
				disaggMap, ok := disaggResp.(map[string]any)
				assert.True(t, ok, "disagg_prefill_resp should be a map")

				// Original response data should be in the wrapper
				for key := range tt.responseData {
					_, exists := disaggMap[key]
					assert.True(t, exists, "disagg_prefill_resp should contain key: %s", key)
				}

				// Should NOT have kv_transfer_params at top level in NIXL mode
				_, hasTopLevelKV := updatedRequest["kv_transfer_params"]
				assert.False(t, hasTopLevelKV, "NIXL mode should NOT have top-level kv_transfer_params")
			}
		})
	}
}

// TestUpdateRoutingContextNIXLMode specifically tests NIXL mode behavior
func TestUpdateRoutingContextNIXLMode(t *testing.T) {
	// Save original value to restore after test
	originalKVConnectorType := aibrixKVConnectorType
	defer func() { aibrixKVConnectorType = originalKVConnectorType }()

	aibrixKVConnectorType = KVConnectorTypeNIXL

	router := &pdRouter{}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "prefill-neuron-1"},
		Status:     v1.PodStatus{PodIP: "10.0.1.100"},
	}

	// Simulate prefill response from Neuron vLLM backend
	prefillResponse := map[string]any{
		"id":      "cmpl-neuron-123",
		"object":  "chat.completion",
		"created": 1234567890,
		"model":   "llama3-8b",
		"choices": []map[string]any{{
			"index": 0,
			"message": map[string]any{
				"role":    "assistant",
				"content": "",
			},
			"finish_reason": "length",
		}},
		"usage": map[string]any{
			"prompt_tokens":     32,
			"completion_tokens": 1,
			"total_tokens":      33,
		},
		"kv_transfer_params": map[string]any{
			"kv_connector":      "NixlConnector",
			"remote_engine_id":  "neuron-engine-abc123",
			"do_remote_decode":  true,
			"do_remote_prefill": false,
		},
	}

	routingCtx := &types.RoutingContext{
		RequestID: "nixl-test-request",
		ReqBody:   []byte(`{"messages":[{"role":"user","content":"Hello"}],"model":"llama3-8b"}`),
		Context:   context.Background(),
	}

	err := router.updateRoutingContextWithKVTransferParams(routingCtx, mustMarshalJSON(t, prefillResponse), pod)
	assert.NoError(t, err)

	// Parse the updated request body
	var updatedRequest map[string]any
	err = sonic.Unmarshal(routingCtx.ReqBody, &updatedRequest)
	assert.NoError(t, err)

	// Verify disagg_prefill_resp wrapper is present
	disaggResp, exists := updatedRequest["disagg_prefill_resp"]
	assert.True(t, exists, "NIXL mode should wrap response in disagg_prefill_resp")

	// Verify the wrapper contains the full prefill response
	disaggMap := disaggResp.(map[string]any)
	assert.Equal(t, "cmpl-neuron-123", disaggMap["id"])
	assert.Equal(t, "chat.completion", disaggMap["object"])
	assert.Equal(t, "llama3-8b", disaggMap["model"])

	// Verify kv_transfer_params is inside the wrapper, not at top level
	kvParams, hasKV := disaggMap["kv_transfer_params"]
	assert.True(t, hasKV, "kv_transfer_params should be inside disagg_prefill_resp")
	kvMap := kvParams.(map[string]any)
	assert.Equal(t, "neuron-engine-abc123", kvMap["remote_engine_id"])

	// Verify no top-level kv_transfer_params
	_, hasTopLevelKV := updatedRequest["kv_transfer_params"]
	assert.False(t, hasTopLevelKV, "NIXL mode should NOT have top-level kv_transfer_params")

	// Original request fields should still be present
	assert.NotNil(t, updatedRequest["messages"])
	assert.Equal(t, "llama3-8b", updatedRequest["model"])
}

func TestVLLMIntegrationWithTestServer(t *testing.T) {
	// Integration test: verify vLLM prefill request extracts KV params from test server
	ts, prefillPort := setupTestServer(t, http.StatusOK, "", VLLMEngine) // Empty resp means use default vLLM response
	defer ts.Close()

	prefillPods := []*v1.Pod{{
		ObjectMeta: metav1.ObjectMeta{
			Name: "prefill-test",
			Labels: map[string]string{
				LLMEngineIdentifier:      VLLMEngine,
				PDRoleIdentifier:         "prefill",
				constants.ModelLabelPort: prefillPort,
			},
		},
		Status: v1.PodStatus{
			PodIP: "127.0.0.1",
			Conditions: []v1.PodCondition{{
				Type:   v1.PodReady,
				Status: v1.ConditionTrue,
			}},
		},
	}}

	routingCtx := &types.RoutingContext{
		RequestID:  "integration-test",
		Model:      "test-model",
		ReqPath:    testChatCompletionsPath,
		ReqBody:    []byte(`{"messages":[{"role":"user","content":"test"}]}`),
		ReqHeaders: map[string]string{"Authorization": "Bearer test"},
		Context:    context.Background(),
	}

	vllmTracker := pd.NewPrefillRequestTracker()
	vllmClient := &http.Client{}
	router := &pdRouter{
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		cache:                 cache.NewWithPodsForTest(prefillPods, "test-model"),
		prefillRequestTracker: vllmTracker,
		httpClient:            vllmClient,
	}
	router.prefillExecutor = prefill.NewDefaultExecutor(vllmClient, vllmTracker)

	vllmTracker.AddPrefillRequest(routingCtx.RequestID, utils.GeneratePodKey(prefillPods[0].Namespace, prefillPods[0].Name))
	err := router.doPrefillRequest(routingCtx, prefillPods[0], engine.Resolve(VLLMEngine))
	assert.NoError(t, err)

	// Verify that routing context was updated with KV transfer params from test server
	var updatedRequest map[string]any
	err = sonic.Unmarshal(routingCtx.ReqBody, &updatedRequest)
	assert.NoError(t, err)

	kvParams, exists := updatedRequest["kv_transfer_params"]
	assert.True(t, exists, "KV transfer params should be extracted from test server response")

	kvMap := kvParams.(map[string]any)
	assert.Equal(t, "127.0.0.1", kvMap["remote_host"], "remote_host should be set to prefill pod IP")
	assert.Equal(t, "test-engine-123", kvMap["remote_engine_id"], "remote_engine_id should match test server response")
	assert.Equal(t, true, kvMap["do_remote_decode"], "do_remote_decode should be true from test server")
	assert.Equal(t, false, kvMap["do_remote_prefill"], "do_remote_prefill should be false from test server")

	// Verify remote_block_ids is present
	blockIds, ok := kvMap["remote_block_ids"].([]any)
	assert.True(t, ok, "remote_block_ids should be an array")
	assert.Len(t, blockIds, 2, "should have 2 block IDs from test server")
	assert.Equal(t, "block1", blockIds[0])
	assert.Equal(t, "block2", blockIds[1])
}

func TestVLLMKVTransferProcessing(t *testing.T) {
	// Test that updateRoutingContextWithKVTransferParams works correctly for vLLM
	tests := []struct {
		name     string
		response map[string]any
		checkKV  bool
	}{
		{
			name: "vllm with kv_transfer_params",
			response: map[string]any{
				"kv_transfer_params": map[string]any{
					"remote_engine_id": "test-engine",
				},
			},
			checkKV: true,
		},
		{
			name: "vllm without kv_transfer_params",
			response: map[string]any{
				"other_data": "value",
			},
			checkKV: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := &pdRouter{}
			pod := &v1.Pod{Status: v1.PodStatus{PodIP: "192.168.1.1"}}
			routingCtx := &types.RoutingContext{
				RequestID: "test-req",
				ReqBody:   []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
				Context:   context.Background(),
			}

			// Call the update function (this is only called for vLLM in real flow)
			err := router.updateRoutingContextWithKVTransferParams(routingCtx, mustMarshalJSON(t, tt.response), pod)
			assert.NoError(t, err)

			if tt.checkKV {
				// Body should be updated when KV params are present
				var updatedRequest map[string]any
				err = sonic.Unmarshal(routingCtx.ReqBody, &updatedRequest)
				assert.NoError(t, err)

				kvParams, exists := updatedRequest["kv_transfer_params"]
				assert.True(t, exists)
				if kvMap, ok := kvParams.(map[string]any); ok {
					assert.Equal(t, "192.168.1.1", kvMap["remote_host"])
					assert.Equal(t, "test-engine", kvMap["remote_engine_id"])
				}
			} else {
				// Body should remain unchanged when no KV params are present
				var updatedRequest map[string]any
				err = sonic.Unmarshal(routingCtx.ReqBody, &updatedRequest)
				assert.NoError(t, err)
				_, exists := updatedRequest["kv_transfer_params"]
				assert.False(t, exists, "KV params should not be added when not in response")
			}
		})
	}
}

func TestTensorRTIntegrationWithTestServer(t *testing.T) {
	// Integration test: verify TRT prefill request extracts disaggregated_params from test server
	ts, prefillPort := setupTestServer(t, http.StatusOK, "", TensorRTLLM)
	defer ts.Close()

	prefillPods := []*v1.Pod{{
		ObjectMeta: metav1.ObjectMeta{
			Name: "prefill-trt",
			Labels: map[string]string{
				LLMEngineIdentifier:      TensorRTLLM,
				PDRoleIdentifier:         "prefill",
				constants.ModelLabelPort: prefillPort,
			},
		},
		Status: v1.PodStatus{
			PodIP: "127.0.0.1",
			Conditions: []v1.PodCondition{{
				Type:   v1.PodReady,
				Status: v1.ConditionTrue,
			}},
		},
	}}

	routingCtx := &types.RoutingContext{
		RequestID:  "integration-test",
		Model:      "test-model",
		ReqPath:    testChatCompletionsPath,
		ReqBody:    []byte(`{"messages":[{"role":"user","content":"test"}]}`),
		ReqHeaders: map[string]string{"Authorization": "Bearer test"},
		Context:    context.Background(),
	}

	trtTracker := pd.NewPrefillRequestTracker()
	trtClient := &http.Client{}
	router := &pdRouter{
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		cache:                 cache.NewWithPodsForTest(prefillPods, "test-model"),
		prefillRequestTracker: trtTracker,
		httpClient:            trtClient,
	}
	router.prefillExecutor = prefill.NewDefaultExecutor(trtClient, trtTracker)

	trtTracker.AddPrefillRequest(routingCtx.RequestID, utils.GeneratePodKey(prefillPods[0].Namespace, prefillPods[0].Name))
	err := router.doPrefillRequest(routingCtx, prefillPods[0], engine.Resolve(TensorRTLLM))
	assert.NoError(t, err)

	// Verify routing context was updated with disaggregated_params from test server
	var updatedRequest map[string]any
	err = sonic.Unmarshal(routingCtx.ReqBody, &updatedRequest)
	assert.NoError(t, err)

	disaggParams, exists := updatedRequest["disaggregated_params"]
	assert.True(t, exists, "disaggregated_params should be extracted from TRT test server response")

	disaggMap := disaggParams.(map[string]any)
	// request_type must be overridden to generation_only for the decode request
	assert.Equal(t, "generation_only", disaggMap["request_type"])
	// Payload fields from the prefill response should be preserved
}

func TestUpdateRoutingContextWithTRTDisaggParams(t *testing.T) {
	tests := []struct {
		name          string
		response      map[string]any
		expectUpdated bool
		expectError   bool
		errorContains string
	}{
		{
			name: "disaggregated_params at top level",
			response: map[string]any{
				"disaggregated_params": map[string]any{
					"request_type":     "context_only",
					"first_gen_tokens": []int{1, 2},
				},
			},
			expectUpdated: true,
		},
		{
			name: "disaggregated_params inside choices[0]",
			response: map[string]any{
				"choices": []any{
					map[string]any{
						"disaggregated_params": map[string]any{
							"request_type": "context_only",
						},
					},
				},
			},
			expectUpdated: true,
		},
		{
			name: "no disaggregated_params in response",
			response: map[string]any{
				"choices": []any{
					map[string]any{"message": map[string]any{"content": "hello"}},
				},
			},
			expectUpdated: false,
		},
		{
			name: "disaggregated_params has wrong type",
			response: map[string]any{
				"disaggregated_params": "not-a-map",
			},
			expectError:   true,
			errorContains: "disaggregated_params has unexpected type",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := &pdRouter{}
			pod := &v1.Pod{Status: v1.PodStatus{PodIP: "10.0.0.1"}}
			routingCtx := &types.RoutingContext{
				RequestID: "trt-test",
				ReqBody:   []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
				Context:   context.Background(),
			}

			err := router.updateRoutingContextWithTRTDisaggParams(routingCtx, mustMarshalJSON(t, tt.response), pod)

			if tt.expectError {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.errorContains)
				return
			}

			assert.NoError(t, err)

			var updatedRequest map[string]any
			err = sonic.Unmarshal(routingCtx.ReqBody, &updatedRequest)
			assert.NoError(t, err)

			disaggParams, exists := updatedRequest["disaggregated_params"]
			if tt.expectUpdated {
				assert.True(t, exists, "disaggregated_params should be set in updated request body")
				disaggMap := disaggParams.(map[string]any)
				// request_type must be overridden to generation_only
				assert.Equal(t, "generation_only", disaggMap["request_type"])
			} else {
				assert.False(t, exists, "disaggregated_params should not be added when absent from response")
			}
		})
	}
}

// Common test utilities

// mustMarshalJSON encodes v as the raw JSON bytes a prefill pod would return,
// so table-driven tests can keep describing responses as map[string]any.
func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := sonic.Marshal(v)
	if err != nil {
		t.Fatalf("failed to marshal test JSON: %v", err)
	}
	return b
}

func TestSelectKvConnectorType(t *testing.T) {
	old := aibrixKVConnectorType
	aibrixKVConnectorType = KVConnectorTypeSHFS
	defer func() {
		aibrixKVConnectorType = old
	}()

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "empty label falls back to global config",
			input:    "",
			expected: KVConnectorTypeSHFS,
		},
		{
			name:     "pod label overrides to nixl",
			input:    KVConnectorTypeNIXL,
			expected: KVConnectorTypeNIXL,
		},
		{
			name:     "pod label overrides to shfs",
			input:    KVConnectorTypeSHFS,
			expected: KVConnectorTypeSHFS,
		},
		{
			name:     "connector type is case insensitive",
			input:    "ShFs",
			expected: KVConnectorTypeSHFS,
		},
		{
			name:     "invalid label falls back to global config",
			input:    "invalid",
			expected: KVConnectorTypeSHFS,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := selectKvConnectorType(tt.input)
			assert.Equal(t, tt.expected, actual)
		})
	}
}
