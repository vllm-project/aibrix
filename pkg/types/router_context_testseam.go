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

package types

// HasError returns true if the request has an error. Unlike GetError it never
// waits for the routing decision, so a test can assert that a request has not
// failed yet.
//
// Nothing in the gateway calls it: production code reads the outcome through
// TargetPod, GetError and HasRouted. It lives in this file, and not in a
// _test.go file, only because the tests that use it are in other packages
// (the queue router tests), which cannot see test-only code in this package.
func (r *RoutingContext) HasError() bool {
	pod := r.targetPod.Load()
	return pod == nil && r.getError() != nil
}
