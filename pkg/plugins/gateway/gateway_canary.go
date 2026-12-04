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
	"fmt"

	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/constants"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

// canaryHeaderEnabled reports whether v opts a request into canary routing.
// Only the exact value "true" is accepted; the caller rejects every other value,
// including "false", so a future meaning for either cannot arrive silently.
// The same rule marks canary pods: Kubernetes label values are case-sensitive,
// so a pod labelled "True" stays a production pod.
func canaryHeaderEnabled(v string) bool {
	return v == "true"
}

// resolveCanaryRequest validates the request's canary header and reports whether
// the request opted into canary routing. With the feature off the header is
// ignored; with it on, any value other than "true" is a client error, and so is
// more than one header.
func (s *Server) resolveCanaryRequest(requestID, value string, present, duplicate bool) (bool, *extProcPb.ProcessingResponse) {
	if !s.canaryRouting || !present {
		return false, nil
	}
	if duplicate {
		klog.V(2).InfoS("rejecting request with duplicate canary headers", "requestID", requestID)
		return false, duplicateCanaryHeaderResponse()
	}
	if !canaryHeaderEnabled(value) {
		klog.V(2).InfoS("rejecting request with invalid canary header", "requestID", requestID)
		return false, invalidCanaryHeaderResponse(value)
	}
	return true, nil
}

// headerMutation builds a request-header mutation. While canary routing is on,
// the canary header is a gateway control rather than an engine input, so it is
// removed before Envoy forwards the request to the selected pod.
func (s *Server) headerMutation(headers []*configPb.HeaderValueOption) *extProcPb.HeaderMutation {
	mutation := &extProcPb.HeaderMutation{SetHeaders: headers}
	if s.canaryRouting {
		mutation.RemoveHeaders = []string{HeaderCanary}
	}
	return mutation
}

// canaryCandidatePods returns the pod list a request may route over: the full
// list for production traffic, canary pods only for a canary request.
func (s *Server) canaryCandidatePods(routingCtx *types.RoutingContext, pods types.PodList) types.PodList {
	if !s.canaryRouting || !routingCtx.Canary {
		return pods
	}
	return canaryPodList(pods)
}

// applyCanaryPolicy enforces the canary contract after strategy validation and
// before the model-RPS charge. It returns the algorithm to use, or the response
// that must be sent instead of routing.
func (s *Server) applyCanaryPolicy(requestID, model string, routingCtx *types.RoutingContext, algorithm types.RoutingAlgorithm, pods types.PodList) (types.RoutingAlgorithm, *extProcPb.ProcessingResponse) {
	if !s.canaryRouting || !routingCtx.Canary {
		return algorithm, nil
	}
	if countRoutablePodsFromList(pods) == 0 {
		klog.InfoS("canary request has no routable canary pod", "requestID", requestID, "model", model)
		return algorithm, noCanaryBackendsResponse(model)
	}
	// RouterNotSet delegates to the HTTPRoute/Service and never sets
	// target-pod, so any pod could take the request. Use least-request over the
	// canary pods instead, the same precedent as POST /v1/videos.
	if algorithm == routing.RouterNotSet {
		routingCtx.Algorithm = routing.RouterLeastRequest
		klog.InfoS("canary request has no routing strategy; using least-request over canary pods",
			"requestID", requestID, "model", model)
		return routing.RouterLeastRequest, nil
	}
	return algorithm, nil
}

// canaryPodList keeps only the pods that carry the canary label. Order and pod
// objects are shared with the input; readiness is applied later by the routing
// path, exactly as it is for the full list.
func canaryPodList(pods types.PodList) types.PodList {
	if pods == nil {
		return &utils.PodArray{}
	}
	all := pods.All()
	filtered := make([]*v1.Pod, 0, len(all))
	for _, pod := range all {
		if isCanaryPod(pod) {
			filtered = append(filtered, pod)
		}
	}
	return &utils.PodArray{Pods: filtered}
}

// isCanaryPod reports whether pod is a canary replica.
func isCanaryPod(pod *v1.Pod) bool {
	if pod == nil {
		return false
	}
	return canaryHeaderEnabled(pod.Labels[constants.ModelLabelCanary])
}

// invalidCanaryHeaderResponse rejects a canary header value other than "true".
func invalidCanaryHeaderResponse(value string) *extProcPb.ProcessingResponse {
	return util.BuildErrorResponse(
		envoyTypePb.StatusCode_BadRequest,
		fmt.Sprintf("invalid %s header %q: only \"true\" is accepted", HeaderCanary, value),
		ErrorCodeInvalidCanaryHeader, HeaderCanary)
}

// duplicateCanaryHeaderResponse rejects a request that carries more than one
// x-aibrix-canary header. Accepting one of several values would make routing
// depend on header order, so duplicates fail closed.
func duplicateCanaryHeaderResponse() *extProcPb.ProcessingResponse {
	return util.BuildErrorResponse(
		envoyTypePb.StatusCode_BadRequest,
		fmt.Sprintf("duplicate %s headers are not allowed", HeaderCanary),
		ErrorCodeInvalidCanaryHeader, HeaderCanary)
}

// noCanaryBackendsResponse rejects a canary request whose model has no routable
// canary pod. A canary request never falls back to production pods.
func noCanaryBackendsResponse(model string) *extProcPb.ProcessingResponse {
	return util.GenerateErrorResponse(
		envoyTypePb.StatusCode_ServiceUnavailable,
		[]*configPb.HeaderValueOption{{Header: &configPb.HeaderValue{
			Key: HeaderErrorNoCanaryBackends, RawValue: []byte("true")}}},
		fmt.Sprintf("no canary backends available for model %s", model),
		ErrorCodeNoCanaryBackends, "")
}
