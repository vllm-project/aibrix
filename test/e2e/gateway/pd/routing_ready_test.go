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

package e2e

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"

	framework "github.com/vllm-project/aibrix/test/e2e/framework"
)

// pdRoutingReadiness remembers the models whose PD routing a test has already waited for.
//
// The wait takes three successful requests in a row, about two seconds, and most tests ran it
// before their first request even though nothing had changed since the test before. A model is
// waited for once, then not again until a test changes what the gateway routes to: one that
// deletes a pod forgets that pod's model, and one that restarts the gateway forgets them all.
// Both do so before the wait of their own, so that wait is a real one.
type pdRoutingReadiness struct {
	mu    sync.Mutex
	ready map[string]struct{}
}

// pdRouting is the package's record. The tests run one at a time, but the lock keeps it safe if
// that changes.
var pdRouting = &pdRoutingReadiness{ready: map[string]struct{}{}}

// waitForPDDisaggregationRouting waits until the gateway can route a PD request for modelName,
// unless an earlier wait for it still holds.
func waitForPDDisaggregationRouting(t *testing.T, modelName string) {
	t.Helper()
	pdRouting.wait(t, modelName, framework.WaitForPDDisaggregationRouting)
}

// forgetPDRoutingReadiness drops what is known about the named models, or about every model when
// none is named, so the next wait for them polls again. Call it after a test deletes a pod or
// restarts the gateway.
func forgetPDRoutingReadiness(models ...string) {
	pdRouting.forget(models...)
}

func (r *pdRoutingReadiness) wait(t *testing.T, modelName string, gate func(*testing.T, string)) {
	t.Helper()
	r.mu.Lock()
	_, ready := r.ready[modelName]
	r.mu.Unlock()
	if ready {
		return
	}
	// Recorded only after the gate returns: a gate that fails stops the test, and the model
	// stays unverified for the next one.
	gate(t, modelName)
	r.mu.Lock()
	r.ready[modelName] = struct{}{}
	r.mu.Unlock()
}

func (r *pdRoutingReadiness) forget(models ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(models) == 0 {
		clear(r.ready)
		return
	}
	for _, model := range models {
		delete(r.ready, model)
	}
}

func TestPDRoutingReadinessWaitsOncePerModelUntilForgotten(t *testing.T) {
	r := &pdRoutingReadiness{ready: map[string]struct{}{}}
	var polled []string
	gate := func(_ *testing.T, model string) { polled = append(polled, model) }

	r.wait(t, "a", gate)
	r.wait(t, "a", gate)
	r.wait(t, "b", gate)
	assert.Equal(t, []string{"a", "b"}, polled, "each model is waited for once while nothing changes")

	r.forget("a")
	r.wait(t, "a", gate)
	r.wait(t, "b", gate)
	assert.Equal(t, []string{"a", "b", "a"}, polled, "forgetting one model leaves the others verified")

	r.forget()
	r.wait(t, "a", gate)
	r.wait(t, "b", gate)
	assert.Equal(t, []string{"a", "b", "a", "a", "b"}, polled, "forgetting with no names drops every model")
}
