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

package cache

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	modelv1alpha1 "github.com/vllm-project/aibrix/api/model/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/cache/discovery"
	"github.com/vllm-project/aibrix/pkg/constants"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

func TestModelConfigFromStaticProvider(t *testing.T) {
	const profiles = `{"profiles": {"default": {"routingStrategy": "least-request"}}}`
	path := filepath.Join(t.TempDir(), "endpoints.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
models:
  - name: configured-model
    workers: ["127.0.0.1:8000"]
    config: '`+profiles+`'
  - name: plain-model
    workers: ["127.0.0.1:8001"]
`), 0o600))

	store := NewForTest()
	stopCh := make(chan struct{})
	defer close(stopCh)
	require.NoError(t, initDiscoveryProvider(store, discovery.NewStaticProvider(path), stopCh))

	var c Cache = store
	provider, ok := c.(ModelConfigCache)
	require.True(t, ok, "the store implements ModelConfigCache")
	cfg, found := provider.ModelConfig("configured-model")
	assert.True(t, found)
	assert.Equal(t, profiles, cfg)
	_, found = provider.ModelConfig("plain-model")
	assert.False(t, found, "a model without config has none")
	assert.ElementsMatch(t, []string{"configured-model", "plain-model"}, store.ListModels())
}

func TestModelConfigDiscoveryEvents(t *testing.T) {
	annotated := testPod("p1", "ns", "k8s-model", 1)
	annotated.Annotations = map[string]string{
		constants.ModelAnnoConfig: `{"profiles": {"default": {"routingStrategy": "random"}}}`,
	}
	first := &discovery.ModelConfig{ModelName: "static-model", Config: `{"profiles": {"a": {}}}`}
	second := &discovery.ModelConfig{ModelName: "static-model", Config: `{"profiles": {"b": {}}}`}

	tests := []struct {
		name       string
		events     []discovery.WatchEvent
		model      string
		wantConfig string
		wantFound  bool
	}{
		{
			name:       "add",
			events:     []discovery.WatchEvent{{Type: discovery.EventAdd, Object: first}},
			model:      "static-model",
			wantConfig: first.Config,
			wantFound:  true,
		},
		{
			name: "update replaces the config",
			events: []discovery.WatchEvent{
				{Type: discovery.EventAdd, Object: first},
				{Type: discovery.EventUpdate, Object: second, OldObject: first},
			},
			model:      "static-model",
			wantConfig: second.Config,
			wantFound:  true,
		},
		{
			name: "delete removes the config",
			events: []discovery.WatchEvent{
				{Type: discovery.EventAdd, Object: first},
				{Type: discovery.EventDelete, Object: first},
			},
			model: "static-model",
		},
		{
			// Kubernetes discovery delivers pods only; their annotation stays
			// the source and is not copied into the model config.
			name:   "annotated pod adds no model config",
			events: []discovery.WatchEvent{{Type: discovery.EventAdd, Object: annotated}},
			model:  "k8s-model",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := NewForTest()
			stopCh := make(chan struct{})
			defer close(stopCh)
			require.NoError(t, initDiscoveryProvider(store, &mockProvider{events: tt.events}, stopCh))

			cfg, found := store.ModelConfig(tt.model)
			assert.Equal(t, tt.wantFound, found)
			assert.Equal(t, tt.wantConfig, cfg)
		})
	}
}

func newVerifiedModelStore(t *testing.T) (*Store, *discovery.KubernetesProvider, *rest.Config, *atomic.Bool) {
	t.Helper()
	pod := v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "served", Namespace: "default", UID: "one", ResourceVersion: "10",
			Labels: map[string]string{constants.ModelLabelName: "model"},
		},
		Status: v1.PodStatus{
			PodIP:      "10.0.0.1",
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
	var deleted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/pods") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("watch") == "true" {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		list := &v1.PodList{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"},
			ListMeta: metav1.ListMeta{ResourceVersion: "10"},
		}
		if !deleted.Load() {
			list.Items = []v1.Pod{pod}
		}
		_ = json.NewEncoder(w).Encode(list)
	}))
	stopCh := make(chan struct{})
	t.Cleanup(func() {
		close(stopCh)
		server.CloseClientConnections()
		server.Close()
	})

	config := &rest.Config{Host: server.URL}
	provider := discovery.NewKubernetesProvider(config).
		WithModelAdapters(false).WithModelListHealth(time.Minute)
	store := NewForTest()
	result := make(chan error, 1)
	go func() { result <- initDiscoveryProvider(store, provider, stopCh) }()
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("discovery did not finish initial handler sync")
	}
	return store, provider, config, &deleted
}

func TestVerifiedModelListUsesAppliedPodEvents(t *testing.T) {
	store, provider, _, deleted := newVerifiedModelStore(t)
	models, err := store.ListModelsVerified(context.Background(), true)
	require.NoError(t, err)
	assert.Equal(t, []string{"model"}, models)

	deleted.Store(true)                     // The watch has not delivered the deletion.
	provider.ModelListHealth().Invalidate() // Force the next request to verify.
	models, err = store.ListModelsVerified(context.Background(), true)
	require.ErrorIs(t, err, discovery.ErrModelListDiscoveryUnavailable)
	assert.Nil(t, models)
}

func readyModelPod(name, model string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels:    map[string]string{constants.ModelLabelName: model},
		},
		Status: v1.PodStatus{
			PodIP:      "10.0.0.1",
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
}

func TestListModelsWithReadyPods(t *testing.T) {
	c := NewForTest()
	first := readyModelPod("first", "ready-model")
	second := readyModelPod("second", "ready-model")
	unready := readyModelPod("unready", "unready-model")
	unready.Status.Conditions[0].Status = v1.ConditionFalse
	draining := readyModelPod("draining", "draining-model")
	draining.Annotations = map[string]string{constants.PodDrainingAnnotationKey: "true"}
	noAddress := readyModelPod("no-address", "no-address-model")
	noAddress.Status.PodIP = ""
	terminating := readyModelPod("terminating", "terminating-model")
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	for _, pod := range []*v1.Pod{first, second, unready, draining, noAddress, terminating} {
		c.addPod(pod)
	}

	assert.ElementsMatch(t, []string{"ready-model"}, c.ListModelsWithReadyPods())
	assert.Len(t, c.ListModels(), 5, "known model listing keeps its existing behavior")

	firstNotReady := first.DeepCopy()
	firstNotReady.Status.Conditions[0].Status = v1.ConditionFalse
	c.updatePod(first, firstNotReady)
	assert.Equal(t, []string{"ready-model"}, c.ListModelsWithReadyPods(), "one ready replica keeps the name visible")

	secondNotReady := second.DeepCopy()
	secondNotReady.Status.Conditions[0].Status = v1.ConditionUnknown
	c.updatePod(second, secondNotReady)
	assert.Empty(t, c.ListModelsWithReadyPods(), "the last ready replica removes the name")

	c.updatePod(firstNotReady, first)
	assert.Equal(t, []string{"ready-model"}, c.ListModelsWithReadyPods())
	c.deletePod(first)
	assert.Empty(t, c.ListModelsWithReadyPods())
}

func TestDisabledModelClaimPodBindingsDoNotAddModels(t *testing.T) {
	c := NewForTest()
	c.disableModelClaimBindings = true

	claimOnly := warmModelClaimPod("claim-only", "default", map[string]int{"claim-model": 9001})
	c.addPod(claimOnly)
	assert.False(t, c.HasModel("claim-model"))
	assert.Empty(t, c.ListModelsWithReadyPods())

	base := readyModelPod("base", "base-model")
	base.Annotations = claimOnly.Annotations
	c.addPod(base)
	assert.Equal(t, []string{"base-model"}, c.ListModelsWithReadyPods())
	assert.False(t, c.HasModel("claim-model"))

	updated := base.DeepCopy()
	updated.Annotations[constants.ModelClaimPodAnnotationPrefix+"new"] = `{"model":"another-claim","port":9002}`
	c.updatePod(base, updated)
	assert.False(t, c.HasModel("another-claim"))
	c.deletePod(updated)
	assert.Empty(t, c.ListModels())
}

func TestListModelsWithReadyPodsIncludesAdapterOnReadyPod(t *testing.T) {
	c := NewForTest()
	pod := readyModelPod("base", "base-model")
	c.addPod(pod)
	c.addModelAdapter(&modelv1alpha1.ModelAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "adapter-model", Namespace: "default"},
		Status:     modelv1alpha1.ModelAdapterStatus{Instances: []string{pod.Name}},
	})

	assert.Equal(t, []string{"adapter-model", "base-model"}, c.ListModelsWithReadyPods())

	unready := pod.DeepCopy()
	unready.Status.Conditions[0].Status = v1.ConditionFalse
	c.updatePod(pod, unready)
	assert.Empty(t, c.ListModelsWithReadyPods())
}
