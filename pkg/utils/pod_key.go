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
	"hash/maphash"
	"sync"
	"sync/atomic"
)

// podKeyBuckets keeps the chains short: 10,000 tracked pods fill about half of the buckets.
const podKeyBuckets = 1 << 14

// podKeys holds the key of each pod the cache store tracks, so GeneratePodKey does not build a
// new string for it on every call: routing asks for every candidate pod's key many times per
// request. Only RegisterPodKey adds entries, so callers asking for the key of any other pod
// cannot grow it.
//
// It is a hash table with a fixed number of buckets, each a linked list. A lookup hashes the
// name once and takes no lock, which keeps it cheaper than building the key. A change relinks
// one bucket, so its cost does not grow with the number of pods.
var (
	podKeys     [podKeyBuckets]atomic.Pointer[podKeyEntry]
	podKeysSeed = maphash.MakeSeed()
	podKeysMu   sync.Mutex // serializes the writers
)

// podKeyEntry is immutable but for next, so a reader that is on an entry while it is removed
// still reads a correct key and can go on along the chain.
type podKeyEntry struct {
	namespace, name, key string
	next                 atomic.Pointer[podKeyEntry]
}

// findPodKey returns the pod's entry and the link that points to it. For a pod without an entry
// it returns nil and the link at the end of the chain.
func findPodKey(podNamespace, podName string) (*podKeyEntry, *atomic.Pointer[podKeyEntry]) {
	link := &podKeys[maphash.String(podKeysSeed, podName)%podKeyBuckets]
	for {
		e := link.Load()
		if e == nil || (e.name == podName && e.namespace == podNamespace) {
			return e, link
		}
		link = &e.next
	}
}

// lookupPodKey returns the registered key of the pod, if it has one.
func lookupPodKey(podNamespace, podName string) (string, bool) {
	if e, _ := findPodKey(podNamespace, podName); e != nil {
		return e.key, true
	}
	return "", false
}

// RegisterPodKey caches the key of a pod the store tracks. It does nothing if the key is
// already cached.
func RegisterPodKey(podNamespace, podName string) {
	podKeysMu.Lock()
	defer podKeysMu.Unlock()
	if e, end := findPodKey(podNamespace, podName); e == nil {
		end.Store(&podKeyEntry{namespace: podNamespace, name: podName, key: podNamespace + "/" + podName})
	}
}

// UnregisterPodKey drops the cached key of a pod the store no longer tracks.
func UnregisterPodKey(podNamespace, podName string) {
	podKeysMu.Lock()
	defer podKeysMu.Unlock()
	if e, link := findPodKey(podNamespace, podName); e != nil {
		link.Store(e.next.Load())
	}
}
