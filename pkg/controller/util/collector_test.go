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

package util

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

func TestManagedCollectorRestart(t *testing.T) {
	reg := prometheus.NewRegistry()
	for _, value := range []float64{1, 2} {
		gauge := prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_cache_value", Help: "Manager-specific cache value."})
		gauge.Set(value)
		runnable := ManagedCollector(reg, gauge)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() { done <- runnable.Start(ctx) }()
		require.Eventually(t, func() bool {
			families, err := reg.Gather()
			return err == nil && len(families) == 1 && families[0].Metric[0].GetGauge().GetValue() == value
		}, time.Second, time.Millisecond)
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("collector did not stop")
		}
		count, err := testutil.GatherAndCount(reg)
		require.NoError(t, err)
		require.Zero(t, count)
	}
}

func TestManagedCollectorPreservesExistingRegistration(t *testing.T) {
	reg := prometheus.NewRegistry()
	opts := prometheus.GaugeOpts{Name: "test_cache_value", Help: "Manager-specific cache value."}
	original := prometheus.NewGauge(opts)
	reg.MustRegister(original)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := ManagedCollector(reg, prometheus.NewGauge(opts)).Start(ctx)
	var duplicate prometheus.AlreadyRegisteredError
	require.ErrorAs(t, err, &duplicate)
	require.Same(t, original, duplicate.ExistingCollector)
	require.True(t, reg.Unregister(original))
}
