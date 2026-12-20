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

package routingalgorithms

import (
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/types"
)

type closableRouter struct{ closed atomic.Int32 }

func (r *closableRouter) Route(*types.RoutingContext, types.PodList) (string, error) {
	return "", nil
}

func (r *closableRouter) Close() error {
	r.closed.Add(1)
	return nil
}

func TestRouterManagerCloseClosesConstructedRouters(t *testing.T) {
	rm := NewRouterManager()
	var built []*closableRouter
	rm.Register("closable", func() (types.Router, error) {
		r := &closableRouter{}
		built = append(built, r)
		return r, nil
	})
	provided := &closableRouter{}
	rm.RegisterProvider("provided", func(*types.RoutingContext) (types.Router, error) { return provided, nil })
	rm.Register("plain", func() (types.Router, error) { return &noCloseRouter{}, nil })
	rm.Init()
	require.Len(t, built, 1)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			require.NoError(t, rm.Close())
		}()
	}
	wg.Wait()
	require.NoError(t, rm.Close())

	require.EqualValues(t, 1, built[0].closed.Load(), "constructed router closed once")
	require.EqualValues(t, 0, provided.closed.Load(), "registrant owns routers from RegisterProvider")
}

func TestRouterManagerInitClosesRoutersItReplaces(t *testing.T) {
	rm := NewRouterManager()
	var built []*closableRouter
	rm.Register("closable", func() (types.Router, error) {
		r := &closableRouter{}
		built = append(built, r)
		return r, nil
	})
	rm.Init()
	rm.Init()
	rm.Init()
	require.Len(t, built, 3)
	require.EqualValues(t, 1, built[0].closed.Load())
	require.EqualValues(t, 1, built[1].closed.Load())
	require.EqualValues(t, 0, built[2].closed.Load(), "the live router stays open")

	require.NoError(t, rm.Close())
	require.EqualValues(t, 1, built[2].closed.Load())
}

type noCloseRouter struct{}

func (noCloseRouter) Route(*types.RoutingContext, types.PodList) (string, error) { return "", nil }

func countPrebleEvictionLoops() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return strings.Count(string(buf[:n]), "(*prefixCachePrebleRouter).evictionLoop(")
		}
		buf = make([]byte, 2*len(buf))
	}
}

// An isolated manager built from the production constructors owns the Preble
// router it constructs, and repeated Init does not orphan the earlier loop.
func TestRouterManagerLeavesNoPrebleLoopBehind(t *testing.T) {
	cache.InitForTest()
	baseline := countPrebleEvictionLoops()

	const managers = 5
	rms := make([]*RouterManager, 0, managers)
	for i := 0; i < managers; i++ {
		rm := NewRouterManagerWithDefaults()
		rm.Init()
		rm.Init()
		rms = append(rms, rm)
		t.Cleanup(func() { _ = rm.Close() })
	}
	require.Eventually(t, func() bool { return countPrebleEvictionLoops() == baseline+managers },
		5*time.Second, 5*time.Millisecond, "one live loop per manager after repeated Init")

	for _, rm := range rms {
		require.NoError(t, rm.Close())
	}
	require.Eventually(t, func() bool { return countPrebleEvictionLoops() == baseline },
		5*time.Second, 5*time.Millisecond, "eviction goroutines still running after Close")
}
