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

package stormservice

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/constants"
)

// The three controllers share one feature switch and cache. Report their
// status independently so a missing child cannot hide its parent.
type orchestrationCollector struct {
	reader  client.Reader
	elected <-chan struct{}
}

var (
	readSuccess     = prometheus.NewDesc("aibrix_orchestration_collect_success", "Whether the elected manager read the resource cache.", []string{"kind"}, nil)
	readyCondition  = prometheus.NewDesc("aibrix_workload_ready_condition", "Reported Ready condition (Unknown if absent).", []string{"workload_namespace", "stormservice", "roleset", "kind", "status"}, nil)
	updatedRoleSets = prometheus.NewDesc("aibrix_stormservice_updated_rolesets", "RoleSets at the target revision, including the ready subset.", []string{"workload_namespace", "stormservice", "state"}, nil)
	updatedRoles    = prometheus.NewDesc("aibrix_roleset_updated_replicas", "Updated role replicas (Pods or PodSets), including the ready subset.", []string{"workload_namespace", "stormservice", "roleset", "role", "state"}, nil)
	podCounts       = prometheus.NewDesc("aibrix_podset_pods", "Physical Pods reported by a PodSet.", []string{"workload_namespace", "stormservice", "roleset", "role", "podset", "phase", "state"}, nil)
)

func (c *orchestrationCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{readSuccess, readyCondition, updatedRoleSets, updatedRoles, podCounts} {
		ch <- d
	}
}

func (c *orchestrationCollector) Collect(ch chan<- prometheus.Metric) {
	select {
	case <-c.elected:
	default:
		return
	}
	emit := func(d *prometheus.Desc, n int32, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, float64(n), labels...)
	}
	read := func(kind string, list client.ObjectList) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := c.reader.List(ctx, list); err != nil {
			klog.ErrorS(err, "Cannot collect workload metrics", "kind", kind)
			emit(readSuccess, 0, kind)
			return false
		}
		emit(readSuccess, 1, kind)
		return true
	}
	var services api.StormServiceList
	if read("StormService", &services) {
		for i := range services.Items {
			s := &services.Items[i]
			ready := s.Status.Conditions.GetCondition(api.StormServiceReady)
			emit(readyCondition, 1, s.Namespace, s.Name, "", "StormService", string(ready.Status))
			emit(updatedRoleSets, s.Status.UpdatedReplicas, s.Namespace, s.Name, "updated")
			emit(updatedRoleSets, s.Status.UpdatedReadyReplicas, s.Namespace, s.Name, "updated_ready")
		}
	}
	var sets api.RoleSetList
	if read("RoleSet", &sets) {
		for i := range sets.Items {
			rs := &sets.Items[i]
			parent := rs.Labels[constants.StormServiceNameLabelKey]
			ready := rs.Status.Conditions.GetCondition(api.RoleSetReady)
			emit(readyCondition, 1, rs.Namespace, parent, rs.Name, "RoleSet", string(ready.Status))
			for _, role := range rs.Status.Roles {
				emit(updatedRoles, role.UpdatedReplicas, rs.Namespace, parent, rs.Name, role.Name, "updated")
				emit(updatedRoles, role.UpdatedReadyReplicas, rs.Namespace, parent, rs.Name, role.Name, "updated_ready")
			}
		}
	}
	var groups api.PodSetList
	if read("PodSet", &groups) {
		for i := range groups.Items {
			g := &groups.Items[i]
			phase := string(g.Status.Phase)
			if phase == "" {
				phase = "Unknown"
			}
			labels := []string{g.Namespace, g.Labels[constants.StormServiceNameLabelKey], g.Labels[constants.RoleSetNameLabelKey], g.Labels[constants.RoleNameLabelKey], g.Name, phase}
			emit(podCounts, g.Status.TotalPods, append(labels, "total")...)
			emit(podCounts, g.Status.ReadyPods, append(labels, "ready")...)
		}
	}
}
