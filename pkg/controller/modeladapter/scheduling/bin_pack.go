/*
Copyright 2024 The Aibrix Team.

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

package scheduling

import (
	"context"
	"fmt"
	"math"

	"github.com/vllm-project/aibrix/pkg/cache"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

type binPackScheduler struct {
	cache cache.Cache
}

func NewBinPackScheduler(c cache.Cache) Scheduler {
	return binPackScheduler{
		cache: c,
	}
}

func (r binPackScheduler) SelectPod(ctx context.Context, model string, readyPods []v1.Pod) (*v1.Pod, error) {
	// Binpack algorithm: choose the pod (1) can place the adapter, (2) with the least remaining space

	selectedPod := v1.Pod{}
	podRemainCapMin := math.MaxInt

	var lastErr error
	for _, pod := range readyPods {
		models, err := r.cache.ListModelsByPod(pod.Name, pod.Namespace)
		if err != nil {
			// A pod missing from the cache (e.g. deleted between candidate listing
			// and selection) cannot be scored, so pass over it instead of failing
			// the whole selection, mirroring leastThroughput (#3299) and
			// leastLatency (#3405). Log at V(4) like the leastLatency skip path so
			// the skipped pod remains diagnosable from controller logs.
			klog.V(4).InfoS("passing over pod whose model list is unavailable", "pod", klog.KObj(&pod), "err", err)
			lastErr = err
			continue
		}
		// podCap is a placeholder (see the review discussion on #3469): treating
		// it as a hard admission limit is a behaviour change for binPack users
		// and is kept explicit here until a real capacity source replaces it.
		podCap := 10 // todo: replace mock data
		if len(models) >= podCap {
			continue
		}

		if podCap-len(models) < podRemainCapMin {
			selectedPod = pod
			podRemainCapMin = podCap - len(models)
		}
	}
	if podRemainCapMin == math.MaxInt {
		if lastErr != nil {
			return nil, &NoSuitablePodError{Err: fmt.Errorf("no ready pod has free adapter capacity: %w", lastErr)}
		}
		if len(readyPods) == 0 {
			return nil, fmt.Errorf("no ready pods to schedule on")
		}
		return nil, &NoSuitablePodError{Err: fmt.Errorf("no ready pod has free adapter capacity")}
	}

	klog.InfoS("pod selected with first fit", "pod", klog.KObj(&selectedPod))
	return &selectedPod, nil
}
