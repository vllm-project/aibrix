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

import "github.com/prometheus/client_golang/prometheus"

// SwapDefaultRegistryForTest points Prometheus' default registerer and gatherer
// at a fresh registry and clears the cached custom collectors, so metrics
// emitted afterwards bind to that registry instead of a collector cached by an
// earlier test. The returned function restores the previous registry and
// collectors, and must be deferred (for example, from t.Cleanup). It exists for
// tests in this package and in packages that import it; production code must
// not call it.
//
// It is not safe for tests that run in parallel: DefaultRegisterer and
// DefaultGatherer are process-wide and are reassigned without a lock (the cache
// maps are only cleared and restored under their own mutexes). Call it from
// serial tests.
func SwapDefaultRegistryForTest() (registry *prometheus.Registry, restore func()) {
	registry = prometheus.NewRegistry()

	previousRegisterer := prometheus.DefaultRegisterer
	previousGatherer := prometheus.DefaultGatherer
	prometheus.DefaultRegisterer = registry
	prometheus.DefaultGatherer = registry

	customGaugesMu.Lock()
	previousGauges, previousGaugeLabelNames := customGauges, customGaugeLabelNames
	customGauges = make(map[string]*prometheus.GaugeVec)
	customGaugeLabelNames = make(map[string][]string)
	customGaugesMu.Unlock()

	customCountersMu.Lock()
	previousCounters, previousCounterLabelNames := customCounters, customCounterLabelNames
	customCounters = make(map[string]*prometheus.CounterVec)
	customCounterLabelNames = make(map[string][]string)
	customCountersMu.Unlock()

	customCounterSnapshotsMu.Lock()
	previousCounterSnapshots := customCounterSnapshots
	customCounterSnapshots = make(map[string]*counterCollector)
	customCounterSnapshotsMu.Unlock()

	customHistogramsMu.Lock()
	previousHistograms := customHistograms
	customHistograms = make(map[string]*histogramCollector)
	customHistogramsMu.Unlock()

	return registry, func() {
		prometheus.DefaultRegisterer = previousRegisterer
		prometheus.DefaultGatherer = previousGatherer

		customGaugesMu.Lock()
		customGauges, customGaugeLabelNames = previousGauges, previousGaugeLabelNames
		customGaugesMu.Unlock()

		customCountersMu.Lock()
		customCounters, customCounterLabelNames = previousCounters, previousCounterLabelNames
		customCountersMu.Unlock()

		customCounterSnapshotsMu.Lock()
		customCounterSnapshots = previousCounterSnapshots
		customCounterSnapshotsMu.Unlock()

		customHistogramsMu.Lock()
		customHistograms = previousHistograms
		customHistogramsMu.Unlock()
	}
}
