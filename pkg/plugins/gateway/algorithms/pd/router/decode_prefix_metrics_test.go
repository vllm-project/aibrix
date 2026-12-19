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

package router

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/vllm-project/aibrix/pkg/metrics"
)

// Dropped credits and decode prefix hits/misses are counted through the
// registered gateway metrics.
func TestDecodePrefixAffinity_Metrics(t *testing.T) {
	orig := metrics.IncrementCounterMetricFnForTest
	t.Cleanup(func() { metrics.IncrementCounterMetricFnForTest = orig })
	counts := map[string]float64{}
	metrics.IncrementCounterMetricFnForTest = func(name, _ string, value float64, labelNames []string, labelValues ...string) {
		key := name
		for i, n := range labelNames {
			if n == "result" {
				key += "|" + labelValues[i]
			}
		}
		counts[key] += value
	}

	for _, name := range []string{metrics.PDDecodePrefixMatchTotal, metrics.PDPrefixUpdateDroppedTotal} {
		def, ok := metrics.Metrics[name]
		assert.True(t, ok, "%s must be registered", name)
		assert.NotEmpty(t, def.Description)
	}

	recordDecodePrefixMatch(nil, nil, true)
	recordDecodePrefixMatch(nil, nil, false)
	recordDecodePrefixMatch(nil, nil, false)
	assert.Equal(t, 1.0, counts[metrics.PDDecodePrefixMatchTotal+"|hit"])
	assert.Equal(t, 2.0, counts[metrics.PDDecodePrefixMatchTotal+"|miss"])

	r := &pdRouter{prefixUpdateCh: make(chan prefixUpdateJob, 1)}
	r.enqueuePrefixUpdate(prefixUpdateJob{model: "m", pod: "ns/p"})
	r.enqueuePrefixUpdate(prefixUpdateJob{model: "m", pod: "ns/p", decodePod: "ns/d"})
	assert.Equal(t, 1.0, counts[metrics.PDPrefixUpdateDroppedTotal], "the dropped job is counted once")
}
