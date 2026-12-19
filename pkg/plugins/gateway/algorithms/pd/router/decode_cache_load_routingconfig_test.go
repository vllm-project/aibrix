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
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/configprofiles"
	"github.com/vllm-project/aibrix/pkg/types"
)

// TestPDRouter_CacheLoadSelectableThroughRoutingConfig checks that a model
// profile can switch decode scoring to cache_load without a gateway restart,
// and that a request without the override keeps the router default.
func TestPDRouter_CacheLoadSelectableThroughRoutingConfig(t *testing.T) {
	r, _ := newDecodeTokenLoadTestRouter(t)
	r.decodePolicy = pd.LoadBalancingDecodePolicy{}

	_, defPol, err := r.effectiveScorePolicies(tokenLoadRequest(t, "default", 100))
	require.NoError(t, err)
	assert.Equal(t, pd.DecodePolicyLoadBalancing, defPol.Name())

	routingConfig := json.RawMessage(fmt.Sprintf(`{"decodeScorePolicy":%q}`, pd.ScorePolicyCacheLoad))
	ctx := tokenLoadRequest(t, "via-routing-config", 100)
	ctx.ConfigProfile = &types.ResolvedConfigProfile{
		RoutingConfig: routingConfig,
		Routing:       configprofiles.ParseRoutingConfig(routingConfig),
	}
	_, decodePol, err := r.effectiveScorePolicies(ctx)
	require.NoError(t, err)
	assert.Equal(t, pd.DecodePolicyCacheLoad, decodePol.Name())
}
