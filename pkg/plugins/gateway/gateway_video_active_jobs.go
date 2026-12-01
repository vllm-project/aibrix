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

// A video create returns as soon as the backend queues the job, and the
// running-request count drops it then, while the pod generates for minutes more
// (#3652). An active-job hold keeps that job on its pod's load until the gateway
// sees it end:
//
//   - Taken when a create returns a job that is queued or in_progress, until the
//     assumed-done bound or the record's expiry, whichever is first.
//   - Released when a status poll returns completed or failed, a DELETE returns 2xx
//     or 404, or a status poll returns 404. A 5xx keeps it: it says nothing about the job.
//   - A hold past its deadline is released as expired by the next count read of
//     its pod. A job whose pod is gone stops counting with no release: holds are
//     counted by pod UID, and only live pods are counted.
//
// Creates add the holds to every running-request count they read and admit
// against requestsInflight minus them. Polls do not: a poll's own job is already
// counted on the pod it is pinned to.

import (
	"context"
	"net/http"
	"time"

	"github.com/tidwall/gjson"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/asyncjob"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

const (
	// defaultVideoActiveJobHoldTimeout is how long a job is assumed to keep running
	// when the gateway never sees it end, for example when the client stops polling.
	defaultVideoActiveJobHoldTimeout = 30 * time.Minute
	envVideoActiveJobHoldTimeout     = "AIBRIX_ASYNC_JOB_ACTIVE_HOLD_TIMEOUT"

	// Video job statuses of the OpenAI Videos API, as vLLM-Omni reports them.
	videoJobStatusQueued     = "queued"
	videoJobStatusInProgress = "in_progress"
	videoJobStatusCompleted  = "completed"
	videoJobStatusFailed     = "failed"
)

var videoActiveJobHoldTimeout = utils.LoadEnvDuration(envVideoActiveJobHoldTimeout, defaultVideoActiveJobHoldTimeout)

// videoActiveJobCounts is the types.RoutingContext.ActiveJobCounts of a video
// create. The holds the read finds expired are counted as releases. An error is
// logged and returned, and the routing context then routes on running requests
// alone.
func (s *Server) videoActiveJobCounts(ctx context.Context, routingCtx *types.RoutingContext) func(pods []*v1.Pod) (map[string]int64, error) {
	registry := s.asyncJobRegistry()
	return func(pods []*v1.Pod) (map[string]int64, error) {
		active, expired, err := registry.ActiveJobCounts(ctx, pods)
		if err != nil {
			klog.ErrorS(err, "failed to read active async video jobs, routing on running requests only", "requestID", routingCtx.RequestID)
			return nil, err
		}
		for _, pod := range pods {
			if pod == nil {
				continue
			}
			if n := expired[utils.GeneratePodKey(pod.Namespace, pod.Name)]; n > 0 {
				klog.InfoS("async video job holds expired", "requestID", routingCtx.RequestID,
					"podName", pod.Name, "podNamespace", pod.Namespace, "holds", n)
				emitVideoJobHoldMetric(routingCtx, pod, "release", "expired", float64(n))
			}
		}
		return active, nil
	}
}

// activeJobsOnPod returns the active jobs counted on pod for this request, or 0
// when the request counts none or the read fails.
func activeJobsOnPod(routingCtx *types.RoutingContext, pod *v1.Pod) int64 {
	if routingCtx.ActiveJobCounts == nil {
		return 0
	}
	counts, err := routingCtx.ActiveJobCounts([]*v1.Pod{pod})
	if err != nil {
		return 0
	}
	return counts[utils.GeneratePodKey(pod.Namespace, pod.Name)]
}

// holdVideoJob takes the hold of a job the create just registered. A create that
// is already completed or failed has nothing left to hold. A failed hold is
// logged and the create still succeeds: the job then goes uncounted, as every job
// did before holds.
func (s *Server) holdVideoJob(ctx context.Context, requestID string, routerCtx *types.RoutingContext, pod *v1.Pod, record asyncjob.AsyncJobRecord, body []byte) {
	status := gjson.GetBytes(body, "status").String()
	if status != videoJobStatusQueued && status != videoJobStatusInProgress {
		return
	}
	until := videoJobHoldDeadline(time.Now(), videoActiveJobHoldTimeout, record.ExpiresAt)
	if err := s.asyncJobRegistry().HoldActiveJob(ctx, pod, record.PublicJobID, until); err != nil {
		klog.ErrorS(err, "failed to hold async video job on its pod", "requestID", requestID,
			"publicJobID", record.PublicJobID, "podName", pod.Name)
		return
	}
	klog.InfoS("async video job hold taken", "requestID", requestID, "publicJobID", record.PublicJobID,
		"podName", pod.Name, "podNamespace", pod.Namespace, "status", status, "until", until.UTC())
	emitVideoJobHoldMetric(routerCtx, pod, "hold", status, 1)
}

// videoJobHoldDeadline is when a hold nobody releases stops counting: the
// assumed-done bound, or the record's expiry when that is sooner, since a job
// that has expired can no longer be polled or deleted to release it.
func videoJobHoldDeadline(now time.Time, timeout time.Duration, expiresAt time.Time) time.Time {
	until := now.Add(timeout)
	if !expiresAt.IsZero() && expiresAt.Before(until) {
		return expiresAt
	}
	return until
}

// maybeReleaseVideoJobHoldOnBody releases the hold of a job whose status poll
// reports it ended. Every poll after the end releases again, as a no-op.
func (s *Server) maybeReleaseVideoJobHoldOnBody(ctx context.Context, requestID string, routerCtx *types.RoutingContext, body []byte) {
	status := gjson.GetBytes(body, "status").String()
	if status == videoJobStatusCompleted || status == videoJobStatusFailed {
		s.releaseVideoJobHold(ctx, requestID, routerCtx, status)
	}
}

// maybeReleaseVideoJobHoldOnStatus releases the hold of a pinned job whose
// backend answered that it is gone: a DELETE that succeeded or found nothing, or
// a status poll that found nothing (vLLM-Omni's file TTL sweep removed it).
// Called from HandleResponseHeaders, where the status is known.
func (s *Server) maybeReleaseVideoJobHoldOnStatus(ctx context.Context, routerCtx *types.RoutingContext, statusCode int) {
	if routerCtx == nil || routerCtx.AsyncJobBackendID == "" {
		return
	}
	method := routerCtx.ReqHeaders[methodKey]
	if !videoJobResponseNeedsBuffering(method, routerCtx.ReqPath) {
		return
	}
	switch {
	case method == http.MethodDelete && (statusCode == http.StatusNotFound || statusCode >= 200 && statusCode < 300):
		s.releaseVideoJobHold(ctx, routerCtx.RequestID, routerCtx, "deleted")
	case method == http.MethodGet && statusCode == http.StatusNotFound:
		s.releaseVideoJobHold(ctx, routerCtx.RequestID, routerCtx, "not_found")
	}
}

// releaseVideoJobHold releases the hold of the job routerCtx is pinned to. A
// failed release is logged: the hold then stops counting at its deadline.
func (s *Server) releaseVideoJobHold(ctx context.Context, requestID string, routerCtx *types.RoutingContext, reason string) {
	publicJobID, ok := extractVideoIDFromPath(routerCtx.ReqPath)
	if !ok || !routerCtx.HasRouted() {
		return
	}
	pod := routerCtx.TargetPod()
	released, err := s.asyncJobRegistry().ReleaseActiveJob(ctx, pod, publicJobID)
	if err != nil {
		klog.ErrorS(err, "failed to release async video job hold, it stops counting at its deadline",
			"requestID", requestID, "publicJobID", publicJobID, "podName", pod.Name, "reason", reason)
		return
	}
	if released {
		klog.InfoS("async video job hold released", "requestID", requestID, "publicJobID", publicJobID,
			"podName", pod.Name, "podNamespace", pod.Namespace, "reason", reason)
		emitVideoJobHoldMetric(routerCtx, pod, "release", reason, 1)
	}
}

// emitVideoJobHoldMetric counts n holds taken or released on pod. A release is
// counted once per job across gateway replicas, since only one release or count
// read finds the hold.
func emitVideoJobHoldMetric(routerCtx *types.RoutingContext, pod *v1.Pod, event, reason string, n float64) {
	metrics.EmitMetricToPrometheus(routerCtx, pod, metrics.GatewayAsyncVideoJobHoldTotal,
		&metrics.SimpleMetricValue{Value: n}, map[string]string{"event": event, "reason": reason})
}
