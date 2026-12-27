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

package types

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPodLookupIsPerDecision(t *testing.T) {
	ctx := NewRoutingContext(context.Background(), "", "m", "", "req", "")
	defer ctx.Delete()

	// Outside a decision nothing is kept.
	ctx.PodLookup().Store("dropped")
	require.Nil(t, ctx.PodLookup().Load())

	ctx.StartRunningRequestsSnapshot()
	ctx.PodLookup().Store("first")
	require.Equal(t, "first", ctx.PodLookup().Load())
	ctx.StopRunningRequestsSnapshot()
	require.Nil(t, ctx.PodLookup().Load())
}

// Readers that took the first decision's lookup and store into it during or after the retry's
// start must not be seen by the retry.
func TestPodLookupLateStoreMissesRetry(t *testing.T) {
	ctx := NewRoutingContext(context.Background(), "", "m", "", "req", "")
	defer ctx.Delete()
	for i := 0; i < 200; i++ {
		ctx.StartRunningRequestsSnapshot()
		var taken, stored sync.WaitGroup
		for g := 0; g < 8; g++ {
			taken.Add(1)
			stored.Add(1)
			go func() {
				defer stored.Done()
				lookup := ctx.PodLookup()
				taken.Done()
				lookup.Store("old")
			}()
		}
		taken.Wait()
		ctx.StopRunningRequestsSnapshot()
		ctx.StartRunningRequestsSnapshot()
		stored.Wait()
		require.Nil(t, ctx.PodLookup().Load(), "decision %d", i)
		ctx.StopRunningRequestsSnapshot()
	}
}
