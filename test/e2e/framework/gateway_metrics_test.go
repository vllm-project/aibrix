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

package e2eframework

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const exclusionsExposition = `# HELP gateway_pod_blacklist_exclusions_total Times the pod blacklist excluded a pod, by reason
# TYPE gateway_pod_blacklist_exclusions_total counter
gateway_pod_blacklist_exclusions_total{gateway_pod="gw",lora_adapter="",model="llama2-7b",reason="request_failures"} 2
gateway_pod_blacklist_exclusions_total{gateway_pod="gw",lora_adapter="a1",model="llama2-7b",reason="request_failures"} 1
gateway_pod_blacklist_exclusions_total{gateway_pod="gw",lora_adapter="",model="llama2-7b",reason="probe_dead"} 5
gateway_pod_blacklist_exclusions_total{gateway_pod="gw",lora_adapter="",model="llama2-7b-vllm",reason="request_failures"} 7
`

func TestCounterSum(t *testing.T) {
	series := func(model, value string) CounterSeries {
		return CounterSeries{
			Metric: "gateway_pod_blacklist_exclusions_total", Model: model, Label: "reason", Value: value,
		}
	}

	t.Run("adds the series that differ only in other labels", func(t *testing.T) {
		got, err := counterSum([]byte(exclusionsExposition), series("llama2-7b", "request_failures"))
		require.NoError(t, err)
		assert.Equal(t, 3.0, got)
	})
	t.Run("keeps the model and the label value apart", func(t *testing.T) {
		got, err := counterSum([]byte(exclusionsExposition), series("llama2-7b", "probe_dead"))
		require.NoError(t, err)
		assert.Equal(t, 5.0, got)
		got, err = counterSum([]byte(exclusionsExposition), series("llama2-7b-vllm", "request_failures"))
		require.NoError(t, err)
		assert.Equal(t, 7.0, got)
	})
	t.Run("a series not emitted yet reads as zero", func(t *testing.T) {
		got, err := counterSum([]byte(exclusionsExposition), series("llama2-7b", "load_outlier"))
		require.NoError(t, err)
		assert.Zero(t, got)
		got, err = counterSum([]byte(exclusionsExposition), CounterSeries{Metric: "no_such_metric", Model: "llama2-7b"})
		require.NoError(t, err)
		assert.Zero(t, got)
	})
	t.Run("text that is not an exposition is an error", func(t *testing.T) {
		_, err := counterSum([]byte("metric{unterminated 1"), series("llama2-7b", "request_failures"))
		assert.Error(t, err)
	})
}

func TestSumCounters(t *testing.T) {
	assert.Equal(t, 5.0, SumCounters(map[string]float64{"gw-a": 2, "gw-b": 3}))
	assert.Zero(t, SumCounters(nil))
}
