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
	"fmt"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

var podKeySink string

func podKeyAllocs(namespace, name string) float64 {
	return testing.AllocsPerRun(100, func() { podKeySink = GeneratePodKey(namespace, name) })
}

func TestGeneratePodKeyCachesRegisteredPods(t *testing.T) {
	const name = "pod-key-test-6434e22-de-56f768fbcc-bgrxq"
	t.Cleanup(func() {
		UnregisterPodKey("default", name)
		UnregisterPodKey("other", name)
	})

	assert.Equal(t, "default/"+name, GeneratePodKey("default", name))
	assert.NotZero(t, podKeyAllocs("default", name), "an unregistered pod's key is built each time")

	RegisterPodKey("default", name)
	assert.Equal(t, "default/"+name, GeneratePodKey("default", name))
	assert.Zero(t, podKeyAllocs("default", name), "a registered pod's key is not rebuilt")

	// The same name in another namespace has its own entry, and neither affects the other.
	assert.Equal(t, "other/"+name, GeneratePodKey("other", name))
	RegisterPodKey("other", name)
	assert.Equal(t, "default/"+name, GeneratePodKey("default", name))
	assert.Equal(t, "other/"+name, GeneratePodKey("other", name))
	assert.Zero(t, podKeyAllocs("default", name))
	assert.Zero(t, podKeyAllocs("other", name))

	UnregisterPodKey("default", name)
	assert.Equal(t, "default/"+name, GeneratePodKey("default", name))
	assert.NotZero(t, podKeyAllocs("default", name), "the entry is gone")
	assert.Zero(t, podKeyAllocs("other", name))
}

// Pods of one name share a bucket, so this walks, extends and cuts a chain at every position.
func TestPodKeyChain(t *testing.T) {
	const name = "pod-key-chain-6434e22-de-56f768fbcc-bgrxq"
	namespaces := []string{"ns-a", "ns-b", "ns-c", "ns-d"}
	for _, removed := range namespaces {
		t.Run(removed, func(t *testing.T) {
			for _, ns := range namespaces {
				RegisterPodKey(ns, name)
				RegisterPodKey(ns, name) // a second call adds nothing
				t.Cleanup(func() { UnregisterPodKey(ns, name) })
			}
			UnregisterPodKey(removed, name)
			for _, ns := range namespaces {
				key, ok := lookupPodKey(ns, name)
				assert.Equal(t, ns != removed, ok, ns)
				if ok {
					assert.Equal(t, ns+"/"+name, key)
				}
			}
			RegisterPodKey(removed, name)
			assert.Zero(t, podKeyAllocs(removed, name), "registered again")
		})
	}
}

// Readers take no lock while pods come and go; run with -race.
func TestGeneratePodKeyConcurrentWithRegistration(t *testing.T) {
	const name = "pod-key-race" // one name, so every pod is in the same chain
	var wg sync.WaitGroup
	for _, ns := range []string{"ns-a", "ns-b", "ns-c", "ns-d"} {
		t.Cleanup(func() { UnregisterPodKey(ns, name) })
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 2000 {
				RegisterPodKey(ns, name)
				UnregisterPodKey(ns, name)
			}
		}()
		go func() {
			defer wg.Done()
			for range 2000 {
				assert.Equal(t, ns+"/"+name, GeneratePodKey(ns, name))
			}
		}()
	}
	wg.Wait()
}

// BenchmarkGeneratePodKey looks up the keys of one model's 100 pods, and of every pod, with
// 10,000 pods registered.
func BenchmarkGeneratePodKey(b *testing.B) {
	names := make([]string, 10000)
	for i := range names {
		names[i] = fmt.Sprintf("model-%03d-56f768fbcc-%05d", i/100, i)
		RegisterPodKey("default", names[i])
	}
	b.Cleanup(func() {
		for _, name := range names {
			UnregisterPodKey("default", name)
		}
	})
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprintf("pods=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				for i := 0; pb.Next(); i++ {
					runtime.KeepAlive(GeneratePodKey("default", names[i%n]))
				}
			})
		})
	}
}
