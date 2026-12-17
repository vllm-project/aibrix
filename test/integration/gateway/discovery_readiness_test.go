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

package gateway

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/alicebob/miniredis/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/vllm-project/aibrix/pkg/cache"
)

// readinessReplica is one gateway replica's discovery check and readiness:
// its own API server connection through a cuttable proxy, its own health
// server, and a Redis client shared with the other replicas.
type readinessReplica struct {
	name      string
	proxy     *cuttableProxy
	health    *health.Server
	readiness *cache.DiscoveryReadiness
	reg       *prometheus.Registry
	stopCh    chan struct{}
}

func startReadinessReplica(name string, cfg *rest.Config, apiServerHost string, client *redis.Client,
	interval, threshold time.Duration) *readinessReplica {
	proxy := newCuttableProxy(apiServerHost)
	proxied := rest.CopyConfig(cfg)
	proxied.Host = strings.Replace(cfg.Host, apiServerHost, proxy.ln.Addr().String(), 1)
	kubeClient, err := kubernetes.NewForConfig(proxied)
	Expect(err).NotTo(HaveOccurred())

	checker, err := cache.NewDiscoveryChecker(cache.DiscoveryCheckOptions{
		Interval:             interval,
		UnreachableThreshold: threshold,
		Reachability:         cache.PodListReachability(kubeClient),
	})
	Expect(err).NotTo(HaveOccurred())

	hs := health.NewServer()
	hs.SetServingStatus("gateway-plugin", healthpb.HealthCheckResponse_SERVING)
	readiness, err := cache.NewDiscoveryReadiness(cache.DiscoveryReadinessOptions{
		Client: client,
		Self:   name,
		// One process, so the local clock is the shared clock.
		NowMillis:            func() int64 { return time.Now().UnixMilli() },
		Interval:             interval,
		UnreachableThreshold: threshold,
		Unreachable:          checker.Unreachable,
		SetServing: func(serving bool) {
			status := healthpb.HealthCheckResponse_NOT_SERVING
			if serving {
				status = healthpb.HealthCheckResponse_SERVING
			}
			hs.SetServingStatus("gateway-plugin", status)
		},
	})
	Expect(err).NotTo(HaveOccurred())
	reg := prometheus.NewRegistry()
	Expect(readiness.Register(reg)).To(Succeed())
	readiness.Attach(checker)

	r := &readinessReplica{
		name: name, proxy: proxy, health: hs, readiness: readiness, reg: reg,
		stopCh: make(chan struct{}),
	}
	go checker.Run(r.stopCh)
	return r
}

func (r *readinessReplica) serving() bool {
	resp, err := r.health.Check(context.Background(), &healthpb.HealthCheckRequest{Service: "gateway-plugin"})
	Expect(err).NotTo(HaveOccurred())
	return resp.Status == healthpb.HealthCheckResponse_SERVING
}

func (r *readinessReplica) withheld() float64 {
	families, err := r.reg.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, family := range families {
		if family.GetName() == "aibrix_gateway_discovery_readiness_withheld" {
			return family.GetMetric()[0].GetGauge().GetValue()
		}
	}
	Fail("withheld gauge not registered")
	return 0
}

func servingReplicas(replicas []*readinessReplica) []string {
	var out []string
	for _, r := range replicas {
		if r.serving() {
			out = append(out, r.name)
		}
	}
	return out
}

var _ = Describe("Gateway readiness that follows discovery", Ordered, Label("gateway", "integration"), func() {
	const (
		interval  = time.Second
		threshold = 3 * time.Second
	)
	var (
		testEnv  *envtest.Environment
		mr       *miniredis.Miniredis
		client   *redis.Client
		replicas []*readinessReplica
		// restoredAt is when the full outage ended.
		restoredAt time.Time
	)
	all := []string{"a", "b", "c"}

	BeforeAll(func() {
		testEnv = &envtest.Environment{}
		cfg, err := testEnv.Start()
		Expect(err).NotTo(HaveOccurred())
		apiServer, err := url.Parse(cfg.Host)
		Expect(err).NotTo(HaveOccurred())

		mr, err = miniredis.Run()
		Expect(err).NotTo(HaveOccurred())
		client = redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, ContextTimeoutEnabled: true})

		// The replicas start a moment apart, so their checks run at
		// different points of each interval, as separate pods' would.
		for _, name := range all {
			replicas = append(replicas, startReadinessReplica(name, cfg, apiServer.Host, client, interval, threshold))
			time.Sleep(interval / 3)
		}
	})

	AfterAll(func() {
		for _, r := range replicas {
			close(r.stopCh)
			r.proxy.Close()
		}
		if client != nil {
			_ = client.Close()
		}
		if mr != nil {
			mr.Close()
		}
		if testEnv != nil {
			Expect(testEnv.Stop()).To(Succeed())
		}
	})

	It("keeps every replica ready while the API server answers", func() {
		Consistently(func() []string { return servingReplicas(replicas) },
			3*interval, 100*time.Millisecond).Should(Equal(all))
	})

	It("takes only the cut-off replica out of rotation while its peers are fresh", func() {
		replicas[0].proxy.Cut()
		Eventually(func() []string { return servingReplicas(replicas) },
			interval+threshold+2*time.Second, 100*time.Millisecond).Should(Equal([]string{"b", "c"}))
		Expect(replicas[0].withheld()).To(Equal(1.0))
		Consistently(func() []string { return servingReplicas(replicas) },
			2*interval, 100*time.Millisecond).Should(Equal([]string{"b", "c"}))
	})

	It("returns the replica to rotation after it reconnects", func() {
		replicas[0].proxy.Restore()
		Eventually(func() []string { return servingReplicas(replicas) },
			4*interval, 100*time.Millisecond).Should(Equal(all))
		Expect(replicas[0].withheld()).To(BeZero())
	})

	It("keeps every replica ready when all of them are cut off", func() {
		Consistently(func() []string { return servingReplicas(replicas) },
			2*interval, 100*time.Millisecond).Should(Equal(all), "settled before the outage")
		for _, r := range replicas {
			r.proxy.Cut()
		}
		// Past the threshold for every replica, and a few checks more.
		Consistently(func() []string { return servingReplicas(replicas) },
			threshold+4*interval, 100*time.Millisecond).Should(Equal(all))
		for _, r := range replicas {
			Expect(r.withheld()).To(BeZero(), r.name)
			r.proxy.Restore()
		}
		restoredAt = time.Now()
	})

	It("keeps a stale replica in rotation when Redis is down", func() {
		// After the outage, client-go's retries have used up a replica's
		// rate limiter tokens, so its first checks can still fail while its
		// peers already pass. It is then the only stale replica and may leave
		// for a moment, which is correct. So wait until every replica has
		// recorded a pass in rotation since the outage ended: a withheld
		// replica records none.
		Eventually(func() []string {
			var fresh []string
			for _, name := range all {
				score, err := mr.ZScore("aibrix:discovery:readiness:fresh", name)
				if err == nil && score >= float64(restoredAt.UnixMilli()) {
					fresh = append(fresh, name)
				}
			}
			return fresh
		}, threshold+6*interval, 100*time.Millisecond).Should(Equal(all), "recovered after the outage")
		Consistently(func() []string { return servingReplicas(replicas) },
			2*interval, 100*time.Millisecond).Should(Equal(all), "settled after the outage")
		mr.Close()
		mr = nil
		replicas[0].proxy.Cut()
		Consistently(func() []string { return servingReplicas(replicas) },
			threshold+3*interval, 100*time.Millisecond).Should(Equal(all))
	})
})
