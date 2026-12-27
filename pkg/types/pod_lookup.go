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

// podLookup boxes the shared lookup so it can sit behind an atomic pointer.
type podLookup struct {
	value any
}

// PodLookup returns what a strategy looked up for the pods it scored earlier in this routing
// decision, or nil. The value belongs to the package that stored it (cache.RoutingPods, which
// this package cannot import); the reader checks that it covers its own pods.
func (r *RoutingContext) PodLookup() any {
	if r == nil {
		return nil
	}
	l := r.podLookup.Load()
	if l == nil {
		return nil
	}
	return l.value
}

// SetPodLookup shares value, which must not change afterwards, with the strategies that score
// later in this decision. Outside StartRunningRequestsSnapshot and StopRunningRequestsSnapshot
// it does nothing, so a caller that scores without a decision always looks pods up again.
func (r *RoutingContext) SetPodLookup(value any) {
	if r == nil || r.runningRequests.Load() == nil {
		return
	}
	r.podLookup.Store(&podLookup{value: value})
}
