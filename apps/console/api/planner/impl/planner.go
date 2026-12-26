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
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openai/openai-go/v3"
	"k8s.io/klog/v2"

	plannerapi "github.com/vllm-project/aibrix/apps/console/api/planner/api"
	plannerclient "github.com/vllm-project/aibrix/apps/console/api/planner/client"
	pu "github.com/vllm-project/aibrix/apps/console/api/planner/utils"
	"github.com/vllm-project/aibrix/apps/console/api/resource_manager/provisioner"
	"github.com/vllm-project/aibrix/apps/console/api/store"
	"github.com/vllm-project/aibrix/apps/console/api/store/models"
	"github.com/vllm-project/aibrix/apps/console/api/utils"

	"github.com/vllm-project/aibrix/apps/console/api/error_injection"
	"github.com/vllm-project/aibrix/apps/console/api/metrics"
)

const (
	defaultWorkerCount      = 10
	defaultPlanningInterval = 60 * time.Second
	defaultListJobsLimit    = 20
	defaultCleanupTimeout   = 30 * time.Second

	// expiryFinalizeGracePeriod bounds how long past the completion window the
	// planner keeps polling MDS before forcing a planner-side expiry. The batch
	// runtime finalizes expiry on its own deadline and aggregates any
	// already-completed requests into the output/error files, so we prefer that
	// terminal batch over a premature planner-side conclusion. The grace period
	// only kicks in as a fallback when the runtime is unresponsive.
	expiryFinalizeGracePeriod = 5 * time.Minute

	metricConsolePlannerDuration  = "console.planner.duration"
	metricConsolePlannerError     = "console.planner.error"
	metricConsolePlannerJobFailed = "console.planner.job.failed"

	listJobsRefreshWorkers = 8
)

// Planner is an asynchronous implementation of plannerapi.Planner.
// Enqueue records the job in memory, returns a placeholder batch in
// "pending" status, and lets workers run Provision, wait for the
// resource to reach Running, then CreateBatch.
type Planner struct {
	bc    plannerclient.BatchClient
	prov  provisioner.Provisioner
	store store.Store

	isRunning atomic.Bool

	backend plannerBackend // per-provisioner decision-making

	// policy makes planning decisions
	policy PlanningPolicy[*queuedJob]

	// Queues for different job states
	pendingQueue pu.PriorityQueue[*queuedJob]
	runningQueue pu.PriorityQueue[*queuedJob]

	// planning worker
	planningLoop *planningLoop

	baseCtx     context.Context
	baseCancel  context.CancelFunc
	lifecycleMu sync.Mutex

	mu   sync.RWMutex          // guards jobs
	jobs map[string]*queuedJob // JobID -> state

	// injector for error injection testing
	injector error_injection.Injector
}

// PlannerConfig holds configuration for creating a Planner.
type PlannerConfig struct {
	BatchClient            plannerclient.BatchClient
	Provisioner            provisioner.Provisioner
	Store                  store.Store
	PolicyType             PlanningPolicyType
	WorkerCount            int                      // concurrent job processing, default 10
	WorkerQueueSize        int                      // pending worker tasks, default 1000
	PlanningInterval       time.Duration            // planning loop interval, default 60s
	MaxConcurrentProvision int                      // max concurrent provisioning jobs, default 1
	Injector               error_injection.Injector // error injection for testing
}

// DefaultPlannerConfig returns a PlannerConfig with default values.
func DefaultPlannerConfig() PlannerConfig {
	return PlannerConfig{
		WorkerCount:            defaultWorkerCount,
		WorkerQueueSize:        pu.DefaultWorkerQueueSize,
		PlanningInterval:       defaultPlanningInterval,
		PolicyType:             PlanningPolicyTypeSimple,
		MaxConcurrentProvision: DefaultPolicyConfig().MaxConcurrentProvisioning,
	}
}

// NewPlanner constructs a Planner with the given configuration.
// A nil Store disables persistence (used by tests).
func NewPlanner(cfg PlannerConfig) *Planner {
	// Apply defaults
	if cfg.WorkerCount < 1 {
		cfg.WorkerCount = DefaultPlannerConfig().WorkerCount
	}
	if cfg.WorkerQueueSize < 1 {
		cfg.WorkerQueueSize = DefaultPlannerConfig().WorkerQueueSize
	}
	if cfg.PlanningInterval <= 0 {
		cfg.PlanningInterval = DefaultPlannerConfig().PlanningInterval
	}
	if cfg.MaxConcurrentProvision < 1 {
		cfg.MaxConcurrentProvision = DefaultPlannerConfig().MaxConcurrentProvision
	}

	if cfg.Provisioner == nil {
		klog.Errorf("[planner] missing provisioner")
		return nil
	}

	policyCfg := PolicyConfig{MaxConcurrentProvisioning: cfg.MaxConcurrentProvision}
	planningPolicy, err := newPlanningPolicy[*queuedJob](cfg.Provisioner.Type(), cfg.PolicyType, policyCfg)
	if err != nil {
		klog.Errorf("[planner] create policy %q failed: %v", cfg.PolicyType, err)
		return nil
	}

	q := &Planner{
		bc:           cfg.BatchClient,
		prov:         cfg.Provisioner,
		store:        cfg.Store,
		backend:      newPlannerBackend(cfg.Provisioner),
		policy:       planningPolicy,
		pendingQueue: pu.NewPriorityQueue[*queuedJob](),
		runningQueue: pu.NewPriorityQueue[*queuedJob](),
		jobs:         make(map[string]*queuedJob),
		isRunning:    atomic.Bool{},
		injector:     cfg.Injector,
	}

	// Planning loop
	q.planningLoop = newPlanningLoop(
		q,
		cfg.PlanningInterval,
		cfg.WorkerCount,
		cfg.WorkerQueueSize,
	)

	klog.Infof(
		"[planner] created planning loop interval=%v worker_pool_size=%d worker_queue_size=%d",
		cfg.PlanningInterval,
		cfg.WorkerCount,
		cfg.WorkerQueueSize,
	)
	return q
}

var _ plannerapi.Planner = (*Planner)(nil)

func (q *Planner) Start(ctx context.Context) error {
	q.lifecycleMu.Lock()
	defer q.lifecycleMu.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if q.isRunning.Load() {
		return nil
	}

	q.isRunning.Store(true)

	ctx, cancel := context.WithCancel(ctx)
	q.baseCtx = ctx
	q.baseCancel = cancel
	q.planningLoop.Start(ctx)
	return nil
}

// Close cancels in-flight work and waits for all workers to exit.
func (q *Planner) Close() error {
	q.lifecycleMu.Lock()
	defer q.lifecycleMu.Unlock()

	if q.baseCancel != nil {
		q.baseCancel()
	}
	if q.planningLoop != nil {
		q.planningLoop.Stop()
	}
	q.isRunning.Store(false)
	return nil
}

// triggerPlanning triggers an immediate planning cycle (non-blocking).
func (q *Planner) triggerPlanning() {
	if q.planningLoop != nil {
		q.planningLoop.Trigger()
	}
}

// releaseAfter reports whether the job can safely forget its provision ID.
// A terminal job that retains the ID still needs a release after restart.
func (q *Planner) releaseAfter(ctx context.Context, jobID, provisionID, reason string) bool {
	if provisionID == "" {
		return true
	}
	if q.prov == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultCleanupTimeout)
	defer cancel()
	if err := q.prov.Release(ctx, provisionID); err != nil {
		klog.Warningf("[planner] release after %s job_id=%q provision_id=%q: %v",
			reason, jobID, provisionID, err)
		return false
	}
	klog.Infof("[planner] release %s job_id=%q provision_id=%q", reason, jobID, provisionID)
	return true
}

// retryRelease runs under the same per-job worker guard as normal cleanup.
func (q *Planner) retryRelease(ctx context.Context, job *queuedJob) {
	// Queued retries drained by Close can wait for the next Recover.
	if ctx.Err() != nil {
		return
	}
	job.mu.RLock()
	jobID, provisionID := job.req.JobID, job.provisionID
	job.mu.RUnlock()
	if provisionID == "" || !q.releaseAfter(ctx, jobID, provisionID, "terminal job") {
		return
	}
	if q.store != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultCleanupTimeout)
		defer cancel()
		if err := q.store.ClearJobProvision(ctx, jobID, provisionID); err != nil {
			klog.Warningf("[planner] clear provision job_id=%q provision_id=%q: %v", jobID, provisionID, err)
			return
		}
	}
	job.mu.Lock()
	job.provisionID = ""
	job.mu.Unlock()
}

func (q *Planner) markFailed(ctx context.Context, job *queuedJob, status plannerapi.JobStatus, err error) {
	job.mu.RLock()
	jobID, provisionID := job.req.JobID, job.provisionID
	job.mu.RUnlock()
	released := q.releaseAfter(ctx, jobID, provisionID, err.Error())

	job.mu.Lock()
	if job.status == plannerapi.JobStatusCancelling {
		status = plannerapi.JobStatusCancelled
	}
	batchID := job.batchID
	job.status = status
	job.errMsg = err.Error()
	if released {
		job.provisionID = ""
	}
	job.batchID = ""
	now := time.Now().UTC()
	switch status {
	case plannerapi.JobStatusResourceFailed:
		job.resourceFailedAt = now
	case plannerapi.JobStatusSubmitFailed:
		job.submitFailedAt = now
	case plannerapi.JobStatusCancelled:
		job.canceledAt = now
	}
	job.mu.Unlock()

	metrics.Emitter.Counter(metricConsolePlannerJobFailed, 1, metrics.T("status", string(status)))

	if provisionID != "" {
		q.persistProvisionChange(ctx, job)
	} else {
		q.persist(ctx, job)
	}

	if batchID != "" {
		klog.Infof("[planner] cancel submitted job_id=%q batch_id=%q", jobID, batchID)
		_, err := q.bc.CancelBatch(ctx, batchID)
		if err != nil {
			klog.Warningf("[planner] CancelBatch failed for job_id=%q: %v", jobID, err)
		}
	}

	klog.Warningf("[planner] job_id=%q status=%s: %v", jobID, status, err)
}

// persistProvisionChange records ownership even during shutdown. Give the
// write its own budget in case the provider used the entire release timeout.
func (q *Planner) persistProvisionChange(ctx context.Context, job *queuedJob) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultCleanupTimeout)
	defer cancel()
	q.persist(ctx, job)
}

// persist writes the in-memory queuedJob snapshot to the store.
func (q *Planner) persist(ctx context.Context, job *queuedJob) {
	if q.store == nil {
		return
	}

	job.mu.RLock()
	jobID := job.req.JobID
	rec := jobToModel(job)
	if job.batch != nil {
		mergeBatchIntoModel(rec, job.batch)
	}
	job.mu.RUnlock()

	if err := q.store.UpsertJob(ctx, rec); err != nil {
		klog.Warningf("[planner] persist job_id=%q: %v", jobID, err)
	}
}

// Recover restores active jobs and outstanding releases for terminal jobs.
// Call once at startup, before the gRPC server begins accepting requests.
// Without a store it just starts the planner.
func (q *Planner) Recover(ctx context.Context) error {
	// CheckPoint: planner.recover (for testing recovery behavior)
	if q.injector != nil {
		if err := q.injector.CheckPoint(ctx, error_injection.POINT_PLANNER_RECOVER); err != nil {
			return err
		}
	}

	if q.store == nil {
		return q.Start(ctx)
	}
	rows, err := q.store.ListNonTerminalJobs(ctx)
	if err != nil {
		return fmt.Errorf("list non-terminal jobs: %w", err)
	}
	pendingRelease, err := q.store.ListJobsPendingRelease(ctx)
	if err != nil {
		return fmt.Errorf("list jobs pending release: %w", err)
	}
	for _, rec := range append(rows, pendingRelease...) {
		job := modelToJob(rec)

		// A completion window starts when MDS accepts the batch, not while the
		// job is waiting in the planner queue. So, when recovering pre-provision
		// states, clear the legacy expiresAt in case it was set.
		modified := false
		if (job.status == plannerapi.JobStatusQueued || job.status == plannerapi.JobStatusPlanned) &&
			!job.expiresAt.IsZero() {
			job.expiresAt = time.Time{}
			modified = true
		}

		// A process can stop after changing the in-memory status to planned
		// but before Provision returns, so a recovered planned job must be
		// scheduled again.
		if job.status == plannerapi.JobStatusPlanned {
			job.status = plannerapi.JobStatusQueued
			modified = true
		}

		if modified {
			if job.batch != nil {
				job.batch.Status = job.status.ToBatchStatus()
				job.batch.ExpiresAt = 0
			}
			q.persist(ctx, job)
		}

		q.jobs[job.req.JobID] = job
		// Re-enqueue the job onto the queue based on the status
		if job.status == plannerapi.JobStatusQueued {
			q.pendingQueue.Push(job, 0)
			job.queue = q.pendingQueue
		} else {
			q.runningQueue.Push(job, 0)
			job.queue = q.runningQueue
		}
	}

	klog.Infof("[planner] recovered %d non-terminal jobs (%d re-enqueued), %d pending releases",
		len(rows), q.pendingQueue.Len(), len(pendingRelease))

	// Start the planner
	if err := q.Start(ctx); err != nil {
		return err
	}

	// Trigger immediate planning if jobs were recovered
	if q.pendingQueue.Len() > 0 {
		q.triggerPlanning()
	}
	return nil
}

// Enqueue records the job, pushes it onto the queue, and returns
// a placeholder batch in "pending" status.
func (q *Planner) Enqueue(ctx context.Context, req *plannerapi.EnqueueRequest) (*plannerapi.Job, error) {
	// Validate the request
	if err := validateEnqueueRequest(req); err != nil {
		return nil, fmt.Errorf("%w: %v", plannerapi.ErrInvalidJob, err)
	}
	// Backend may impose additional pre-flight checks. Default is a no-op.
	if err := q.backend.ValidateRequest(req); err != nil {
		return nil, err
	}
	if err := q.baseCtx.Err(); err != nil {
		return nil, fmt.Errorf("planner closed: %w", err)
	}

	// CheckPoint: planner.enqueue
	if q.injector != nil {
		ctx = error_injection.WithInjectionContext(ctx, req.InjectionConfig)
		if err := q.injector.CheckPoint(ctx, error_injection.POINT_PLANNER_ENQUEUE); err != nil {
			return nil, err
		}
	}

	now := time.Now().UTC()
	q.mu.Lock()
	if _, exists := q.jobs[req.JobID]; exists {
		q.mu.Unlock()
		return nil, fmt.Errorf("%w: duplicate job_id %q", plannerapi.ErrInvalidJob, req.JobID)
	}
	job := &queuedJob{
		req:        req,
		status:     plannerapi.JobStatusQueued,
		queuedAt:   now,
		pqPriority: 0,
		queue:      q.pendingQueue,
	}
	q.jobs[req.JobID] = job
	q.mu.Unlock()

	// Add to pending queue
	q.pendingQueue.Push(job, 0)

	// Persist to store
	q.persist(ctx, job)

	// Trigger immediate planning cycle
	q.triggerPlanning()

	reqJson, err := json.Marshal(req)
	if err != nil {
		reqJson = []byte("null")
	}

	klog.Infof("[planner] enqueue job_id=%q %s", req.JobID, reqJson)
	return &plannerapi.Job{
		JobID: req.JobID,
		Batch: placeholderBatch(req, plannerapi.JobStatusQueued.ToBatchStatus(), now, time.Time{}),
		State: &plannerapi.JobState{
			QueuedAt: now,
		},
	}, nil
}

// GetJob resolves the JobID.
func (q *Planner) GetJob(ctx context.Context, jobID string) (*plannerapi.Job, error) {
	if jobID == "" {
		return nil, fmt.Errorf("%w: empty job_id", plannerapi.ErrInvalidJob)
	}

	q.mu.RLock()
	job, ok := q.jobs[jobID]
	if !ok {
		q.mu.RUnlock()
		return q.getJobFromStore(ctx, jobID)
	}
	q.mu.RUnlock()

	job.mu.RLock()
	status := job.status
	req := job.req
	queuedAt := job.queuedAt
	terminalAt := terminalTime(job)
	batch := job.batch
	batchID := job.batchID
	state := jobStateSnapshot(job)
	job.mu.RUnlock()

	// Job detail polls this method more frequently than the planning loop. Read
	// MDS on every request so request counts and usage reflect current progress;
	// include_deployment remains an optional query flag carried by ctx.
	if batchID != "" {
		if newBatch, err := q.bc.GetBatch(ctx, batchID); err == nil {
			// Do not regress a planner-owned terminal state when MDS is briefly
			// behind (for example, immediately after cancellation or expiry).
			if !status.IsTerminal() || plannerapi.JobStatus(newBatch.Status).IsTerminal() {
				batch = newBatch
			}
		}
	}

	return &plannerapi.Job{
		JobID: jobID,
		Batch: getBatchOrPlaceholder(batch, req, status, queuedAt, terminalAt),
		State: state,
	}, nil
}

// getJobFromStore resolves a job that is no longer in the in-memory map
// (terminal/evicted jobs after a Planner restart) from the durable store.
func (q *Planner) getJobFromStore(ctx context.Context, jobID string) (*plannerapi.Job, error) {
	if q.store == nil {
		return nil, fmt.Errorf("%w: job_id %q", plannerapi.ErrJobNotFound, jobID)
	}
	rec, err := q.store.GetJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, fmt.Errorf("%w: job_id %q", plannerapi.ErrJobNotFound, jobID)
	}
	j := modelToJob(rec)
	if j.batchID != "" {
		klog.Infof("[planner] get_job (store) job_id=%q batch_id=%q", jobID, j.batchID)
		batch, err := q.bc.GetBatch(ctx, j.batchID)
		if err != nil {
			return nil, err
		}
		if j.status.IsTerminal() && !plannerapi.JobStatus(batch.Status).IsTerminal() {
			batch = getBatchOrPlaceholder(j.batch, j.req, j.status, j.queuedAt, terminalTime(j))
		}
		return &plannerapi.Job{JobID: jobID, Batch: batch, State: jobStateSnapshot(j)}, nil
	}
	return &plannerapi.Job{
		JobID: jobID,
		Batch: getBatchOrPlaceholder(j.batch, j.req, j.status, j.queuedAt, terminalTime(j)),
		State: jobStateSnapshot(j),
	}, nil
}

func (q *Planner) refreshStoredJobFromMDS(ctx context.Context, rec *models.Job) *queuedJob {
	j := modelToJob(rec)
	if j.batchID == "" || j.status.IsTerminal() {
		return j
	}
	batch, err := q.bc.GetBatch(ctx, j.batchID)
	if err != nil {
		klog.Warningf("[planner] ListJobs refresh failed job_id=%q batch_id=%q: %v",
			j.req.JobID, j.batchID, err)
		return j
	}

	// A stale list response must not undo a worker's release or overwrite
	// a pending cancellation. Still return the latest MDS data to the caller.
	persistRefresh := j.provisionID == "" && j.status != plannerapi.JobStatusCancelling
	j.status = plannerapi.JobStatus(batch.Status)
	j.batch = batch
	refreshed := jobToModel(j)
	mergeBatchIntoModel(refreshed, batch)
	if q.store != nil && persistRefresh {
		if err := q.store.UpsertJob(ctx, refreshed); err != nil {
			klog.Warningf("[planner] ListJobs refresh persist job_id=%q: %v", j.req.JobID, err)
		}
	}
	return modelToJob(refreshed)
}

// Cancel enqueues a cancel request for async processing.
// It returns immediately with the cancelling job state.
func (q *Planner) Cancel(ctx context.Context, jobID string) (*plannerapi.Job, error) {
	if jobID == "" {
		return nil, fmt.Errorf("%w: empty job_id", plannerapi.ErrInvalidJob)
	}

	// CheckPoint: planner.cancel
	if q.injector != nil {
		if err := q.injector.CheckPoint(ctx, error_injection.POINT_PLANNER_CANCEL); err != nil {
			return nil, err
		}
	}

	q.mu.RLock()
	job, ok := q.jobs[jobID]
	if !ok {
		q.mu.RUnlock()
		// Job not found in memory, must be a terminal job in the store
		return q.getJobFromStore(ctx, jobID)
	}
	q.mu.RUnlock()

	now := time.Now().UTC()
	job.mu.Lock()
	ctx = error_injection.WithInjectionContext(ctx, job.req.InjectionConfig)
	status := job.status
	req := job.req
	queuedAt := job.queuedAt

	// Already terminal — return current view, no double-cancel side effects.
	if status.IsTerminal() {
		terminalAt := terminalTime(job)
		batch := job.batch
		state := jobStateSnapshot(job)
		job.mu.Unlock()
		return &plannerapi.Job{JobID: jobID, Batch: getBatchOrPlaceholder(batch, req, status, queuedAt, terminalAt), State: state}, nil
	}

	job.cancelRequestedAt = now
	job.status = plannerapi.JobStatusCancelling
	batch := job.batch
	state := jobStateSnapshot(job)
	job.mu.Unlock()

	q.persist(ctx, job)
	klog.Infof("[planner] cancelling in-progress job_id=%q prior_status=%s", jobID, status)

	// Return with status cancelled
	status = plannerapi.JobStatusCancelled
	if batch != nil {
		batchCopy := *batch
		batchCopy.Status = openai.BatchStatusCancelled
		batch = &batchCopy
	}
	return &plannerapi.Job{JobID: jobID, Batch: getBatchOrPlaceholder(batch, req, status, queuedAt, now), State: state}, nil
}

// ListJobs lists all jobs from the store with cursor-based pagination.
func (q *Planner) ListJobs(ctx context.Context, req *plannerapi.ListJobsRequest) (*plannerapi.ListJobsResponse, error) {
	if q.store == nil {
		return &plannerapi.ListJobsResponse{Data: nil, HasMore: false}, nil
	}

	limit := defaultListJobsLimit
	if req != nil && req.Limit > 0 {
		limit = req.Limit
	}

	after := ""
	if req != nil {
		after = req.After
	}

	rows, hasMore, err := q.store.ListAllJobs(ctx, after, limit)
	if err != nil {
		return nil, err
	}

	jobs := q.refreshStoredJobsFromMDS(ctx, rows)
	out := make([]*plannerapi.Job, 0, len(rows))
	for i, row := range rows {
		j := jobs[i]
		out = append(out, &plannerapi.Job{
			JobID: row.ID,
			Batch: getBatchOrPlaceholder(j.batch, j.req, j.status, j.queuedAt, terminalTime(j)),
			State: jobStateSnapshot(j),
		})
	}

	return &plannerapi.ListJobsResponse{Data: out, HasMore: hasMore}, nil
}

func (q *Planner) refreshStoredJobsFromMDS(ctx context.Context, rows []*models.Job) []*queuedJob {
	jobs := make([]*queuedJob, len(rows))
	if len(rows) == 0 {
		return jobs
	}
	if len(rows) == 1 {
		jobs[0] = q.refreshStoredJobFromMDS(ctx, rows[0])
		return jobs
	}

	workers := listJobsRefreshWorkers
	if len(rows) < workers {
		workers = len(rows)
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, row := range rows {
		wg.Add(1)
		go func(i int, row *models.Job) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				jobs[i] = modelToJob(row)
				return
			}
			jobs[i] = q.refreshStoredJobFromMDS(ctx, row)
		}(i, row)
	}
	wg.Wait()
	return jobs
}

// placeholderBatch builds the batch view for jobs without an MDS batch.ID.
// terminalAt is the recorded transition time for failed/canceled states;
// a zero value leaves FailedAt/CancelledAt at zero.
func placeholderBatch(req *plannerapi.EnqueueRequest, st openai.BatchStatus, enqueuedAt, terminalAt time.Time) *openai.Batch {
	b := &openai.Batch{
		Object:           "batch",
		Status:           st,
		Endpoint:         string(req.BatchParams.Endpoint),
		InputFileID:      req.BatchParams.InputFileID,
		CompletionWindow: string(req.BatchParams.CompletionWindow),
		Model:            req.Model,
		CreatedAt:        utils.UnixOrZero(enqueuedAt),
	}
	if len(req.BatchParams.Metadata) > 0 {
		b.Metadata = map[string]string(req.BatchParams.Metadata)
	}
	if !terminalAt.IsZero() {
		switch st {
		case openai.BatchStatusFailed:
			b.FailedAt = terminalAt.Unix()
		case openai.BatchStatusExpired:
			b.ExpiredAt = terminalAt.Unix()
		case openai.BatchStatusCancelled:
			b.CancelledAt = terminalAt.Unix()
		}
	}
	return b
}

func getBatchOrPlaceholder(batch *openai.Batch, req *plannerapi.EnqueueRequest, status plannerapi.JobStatus, enqueuedAt, terminalAt time.Time) *openai.Batch {
	if batch == nil {
		batch = placeholderBatch(req, status.ToBatchStatus(), enqueuedAt, terminalAt)
	}
	return batch
}
