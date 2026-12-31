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
package utils

import (
	"slices"
	"sync"

	v1 "k8s.io/api/core/v1"

	"github.com/vllm-project/aibrix/pkg/constants"
)

// PodArray is a simple implementation of types.PodList indexed by deployment names.
//
// Pods may be a snapshot shared with other readers, such as the per-model
// Registry snapshot that every request reads through All(). Indexing therefore
// never writes to Pods: the per-deployment lists are built in their own slices.
type PodArray struct {
	Pods []*v1.Pod

	deployments      []string
	podsByDeployment map[string][]*v1.Pod
	indexOnce        sync.Once
	// indexPanic keeps a panic raised while indexing so that every later
	// ListByIndex or Indexes call re-panics with it, instead of the Once leaving
	// the index silently empty.
	indexPanic any

	routable     *PodArray
	routableOnce sync.Once
	// routablePanic keeps a panic raised while filtering so that every later
	// Routable call re-panics with it, matching buildIndex.
	routablePanic any

	keySet      map[string]struct{}
	keySetOnce  sync.Once
	keySetPanic any

	byKey      map[string]*v1.Pod
	byKeyOnce  sync.Once
	byKeyPanic any

	splitOnce  sync.Once
	serving    *PodArray
	encoders   []*v1.Pod
	splitPanic any
}

func (arr *PodArray) Len() int {
	if arr == nil {
		return 0
	}
	return len(arr.Pods)
}

// All returns Pods itself, not a copy. Callers must treat it as read-only: it may
// be a snapshot shared by concurrent requests.
func (arr *PodArray) All() []*v1.Pod {
	if arr == nil {
		return nil
	}
	return arr.Pods
}

// ListByIndex returns the pods of one deployment. Callers must treat the result
// as read-only: when all pods are in one deployment it is Pods itself, the same
// shared snapshot All returns, so an in-place writer such as
// FilterRoutablePodsInPlace must copy it first.
func (arr *PodArray) ListByIndex(deploymentName string) []*v1.Pod {
	if len(arr.Pods) == 0 {
		return nil
	}

	arr.buildIndex()

	return arr.podsByDeployment[deploymentName]
}

func (arr *PodArray) Indexes() []string {
	if len(arr.Pods) == 0 {
		return nil
	}

	arr.buildIndex()

	return arr.deployments
}

// buildIndex runs initDeployments once and re-raises its panic, if any, on every
// call, as the index did before it used sync.Once.
func (arr *PodArray) buildIndex() {
	arr.indexOnce.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				arr.indexPanic = r
			}
		}()
		arr.initDeployments()
	})
	if arr.indexPanic != nil {
		panic(arr.indexPanic)
	}
}

// initDeployments groups the pods by deployment, keeping the first-seen order of
// the deployments and the original order of the pods within each one. It runs
// once, through buildIndex, so the index fields are published fully built.
func (arr *PodArray) initDeployments() {
	podsByDeployment := make(map[string][]*v1.Pod)
	var deployments []string
	for _, pod := range arr.Pods {
		deploymentName := DeploymentNameFromPod(pod) // Count "" in.
		if _, ok := podsByDeployment[deploymentName]; !ok {
			deployments = append(deployments, deploymentName)
		}
		podsByDeployment[deploymentName] = append(podsByDeployment[deploymentName], pod)
	}
	if len(deployments) == 1 {
		// Every pod is in the one deployment, so share Pods instead of a copy.
		podsByDeployment[deployments[0]] = arr.Pods
	}
	// Clip each list so that a caller appending to it cannot write into spare
	// capacity another caller of ListByIndex also sees. Pods itself may have
	// spare capacity when the caller built it with append.
	for name, pods := range podsByDeployment {
		podsByDeployment[name] = slices.Clip(pods)
	}

	arr.deployments = deployments
	arr.podsByDeployment = podsByDeployment
}

// Routable returns a cached *PodArray containing only the pods in arr that pass
// FilterReadyPod, preserving snapshot order. Callers must treat the returned
// slice as read-only: when every pod in arr is routable and arr.Pods has no
// spare capacity, Routable returns arr itself; otherwise it returns a clipped
// *PodArray whose Pods slice is shared across concurrent callers.
//
// Immutability invariant: the cached result is valid only while arr.Pods and
// the published *v1.Pod objects it references are not mutated in place (the
// per-model CustomizedRegistry enforces this by publishing a fresh *PodArray
// on every informer update).
func (arr *PodArray) Routable() *PodArray {
	if arr == nil {
		return nil
	}
	if len(arr.Pods) == 0 && cap(arr.Pods) == 0 {
		return arr
	}
	arr.routableOnce.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				arr.routablePanic = r
			}
		}()
		arr.initRoutable()
	})
	if arr.routablePanic != nil {
		panic(arr.routablePanic)
	}
	return arr.routable
}

// initRoutable computes and caches arr's routable subset once, through
// Routable, so concurrent readers share a fully built, clipped *PodArray.
func (arr *PodArray) initRoutable() {
	firstUnready := -1
	for i, pod := range arr.Pods {
		if !FilterReadyPod(pod) {
			firstUnready = i
			break
		}
	}
	if firstUnready == -1 {
		if cap(arr.Pods) == len(arr.Pods) {
			arr.routable = arr
			return
		}
		var clipped []*v1.Pod
		if len(arr.Pods) > 0 {
			clipped = slices.Clip(arr.Pods)
		}
		r := &PodArray{Pods: clipped}
		r.routableOnce.Do(func() { r.routable = r })
		arr.routable = r
		return
	}

	var ready []*v1.Pod
	if firstUnready > 0 {
		ready = make([]*v1.Pod, firstUnready, len(arr.Pods)-1)
		copy(ready, arr.Pods[:firstUnready])
	}
	for i := firstUnready + 1; i < len(arr.Pods); i++ {
		pod := arr.Pods[i]
		if !FilterReadyPod(pod) {
			continue
		}
		if ready == nil {
			ready = make([]*v1.Pod, 0, len(arr.Pods)-i)
		}
		ready = append(ready, pod)
	}
	r := &PodArray{Pods: slices.Clip(ready)}
	r.routableOnce.Do(func() { r.routable = r })
	arr.routable = r
}

// IsEncoderPod reports whether the pod runs only the encode stage.
func IsEncoderPod(pod *v1.Pod) bool {
	return pod.Labels[constants.PodRoleLabel] == constants.EncoderRole
}

// SplitEncoderPods preserves input order and returns pods itself when there
// are no encoders. The input may be shared and must never be modified.
func SplitEncoderPods(pods []*v1.Pod) (serving, encoders []*v1.Pod) {
	first := slices.IndexFunc(pods, IsEncoderPod)
	if first < 0 {
		return pods, nil
	}
	if first > 0 {
		serving = make([]*v1.Pod, first, len(pods)-1)
		copy(serving, pods[:first])
	}
	for i := first; i < len(pods); i++ {
		pod := pods[i]
		if IsEncoderPod(pod) {
			encoders = append(encoders, pod)
		} else {
			if serving == nil {
				serving = make([]*v1.Pod, 0, len(pods)-i)
			}
			serving = append(serving, pod)
		}
	}
	return serving, encoders
}

// ServingAndEncoders partitions an immutable snapshot once. The serving subset
// owns its own key indexes when encoders are present. Both results are read-only.
// Like Routable, a role change takes effect with the next registry snapshot.
func (arr *PodArray) ServingAndEncoders() (*PodArray, []*v1.Pod) {
	if arr == nil {
		return nil, nil
	}
	arr.splitOnce.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				arr.splitPanic = r
			}
		}()
		serving, encoders := SplitEncoderPods(arr.Pods)
		if len(encoders) == 0 && cap(serving) == len(serving) {
			arr.serving = arr
			return
		}
		arr.serving = &PodArray{Pods: slices.Clip(serving)}
		arr.encoders = slices.Clip(encoders)
	})
	if arr.splitPanic != nil {
		panic(arr.splitPanic)
	}
	return arr.serving, arr.encoders
}

// KeySet returns a cached read-only set of pod keys (GeneratePodKey(Namespace, Name))
// for all pods in arr, built lazily on first call. Non-prefix-cache callers that
// never call KeySet pay zero map builds per snapshot generation.
//
// Callers must treat the returned map as read-only: it is shared across
// concurrent requests. Immutability invariant: valid only while arr.Pods and
// each referenced *v1.Pod's Namespace and Name are not mutated in place
// (CustomizedRegistry enforces this by publishing a fresh *PodArray on every
// informer update).
func (arr *PodArray) KeySet() map[string]struct{} {
	if arr == nil || len(arr.Pods) == 0 {
		return nil
	}
	arr.keySetOnce.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				arr.keySetPanic = r
			}
		}()
		arr.initKeySet()
	})
	if arr.keySetPanic != nil {
		panic(arr.keySetPanic)
	}
	return arr.keySet
}

func (arr *PodArray) initKeySet() {
	keys := make(map[string]struct{}, len(arr.Pods))
	for _, pod := range arr.Pods {
		keys[GeneratePodKey(pod.Namespace, pod.Name)] = struct{}{}
	}
	arr.keySet = keys
}

// ByKey returns a cached read-only map from pod key (GeneratePodKey(Namespace, Name))
// to *v1.Pod for all pods in arr, built lazily on first call. Built under its
// own sync.Once so callers that only need KeySet (such as prefix misses or
// ScoreAll) do not build this map.
//
// Callers must treat the returned map as read-only: it is shared across
// concurrent requests. Immutability invariant: valid only while arr.Pods and
// each referenced *v1.Pod's Namespace and Name are not mutated in place.
func (arr *PodArray) ByKey() map[string]*v1.Pod {
	if arr == nil || len(arr.Pods) == 0 {
		return nil
	}
	arr.byKeyOnce.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				arr.byKeyPanic = r
			}
		}()
		arr.initByKey()
	})
	if arr.byKeyPanic != nil {
		panic(arr.byKeyPanic)
	}
	return arr.byKey
}

func (arr *PodArray) initByKey() {
	byKey := make(map[string]*v1.Pod, len(arr.Pods))
	for _, pod := range arr.Pods {
		byKey[GeneratePodKey(pod.Namespace, pod.Name)] = pod
	}
	arr.byKey = byKey
}

// ListPortsForPod returns each pod's ports keyed by pod key (namespace/name, see
// GeneratePodKey).
func (arr *PodArray) ListPortsForPod() map[string][]int {
	pods := arr.All()
	if len(pods) == 0 {
		return nil
	}

	podWithPort := make(map[string][]int, len(pods))
	for _, pod := range pods {
		ports := GetPortsForPod(pod)
		if ports == nil {
			ports = []int{}
		}
		podWithPort[GeneratePodKey(pod.Namespace, pod.Name)] = ports
	}

	return podWithPort
}
