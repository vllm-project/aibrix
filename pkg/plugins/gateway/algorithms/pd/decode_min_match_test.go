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

package pd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
)

// setDecodeFloor pins the decode floor for one test, whatever the environment says.
func setDecodeFloor(t *testing.T, v float64) {
	t.Helper()
	old := decodeMinMatchPct
	decodeMinMatchPct = v
	t.Cleanup(func() { decodeMinMatchPct = old })
}

func TestEffectiveDecodeMinMatchPct(t *testing.T) {
	setDecodeFloor(t, 10)
	assert.Equal(t, decodeMinMatchPct, effectiveDecodeMinMatchPct(0), "no override uses the decode floor")
	assert.Equal(t, 30.0, effectiveDecodeMinMatchPct(30), "an override above 0 wins")
}

func TestCacheLoadDecodePolicy_MinMatchFloor(t *testing.T) {
	policy := CacheLoadDecodePolicy{}
	pod := &v1.Pod{}
	overrides := *types.DefaultPDOverrides()
	overrides.MinMatchPct = 0
	ctx := knobsContext(t, &overrides)

	setDecodeFloor(t, 10)
	floor := decodeMinMatchPct
	require.Greater(t, floor, 0.0)
	below := floor - 1
	above := floor + 2

	none := policy.ScoreDecodePod(ctx, pod, cacheLoadInput(0, 0, 10))
	assert.Equal(t, none, policy.ScoreDecodePod(ctx, pod, cacheLoadInput(below, 0, 10)), "a match below the floor scores like no match")
	assert.Less(t, policy.ScoreDecodePod(ctx, pod, cacheLoadInput(above, 0, 10)), none, "a match above the floor is discounted")

	// An explicit effective MinMatchPct replaces the decode floor.
	overrides.MinMatchPct = 5
	ctx5 := knobsContext(t, &overrides)
	assert.Less(t, policy.ScoreDecodePod(ctx5, pod, cacheLoadInput(6, 0, 10)),
		policy.ScoreDecodePod(ctx5, pod, cacheLoadInput(0, 0, 10)), "override 5 lets a 6 percent match count even below the decode floor")
	assert.Equal(t, 5.0, EffectiveDecodeMinMatchPct(ctx5))
}
