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

package modelwarmup

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	model "github.com/vllm-project/aibrix/api/model/v1alpha1"
)

// Use the manager cache so deletions and phase changes remove old series
// without keeping a second object index in the reconciler.
type warmupCollector struct {
	reader  client.Reader
	elected <-chan struct{}
}

func warmupMetric(suffix, help string, extra ...string) *prometheus.Desc {
	labels := append([]string{"workload_namespace", "warmup", "mode"}, extra...)
	return prometheus.NewDesc("aibrix_modelwarmup_"+suffix, help, labels, nil)
}

var (
	phaseMetric      = warmupMetric("phase", "Current ModelWarmup phase (1 for the active phase).", "phase")
	nodesMetric      = warmupMetric("nodes", "Target nodes by status count. Desired includes all targets.", "state")
	omittedMetric    = warmupMetric("omitted_target_details", "Target details omitted from status.")
	startMetric      = warmupMetric("start_timestamp_seconds", "Start of the current warmup in Unix seconds.")
	completionMetric = warmupMetric("completion_timestamp_seconds", "Completion of a Once warmup in Unix seconds.")
	convergedMetric  = warmupMetric("last_converged_timestamp_seconds", "Last convergence of a Continuous warmup in Unix seconds.")
	scrapeMetric     = prometheus.NewDesc("aibrix_modelwarmup_collect_success", "Whether the elected manager could read ModelWarmups from cache.", nil, nil)
)

func (c *warmupCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{phaseMetric, nodesMetric, omittedMetric, startMetric, completionMetric, convergedMetric, scrapeMetric} {
		ch <- desc
	}
}

func (c *warmupCollector) Collect(ch chan<- prometheus.Metric) {
	select {
	case <-c.elected:
	default:
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var list model.ModelWarmupList
	if err := c.reader.List(ctx, &list); err != nil {
		klog.ErrorS(err, "Cannot collect ModelWarmup metrics")
		ch <- prometheus.MustNewConstMetric(scrapeMetric, prometheus.GaugeValue, 0)
		return
	}
	ch <- prometheus.MustNewConstMetric(scrapeMetric, prometheus.GaugeValue, 1)
	for i := range list.Items {
		w := &list.Items[i]
		s := &w.Status
		emit := func(desc *prometheus.Desc, value float64, extra ...string) {
			labels := append([]string{w.Namespace, w.Name, string(effectiveMode(w))}, extra...)
			ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...)
		}
		phase := string(s.Phase)
		if phase == "" {
			phase = "Unknown"
		}
		emit(phaseMetric, 1, phase)
		emit(nodesMetric, float64(s.DesiredNodes), "desired")
		emit(nodesMetric, float64(s.ActiveNodes), "active")
		emit(nodesMetric, float64(s.SucceededNodes), "succeeded")
		emit(nodesMetric, float64(s.FailedNodes), "failed")
		emit(omittedMetric, float64(s.OmittedTargetDetails))
		if !s.StartTime.IsZero() {
			emit(startMetric, float64(s.StartTime.Unix()))
		}
		if !s.CompletionTime.IsZero() {
			emit(completionMetric, float64(s.CompletionTime.Unix()))
		}
		if !s.LastConvergedTime.IsZero() {
			emit(convergedMetric, float64(s.LastConvergedTime.Unix()))
		}
	}
}
