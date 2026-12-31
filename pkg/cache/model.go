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
	"sync/atomic"

	"github.com/vllm-project/aibrix/pkg/cache/discovery"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
)

// ModelRouterProviderFunc defines the function to provider per-model router
type ModelRouterProviderFunc func(modelName string) (types.QueueRouter, error)

type Model struct {
	// Pods is a CustomizedRegistry that stores *v1.Pod objects.
	// The internal map uses `namespace/name` as the key and `*v1.Pod` as the value.
	// This allows efficient lookups and caching of Pod objects by their unique identifier.
	// By outputing utils.PodArray on Array() call, the PodArray support efficient filtering by
	// GPU (by deployment-like names, see utils.DeploymentNameFromPod() in utils/pod.go).
	Pods *utils.CustomizedRegistry[*v1.Pod, *utils.PodArray]
	// OutputPredictor predicts the number of output tokens per request by history requests.
	// The prediction is essential to SLO-aware features.
	OutputPredictor types.OutputPredictor
	// QueueRouter maintains a local request queue, enabling flexible request reordering.
	QueueRouter types.QueueRouter

	// baseModel stores the served base-model name a LoRA adapter is attached to
	// (ModelAdapter spec.baseModel). Nil/empty for base models. Stored atomically
	// so request-path reads stay lock-free even while Store.mu is held by pod
	// lifecycle updates (e.g. ZMQ subscriber teardown).
	baseModel atomic.Pointer[string]

	pendingRequests int32
}

// GetBaseModel returns the served base-model name for a LoRA adapter, or "" for base models.
func (m *Model) GetBaseModel() string {
	if p := m.baseModel.Load(); p != nil {
		return *p
	}
	return ""
}

// SetBaseModel atomically updates the served base-model name for a LoRA adapter.
func (m *Model) SetBaseModel(base string) {
	if base == "" {
		m.baseModel.Store(nil)
		return
	}
	if cur := m.baseModel.Load(); cur != nil && *cur == base {
		return
	}
	b := base
	m.baseModel.Store(&b)
}

// setModelConfig records the config that discovery supplied for a model. It
// is kept apart from the model's pods, so it neither adds the model nor goes
// away with its last pod.
func (c *Store) setModelConfig(cfg *discovery.ModelConfig) {
	c.modelConfigs.Store(cfg.ModelName, cfg.Config)
}

func (c *Store) deleteModelConfig(cfg *discovery.ModelConfig) {
	c.modelConfigs.Delete(cfg.ModelName)
}

// ModelConfig implements ModelConfigCache.
func (c *Store) ModelConfig(modelName string) (string, bool) {
	return c.modelConfigs.Load(modelName)
}

var _ ModelConfigCache = (*Store)(nil)

// ListModelsVerified returns the selected list only after required discovery
// sources match a recent Kubernetes snapshot. Static discovery has no
// continuing watch and uses its loaded configuration directly.
func (c *Store) ListModelsVerified(ctx context.Context, readyPods bool) ([]string, error) {
	list := c.ListModels
	if readyPods {
		list = c.ListModelsWithReadyPods
	}
	if c.modelListHealth == nil {
		return list(), nil
	}
	if err := c.modelListHealth.EnsureVerified(ctx); err != nil {
		return nil, err
	}
	models, ok := c.modelListHealth.ModelsIfHealthy(list)
	if !ok {
		return nil, discovery.ErrModelListDiscoveryUnavailable
	}
	return models, nil
}
