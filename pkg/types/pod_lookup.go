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

import "sync/atomic"

// PodLookup holds what a strategy looked up for the pods it scored, for the strategies that
// score later in the same routing decision. Each decision has its own: a reader takes it before
// it resolves pods, so a value it stores after the decision ended never reaches the next one.
// The value belongs to the package that stored it (cache.RoutingPods, which this package cannot
// import); the reader checks that it covers its own pods. A nil PodLookup holds nothing.
type PodLookup struct {
	value atomic.Pointer[any]
}

// Load returns the stored value, or nil.
func (l *PodLookup) Load() any {
	if l == nil {
		return nil
	}
	if v := l.value.Load(); v != nil {
		return *v
	}
	return nil
}

// Store shares value, which must not change afterwards.
func (l *PodLookup) Store(value any) {
	if l != nil {
		l.value.Store(&value)
	}
}

// PodLookup returns the current routing decision's lookup. It is nil outside
// StartRunningRequestsSnapshot and StopRunningRequestsSnapshot, so a caller that scores without
// a decision always looks pods up again.
func (r *RoutingContext) PodLookup() *PodLookup {
	if r == nil {
		return nil
	}
	return r.podLookup.Load()
}
