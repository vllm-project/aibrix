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

package asyncjob

import (
	"context"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
	v1 "k8s.io/api/core/v1"

	"github.com/vllm-project/aibrix/pkg/utils"
)

// An async job keeps its pod busy for minutes after the create request that
// started it has finished, so the running-request count stops seeing it as soon
// as the create returns (#3652). An active-job hold is the registry's record of
// that work: one per job, on the pod that accepted it, from create until the job
// is done.
//
// Holds form a set per pod, not a counter. The gateway learns that a job is done
// from whatever it happens to see - a terminal status on every poll after
// completion, a DELETE, a 404 - so a release can arrive many times or never.
// Releasing a member that is gone is a no-op, and a hold nobody releases stops
// counting at its deadline, the assumed-done bound, without any timer.
//
// The pod UID is part of the identity: a pod replaced under the same name has
// none of the old pod's jobs.

// activeJobCountReadTimeout bounds ActiveJobCounts, which runs on a create's
// routing path. A slow store costs routing quality, not latency: the caller
// treats an error as no holds.
const activeJobCountReadTimeout = 100 * time.Millisecond

// activeJobHoldKeyGrace keeps a pod's hold key this long past its latest
// deadline, so the next count read can still find, and report, the holds that
// expired. A pod that gets no count read for that long, because it was removed or
// its model saw no creates, loses them unreported.
const activeJobHoldKeyGrace = 24 * time.Hour

func asyncJobPodTargetOf(pod *v1.Pod) AsyncJobPodTarget {
	return AsyncJobPodTarget{Namespace: pod.Namespace, Name: pod.Name, UID: string(pod.UID)}
}

func (t AsyncJobPodTarget) holdKey() string {
	return t.Namespace + "/" + t.Name + "/" + t.UID
}

func validateActiveJobHold(pod *v1.Pod, publicJobID string) error {
	switch {
	case pod == nil:
		return newAsyncJobInvalidRecordError("active job hold needs a pod")
	case pod.Name == "" || pod.Namespace == "" || pod.UID == "":
		return newAsyncJobInvalidRecordError("active job hold needs a pod namespace, name and uid")
	case !isValidPublicJobID(publicJobID):
		return newAsyncJobInvalidRecordError("invalid public job id %q", publicJobID)
	}
	return nil
}

// HoldActiveJob counts publicJobID as live work on pod until the deadline until.
// Holding the same id again moves its deadline; it never counts twice.
func (r *asyncJobRegistryCore) HoldActiveJob(ctx context.Context, pod *v1.Pod, publicJobID string, until time.Time) error {
	if err := validateActiveJobHold(pod, publicJobID); err != nil {
		return err
	}
	return r.store.holdActiveJob(ctx, asyncJobPodTargetOf(pod), publicJobID, until)
}

// ReleaseActiveJob stops counting publicJobID on pod and reports whether it was
// held. Releasing an id that is not held is a no-op that reports false.
func (r *asyncJobRegistryCore) ReleaseActiveJob(ctx context.Context, pod *v1.Pod, publicJobID string) (bool, error) {
	if err := validateActiveJobHold(pod, publicJobID); err != nil {
		return false, err
	}
	return r.store.releaseActiveJob(ctx, asyncJobPodTargetOf(pod), publicJobID)
}

// ActiveJobCounts returns the number of unexpired holds on each pod, keyed by
// utils.GeneratePodKey like the running-request counts. It also removes the holds
// past their deadline and returns how many it removed on each pod: each expired
// hold is removed, and reported, by one call only. A pod with none of either may
// be missing; treat it as 0. On error the caller should route as if there were no
// holds.
func (r *asyncJobRegistryCore) ActiveJobCounts(ctx context.Context, pods []*v1.Pod) (active, expired map[string]int64, err error) {
	targets := make([]AsyncJobPodTarget, 0, len(pods))
	for _, pod := range pods {
		if pod != nil {
			targets = append(targets, asyncJobPodTargetOf(pod))
		}
	}
	if len(targets) == 0 {
		return map[string]int64{}, map[string]int64{}, nil
	}
	return r.store.activeJobCounts(ctx, targets)
}

// In memory: holds[holdKey][publicJobID] = deadline, under the store's mutex.

func (s *inMemoryAsyncJobStore) holdActiveJob(_ context.Context, pod AsyncJobPodTarget, publicJobID string, until time.Time) error {
	now := s.now()
	if !until.After(now) {
		return newAsyncJobInvalidRecordError("active job hold deadline %s has already elapsed", until.UTC().Format(time.RFC3339))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.holds == nil {
		s.holds = map[string]map[string]time.Time{}
	}
	key := pod.holdKey()
	jobs := s.holds[key]
	if jobs == nil {
		jobs = map[string]time.Time{}
		s.holds[key] = jobs
	}
	jobs[publicJobID] = until
	return nil
}

func (s *inMemoryAsyncJobStore) releaseActiveJob(_ context.Context, pod AsyncJobPodTarget, publicJobID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := pod.holdKey()
	jobs := s.holds[key]
	if _, held := jobs[publicJobID]; !held {
		return false, nil
	}
	delete(jobs, publicJobID)
	if len(jobs) == 0 {
		delete(s.holds, key)
	}
	return true, nil
}

func (s *inMemoryAsyncJobStore) activeJobCounts(_ context.Context, pods []AsyncJobPodTarget) (active, expired map[string]int64, err error) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	active = make(map[string]int64, len(pods))
	expired = map[string]int64{}
	for _, pod := range pods {
		podKey := utils.GeneratePodKey(pod.Namespace, pod.Name)
		jobs := s.holds[pod.holdKey()]
		for id, deadline := range jobs {
			if !deadline.After(now) {
				delete(jobs, id)
				expired[podKey]++
			}
		}
		if len(jobs) > 0 {
			active[podKey] = int64(len(jobs))
		} else if jobs != nil {
			delete(s.holds, pod.holdKey())
		}
	}
	return active, expired, nil
}

// In Redis: one ZSET per pod, member = public job id, score = deadline in unix
// ms. Deadlines are compared with the gateway's clock, passed in. Only the count
// read removes expired members, so it can report each one once. Each command or
// script touches one key, so it is safe on Redis Cluster.

func asyncJobHoldKey(pod AsyncJobPodTarget) string {
	return asyncJobRedisKeyPrefix + "active:" + pod.holdKey()
}

// asyncJobHoldScript adds or moves one hold and keeps the key alive at least
// until activeJobHoldKeyGrace past the new deadline. The key's own TTL is only
// keyspace hygiene for pods nobody routes to any more.
// KEYS[1] = hold key; ARGV = public id, deadline ms, key TTL ms.
var asyncJobHoldScript = redis.NewScript(`
redis.call('ZADD', KEYS[1], ARGV[2], ARGV[1])
local ttl = tonumber(ARGV[3])
if tonumber(redis.call('PTTL', KEYS[1])) < ttl then
  redis.call('PEXPIRE', KEYS[1], ttl)
end
return 1
`)

func (s *redisAsyncJobStore) holdActiveJob(ctx context.Context, pod AsyncJobPodTarget, publicJobID string, until time.Time) error {
	now := s.now()
	ttl := until.Sub(now)
	if ttl <= 0 {
		return newAsyncJobInvalidRecordError("active job hold deadline %s has already elapsed", until.UTC().Format(time.RFC3339))
	}
	key := asyncJobHoldKey(pod)
	return retryAsyncJobStoreOp(ctx, s.retry, "hold", func(ctx context.Context) error {
		return asyncJobHoldScript.Run(ctx, s.client, []string{key},
			publicJobID, until.UnixMilli(), (ttl + activeJobHoldKeyGrace).Milliseconds()).Err()
	})
}

func (s *redisAsyncJobStore) releaseActiveJob(ctx context.Context, pod AsyncJobPodTarget, publicJobID string) (bool, error) {
	key := asyncJobHoldKey(pod)
	var removed int64
	err := retryAsyncJobStoreOp(ctx, s.retry, "release", func(ctx context.Context) error {
		var err error
		removed, err = s.client.ZRem(ctx, key, publicJobID).Result()
		return err
	})
	return removed > 0, err
}

func (s *redisAsyncJobStore) activeJobCounts(ctx context.Context, pods []AsyncJobPodTarget) (active, expired map[string]int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, activeJobCountReadTimeout)
	defer cancel()
	// Inclusive: a hold whose deadline is now has already expired.
	now := strconv.FormatInt(s.now().UnixMilli(), 10)
	pipe := s.client.Pipeline()
	removed := make([]*redis.IntCmd, len(pods))
	left := make([]*redis.IntCmd, len(pods))
	for i, pod := range pods {
		key := asyncJobHoldKey(pod)
		// Each ZREMRANGEBYSCORE is atomic, so of all gateways reading one pod at
		// once, only one removes, and reports, a given expired hold.
		removed[i] = pipe.ZRemRangeByScore(ctx, key, "-inf", now)
		left[i] = pipe.ZCard(ctx, key)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, nil, err
	}
	active = make(map[string]int64, len(pods))
	expired = map[string]int64{}
	for i, pod := range pods {
		podKey := utils.GeneratePodKey(pod.Namespace, pod.Name)
		if n := left[i].Val(); n > 0 {
			active[podKey] = n
		}
		if n := removed[i].Val(); n > 0 {
			expired[podKey] = n
		}
	}
	return active, expired, nil
}
