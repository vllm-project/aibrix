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

package blacklist

import (
	"sync"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/types"
)

// StartProbeSweep periodically checks eligible pods, including idle and excluded
// pods. Continued probing detects stale registrations and early recovery.
func (b *PodBlacklist) StartProbeSweep(src PodSource, stopCh <-chan struct{}) {
	startSweep("probe", podProbeSweepInterval, stopCh, func() {
		b.sweepPodProbes(src)
	})
}

type podProbeTarget struct {
	pod    *v1.Pod
	model  string
	engine string
	addr   string
}

func (b *PodBlacklist) sweepPodProbes(src PodSource) {
	defer b.publishExcludedPods()
	targets := b.podProbeTargets(src)
	if len(targets) == 0 {
		return
	}

	sem := make(chan struct{}, podProbeConcurrency)
	var wg sync.WaitGroup
	for _, t := range targets {
		sem <- struct{}{}
		wg.Add(1)
		go func(t podProbeTarget) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					klog.Errorf("panic recovered while probing pod %s: %v", podDesc(t.pod, t.addr, t.model), r)
				}
			}()
			result, failure := b.probe(t.addr, t.model, t.engine, podProbeTimeout)
			emitProbeVerdict(t.pod, result)
			b.RecordProbeResult(t.pod, result, failure)
		}(t)
	}
	wg.Wait()
}

// Probe each eligible pod once across its base model and LoRA listings.
func (b *PodBlacklist) podProbeTargets(src PodSource) []podProbeTarget {
	seen := make(map[string]struct{})
	var targets []podProbeTarget
	visitModelPods(src, func(model string, podsArr types.PodList) {
		for _, pod := range routablePods(podsArr) {
			if eligibility(pod) == skipPod {
				continue
			}
			key := podID(pod)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			// Prefer the base model when an adapter listing leads us here.
			served, _ := constants.ModelNameFromMetadata(pod.Labels, pod.Annotations)
			if served == "" {
				served = model
			}
			addr := types.PodTargetAddress(pod, served, "")
			if addr == "" {
				continue
			}
			targets = append(targets, podProbeTarget{
				pod:    pod,
				model:  served,
				engine: pod.Labels[constants.ModelLabelEngine],
				addr:   addr,
			})
		}
	})
	return targets
}
