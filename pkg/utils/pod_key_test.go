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

	// The same name in another namespace gets its own key, and cannot drop the entry.
	assert.Equal(t, "other/"+name, GeneratePodKey("other", name))
	UnregisterPodKey("other", name)
	assert.Zero(t, podKeyAllocs("default", name))

	UnregisterPodKey("default", name)
	assert.Equal(t, "default/"+name, GeneratePodKey("default", name))
	assert.NotZero(t, podKeyAllocs("default", name), "the entry is gone")

	// The last pod registered under a name holds the slot; both keys stay right.
	RegisterPodKey("default", name)
	RegisterPodKey("other", name)
	assert.Equal(t, "default/"+name, GeneratePodKey("default", name))
	assert.Equal(t, "other/"+name, GeneratePodKey("other", name))
}

// Readers take no lock while pods come and go; run with -race.
func TestGeneratePodKeyConcurrentWithRegistration(t *testing.T) {
	names := []string{"pod-key-race-a", "pod-key-race-b", "pod-key-race-c", "pod-key-race-d"}
	var wg sync.WaitGroup
	for _, name := range names {
		t.Cleanup(func() { UnregisterPodKey("default", name) })
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 200 {
				RegisterPodKey("default", name)
				UnregisterPodKey("default", name)
			}
		}()
		go func() {
			defer wg.Done()
			for range 200 {
				assert.Equal(t, "default/"+name, GeneratePodKey("default", name))
			}
		}()
	}
	wg.Wait()
}
