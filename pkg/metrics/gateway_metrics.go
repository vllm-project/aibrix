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

package metrics

const (
	GatewayRequestTotal  = "gateway_request_total"
	GatewayInFlight      = "gateway_in_flight_requests"
	GatewayModelInFlight = "gateway_model_in_flight_requests"

	// counter to track panics recovered on the request path instead of letting
	// one defective request end the process
	GatewayRequestPanicTotal = "gateway_request_panic_total"

	// Count of streamed responses where first token delay > 1s
	GatewayFirstTokenDelayOver1sTotal = "gateway_first_token_delay_over_1s_total"

	// counter to track #success & #fail requests for each model
	GatewayRequestModelSuccessTotal = "gateway_request_model_success_total"
	GatewayRequestModelFailTotal    = "gateway_request_model_fail_total"

	// counter to track #prompt & #completion tokenss
	GatewayPromptTokenBucketTotal     = "gateway_prompt_token_bucket_total"
	GatewayCompletionTokenBucketTotal = "gateway_completion_token_bucket_total"

	// Summable token counters for cost-per-million-token calculations.
	GatewayInputTokensTotal       = "gateway_input_tokens_total"
	GatewayOutputTokensTotal      = "gateway_output_tokens_total"
	GatewayRequestsWithUsageTotal = "gateway_requests_with_usage_total"

	// counter to track per-user TPM increments that failed after the response
	// was served, so the tokens were not charged against the user's limit
	GatewayTPMIncrementFailuresTotal = "gateway_tpm_increment_failures_total"

	// counter to track non-streamed responses whose body exceeded the per-request
	// buffer cap: the gateway stops buffering and forwards them without reading usage,
	// so those requests go uncharged
	GatewayResponseBufferOverflowTotal = "gateway_response_buffer_overflow_total"

	// counter to track #success & #fail prefill requests
	GatewayPrefillRequestSuccessTotal = "gateway_prefill_request_success_total"
	GatewayPrefillRequestFailTotal    = "gateway_prefill_request_fail_total"

	// gauge to track #outstanding prefill requests
	GatewayPrefillOutstandingRequests = "gateway_prefill_outstanding_requests"

	// counter to track the media items the gateway sends to EPD encode pods
	GatewayPDEncodeRequestTotal = "gateway_pd_encode_request_total"

	// counter to track the decode-leg aborts the gateway fires when the
	// prefill leg of a PD request fails or the decode watchdog gives up on it
	GatewayPDDecodeAbortTotal = "gateway_pd_decode_abort_total"

	// counter to track client-facing fail-fast actions taken on a PD prefill failure
	GatewayPDPrefillFailureTotal = "gateway_pd_prefill_failure_total"

	// counter to track PD decode legs the gateway gave up on because they
	// stopped responding, by watchdog phase
	GatewayPDDecodeWatchdogTotal = "gateway_pd_decode_watchdog_total"

	// counter to track best-effort compensating DELETE calls sent to the creating
	// pod when async video job registration fails after the backend accepted create
	GatewayAsyncVideoCompensatingDeleteTotal = "gateway_async_video_compensating_delete_total"

	// counter to track #prefill & #decode pods selected by pd
	PDSelectedPrefillPodTotal = "pd_selected_prefill_pod_total"
	PDSelectedDecodePodTotal  = "pd_selected_decode_pod_total"
	// PDDecodePrefixMatchTotal counts decode picks made while decode prefix
	// affinity was active, labelled result=hit|miss by whether the selected pod
	// held a prefix match.
	PDDecodePrefixMatchTotal = "pd_decode_prefix_match_total"
	// PDPrefixUpdateDroppedTotal counts prefix credits the PD router dropped
	// because its update channel was full.
	PDPrefixUpdateDroppedTotal = "pd_prefix_update_dropped_total"

	// gauges to track the token-weighted prefill load the pd router has
	// charged to each prefill pod (token_load prefill score policy)
	PDTokenLoadActiveTokens = "pd_token_load_active_tokens"
	PDTokenLoadKVTokens     = "pd_token_load_kv_tokens"
	// gauge to track the prompt tokens the pd router has handed to each decode
	// pod (token_load decode score policy)
	PDTokenLoadDecodeTokens = "pd_token_load_decode_tokens"

	// counters and a gauge of the adaptive bucket-serve plan of the pd prefill
	// routing: the requests and prompt tokens each banded roleset carried, and
	// the current upper bound of the bands it holds
	PDBucketServeBandTotal         = "pd_bucket_serve_band_total"
	PDBucketServePromptTokensTotal = "pd_bucket_serve_prompt_tokens_total"
	PDBucketServeBandMax           = "pd_bucket_serve_band_max"

	// Duration bucket counters for timing breakdowns
	GatewayRoutingTimeBucketTotal    = "gateway_routing_time_bucket_total"
	GatewayPrefillTimeBucketTotal    = "gateway_prefill_time_bucket_total"
	GatewayKVTransferTimeBucketTotal = "gateway_kv_transfer_time_bucket_total"
	GatewayTTFTBucketTotal           = "gateway_ttft_bucket_total"
	GatewayTPOTBucketTotal           = "gateway_tpot_bucket_total"
	GatewayDecodeTimeBucketTotal     = "gateway_decode_time_bucket_total"
	GatewayTotalTimeBucketTotal      = "gateway_total_time_bucket_total"

	// Queue observability: how long requests wait in the gateway's SLO queue before
	// dispatch, how deep the queue is, and how requests leave it. Signals stay
	// low-cardinality on purpose: model, adapter, and the gateway pod only.
	GatewayQueueWaitTimeBucketTotal = "gateway_queue_wait_time_bucket_total"
	GatewayQueuePendingRequests     = "gateway_queue_pending_requests"
	GatewayQueueOutcomeTotal        = "gateway_queue_outcome_total"
	GatewayQueueFIFOFallbackTotal   = "gateway_queue_fifo_fallback_total"

	// Pod blacklist (see pkg/plugins/gateway/blacklist). Low-cardinality on purpose: model,
	// adapter and the gateway pod, plus the reason or verdict, never the pod.
	//
	// Exclusions counts each time a pod becomes excluded, by reason: probe_dead,
	// probe_degraded, load_outlier or flaky_readd. Recoveries counts a pod leaving
	// exclusion early, by reason: probe_healthy or load_recovered. ProbeTotal counts every
	// probe the sweep sends, by verdict (healthy, degraded, dead). A burst of dead verdicts
	// across a whole model is a gateway-side fault, not a fleet of dead pods. ExcludedPods is
	// how many pods the blacklist currently excludes on this gateway, as of the end of the
	// last sweep. FallbackTotal counts requests routed with the blacklist ignored, by
	// reason: all_excluded (every pod was excluded), over_cap (more than
	// AIBRIX_POD_BLACKLIST_MAX_EXCLUDED_PERCENT of them were) or roleset_incomplete (a PD
	// request whose non-excluded pods left the PD router no RoleSet to route to).
	GatewayPodBlacklistExclusionsTotal = "gateway_pod_blacklist_exclusions_total"
	GatewayPodBlacklistRecoveriesTotal = "gateway_pod_blacklist_recoveries_total"
	GatewayPodBlacklistProbeTotal      = "gateway_pod_blacklist_probe_total"
	GatewayPodBlacklistExcludedPods    = "gateway_pod_blacklist_excluded_pods"
	GatewayPodBlacklistFallbackTotal   = "gateway_pod_blacklist_fallback_total"
	// GatewayPodBlacklistReselectTotal counts requests whose candidate stage re-ran over all
	// non-blacklisted ready pods because too many or all candidates were excluded while the
	// fleet as a whole stayed within the cap, by reason (all_excluded or over_cap).
	GatewayPodBlacklistReselectTotal = "gateway_pod_blacklist_reselect_total"
	// GatewayPodBlacklistRequestFailuresTotal counts upstream failure statuses the request-failure
	// source saw, by status and by outcome (counted or ignored while the pod was excluded).
	GatewayPodBlacklistRequestFailuresTotal = "gateway_pod_blacklist_request_failures_total"
)

var (
	GatewayMetrics = map[string]Metric{
		GatewayRequestTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total number of requests received by the gateway",
		},
		GatewayRequestPanicTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Requests the gateway plugin recovered from a panic on the request path",
		},

		GatewayRequestModelSuccessTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total number of successful requests received by the gateway for each model",
		},
		GatewayRequestModelFailTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total number of failed requests received by the gateway for each model",
		},

		GatewayPrefillRequestSuccessTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total number of successful prefill requests received by the gateway",
		},
		GatewayPrefillRequestFailTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total number of failed prefill requests received by the gateway",
		},

		GatewayPrefillOutstandingRequests: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Gauge,
			},
			Description: "Total number of outstanding prefill requests received by the gateway",
		},
		GatewayPDEncodeRequestTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total number of media items the gateway sent to EPD encode pods, by result",
		},
		GatewayPDDecodeAbortTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total number of decode-leg aborts attempted by the gateway after a PD prefill failure or a decode watchdog timeout, by prefill failure class (or watchdog trigger) and abort result",
		},
		GatewayPDPrefillFailureTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total number of PD prefill failures the gateway acted on for the client, by prefill failure class and the stage the decode leg had reached",
		},
		GatewayPDDecodeWatchdogTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total number of PD decode legs the gateway failed because the decode pod stopped responding, by watchdog phase (first_response, stream_idle)",
		},
		GatewayAsyncVideoCompensatingDeleteTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total number of best-effort compensating DELETE calls sent to the creating pod when async video job registration fails, by result (success, not_found, error, timeout, skipped)",
		},
		PDTokenLoadActiveTokens: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Gauge,
			},
			Description: "Estimated prompt tokens of the prefill requests currently in flight on a prefill pod, as charged by the pd router",
		},
		PDTokenLoadKVTokens: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Gauge,
			},
			Description: "Estimated prompt tokens whose KV cache is still resident on a prefill pod, as charged by the pd router",
		},
		PDTokenLoadDecodeTokens: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Gauge,
			},
			Description: "Estimated prompt tokens of the requests the pd router has routed to a decode pod that have not completed yet",
		},
		PDBucketServeBandTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Requests the pd router banded to a roleset by the adaptive bucket-serve plan",
		},
		PDBucketServePromptTokensTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Prompt tokens the pd router banded to a roleset by the adaptive bucket-serve plan",
		},
		PDBucketServeBandMax: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Gauge,
			},
			Description: "Current highest upper prompt-length bound among the adaptive bucket-serve bands a roleset holds",
		},
		GatewayInFlight: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Gauge,
			},
			Description: "Current number of requests in flight (i.e., being processed) by the gateway",
		},
		GatewayModelInFlight: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Gauge,
			},
			Description: "Current number of in-flight gateway requests per model",
		},

		// The 1-minute rolling rate at which requests complete on an inference pod,
		// as this gateway tracks it (see Store.updateRealtimeRunningRequestsDrainRate1m).
		// The PD-disaggregation decode router scores decode pods on it. Pod-scoped, so
		// it describes the whole pod even when it serves several models or adapters;
		// the model label is the pod's model.aibrix.ai/name label, or the annotation
		// of the same name, empty when neither is set. Exported at scrape time by the
		// gateway's pod metrics collector, so a deleted or relabeled pod leaves no series.
		RealtimeRunningRequestsDrainRate1m: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Gauge,
			},
			Description: "1-minute rolling rate of requests completed per second on an inference pod, as tracked by the gateway",
		},

		GatewayFirstTokenDelayOver1sTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Count of streamed responses where first token delay > 1s",
		},
		// Bucketized prompt token counters
		GatewayPromptTokenBucketTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Requests counted by prompt token bucket",
		},
		// Bucketized completion token counters
		GatewayCompletionTokenBucketTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Requests counted by completion token bucket",
		},
		GatewayInputTokensTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total input (prompt) tokens from completed requests with usage",
		},
		GatewayOutputTokensTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total output (completion) tokens from completed requests with usage",
		},
		GatewayRequestsWithUsageTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Requests with usage information, labeled by has_usage",
		},
		GatewayTPMIncrementFailuresTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total number of per-user TPM increments that failed after the response was served, so the tokens went uncharged, by reason (cancelled or error)",
		},
		GatewayResponseBufferOverflowTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total number of non-streamed responses that exceeded the per-request buffer cap, so the gateway stopped buffering and forwarded them without reading usage (the request went uncharged)",
		},
		PDSelectedPrefillPodTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total selections of prefill pods by the PD router",
		},
		PDSelectedDecodePodTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Total selections of decode pods by the PD router",
		},
		PDDecodePrefixMatchTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Decode picks made with decode prefix affinity active, by result (hit when the selected decode pod held a prefix match, miss otherwise)",
		},
		PDPrefixUpdateDroppedTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType: MetricType{
				Raw: Counter,
			},
			Description: "Prefix credits dropped by the PD router because the update channel was full (the prefill and decode credits drop together)",
		},
		// Duration bucket counters
		GatewayRoutingTimeBucketTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Requests counted by routing time bucket",
		},
		GatewayPrefillTimeBucketTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Requests counted by prefill time bucket",
		},
		GatewayKVTransferTimeBucketTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Requests counted by KV transfer time bucket",
		},
		GatewayTTFTBucketTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Requests counted by TTFT bucket",
		},
		GatewayTPOTBucketTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Requests counted by TPOT bucket",
		},
		GatewayDecodeTimeBucketTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Requests counted by decode time bucket",
		},
		GatewayTotalTimeBucketTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Requests counted by total time bucket",
		},
		GatewayQueueWaitTimeBucketTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Requests counted by time spent waiting in the gateway SLO queue before dispatch",
		},
		GatewayQueuePendingRequests: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Gauge},
			Description:  "Current number of requests waiting in the gateway SLO queue for the model",
		},
		GatewayQueueOutcomeTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Requests leaving the gateway SLO queue, by routing outcome",
		},
		GatewayQueueFIFOFallbackTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Requests the gateway SLO queue dispatched FIFO because no profile or SLO information was available",
		},

		GatewayPodBlacklistExclusionsTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Times the pod blacklist excluded a pod from routing, by reason",
		},
		GatewayPodBlacklistRecoveriesTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Times the pod blacklist lifted a pod's exclusion before its deadline, by reason",
		},
		GatewayPodBlacklistProbeTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Background health probes the pod blacklist sent, by verdict",
		},
		GatewayPodBlacklistExcludedPods: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Gauge},
			Description:  "Pods the pod blacklist currently excludes from routing on this gateway",
		},
		GatewayPodBlacklistFallbackTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Requests routed with the pod blacklist ignored, because every pod or too many of them were excluded, or a PD request had no complete RoleSet left",
		},
		GatewayPodBlacklistReselectTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Requests whose candidate stage re-ran over all non-blacklisted ready pods because too many or all candidates were excluded",
		},
		GatewayPodBlacklistRequestFailuresTotal: {
			MetricScope:  PodMetricScope,
			MetricSource: PodRawMetrics,
			MetricType:   MetricType{Raw: Counter},
			Description:  "Upstream failure statuses (502, 503, 504) the pod blacklist saw in responses, by status and outcome",
		},
	}
)

func init() {
	for k, v := range GatewayMetrics {
		Metrics[k] = v
	}
}
