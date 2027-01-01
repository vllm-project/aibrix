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

package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
)

func TestSwapDefaultRegistryForTestRestoresState(t *testing.T) {
	// Capture the real state so the seeded sentinels do not leak into other tests.
	originalRegisterer := prometheus.DefaultRegisterer
	originalGatherer := prometheus.DefaultGatherer

	customGaugesMu.RLock()
	originalGauges, originalGaugeLabelNames := customGauges, customGaugeLabelNames
	customGaugesMu.RUnlock()

	customCountersMu.RLock()
	originalCounters, originalCounterLabelNames := customCounters, customCounterLabelNames
	customCountersMu.RUnlock()

	customCounterSnapshotsMu.RLock()
	originalCounterSnapshots := customCounterSnapshots
	customCounterSnapshotsMu.RUnlock()

	customHistogramsMu.RLock()
	originalHistograms := customHistograms
	customHistogramsMu.RUnlock()

	t.Cleanup(func() {
		prometheus.DefaultRegisterer = originalRegisterer
		prometheus.DefaultGatherer = originalGatherer

		customGaugesMu.Lock()
		customGauges, customGaugeLabelNames = originalGauges, originalGaugeLabelNames
		customGaugesMu.Unlock()

		customCountersMu.Lock()
		customCounters, customCounterLabelNames = originalCounters, originalCounterLabelNames
		customCountersMu.Unlock()

		customCounterSnapshotsMu.Lock()
		customCounterSnapshots = originalCounterSnapshots
		customCounterSnapshotsMu.Unlock()

		customHistogramsMu.Lock()
		customHistograms = originalHistograms
		customHistogramsMu.Unlock()
	})

	gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "swap_seed_gauge", Help: "seed"}, []string{"pod"})
	counter := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "swap_seed_counter", Help: "seed"}, []string{"pod"})
	counterSnapshot := newCounterCollector("swap_seed_counter_snapshot", "seed", []string{"pod"})
	histogram := newHistogramCollector("swap_seed_histogram", "seed", []string{"pod"})

	customGaugesMu.Lock()
	customGauges = map[string]*prometheus.GaugeVec{"swap_seed_gauge": gauge}
	customGaugeLabelNames = map[string][]string{"swap_seed_gauge": {"pod"}}
	customGaugesMu.Unlock()

	customCountersMu.Lock()
	customCounters = map[string]*prometheus.CounterVec{"swap_seed_counter": counter}
	customCounterLabelNames = map[string][]string{"swap_seed_counter": {"pod"}}
	customCountersMu.Unlock()

	customCounterSnapshotsMu.Lock()
	customCounterSnapshots = map[string]*counterCollector{"swap_seed_counter_snapshot": counterSnapshot}
	customCounterSnapshotsMu.Unlock()

	customHistogramsMu.Lock()
	customHistograms = map[string]*histogramCollector{"swap_seed_histogram": histogram}
	customHistogramsMu.Unlock()

	registry, restore := SwapDefaultRegistryForTest()

	assert.Same(t, registry, prometheus.DefaultRegisterer, "swap must install the new registry as the registerer")
	assert.Same(t, registry, prometheus.DefaultGatherer, "swap must install the new registry as the gatherer")

	customGaugesMu.RLock()
	assert.Empty(t, customGauges, "swap must clear cached gauges")
	assert.Empty(t, customGaugeLabelNames, "swap must clear cached gauge label names")
	customGaugesMu.RUnlock()

	customCountersMu.RLock()
	assert.Empty(t, customCounters, "swap must clear cached counters")
	assert.Empty(t, customCounterLabelNames, "swap must clear cached counter label names")
	customCountersMu.RUnlock()

	customCounterSnapshotsMu.RLock()
	assert.Empty(t, customCounterSnapshots, "swap must clear cached counter snapshots")
	customCounterSnapshotsMu.RUnlock()

	customHistogramsMu.RLock()
	assert.Empty(t, customHistograms, "swap must clear cached histograms")
	customHistogramsMu.RUnlock()

	restore()

	assert.Same(t, originalRegisterer, prometheus.DefaultRegisterer, "restore must put the registerer back")
	assert.Same(t, originalGatherer, prometheus.DefaultGatherer, "restore must put the gatherer back")

	customGaugesMu.RLock()
	assert.Same(t, gauge, customGauges["swap_seed_gauge"], "restore must put cached gauges back")
	assert.Equal(t, []string{"pod"}, customGaugeLabelNames["swap_seed_gauge"], "restore must put gauge label names back")
	customGaugesMu.RUnlock()

	customCountersMu.RLock()
	assert.Same(t, counter, customCounters["swap_seed_counter"], "restore must put cached counters back")
	assert.Equal(t, []string{"pod"}, customCounterLabelNames["swap_seed_counter"], "restore must put counter label names back")
	customCountersMu.RUnlock()

	customCounterSnapshotsMu.RLock()
	assert.Same(t, counterSnapshot, customCounterSnapshots["swap_seed_counter_snapshot"], "restore must put cached counter snapshots back")
	customCounterSnapshotsMu.RUnlock()

	customHistogramsMu.RLock()
	assert.Same(t, histogram, customHistograms["swap_seed_histogram"], "restore must put cached histograms back")
	customHistogramsMu.RUnlock()
}
