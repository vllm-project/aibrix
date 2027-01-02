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

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// ManagedCollector ties a cache-backed collector to the manager's lifetime.
// A later manager in the same process must never scrape the previous cache.
// Keep registration errors visible if another live collector owns the metrics.
func ManagedCollector(reg prometheus.Registerer, collector prometheus.Collector) manager.Runnable {
	return manager.RunnableFunc(func(ctx context.Context) error {
		if err := reg.Register(collector); err != nil {
			return err
		}
		defer reg.Unregister(collector)
		<-ctx.Done()
		return nil
	})
}
