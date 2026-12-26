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
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/constants"
)

const (
	// discoveryReadinessLiveKey holds every gateway replica that ran a
	// discovery check recently, scored by the time of that check on the shared
	// Redis clock (redisNowMillis).
	discoveryReadinessLiveKey = "aibrix:discovery:readiness:live"
	// discoveryReadinessFreshKey holds the replicas whose last reachability
	// check succeeded while they were in rotation, scored by when that check
	// started.
	discoveryReadinessFreshKey = "aibrix:discovery:readiness:fresh"
	// discoveryReadinessLiveIntervals is how many check intervals a replica's
	// live entry counts for.
	discoveryReadinessLiveIntervals = 3
	// discoveryReadinessTTL expires both keys when no replica writes them, and
	// is how long a member stays before it is pruned.
	discoveryReadinessTTL = 10 * time.Minute
	// discoveryReadinessReturnPasses is how many reachability checks in a row
	// must pass before a withheld replica returns to rotation.
	discoveryReadinessReturnPasses = 2
)

// readinessPeers counts the replicas a readiness decision is made against.
// live includes this replica. fresh counts only replicas that are also live.
type readinessPeers struct {
	live  int
	fresh int
}

// readinessCapHolds reports whether enough of the live replicas are fresh for
// one more stale replica to leave rotation: fresh replicas must be at least
// half of the live ones. It counts fresh replicas rather than serving ones, so
// stale replicas deciding at the same moment cannot together leave fewer than
// half of the live replicas in rotation.
func readinessCapHolds(p readinessPeers) bool {
	return p.live > 0 && 2*p.fresh >= p.live
}

// readinessState is what a replica remembers between checks.
type readinessState struct {
	withheld bool
	// passes counts reachability checks in a row that passed while withheld.
	passes int
}

// readinessInput is what one check observed.
type readinessInput struct {
	// passed is this check's reachability result.
	passed bool
	// unreachable is DiscoveryChecker.Unreachable after this check.
	unreachable bool
	// peers is valid only when peersErr is nil.
	peers    readinessPeers
	peersErr error
}

// nextReadiness decides whether the replica is withheld from rotation after a
// check. Without peer counts, because Redis failed, the replica is never
// withheld: an outage of Redis alone must not take replicas out of rotation.
func nextReadiness(s readinessState, in readinessInput) readinessState {
	capHolds := in.peersErr == nil && readinessCapHolds(in.peers)
	if !s.withheld {
		if in.unreachable && capHolds {
			return readinessState{withheld: true}
		}
		return readinessState{}
	}
	// Withheld. Return at once if the cap no longer holds: the peers that
	// justified leaving went stale too, or Redis failed.
	if !capHolds {
		return readinessState{}
	}
	if !in.passed {
		return readinessState{withheld: true}
	}
	if s.passes+1 >= discoveryReadinessReturnPasses {
		return readinessState{}
	}
	return readinessState{withheld: true, passes: s.passes + 1}
}

// countReadinessPeers counts live and fresh replicas from the two sets' scores
// in Redis milliseconds. An entry counts while it is younger than its window,
// so a replica whose last pass is exactly the unreachable threshold old is
// unreachable and not fresh, never both. self is always counted as live, so a
// lost write of this replica's own entry cannot make it look like it has no
// peers.
func countReadinessPeers(self string, live, fresh []redis.Z, nowMillis int64,
	liveWindow, freshWindow time.Duration) readinessPeers {
	liveCutoff := float64(nowMillis - liveWindow.Milliseconds())
	freshCutoff := float64(nowMillis - freshWindow.Milliseconds())
	liveSet := map[string]struct{}{self: {}}
	for _, z := range live {
		if member, ok := z.Member.(string); ok && z.Score > liveCutoff {
			liveSet[member] = struct{}{}
		}
	}
	p := readinessPeers{live: len(liveSet)}
	for _, z := range fresh {
		member, ok := z.Member.(string)
		if !ok || z.Score <= freshCutoff {
			continue
		}
		if _, isLive := liveSet[member]; isLive {
			p.fresh++
		}
	}
	return p
}

// discoveryReadinessFreshWindow is how long after a passing check a replica
// counts as fresh: the unreachable threshold minus one interval. Replicas'
// checks run up to one interval apart, so when every replica is cut off at
// once, the first to become unreachable still sees peers whose last pass was
// up to one interval after its own. With a window of the full threshold it
// would count them fresh and leave; with this one, none of them is fresh by
// then. A healthy peer's newest entry is at most 1.5 intervals old (one tick,
// plus a check of up to half an interval before it is written), so with the
// default 10 s interval and 30 s threshold it counts as fresh. At the minimum
// threshold of two intervals a healthy peer can briefly look stale, which only
// keeps a stale replica in rotation.
func discoveryReadinessFreshWindow(interval, threshold time.Duration) time.Duration {
	return threshold - interval
}

// DiscoveryReadiness takes this replica out of rotation while it cannot read
// from the API server and enough of its peers can. It runs on the discovery
// checker's goroutine, after each reachability check.
type DiscoveryReadiness struct {
	client      *redis.Client
	self        string
	nowMillis   func() int64
	liveWindow  time.Duration
	freshWindow time.Duration
	timeout     time.Duration
	unreachable func() bool
	setServing  func(serving bool)

	mu         sync.Mutex
	state      readinessState
	redisErred bool

	withheld prometheus.GaugeFunc
}

// DiscoveryReadinessOptions configures NewDiscoveryReadiness.
type DiscoveryReadinessOptions struct {
	Client *redis.Client
	// Self is this process's member name in both sets.
	Self string
	// NowMillis returns the current time on the shared Redis clock.
	NowMillis func() int64
	// Interval and UnreachableThreshold are the discovery checker's.
	Interval             time.Duration
	UnreachableThreshold time.Duration
	// Unreachable is DiscoveryChecker.Unreachable.
	Unreachable func() bool
	// SetServing sets the readiness health service. It is called only when
	// the decision changes. After grpc health.Server.Shutdown it has no
	// effect, which keeps shutdown winning.
	SetServing func(serving bool)
}

// NewDiscoveryReadiness returns a readiness tracker that starts in rotation.
func NewDiscoveryReadiness(opts DiscoveryReadinessOptions) (*DiscoveryReadiness, error) {
	switch {
	case opts.Client == nil:
		return nil, errors.New("discovery readiness needs a Redis client")
	case opts.Self == "" || opts.NowMillis == nil || opts.Unreachable == nil || opts.SetServing == nil:
		return nil, errors.New("discovery readiness needs Self, NowMillis, Unreachable and SetServing")
	case opts.Interval <= 0:
		return nil, errors.New("discovery readiness needs a positive check interval")
	}
	r := &DiscoveryReadiness{
		client:      opts.Client,
		self:        opts.Self,
		nowMillis:   opts.NowMillis,
		liveWindow:  discoveryReadinessLiveIntervals * opts.Interval,
		freshWindow: discoveryReadinessFreshWindow(opts.Interval, opts.UnreachableThreshold),
		timeout:     opts.Interval / 2,
		unreachable: opts.Unreachable,
		setServing:  opts.SetServing,
	}
	r.withheld = prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Subsystem: constants.AibrixSubsystemName,
		Name:      "gateway_discovery_readiness_withheld",
		Help:      "1 while --readiness-follows-discovery holds this replica out of rotation: it cannot read from the Kubernetes API server and at least half of the live gateway replicas can; 0 otherwise",
	}, func() float64 {
		if r.Withheld() {
			return 1
		}
		return 0
	})
	return r, nil
}

// Register registers the withheld gauge.
func (r *DiscoveryReadiness) Register(reg prometheus.Registerer) error {
	return reg.Register(r.withheld)
}

// Attach makes checker call OnCheck after each reachability check. Call it
// before checker.Run.
func (r *DiscoveryReadiness) Attach(checker *DiscoveryChecker) {
	checker.onCheck = r.OnCheck
}

// Withheld reports whether the replica is out of rotation.
func (r *DiscoveryReadiness) Withheld() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state.withheld
}

// OnCheck records this replica in Redis, reads its peers and updates
// readiness. passed is the reachability check's result, and elapsed the time
// since that check started.
func (r *DiscoveryReadiness) OnCheck(ctx context.Context, passed bool, elapsed time.Duration) {
	r.mu.Lock()
	wasWithheld := r.state.withheld
	r.mu.Unlock()
	// A withheld replica does not count itself fresh, so no peer leaves on
	// the strength of a replica that is not serving yet.
	peers, err := r.exchange(ctx, passed && !wasWithheld, elapsed)
	if ctx.Err() != nil {
		// Shutting down: the result says nothing about discovery.
		return
	}
	in := readinessInput{passed: passed, unreachable: r.unreachable(), peers: peers, peersErr: err}

	r.mu.Lock()
	next := nextReadiness(r.state, in)
	changed := next.withheld != r.state.withheld
	r.state = next
	redisChanged := (err != nil) != r.redisErred
	r.redisErred = err != nil
	r.mu.Unlock()

	if redisChanged {
		if err != nil {
			klog.InfoS("Discovery readiness cannot read gateway peers from Redis; the replica stays in rotation until it can", "err", err)
		} else {
			klog.InfoS("Discovery readiness reads gateway peers from Redis again")
		}
	}
	if changed {
		r.setServing(!next.withheld)
		if next.withheld {
			klog.InfoS("Taking this gateway replica out of rotation: it cannot read from the Kubernetes API server and enough peers can",
				"fresh", peers.fresh, "live", peers.live)
		} else {
			klog.InfoS("Returning this gateway replica to rotation",
				"reachable", passed, "redisOK", err == nil, "fresh", peers.fresh, "live", peers.live)
		}
	}
}

// exchange writes this replica's entries and reads both sets in one pipeline.
// The fresh entry is scored by when the check started, elapsed ago, as the
// checker counts reachability age from then.
func (r *DiscoveryReadiness) exchange(ctx context.Context, fresh bool, elapsed time.Duration) (readinessPeers, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	now := r.nowMillis()
	pruneBefore := "(" + strconv.FormatInt(now-discoveryReadinessTTL.Milliseconds(), 10)
	entry := redis.Z{Score: float64(now), Member: r.self}

	pipe := r.client.Pipeline()
	pipe.ZAdd(ctx, discoveryReadinessLiveKey, entry)
	if fresh {
		pipe.ZAdd(ctx, discoveryReadinessFreshKey, redis.Z{Score: float64(now - elapsed.Milliseconds()), Member: r.self})
	}
	for _, key := range []string{discoveryReadinessLiveKey, discoveryReadinessFreshKey} {
		pipe.ZRemRangeByScore(ctx, key, "-inf", pruneBefore)
		pipe.PExpire(ctx, key, discoveryReadinessTTL)
	}
	liveCmd := pipe.ZRangeWithScores(ctx, discoveryReadinessLiveKey, 0, -1)
	freshCmd := pipe.ZRangeWithScores(ctx, discoveryReadinessFreshKey, 0, -1)
	if _, err := pipe.Exec(ctx); err != nil {
		return readinessPeers{}, err
	}
	return countReadinessPeers(r.self, liveCmd.Val(), freshCmd.Val(), now, r.liveWindow, r.freshWindow), nil
}
