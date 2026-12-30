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
	"context"
	"fmt"
	"time"

	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
	"k8s.io/klog/v2"
)

func (s *Server) checkTPM(ctx context.Context, username string, tpmLimit int64) (envoyTypePb.StatusCode, error) {
	tpmCurrent, err := s.ratelimiter.Get(ctx, fmt.Sprintf("%v_TPM_CURRENT", username))
	if err != nil {
		return envoyTypePb.StatusCode_InternalServerError, fmt.Errorf("fail to get TPM for user: %v", username)
	}

	if tpmCurrent >= tpmLimit {
		return envoyTypePb.StatusCode_TooManyRequests, fmt.Errorf("user: %v has exceeded TPM: %v", username, tpmLimit)
	}

	return envoyTypePb.StatusCode_OK, nil
}

// enforceModelRPS atomically increments the per-profile RPS counter and rejects the request
// if the new value exceeds the limit. A rejected increment never admitted a request, so it
// is refunded immediately (rather than left for HandleRequestBody's needsRollback defer,
// which is not registered until after this returns) -- otherwise every 429 would
// permanently consume a slot in the window it was rejected from.
func (s *Server) enforceModelRPS(ctx context.Context, model string, routingCtx *types.RoutingContext) *extProcPb.ProcessingResponse {
	if routingCtx.ConfigProfile == nil || routingCtx.ConfigProfile.RequestsPerSecond <= 0 {
		return nil
	}
	limit := routingCtx.ConfigProfile.RequestsPerSecond
	window := rateWindow(routingCtx.ConfigProfile.RateWindowSeconds)
	key := modelRPSKey(model, routingCtx.ConfigProfile.ProfileName)
	newVal, err := s.modelRateLimiter.Incr(ctx, key, 1, window...)
	if err != nil {
		klog.ErrorS(err, "fail to increment RPS for model", "model", model, "profile", routingCtx.ConfigProfile.ProfileName)
		return util.BuildErrorResponse(envoyTypePb.StatusCode_InternalServerError,
			fmt.Sprintf("fail to increment RPS for model: %v", model),
			"", "", HeaderErrorIncrModelRPS, "true")
	}
	if newVal > limit {
		if _, derr := s.modelRateLimiter.Incr(ctx, key, -1, window...); derr != nil {
			klog.ErrorS(derr, "fail to refund rejected RPS increment for model", "model", model, "profile", routingCtx.ConfigProfile.ProfileName)
		}
		headers := []string{HeaderErrorModelRPSExceeded, "true"}
		// Report the profile that config-profile auto selected, as a routed response does.
		if profile, ok := routingCtx.RespHeaders[HeaderAIBrixConfigProfile]; ok {
			headers = append(headers, HeaderAIBrixConfigProfile, profile)
		}
		return util.BuildErrorResponse(envoyTypePb.StatusCode_TooManyRequests,
			fmt.Sprintf("model: %v has exceeded RPS: %v", model, limit),
			ErrorCodeRateLimitExceeded, "", headers...)
	}
	return nil
}

// decrModelRPS decrements the per-profile RPS counter by 1. Call this when a routing
// failure occurs after enforceModelRPS has already incremented the counter, so that
// requests which never reached the backend do not consume quota.
// Note: if the 1-second window expires between the increment and this decrement, the
// decrement lands on a fresh (zero) key and drives the counter negative. Preventing this
// would require an atomic floor-at-zero Lua script, which is not worth the added complexity
// given the window resets within one second and the counter self-corrects.
func (s *Server) decrModelRPS(ctx context.Context, model string, routingCtx *types.RoutingContext) {
	if routingCtx.ConfigProfile == nil || routingCtx.ConfigProfile.RequestsPerSecond <= 0 {
		return
	}
	key := modelRPSKey(model, routingCtx.ConfigProfile.ProfileName)
	if _, err := s.modelRateLimiter.Incr(ctx, key, -1, rateWindow(routingCtx.ConfigProfile.RateWindowSeconds)...); err != nil {
		klog.ErrorS(err, "fail to decrement RPS for model", "model", model, "profile", routingCtx.ConfigProfile.ProfileName)
	}
}

// modelRPSKey returns the RPS counter key for model and profile. An empty profile
// keeps the per-model key.
func modelRPSKey(model, profile string) string {
	if profile == "" {
		return fmt.Sprintf("%v_MODEL_RPS_CURRENT", model)
	}
	return fmt.Sprintf("%v_MODEL_RPS_CURRENT:%v", model, profile)
}

// rateWindow converts RateWindowSeconds into the variadic window override accepted by
// ratelimiter.RateLimiter.Incr. A window of 1s or less means "use the limiter's default",
// so it's represented as no override at all.
func rateWindow(seconds int64) []time.Duration {
	if seconds <= 1 {
		return nil
	}
	return []time.Duration{time.Duration(seconds) * time.Second}
}
