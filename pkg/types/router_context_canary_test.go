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

import (
	"context"
	"testing"
)

// TestRoutingContextResetClearsCanary guards the pooled RoutingContext: a
// context that carried a canary request must not hand that flag to the next
// request that reuses it.
func TestRoutingContextResetClearsCanary(t *testing.T) {
	ctx := NewRoutingContext(context.Background(), "", "model", "", "req", "")
	ctx.Canary = true
	ctx.reset(context.Background(), "", "model", "", "req", "")
	if ctx.Canary {
		t.Fatal("reset() must clear Canary")
	}
}
