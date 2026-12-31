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

package e2e

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	ext "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	framework "github.com/vllm-project/aibrix/test/e2e/framework"
)

const (
	syncStream  = "aibrix:{prefixcache}:updates"
	syncTimeout = 90 * time.Second
)

func TestPrefixCacheSyncGatewayRestart(t *testing.T) {
	f, warm := newSyncFixture(t)

	previous := f.reader
	f.remove(previous)
	f.reader = f.gateway()
	require.NotEqual(t, previous.UID, f.reader.UID)
	// Neither gateway handles the prompt again until the new reader has replayed.
	f.waitForSync(1)
	f.route(f.reader, "warm", warm)
}

func TestPrefixCacheSyncAllGatewaysRestart(t *testing.T) {
	f, warm := newSyncFixture(t)

	// Remove both local indexes before starting either replacement.
	f.remove(f.writer, f.reader)
	f.writer, f.reader = f.gateway(), f.gateway()
	f.waitForSync(1)
	f.route(f.writer, "warm", warm)
	f.route(f.reader, "warm", warm)
}

func TestPrefixCacheSyncWorkerReplacement(t *testing.T) {
	f, warm := newSyncFixture(t)

	f.remove(warm)
	delete(f.workers, warm.Status.PodIP)
	replacement := f.worker()
	require.NotEqual(t, warm.Name, replacement.Name)
	for _, gw := range []*v1.Pod{f.writer, f.reader} {
		f.waitLog(gw, "POD DELETED: "+warm.Namespace+"/"+warm.Name,
			"POD UPDATED: "+replacement.Namespace+"/"+replacement.Name+" Running")
	}

	// Old Redis history still names the deleted worker. Both gateways must
	// filter it against their ready sets, then agree on the new holder.
	before, err := f.redis.XLen(f.ctx, syncStream).Result()
	require.NoError(t, err)
	next := f.route(f.writer, "warm", nil)
	require.NotEqual(t, warm.UID, next.UID)
	f.waitForSync(before + 1)
	f.route(f.reader, "warm", next)
}

func TestPrefixCacheSyncRedisRecovery(t *testing.T) {
	f, warm := newSyncFixture(t)

	f.remove(f.redisPod)
	queued := f.route(f.writer, "outage", nil)
	f.waitLog(f.writer, "prefix cache sync publish failed")
	f.route(f.writer, "warm", warm)

	// The replacement Redis starts empty. Do not send the outage prompt to
	// the writer again: only a retry can make it visible to the reader.
	f.startRedis()
	f.waitForSync(1)
	f.route(f.reader, "outage", queued)
}

func TestPrefixCacheSyncHotPrefixAfterRedisLoss(t *testing.T) {
	f, warm := newSyncFixture(t)
	f.remove(f.reader, f.redisPod)
	f.startRedis()
	f.reader = f.gateway()
	f.waitForSync(0)
	n, err := f.redis.XLen(f.ctx, syncStream).Result()
	require.NoError(t, err)
	require.Zero(t, n, "the replacement reader must start without history")

	// Only the writer still knows this prefix. Keep it hot through the
	// refresh interval without ever warming the replacement reader.
	refresh := func(ctx context.Context) (bool, error) {
		f.route(f.writer, "warm", warm)
		n, err := f.redis.XLen(ctx, syncStream).Result()
		return n > 0, err
	}
	require.NoError(t, wait.PollUntilContextTimeout(f.ctx, 3*time.Second, syncTimeout, true, refresh))
	f.waitForSync(1)
	f.route(f.reader, "warm", warm)
}

// Only test-owned Pods and a private Redis Service are touched. The gateway
// uses normal Kubernetes discovery. Worker Pods supply real identities and
// readiness, while the ext_proc client simulates the inference response.
type syncFixture struct {
	t                        *testing.T
	ctx                      context.Context
	client                   kubernetes.Interface
	model                    string
	template                 v1.PodSpec
	workers                  map[string]*v1.Pod
	writer, reader, redisPod *v1.Pod
	redis                    *redis.Client
}

func newSyncFixture(t *testing.T) (*syncFixture, *v1.Pod) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	client := framework.InitializeKubernetesClient(t)
	ns := e2eConfig.GatewayNamespace
	deploy, err := client.AppsV1().Deployments(ns).Get(ctx, framework.GatewayPluginsDeployment, metav1.GetOptions{})
	require.NoError(t, err)
	f := &syncFixture{
		t: t, ctx: ctx, client: client, model: "sync-" + uuid.NewString()[:12],
		template: deploy.Spec.Template.Spec, workers: make(map[string]*v1.Pod),
	}
	services := client.CoreV1().Services(ns)
	service, err := services.Create(ctx, &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: f.model},
		Spec:       v1.ServiceSpec{Selector: f.redisLabels(), Ports: []v1.ServicePort{{Port: 6379}}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, services.Delete(context.Background(), service.Name, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &service.UID},
		}))
	})
	f.startRedis()
	for i := 0; i < 3; i++ {
		f.worker()
	}
	f.writer, f.reader = f.gateway(), f.gateway()
	f.waitForSync(0)
	warm := f.route(f.writer, "warm", nil)
	f.waitForSync(1)
	f.route(f.reader, "warm", warm)
	return f, warm
}

func (f *syncFixture) startPod(ns string, meta metav1.ObjectMeta, account string, c v1.Container) *v1.Pod {
	f.t.Helper()
	pods := f.client.CoreV1().Pods(ns)
	meta.GenerateName = f.model + "-" + c.Name + "-"
	pod, err := pods.Create(f.ctx, &v1.Pod{
		ObjectMeta: meta,
		Spec: v1.PodSpec{
			Containers:                    []v1.Container{c},
			ServiceAccountName:            account,
			RestartPolicy:                 v1.RestartPolicyNever,
			TerminationGracePeriodSeconds: ptr.To(int64(1)),
		},
	}, metav1.CreateOptions{})
	require.NoError(f.t, err)
	f.t.Cleanup(func() {
		pre := &metav1.Preconditions{UID: &pod.UID}
		err := pods.Delete(context.Background(), pod.Name, metav1.DeleteOptions{Preconditions: pre})
		if !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			require.NoError(f.t, err)
		}
	})
	ready := func(ctx context.Context) (bool, error) {
		current, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if current.Status.Phase == v1.PodFailed || current.Status.Phase == v1.PodSucceeded {
			return false, fmt.Errorf("pod exited before becoming ready: %v", current.Status.ContainerStatuses)
		}
		pod = current
		return isPodReady(pod), nil
	}
	err = wait.PollUntilContextTimeout(f.ctx, 250*time.Millisecond, syncTimeout, true, ready)
	require.NoError(f.t, err, "pod %s did not become ready: %v", pod.Name, pod.Status.ContainerStatuses)
	return pod
}

func (f *syncFixture) remove(targets ...*v1.Pod) {
	f.t.Helper()
	for _, pod := range targets {
		pre := &metav1.Preconditions{UID: &pod.UID}
		require.NoError(f.t, f.client.CoreV1().Pods(pod.Namespace).Delete(f.ctx, pod.Name,
			metav1.DeleteOptions{Preconditions: pre}))
	}
	for _, pod := range targets {
		require.Eventually(f.t, func() bool {
			_, err := f.client.CoreV1().Pods(pod.Namespace).Get(f.ctx, pod.Name, metav1.GetOptions{})
			return apierrors.IsNotFound(err)
		}, syncTimeout, 250*time.Millisecond, "waiting for %s deletion", pod.Name)
	}
}

func (f *syncFixture) worker() *v1.Pod {
	labels := map[string]string{
		"model.aibrix.ai/name": f.model, "model.aibrix.ai/port": "8000", "app.kubernetes.io/name": f.model,
	}
	pod := f.startPod(e2eConfig.Namespace, metav1.ObjectMeta{Labels: labels}, "", v1.Container{
		Name: "worker", Image: "redis:7.4", Command: []string{"sleep", "600"},
	})
	f.workers[pod.Status.PodIP] = pod
	return pod
}

func (f *syncFixture) gateway() *v1.Pod {
	for _, c := range f.template.Containers {
		if c.Name != "gateway-plugin" {
			continue
		}
		return f.startPod(e2eConfig.GatewayNamespace, metav1.ObjectMeta{}, f.template.ServiceAccountName, v1.Container{
			Name: c.Name, Image: c.Image, ImagePullPolicy: c.ImagePullPolicy,
			Args: []string{"--v=4", "--watch-model-adapters=false", "--watch-model-claims=false"},
			Env: framework.MergeEnv(nil, map[string]string{
				"REDIS_HOST":                                 f.model,
				"AIBRIX_DISABLE_RATE_LIMITING":               "true",
				"AIBRIX_PREFIX_CACHE_SYNC_ENABLED":           "true",
				"AIBRIX_PREFIX_CACHE_SYNC_PERIOD":            "1s",
				"AIBRIX_PREFIX_CACHE_BLOCK_SIZE":             "128",
				"AIBRIX_PREFIX_CACHE_EVICTION_DURATION_MINS": "1", // Refresh hot prefixes after 15s.
			}),
		})
	}
	f.t.Fatal("missing gateway-plugin container")
	return nil
}

func (f *syncFixture) redisLabels() map[string]string {
	return map[string]string{"prefix-sync-redis": f.model}
}

func (f *syncFixture) startRedis() {
	ns := e2eConfig.GatewayNamespace
	f.redisPod = f.startPod(ns, metav1.ObjectMeta{Labels: f.redisLabels()}, "",
		v1.Container{Name: "redis", Image: "redis:7.4"})
	addr := framework.ForwardPodPort(f.t, f.client, ns, f.redisPod.Name, 6379)
	client := redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1})
	f.t.Cleanup(func() { _ = client.Close() })
	f.redis = client
	require.Eventually(f.t, func() bool { return client.Ping(f.ctx).Err() == nil }, syncTimeout, time.Second)
}

// Only the two gateway readers block on this Redis. After publication both
// must return to XREAD before we probe the prefix exactly once.
func (f *syncFixture) waitForSync(entries int64) {
	f.t.Helper()
	require.EventuallyWithT(f.t, func(c *assert.CollectT) {
		n, err := f.redis.XLen(f.ctx, syncStream).Result()
		require.NoError(c, err)
		require.GreaterOrEqual(c, n, entries)
		clients, err := f.redis.Info(f.ctx, "clients").Result()
		require.NoError(c, err)
		require.Contains(c, clients, "blocked_clients:2\r\n")
	}, syncTimeout, 250*time.Millisecond, "waiting for %d stream entries and two blocked readers", entries)
}

// waitLog returns a snapshot once the events have appeared in order.
func (f *syncFixture) waitLog(pod *v1.Pod, parts ...string) string {
	f.t.Helper()
	var snapshot string
	found := func(ctx context.Context) (bool, error) {
		logs, err := f.client.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &v1.PodLogOptions{}).DoRaw(ctx)
		if err != nil {
			return false, err
		}
		snapshot = string(logs)
		rest := snapshot
		for _, part := range parts {
			var ok bool
			if _, rest, ok = strings.Cut(rest, part); !ok {
				return false, nil
			}
		}
		return true, nil
	}
	err := wait.PollUntilContextTimeout(f.ctx, 500*time.Millisecond, syncTimeout, true, found)
	require.NoError(f.t, err, "waiting for %v in %s logs", parts, pod.Name)
	return snapshot
}

// route drives a single ext_proc exchange directly against one replica.
// Correlate the chosen address with the pre-update overlap for this request:
// least-request fallback can otherwise select the warm worker by chance.
func (f *syncFixture) route(gw *v1.Pod, prompt string, want *v1.Pod) *v1.Pod {
	t := f.t
	t.Helper()
	addr := framework.ForwardPodPort(t, f.client, gw.Namespace, gw.Name, 50052)
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(f.ctx, 20*time.Second)
	defer cancel()
	stream, err := ext.NewExternalProcessorClient(conn).Process(ctx, grpc.WaitForReady(true))
	require.NoError(t, err)
	exchange := func(req *ext.ProcessingRequest) *ext.ProcessingResponse {
		t.Helper()
		require.NoError(t, stream.Send(req))
		resp, err := stream.Recv()
		require.NoError(t, err)
		require.Nil(t, resp.GetImmediateResponse())
		return resp
	}
	headers := func(pairs ...string) *ext.HttpHeaders {
		h := &core.HeaderMap{}
		for i := 0; i < len(pairs); i += 2 {
			h.Headers = append(h.Headers, &core.HeaderValue{Key: pairs[i], RawValue: []byte(pairs[i+1])})
		}
		return &ext.HttpHeaders{Headers: h}
	}
	exchange(&ext.ProcessingRequest{Request: &ext.ProcessingRequest_RequestHeaders{RequestHeaders: headers(
		":method", "POST", ":path", "/v1/chat/completions",
		"routing-strategy", "prefix-cache", "content-type", "application/json")}})
	body := fmt.Sprintf(`{"model":"%s","messages":[{"role":"user","content":"%s"}]}`,
		f.model, strings.Repeat(prompt+" ", 200))
	resp := exchange(&ext.ProcessingRequest{Request: &ext.ProcessingRequest_RequestBody{
		RequestBody: &ext.HttpBody{Body: []byte(body), EndOfStream: true}}})
	out := map[string]string{}
	for _, h := range resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders() {
		out[strings.ToLower(h.Header.Key)] = string(h.Header.RawValue)
	}
	exchange(&ext.ProcessingRequest{Request: &ext.ProcessingRequest_ResponseHeaders{
		ResponseHeaders: headers(":status", "200", "content-type", "application/json")}})
	reply := fmt.Sprintf(`{"model":"%s","choices":[{"message":{"role":"assistant","content":"ok"}}],
		"usage":{"prompt_tokens":200,"completion_tokens":1,"total_tokens":201}}`, f.model)
	exchange(&ext.ProcessingRequest{Request: &ext.ProcessingRequest_ResponseBody{
		ResponseBody: &ext.HttpBody{Body: []byte(reply), EndOfStream: true}}})
	require.NoError(t, stream.CloseSend())
	host, _, err := net.SplitHostPort(out["target-pod"])
	require.NoError(t, err)
	worker := f.workers[host]
	require.NotNil(t, worker, "unexpected target %s", host)
	requestID := out["x-request-id"]
	require.NotEmpty(t, requestID)
	t.Logf("%s -> %s for %q", gw.Name, worker.Name, prompt)
	// The gateway emits request_start after the routing decision. Cold
	// requests can omit prefix_cache_route altogether.
	logs := f.waitLog(gw, `"request_start" request_id="`+requestID+`"`)
	hit := false
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "prefix_cache_route") && strings.Contains(line, requestID) {
			require.Contains(t, line, worker.Name)
			if want == nil {
				require.Contains(t, line, "prefix_overlap_pct=0", "cold worker %s inherited a prefix match", worker.Name)
			}
			hit = strings.Contains(line, "prefix_overlap_pct=100")
		}
	}
	if want != nil {
		require.Equal(t, want.UID, worker.UID, "expected %s, got %s", want.Name, worker.Name)
		require.True(t, hit, "expected a full prefix match on %s", worker.Name)
	}
	return worker
}
