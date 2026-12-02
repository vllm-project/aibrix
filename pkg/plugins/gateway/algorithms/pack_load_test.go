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
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/types"
)

// fakeCappedLoadProvider serves utilization and consumption by pod name. A pod listed in
// utilErr or consumptionErr fails that call with the given error.
type fakeCappedLoadProvider struct {
	capacity       float64
	util           map[string]float64
	consumption    map[string]float64
	utilErr        map[string]error
	consumptionErr map[string]error
}

func (p *fakeCappedLoadProvider) Cap() float64 { return p.capacity }

func (p *fakeCappedLoadProvider) GetUtilization(_ *types.RoutingContext, pod *v1.Pod) (float64, error) {
	if err := p.utilErr[pod.Name]; err != nil {
		return 0, err
	}
	return p.util[pod.Name], nil
}

func (p *fakeCappedLoadProvider) GetConsumption(_ *types.RoutingContext, pod *v1.Pod) (float64, error) {
	if err := p.consumptionErr[pod.Name]; err != nil {
		return 0, err
	}
	return p.consumption[pod.Name], nil
}

func packLoadRoute(t *testing.T, provider *fakeCappedLoadProvider, pods []*v1.Pod) (string, error) {
	t.Helper()
	router, err := NewPackLoadRouter(provider)
	require.NoError(t, err)
	ctx := types.NewRoutingContext(context.Background(), "pack-load", "model1", "", "req-pack-load", "")
	return router.Route(ctx, newMockPodList(pods, nil))
}

func packLoadPods() []*v1.Pod {
	labels := map[string]string{"model.aibrix.ai/port": "8000"}
	return []*v1.Pod{
		newPod("pod-a", "10.0.0.1", true, labels),
		newPod("pod-b", "10.0.0.2", true, labels),
		newPod("pod-c", "10.0.0.3", true, labels),
	}
}

// The router packs: it picks the pod whose load after this request is highest while still
// under the capacity.
func TestPackLoadRouterPicksFullestPodUnderCap(t *testing.T) {
	provider := &fakeCappedLoadProvider{
		capacity:    1.0,
		util:        map[string]float64{"pod-a": 0.2, "pod-b": 0.6, "pod-c": 0.9},
		consumption: map[string]float64{"pod-a": 0.1, "pod-b": 0.1, "pod-c": 0.2},
	}

	addr, err := packLoadRoute(t, provider, packLoadPods())
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.2:8000", addr, "pod-c would exceed the cap, so pod-b is the fullest that fits")
}

func TestPackLoadRouterNoPods(t *testing.T) {
	_, err := packLoadRoute(t, &fakeCappedLoadProvider{capacity: 1}, nil)
	assert.ErrorIs(t, err, ErrorNoAvailablePod)
}

func TestPackLoadRouterSkipsPodsWithoutIP(t *testing.T) {
	pods := []*v1.Pod{newPod("no-ip", "", false, nil)}
	_, err := packLoadRoute(t, &fakeCappedLoadProvider{capacity: 1}, pods)
	assert.ErrorIs(t, err, ErrorNoAvailablePod, "a pod without an IP is not a candidate")
}

// Every pod the router cannot use is skipped, and the request fails with the most relevant
// reason. Reaching the capacity is sticky: once seen, it is what the request reports.
func TestPackLoadRouterSkipsUnusablePods(t *testing.T) {
	metricErr := errors.New("metric unavailable")
	tests := []struct {
		name     string
		provider *fakeCappedLoadProvider
		wantAddr string
		wantErr  error
	}{
		{
			name: "utilization error skips the pod",
			provider: &fakeCappedLoadProvider{
				capacity: 1, utilErr: map[string]error{"pod-b": metricErr},
				util: map[string]float64{"pod-a": 0.1, "pod-b": 0.9, "pod-c": 0.2},
			},
			wantAddr: "10.0.0.3:8000",
		},
		{
			name: "SLO failure skips the pod",
			provider: &fakeCappedLoadProvider{
				capacity: 1, consumptionErr: map[string]error{"pod-b": cache.ErrorSLOFailureRequest},
				util: map[string]float64{"pod-a": 0.1, "pod-b": 0.9, "pod-c": 0.2},
			},
			wantAddr: "10.0.0.3:8000",
		},
		{
			name: "consumption error skips the pod",
			provider: &fakeCappedLoadProvider{
				capacity: 1, consumptionErr: map[string]error{"pod-b": metricErr},
				util: map[string]float64{"pod-a": 0.1, "pod-b": 0.9, "pod-c": 0.2},
			},
			wantAddr: "10.0.0.3:8000",
		},
		{
			name: "all pods fail their utilization",
			provider: &fakeCappedLoadProvider{
				capacity: 1, utilErr: map[string]error{"pod-a": metricErr, "pod-b": metricErr, "pod-c": metricErr},
			},
			wantErr: metricErr,
		},
		{
			name: "all pods would violate their SLO",
			provider: &fakeCappedLoadProvider{
				capacity: 1,
				consumptionErr: map[string]error{
					"pod-a": cache.ErrorSLOFailureRequest, "pod-b": cache.ErrorSLOFailureRequest, "pod-c": cache.ErrorSLOFailureRequest,
				},
			},
			wantErr: cache.ErrorSLOFailureRequest,
		},
		{
			name: "capacity reached wins over a later SLO failure",
			provider: &fakeCappedLoadProvider{
				capacity:       1,
				util:           map[string]float64{"pod-a": 0.95, "pod-b": 0.99},
				consumption:    map[string]float64{"pod-a": 0.1, "pod-b": 0.1},
				consumptionErr: map[string]error{"pod-c": cache.ErrorSLOFailureRequest},
			},
			wantErr: cache.ErrorLoadCapacityReached,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr, err := packLoadRoute(t, tt.provider, packLoadPods())
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				assert.Empty(t, addr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantAddr, addr)
		})
	}
}
