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

package impl

import (
	"context"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vllm-project/aibrix/apps/console/api/error_injection"
	"github.com/vllm-project/aibrix/apps/console/api/metrics"
	plannerapi "github.com/vllm-project/aibrix/apps/console/api/planner/api"
	"github.com/vllm-project/aibrix/apps/console/api/planner/utils"
	"k8s.io/klog/v2"
)

// planningLoop runs the planning loop.
type planningLoop struct {
	trigger      chan struct{}
	planInterval time.Duration
	planner      *Planner
	ctx          context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup // tracks goroutine completion
	lifecycleMu  sync.Mutex
	ready        chan struct{} // signaled when goroutine is ready to receive triggers
	isRunning    atomic.Bool
	runningFirst bool
	// workerPool executes queue processing functions submitted by planningLoop
	workerPool *utils.WorkerPool
}

// newPlanningLoop creates a new planning worker.
func newPlanningLoop(
	planner *Planner,
	interval time.Duration,
	workerCount int,
	workerQueueSize int,
) *planningLoop {
	return &planningLoop{
		trigger:      make(chan struct{}, 1),
		planInterval: interval,
		planner:      planner,
		ready:        make(chan struct{}),
		runningFirst: true,
		workerPool:   utils.NewWorkerPoolWithQueueSize(workerCount, workerQueueSize),
	}
}

// Trigger triggers an immediate planning cycle (non-blocking).
func (w *planningLoop) Trigger() {
	select {
	case w.trigger <- struct{}{}:
	default:
		// Already a pending trigger
	}
}

// Start starts the planning worker and waits for the goroutine to be ready.
func (w *planningLoop) Start(ctx context.Context) {
	w.lifecycleMu.Lock()
	defer w.lifecycleMu.Unlock()

	if w.isRunning.Load() {
		return
	}
	w.ready = make(chan struct{})
	w.isRunning.Store(true)
	w.ctx, w.cancel = context.WithCancel(ctx)
	w.wg.Add(1)
	w.workerPool.Start(w.ctx)
	go w.runWithTrigger()
	// Wait for goroutine to be ready to receive triggers
	<-w.ready
}

// Stop stops the planning worker and waits for the goroutine to exit
func (w *planningLoop) Stop() {
	w.lifecycleMu.Lock()
	defer w.lifecycleMu.Unlock()

	if w.cancel != nil {
		w.cancel()
	}
	if w.workerPool != nil {
		w.workerPool.Stop()
	}
	w.wg.Wait() // Wait for goroutine to exit
	w.isRunning.Store(false)
	w.cancel = nil
}

func (w *planningLoop) runWithTrigger() {
	defer w.wg.Done()
	ticker := time.NewTicker(w.planInterval)
	defer ticker.Stop()

	// Signal that we're ready to receive triggers
	close(w.ready)

	for {
		select {
		case <-w.ctx.Done():
			return
		case <-w.trigger:
			w.planOnce()
		case <-ticker.C:
			w.planOnce()
		}
	}
}

func (w *planningLoop) planOnce() {
	cycleStart := time.Now().UTC()

	// 1. Remove terminal jobs
	w.removeTerminalJobs()

	// 2. Run policy
	err := w.planner.policy.Plan(w.ctx, PlanningInput[*queuedJob]{
		PlannerBackend: w.planner.backend,
		RunningQueue:   w.planner.runningQueue,
		PendingQueue:   w.planner.pendingQueue,
	})
	if err != nil {
		metrics.Emitter.Counter(metricConsolePlannerError, 1, metrics.T("method", "plan_once"), metrics.T("reason", "policy_plan_failed"))
		klog.Warningf("planning: policy failed: %v", err)
		return
	}

	// 3. Alternate which queue gets first access to bounded worker capacity so
	// neither active jobs nor pending provisioning can starve under saturation.
	if w.runningFirst {
		w.processRunningQueue()
		w.processPendingQueue()
	} else {
		w.processPendingQueue()
		w.processRunningQueue()
	}
	w.runningFirst = !w.runningFirst

	// 4. Emit queue gauges and cycle latency
	metrics.Emitter.Gauge("console.planner.queue.pending.size", float32(w.planner.pendingQueue.Len()))
	metrics.Emitter.Gauge("console.planner.queue.running.size", float32(w.planner.runningQueue.Len()))
	metrics.Duration(metrics.Emitter, metricConsolePlannerDuration, cycleStart, metrics.T("method", "planning_loop"))
}

func (w *planningLoop) trySubmitJobTask(job *queuedJob, fn func()) bool {
	if job == nil || fn == nil || !job.workInFlight.CompareAndSwap(false, true) {
		return false
	}
	if w.workerPool.TrySubmit(func() {
		defer job.workInFlight.Store(false)
		fn()
	}) {
		return true
	}
	job.workInFlight.Store(false)
	return false
}

func (w *planningLoop) processPendingQueue() {
	p := w.planner

	// Collect pending jobs
	var pendingCancelling []*queuedJob
	var toProvision []*queuedJob
	p.pendingQueue.ForEach(func(job *queuedJob) bool {
		job.mu.RLock()
		status := job.status
		isScheduled := job.scheduledResource != nil
		job.mu.RUnlock()
		switch status {
		case plannerapi.JobStatusCancelling:
			pendingCancelling = append(pendingCancelling, job)
		case plannerapi.JobStatusQueued:
			// Only process if planned and no provisionID yet
			if isScheduled {
				toProvision = append(toProvision, job)
			}
		}
		return true
	})

	for _, job := range pendingCancelling {
		ctx := w.ctx
		if w.planner.injector != nil && job.req.InjectionConfig != nil {
			ctx = error_injection.WithInjectionContext(ctx, job.req.InjectionConfig)
		}
		w.trySubmitJobTask(job, func() {
			handleCleanup(ctx, w.planner, job, plannerapi.JobStatusCancelling, plannerapi.JobStatusCancelled)
		})
	}

	// Execute provisioning
	for _, job := range toProvision {
		w.trySubmitJobTask(job, func() {
			handleProvisioning(p, job)
		})
	}
}

func (w *planningLoop) processRunningQueue() {
	p := w.planner
	accepted := make([]*queuedJob, 0)

	// First, submit ready jobs to MDS
	var toSubmit []*queuedJob
	p.runningQueue.ForEach(func(job *queuedJob) bool {
		job.mu.RLock()
		status := job.status
		readyToSubmit := job.readyToSubmit
		allocatedResource := job.allocatedResource
		job.mu.RUnlock()

		if status == plannerapi.JobStatusResourcePreparing &&
			readyToSubmit &&
			provisionStartReached(
				p.backend.AllocationTimeWindow(allocatedResource),
				time.Now().UTC(),
			) {
			toSubmit = append(toSubmit, job)
		}
		return true
	})

	for _, job := range toSubmit {
		if w.trySubmitJobTask(job, func() {
			submitToMDS(p, job)
		}) {
			accepted = append(accepted, job)
		}
	}

	// Then, dispatch query-only operations to worker pool
	p.runningQueue.ForEach(func(job *queuedJob) bool {
		job.mu.RLock()
		status := job.status
		if status.IsTerminal() {
			pendingRelease := job.provisionID != ""
			job.mu.RUnlock()
			// Retry only Release, never replay submission or cancellation.
			if pendingRelease && w.trySubmitJobTask(job, func() {
				p.retryRelease(w.ctx, job)
			}) {
				accepted = append(accepted, job)
			}
			return true
		}
		deadline := job.expiresAt
		ctx := w.ctx
		if w.planner.injector != nil && job.req.InjectionConfig != nil {
			ctx = error_injection.WithInjectionContext(ctx, job.req.InjectionConfig)
		}
		job.mu.RUnlock()

		now := time.Now().UTC()
		if !deadline.IsZero() && deadline.Before(now) {
			// Past the completion window. The batch runtime finalizes expiry on
			// its own deadline and aggregates any already-completed requests into
			// the output/error files, so prefer that terminal batch over a
			// planner-side conclusion. While the batch is still running and
			// within the grace period, fall through to the normal MDS poll so
			// handleRunning adopts the finalized terminal batch (with partial
			// output/counts). Force a planner-side expiry only as a fallback once
			// the runtime is unresponsive past the grace period.
			if !isBatchRunning(status) || now.After(deadline.Add(expiryFinalizeGracePeriod)) {
				if w.trySubmitJobTask(job, func() {
					handleCleanup(ctx, w.planner, job, status, plannerapi.JobStatusExpired)
				}) {
					accepted = append(accepted, job)
				}
				return true
			}
			// else: fall through to poll MDS for the runtime's finalized state.
		}

		switch status {
		case plannerapi.JobStatusCancelling:
			if w.trySubmitJobTask(job, func() {
				handleCleanup(ctx, w.planner, job, status, plannerapi.JobStatusCancelled)
			}) {
				accepted = append(accepted, job)
			}
		case plannerapi.JobStatusResourcePreparing:
			job.mu.RLock()
			hasAllocation := job.allocatedResource != nil
			job.mu.RUnlock()
			if !hasAllocation {
				// Query until RM reports the allocation ready. Once ready, wait
				// locally for the provision start time without polling RM again.
				if w.trySubmitJobTask(job, func() {
					handleResourcePreparing(w.planner, job)
				}) {
					accepted = append(accepted, job)
				}
			}
		default:
			if isBatchRunning(status) {
				// Query batch status only, update job state
				if w.trySubmitJobTask(job, func() {
					handleRunning(w.planner, job)
				}) {
					accepted = append(accepted, job)
				}
			}
			// skip others
		}
		return true
	})

	// Move accepted work to the back of the FIFO so a saturated bounded queue
	// cannot select the same prefix on every planning cycle.
	for _, job := range accepted {
		p.runningQueue.Remove(job.Key())
		p.runningQueue.Push(job, 0)
	}
}

// removeTerminalJobs evicts finished jobs once their provisions are released.
func (w *planningLoop) removeTerminalJobs() {
	w.planner.mu.Lock()
	jobsClone := maps.Clone(w.planner.jobs)
	w.planner.mu.Unlock()

	keysToRemove := make(map[utils.PriorityQueue[*queuedJob]][]string)
	toDelete := make([]string, 0)
	for jobID, job := range jobsClone {
		job.mu.Lock()
		status := job.status
		queue := job.queue
		if status.IsTerminal() && job.provisionID == "" {
			job.queue = nil
			toDelete = append(toDelete, jobID)
			if queue != nil {
				keysToRemove[queue] = append(keysToRemove[queue], jobID)
			}
		}
		job.mu.Unlock()
	}

	w.planner.mu.Lock()
	for _, jobID := range toDelete {
		delete(w.planner.jobs, jobID)
	}
	w.planner.mu.Unlock()

	for queue, keys := range keysToRemove {
		queue.Remove(keys...)
	}
}
