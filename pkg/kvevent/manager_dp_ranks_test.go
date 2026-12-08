// Copyright 2026 AIBrix Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build zmq

package kvevent

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache/kvcache"
	"github.com/vllm-project/aibrix/pkg/constants"
)

func TestPodDPLayout(t *testing.T) {
	for name, tc := range map[string]struct {
		labels map[string]string
		want   dpLayout
	}{
		"unset":               {nil, dpLayout{size: 1, replayBase: 5558}},
		"one rank":            {map[string]string{constants.KVEventsDPSizeLabel: "1"}, dpLayout{size: 1, replayBase: 5558}},
		"ranks with replay":   {map[string]string{constants.KVEventsDPSizeLabel: "4", constants.KVEventsReplayPortLabel: "5600"}, dpLayout{size: 4, replayBase: 5600}},
		"replay port only":    {map[string]string{constants.KVEventsReplayPortLabel: "6000"}, dpLayout{size: 1, replayBase: 6000}},
		"ranks overlap 5558":  {map[string]string{constants.KVEventsDPSizeLabel: "2"}, dpLayout{size: 1, replayBase: 5558}},
		"replay inside range": {map[string]string{constants.KVEventsDPSizeLabel: "8", constants.KVEventsReplayPortLabel: "5560"}, dpLayout{size: 1, replayBase: 5560}},
		"bad size":            {map[string]string{constants.KVEventsDPSizeLabel: "zero"}, dpLayout{size: 1, replayBase: 5558}},
		"bad port":            {map[string]string{constants.KVEventsReplayPortLabel: "70000"}, dpLayout{size: 1, replayBase: 5558}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, podDPLayout(tc.labels))
		})
	}
}

// SGLang binds rank r's publisher on 5557 + r and its replay endpoint on the
// replay base + r; each rank's blocks go to its own index source.
func TestManagerSubscribesEachDPRank(t *testing.T) {
	m, indexer := newUpdateTestManager(t)
	pod := updateTestPod()
	pod.Labels[constants.KVEventsDPSizeLabel] = "3"
	pod.Labels[constants.KVEventsReplayPortLabel] = "5600"

	var configs []*kvcache.ZMQClientConfig
	handlers := map[string]*eventHandler{}
	m.startSubscriber = func(c *kvcache.ZMQClientConfig, h kvcache.EventHandler) (*kvcache.ZMQClient, error) {
		c.ReplayTimeout = time.Millisecond
		configs = append(configs, c)
		handlers[c.PodKey] = h.(*eventHandler)
		return startZMQSubscriber(c, h)
	}

	key := "default/relabeled"
	require.NoError(t, m.subscribeToPod(m.ctx, key, podInfoFromPod(pod)))

	require.Len(t, configs, 3)
	for rank, want := range []struct {
		source            string
		pubPort, replayPt int
	}{
		{key, 5557, 5600},
		{key + "@dp1", 5558, 5601},
		{key + "@dp2", 5559, 5602},
	} {
		assert.Equal(t, want.source, configs[rank].PodKey)
		assert.Equal(t, want.pubPort, configs[rank].PubPort)
		assert.Equal(t, want.replayPt, configs[rank].RouterPort)
		_, stored := m.subscribers.Load(want.source)
		assert.True(t, stored, want.source)
	}

	require.NoError(t, handlers[key+"@dp1"].HandleEvent(&kvcache.BlockStoredEvent{BlockHashes: []int64{1}, TokenIDs: [][]byte{{1}}}))
	require.Len(t, indexer.storedEvents, 1)
	assert.Equal(t, key+"@dp1", indexer.storedEvents[0].SourcePod)

	m.unsubscribeFromPod(key)
	m.subscribers.Range(func(k string, _ *kvcache.ZMQClient) bool {
		t.Errorf("subscriber %s left after unsubscribe", k)
		return true
	})
}

// A rank that fails to start leaves no subscriber behind, so the next attempt
// subscribes every rank again.
func TestManagerDPRankSubscriptionIsAllOrNothing(t *testing.T) {
	m, _ := newUpdateTestManager(t)
	pod := updateTestPod()
	pod.Labels[constants.KVEventsDPSizeLabel] = "2"
	pod.Labels[constants.KVEventsReplayPortLabel] = "5600"
	m.startSubscriber = func(c *kvcache.ZMQClientConfig, h kvcache.EventHandler) (*kvcache.ZMQClient, error) {
		if c.PubPort == 5558 {
			return nil, errors.New("rank 1 failed")
		}
		c.ReplayTimeout = time.Millisecond
		return startZMQSubscriber(c, h)
	}
	require.Error(t, m.subscribeToPod(m.ctx, "default/relabeled", podInfoFromPod(pod)))
	_, stored := m.subscribers.Load("default/relabeled")
	assert.False(t, stored)
}

// Changing the rank layout replaces the subscriptions and purges the pod.
func TestManagerPodUpdateDPLayoutChange(t *testing.T) {
	m, indexer := newUpdateTestManager(t)
	starts := countSubscriberStarts(m)
	oldPod := updateTestPod()
	newPod := oldPod.DeepCopy()
	newPod.Labels[constants.KVEventsDPSizeLabel] = "2"
	newPod.Labels[constants.KVEventsReplayPortLabel] = "5600"

	key := "default/relabeled"
	require.NoError(t, m.subscribeToPod(m.ctx, key, podInfoFromPod(oldPod)))
	m.OnPodUpdate(oldPod, newPod)

	assert.Equal(t, 3, *starts, "one rank before, two after")
	assert.Equal(t, []removePrefixCall{{"old-model", 11, key}}, indexer.removePrefixCalls)
	_, rank1 := m.subscribers.Load(key + "@dp1")
	assert.True(t, rank1)
}
