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

package utils

import (
	"maps"
	"sync"
	"sync/atomic"
)

// podKeys holds the key of each pod the cache store tracks, by pod name, so GeneratePodKey does
// not build a new string for it on every call: routing asks for every candidate pod's key many
// times per request. Only RegisterPodKey adds entries, so callers asking for the key of any
// other pod cannot grow the map. Two namespaces with a pod of the same name share one slot; the
// pod that does not hold it has its key built on each call.
//
// A published map is never written: a change publishes a changed copy. A lookup is then one
// atomic load and one map read, cheaper than building the key, where a sync.Map lookup is not.
// Pods are added and removed far more rarely than their keys are read.
var (
	podKeys   atomic.Pointer[map[string]podKeyEntry]
	podKeysMu sync.Mutex // serializes the writers
)

type podKeyEntry struct {
	namespace, key string
}

// lookupPodKey returns the registered key of the pod, if it has one.
func lookupPodKey(podNamespace, podName string) (string, bool) {
	if m := podKeys.Load(); m != nil {
		if e, ok := (*m)[podName]; ok && e.namespace == podNamespace {
			return e.key, true
		}
	}
	return "", false
}

// RegisterPodKey caches the key of a pod the store has started tracking.
func RegisterPodKey(podNamespace, podName string) {
	podKeysMu.Lock()
	defer podKeysMu.Unlock()
	if _, ok := lookupPodKey(podNamespace, podName); ok {
		return
	}
	next := map[string]podKeyEntry{}
	if m := podKeys.Load(); m != nil {
		next = maps.Clone(*m)
	}
	next[podName] = podKeyEntry{namespace: podNamespace, key: podNamespace + "/" + podName}
	podKeys.Store(&next)
}

// UnregisterPodKey drops the cached key of a pod the store no longer tracks. It leaves the entry
// of a same-named pod in another namespace.
func UnregisterPodKey(podNamespace, podName string) {
	podKeysMu.Lock()
	defer podKeysMu.Unlock()
	if _, ok := lookupPodKey(podNamespace, podName); !ok {
		return
	}
	next := maps.Clone(*podKeys.Load())
	delete(next, podName)
	podKeys.Store(&next)
}
