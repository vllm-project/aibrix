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

package cache

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	modelv1alpha1 "github.com/vllm-project/aibrix/api/model/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// A status update of the only pod serving a model is a delete plus a re-add
// inside updatePod. It must keep the model's pending count and output predictor.
func TestUpdatePodKeepsModelOfOnlyReplica(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		requestID = "request-1"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()
	pod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(pod)

	routingCtx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
	routingCtx.SetTargetPod(pod)
	traceTerm := cache.AddRequestCount(routingCtx, requestID, modelName)

	before, ok := cache.metaModels.Load(modelName)
	assert.True(t, ok)
	assert.Equal(t, int32(1), atomic.LoadInt32(&before.pendingRequests))

	cache.updatePod(pod, requestTrackerTestPod(podName, namespace, modelName, podIP))

	after, ok := cache.metaModels.Load(modelName)
	assert.True(t, ok)
	assert.Same(t, before, after, "a status update must not rebuild the model")
	assert.Equal(t, 1, after.Pods.Len())

	cache.DoneRequestCount(routingCtx, requestID, modelName, traceTerm)
	assert.Equal(t, int32(0), atomic.LoadInt32(&after.pendingRequests),
		"the in-flight request must be released from the model it was counted on")
}

// An update that moves the only pod to another model still drops the old model.
func TestUpdatePodDropsModelItNoLongerServes(t *testing.T) {
	const (
		namespace = "default"
		podName   = "decode-0"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()
	oldPod := requestTrackerTestPod(podName, namespace, "model-a", podIP)
	cache.addPod(oldPod)

	cache.updatePod(oldPod, requestTrackerTestPod(podName, namespace, "model-b", podIP))

	_, ok := cache.metaModels.Load("model-a")
	assert.False(t, ok, "a model with no pod must be removed")
	meta, ok := cache.metaModels.Load("model-b")
	assert.True(t, ok)
	assert.Equal(t, 1, meta.Pods.Len())
}

// An adapter update that leaves its instance list unchanged swaps the mappings in
// place. It must keep the adapter model and its pending count.
func TestUpdateModelAdapterKeepsModelWithUnchangedInstances(t *testing.T) {
	cache := NewForTest()
	pod := requestTrackerTestPod("decode-0", "default", "base-model", "10.0.0.1")
	cache.addPod(pod)

	adapter := &modelv1alpha1.ModelAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "adapter-model", Namespace: "default"},
		Status:     modelv1alpha1.ModelAdapterStatus{Instances: []string{pod.Name}},
	}
	cache.addModelAdapter(adapter)
	before, ok := cache.metaModels.Load("adapter-model")
	assert.True(t, ok)
	atomic.StoreInt32(&before.pendingRequests, 3)

	cache.updateModelAdapter(adapter, adapter.DeepCopy())

	after, ok := cache.metaModels.Load("adapter-model")
	assert.True(t, ok)
	assert.Same(t, before, after, "an unchanged instance list must not rebuild the adapter model")
	assert.Equal(t, int32(3), atomic.LoadInt32(&after.pendingRequests))
	assert.Equal(t, 1, after.Pods.Len())
}

// An adapter update that removes its last instance still drops the adapter model.
func TestUpdateModelAdapterDropsModelWithoutInstances(t *testing.T) {
	cache := NewForTest()
	pod := requestTrackerTestPod("decode-0", "default", "base-model", "10.0.0.1")
	cache.addPod(pod)

	adapter := &modelv1alpha1.ModelAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "adapter-model", Namespace: "default"},
		Status:     modelv1alpha1.ModelAdapterStatus{Instances: []string{pod.Name}},
	}
	cache.addModelAdapter(adapter)
	_, ok := cache.metaModels.Load("adapter-model")
	assert.True(t, ok)

	updated := adapter.DeepCopy()
	updated.Status.Instances = nil
	cache.updateModelAdapter(adapter, updated)

	_, ok = cache.metaModels.Load("adapter-model")
	assert.False(t, ok, "a model with no instance must be removed")
}

type stubQueueRouter struct {
	id int
}

func (s *stubQueueRouter) Route(ctx *types.RoutingContext, readyPodList types.PodList) (string, error) {
	return "", nil
}

func (s *stubQueueRouter) Len() int {
	return s.id
}

func TestPreserveServedModel_OnSinglePodUpdate(t *testing.T) {
	routerCalls := 0
	st := InitWithModelRouterProvider(NewForTest(), func(modelName string) (types.QueueRouter, error) {
		routerCalls++
		return &stubQueueRouter{id: routerCalls}, nil
	})

	podV1 := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "p1",
			Namespace:       "default",
			ResourceVersion: "1",
			Labels: map[string]string{
				constants.ModelLabelName: "m1",
			},
		},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			PodIP: "10.0.0.1",
		},
	}
	st.addPod(podV1)

	beforeModel, ok := st.metaModels.Load("m1")
	require.True(t, ok, "model m1 must exist after addPod")
	atomic.StoreInt32(&beforeModel.pendingRequests, 7)
	beforePredictor := beforeModel.OutputPredictor
	beforeRouter := beforeModel.QueueRouter
	require.NotNil(t, beforePredictor)
	require.NotNil(t, beforeRouter)
	assert.Equal(t, 1, routerCalls)

	// In-place update of the single pod serving m1 (e.g. annotation/resourceVersion update).
	podV2 := podV1.DeepCopy()
	podV2.ResourceVersion = "2"
	podV2.Annotations = map[string]string{"updated": "true"}
	st.updatePod(podV1, podV2)

	afterModel, ok := st.metaModels.Load("m1")
	require.True(t, ok, "model m1 must still exist after updatePod")
	assert.Same(t, beforeModel, afterModel, "updatePod on single pod must preserve *Model instance")
	assert.Equal(t, int32(7), atomic.LoadInt32(&afterModel.pendingRequests), "pendingRequests must be preserved across updatePod")
	assert.Same(t, beforePredictor, afterModel.OutputPredictor, "OutputPredictor must be preserved across updatePod")
	assert.Same(t, beforeRouter, afterModel.QueueRouter, "QueueRouter must be preserved across updatePod")
	assert.Equal(t, 1, routerCalls, "modelRouterProvider must not be called again when model stays served")

	storedPod, ok := afterModel.Pods.Load("default/p1")
	require.True(t, ok, "pod default/p1 must remain registered on m1")
	assert.Equal(t, "2", storedPod.ResourceVersion, "metaModel.Pods must hold updated *v1.Pod pointer")
}

func TestPreserveServedModel_OnModelAdapterUpdate(t *testing.T) {
	routerCalls := 0
	st := InitWithModelRouterProvider(NewForTest(), func(modelName string) (types.QueueRouter, error) {
		routerCalls++
		return &stubQueueRouter{id: routerCalls}, nil
	})

	p1 := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "p1",
			Namespace: "default",
			Labels: map[string]string{
				constants.ModelLabelName: "base-m",
			},
		},
	}
	p2 := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "p2",
			Namespace: "default",
			Labels: map[string]string{
				constants.ModelLabelName: "base-m",
			},
		},
	}
	st.addPod(p1)
	st.addPod(p2)

	adapterV1 := &modelv1alpha1.ModelAdapter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "lora-1",
			Namespace: "default",
		},
		Spec: modelv1alpha1.ModelAdapterSpec{
			BaseModel: ptr.To("base-m"),
		},
		Status: modelv1alpha1.ModelAdapterStatus{
			Instances: []string{"p1"},
		},
	}
	st.addModelAdapter(adapterV1)

	beforeModel, ok := st.metaModels.Load("lora-1")
	require.True(t, ok, "adapter model lora-1 must exist")
	atomic.StoreInt32(&beforeModel.pendingRequests, 5)
	beforePredictor := beforeModel.OutputPredictor
	beforeRouter := beforeModel.QueueRouter
	assert.Equal(t, "base-m", beforeModel.GetBaseModel())

	// Update adapter instances from [p1] to [p2] (rolling replacement) or [p1, p2].
	adapterV2 := adapterV1.DeepCopy()
	adapterV2.Status.Instances = []string{"p2"}
	st.updateModelAdapter(adapterV1, adapterV2)

	afterModel, ok := st.metaModels.Load("lora-1")
	require.True(t, ok, "adapter model lora-1 must remain in metaModels")
	assert.Same(t, beforeModel, afterModel, "updateModelAdapter must preserve *Model instance while model remains served")
	assert.Equal(t, int32(5), atomic.LoadInt32(&afterModel.pendingRequests), "pendingRequests must be preserved across updateModelAdapter")
	assert.Same(t, beforePredictor, afterModel.OutputPredictor, "OutputPredictor must be preserved across updateModelAdapter")
	assert.Same(t, beforeRouter, afterModel.QueueRouter, "QueueRouter must be preserved across updateModelAdapter")
	assert.Equal(t, "base-m", afterModel.GetBaseModel())
	_, hasP1 := afterModel.Pods.Load("default/p1")
	_, hasP2 := afterModel.Pods.Load("default/p2")
	assert.False(t, hasP1, "removed instance p1 must be unmapped")
	assert.True(t, hasP2, "new instance p2 must be mapped")
}

func TestPreserveServedModel_DropsEmptyModelWhenPodModelChanges(t *testing.T) {
	st := NewForTest()

	podV1 := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "p1",
			Namespace: "default",
			Labels: map[string]string{
				constants.ModelLabelName: "m1",
			},
		},
	}
	st.addPod(podV1)

	podV2 := podV1.DeepCopy()
	podV2.Labels[constants.ModelLabelName] = "m2"
	st.updatePod(podV1, podV2)

	_, hasM1 := st.metaModels.Load("m1")
	_, hasM2 := st.metaModels.Load("m2")
	assert.False(t, hasM1, "model m1 must be dropped when its last pod moves to m2")
	assert.True(t, hasM2, "model m2 must be registered")
}

func TestPreserveServedModel_DropsAdapterModelWhenInstancesRemoved(t *testing.T) {
	st := NewForTest()

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "p1",
			Namespace: "default",
			Labels: map[string]string{
				constants.ModelLabelName: "base-m",
			},
		},
	}
	st.addPod(pod)

	adapter := &modelv1alpha1.ModelAdapter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "lora-1",
			Namespace: "default",
		},
		Status: modelv1alpha1.ModelAdapterStatus{
			Instances: []string{"p1"},
		},
	}
	st.addModelAdapter(adapter)
	_, ok := st.metaModels.Load("lora-1")
	require.True(t, ok)

	updated := adapter.DeepCopy()
	updated.Status.Instances = nil
	st.updateModelAdapter(adapter, updated)

	_, ok = st.metaModels.Load("lora-1")
	assert.False(t, ok, "adapter model must be dropped when all instances are removed")
}

func TestModelBaseModelConcurrentWithUpdateModelAdapter(t *testing.T) {
	st := NewForTest()
	p1 := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "p1",
			Namespace: "default",
			Labels: map[string]string{
				constants.ModelLabelName: "base-m",
			},
		},
	}
	p2 := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "p2",
			Namespace: "default",
			Labels: map[string]string{
				constants.ModelLabelName: "base-m",
			},
		},
	}
	st.addPod(p1)
	st.addPod(p2)

	adapterV1 := &modelv1alpha1.ModelAdapter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "lora-1",
			Namespace: "default",
		},
		Spec: modelv1alpha1.ModelAdapterSpec{
			BaseModel: ptr.To("base-m"),
		},
		Status: modelv1alpha1.ModelAdapterStatus{
			Instances: []string{"p1"},
		},
	}
	adapterV2 := adapterV1.DeepCopy()
	adapterV2.Status.Instances = []string{"p2"}
	st.addModelAdapter(adapterV1)

	const iterations = 200
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			if i%2 == 0 {
				st.updateModelAdapter(adapterV1, adapterV2)
			} else {
				st.updateModelAdapter(adapterV2, adapterV1)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			base, ok := st.ModelBaseModel("lora-1")
			assert.True(t, ok)
			assert.Equal(t, "base-m", base)
		}
	}()
	wg.Wait()
}

func TestModelBaseModelDoesNotBlockOnStoreWriteLock(t *testing.T) {
	st := NewForTest()
	p1 := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "p1",
			Namespace: "default",
			Labels: map[string]string{
				constants.ModelLabelName: "base-m",
			},
		},
	}
	st.addPod(p1)
	st.addModelAdapter(&modelv1alpha1.ModelAdapter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "lora-1",
			Namespace: "default",
		},
		Spec: modelv1alpha1.ModelAdapterSpec{
			BaseModel: ptr.To("base-m"),
		},
		Status: modelv1alpha1.ModelAdapterStatus{
			Instances: []string{"p1"},
		},
	})

	// Hold Store.mu exclusively (as updatePod does during ZMQ teardown) and verify
	// ModelBaseModel returns immediately without blocking on the write lock.
	st.mu.Lock()
	defer st.mu.Unlock()

	done := make(chan string, 1)
	go func() {
		base, ok := st.ModelBaseModel("lora-1")
		if ok {
			done <- base
		} else {
			done <- ""
		}
	}()

	select {
	case got := <-done:
		assert.Equal(t, "base-m", got)
	case <-time.After(200 * time.Millisecond):
		t.Fatal("ModelBaseModel blocked while Store.mu write lock was held")
	}
}

var podKeyCacheSink string

// A pod's key is cached while the store tracks the pod, and dropped with it, so pod churn does
// not leave entries behind.
func TestStorePodKeyCacheFollowsPodLifetime(t *testing.T) {
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-key-lifetime-56f768fbcc-bgrxq", Namespace: "default"}}
	allocs := func() float64 {
		return testing.AllocsPerRun(100, func() { podKeyCacheSink = utils.GeneratePodKey(pod.Namespace, pod.Name) })
	}
	assert.NotZero(t, allocs())

	store := NewWithPodsForTest([]*v1.Pod{pod}, "m")
	assert.Zero(t, allocs(), "tracked pod")

	store.deletePod(pod)
	assert.NotZero(t, allocs(), "deleted pod")
	assert.Equal(t, "default/"+pod.Name, podKeyCacheSink)
}

// updatePod deletes and re-adds the pod, but its cached key stays, so status updates do not copy
// the cache. The key goes when the update stops the store from tracking the pod.
func TestStorePodUpdateKeepsCachedKey(t *testing.T) {
	tracked := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "pod-key-update-56f768fbcc-bgrxq", Namespace: "default",
		Labels: map[string]string{constants.ModelLabelName: "m"},
	}}
	noModel := tracked.DeepCopy()
	noModel.Labels = nil
	worker := tracked.DeepCopy()
	worker.Labels[nodeType] = nodeWorker

	keyData := func() *byte { return unsafe.StringData(utils.GeneratePodKey(tracked.Namespace, tracked.Name)) }
	allocs := func() float64 {
		return testing.AllocsPerRun(100, func() { podKeyCacheSink = utils.GeneratePodKey(tracked.Namespace, tracked.Name) })
	}
	for name, untracked := range map[string]*v1.Pod{"model label removed": noModel, "became a worker": worker} {
		t.Run(name, func(t *testing.T) {
			store := NewForTest()
			store.addPod(tracked)
			before := keyData()

			ready := tracked.DeepCopy()
			ready.Status.Phase = v1.PodRunning
			store.updatePod(tracked, ready)
			assert.Same(t, before, keyData(), "the same cached string, not a rebuilt one")

			store.updatePod(ready, untracked)
			assert.NotZero(t, allocs(), "untracked pod")
		})
	}
}

type closableStubQueueRouter struct {
	stubQueueRouter
	closed atomic.Int32
}

func (s *closableStubQueueRouter) Close() error {
	s.closed.Add(1)
	return nil
}

func TestDropModelIfEmptyClosesQueueRouter(t *testing.T) {
	var routers []*closableStubQueueRouter
	st := InitWithModelRouterProvider(NewForTest(), func(modelName string) (types.QueueRouter, error) {
		r := &closableStubQueueRouter{stubQueueRouter: stubQueueRouter{id: len(routers) + 1}}
		routers = append(routers, r)
		return r, nil
	})

	p1 := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "p1",
			Namespace:       "default",
			ResourceVersion: "1",
			Labels: map[string]string{
				constants.ModelLabelName: "m-close",
			},
		},
		Status: v1.PodStatus{Phase: v1.PodRunning, PodIP: "10.0.0.1"},
	}
	st.addPod(p1)
	require.Len(t, routers, 1)
	assert.Equal(t, int32(0), routers[0].closed.Load())

	// In-place pod update keeps the model alive and must not close its QueueRouter.
	p1v2 := p1.DeepCopy()
	p1v2.ResourceVersion = "2"
	st.updatePod(p1, p1v2)
	assert.Equal(t, int32(0), routers[0].closed.Load(), "QueueRouter must not be closed while model remains served")

	// Deleting the last pod drops the model and must close its QueueRouter.
	st.deletePod(p1v2)
	_, ok := st.metaModels.Load("m-close")
	assert.False(t, ok, "model must be removed once its last pod is deleted")
	assert.Equal(t, int32(1), routers[0].closed.Load(), "QueueRouter must be closed when model is dropped")
}
