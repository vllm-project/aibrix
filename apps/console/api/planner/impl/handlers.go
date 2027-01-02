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
	"errors"
	"fmt"
	"time"

	"k8s.io/klog/v2"

	"github.com/openai/openai-go/v3"
	"github.com/vllm-project/aibrix/apps/console/api/error_injection"
	"github.com/vllm-project/aibrix/apps/console/api/metrics"
	plannerapi "github.com/vllm-project/aibrix/apps/console/api/planner/api"
	plannerclient "github.com/vllm-project/aibrix/apps/console/api/planner/client"
	rmtypes "github.com/vllm-project/aibrix/apps/console/api/resource_manager/types"
	"github.com/vllm-project/aibrix/apps/console/api/utils"
)

func isBatchRunning(s plannerapi.JobStatus) bool {
	switch s {
	case plannerapi.JobStatusSubmitting, plannerapi.JobStatusScheduling, plannerapi.JobStatusValidating, plannerapi.JobStatusInProgress, plannerapi.JobStatusFinalizing:
		return true
	}
	return false
}

func updateStatusUnsafe(job *queuedJob, newStatus plannerapi.JobStatus) {
	if job.status == newStatus {
		return
	}

	job.status = newStatus
	now := time.Now().UTC()
	switch newStatus {
	case plannerapi.JobStatusQueued:
		job.queuedAt = now
	case plannerapi.JobStatusPlanned:
		job.plannedAt = now
	case plannerapi.JobStatusResourcePreparing:
		job.resourcePreparingAt = now
	case plannerapi.JobStatusSubmitting:
		job.submittingAt = now
	case plannerapi.JobStatusResourceFailed:
		job.resourceFailedAt = now
	case plannerapi.JobStatusSubmitFailed:
		job.submitFailedAt = now
	case plannerapi.JobStatusCancelled:
		job.canceledAt = now
	case plannerapi.JobStatusExpired:
		job.expiredAt = now
	case plannerapi.JobStatusCompleted:
		job.completedAt = now
	}
}

func handleCleanup(ctx context.Context, p *Planner, job *queuedJob, sourceStatus, targetStatus plannerapi.JobStatus) {
	job.mu.RLock()
	if job.status.IsTerminal() || job.status != sourceStatus {
		job.mu.RUnlock()
		return
	}

	jobID := job.req.JobID
	batchID := job.batchID
	provisionID := job.provisionID
	job.mu.RUnlock()

	released := p.releaseAfter(ctx, jobID, provisionID, string(targetStatus))

	var batch *openai.Batch
	resolvedStatus := targetStatus
	switch {
	case batchID == "":
		// No MDS batch association yet (e.g. expiry/cancel before submission).
	case targetStatus == plannerapi.JobStatusExpired || targetStatus == plannerapi.JobStatusCompleted:
		// Natural terminal states are finalized by the runtime, which aggregates
		// any already-completed requests into the output/error files. Read the
		// finalized batch so a planner-side conclusion still records MDS output,
		// counts, and timestamps instead of a stale in-progress snapshot.
		var err error
		if batch, err = p.bc.GetBatch(ctx, batchID); err != nil {
			klog.Warningf("[planner] GetBatch on cleanup failed job_id=%q batch_id=%q: %v", jobID, batchID, err)
		}
	default:
		// Cancellation is planner-initiated: tell MDS to cancel and adopt the
		// returned batch.
		klog.Infof("[planner] cancel submitted job_id=%q batch_id=%q", jobID, batchID)
		var err error
		if batch, err = p.bc.CancelBatch(ctx, batchID); err != nil {
			klog.Warningf("[planner] CancelBatch failed for job_id=%q: %v", jobID, err)
			if batch, err = p.bc.GetBatch(ctx, batchID); err != nil {
				klog.Warningf("[planner] GetBatch after cancel failure failed job_id=%q batch_id=%q: %v", jobID, batchID, err)
				// A shutdown can interrupt MDS cancellation after Release.
				// Checkpoint the release but keep the cancellation retryable.
				if ctx.Err() != nil && sourceStatus == plannerapi.JobStatusCancelling {
					resolvedStatus = sourceStatus
				}
			}
		}
	}

	job.mu.Lock()
	if !job.status.IsTerminal() {
		if released {
			job.provisionID = ""
		}
		if batchID != "" {
			// The MDS batch remains the source of truth for terminal output,
			// counts, and timestamps. Keep the association so GetJob/ListJobs
			// can still hydrate from MDS after the in-memory job is evicted.
			if batch != nil {
				job.batch = batch
				if targetStatus == plannerapi.JobStatusCancelled {
					resolvedStatus = plannerapi.JobStatus(batch.Status)
				}
			}
		} else {
			job.batchID = ""
			job.batch = batch
		}
		updateStatusUnsafe(job, resolvedStatus)
	}
	job.mu.Unlock()
	p.persistProvisionChange(ctx, job)
}

func handleProvisioning(p *Planner, job *queuedJob) {
	job.mu.Lock()
	jobID := job.req.JobID
	klog.Infof("[planner] executeProvisioning job_id=%q", jobID)
	status := job.status
	// Only process jobs that are Queued or Planned
	if status != plannerapi.JobStatusQueued && status != plannerapi.JobStatusPlanned {
		job.mu.Unlock()
		return
	}
	spec := job.scheduledResource
	if spec == nil {
		job.mu.Unlock()
		klog.Warningf("[planner] job_id=%q has no scheduled resource", jobID)
		return
	}

	// Set status to Provisioning if not already
	if job.status != plannerapi.JobStatusPlanned {
		job.status = plannerapi.JobStatusPlanned
		job.plannedAt = time.Now().UTC()
	}
	ctx := p.baseCtx
	if p.injector != nil && job.req.InjectionConfig != nil {
		ctx = error_injection.WithInjectionContext(ctx, job.req.InjectionConfig)
	}
	job.mu.Unlock()

	provReq := &rmtypes.ResourceProvision{
		Spec:           *spec,
		IdempotencyKey: jobID,
	}

	provStart := time.Now().UTC()
	provResult, err := p.prov.Provision(ctx, provReq)
	if err != nil {
		klog.Warningf("[planner] Provision failed for job_id=%q: %v", jobID, err)
		metrics.Emitter.Counter(metricConsolePlannerError, 1, metrics.T("method", "handle_provisioning"), metrics.T("reason", "provision_failed"))
		p.markFailed(ctx, job, plannerapi.JobStatusResourceFailed, errors.Join(plannerapi.ErrInsufficientResources, err))
		return
	}
	metrics.Duration(metrics.Emitter, metricConsolePlannerDuration, provStart, metrics.T("method", "provision_create"))

	if logger, ok := p.backend.(provisionResponseLogger); ok {
		logger.LogProvisionResponse(jobID, provResult, *spec)
	}

	// Add before changing the state so admission accounting always observes the
	// job in at least one queue during migration.
	p.runningQueue.Push(job, 0)
	job.mu.Lock()
	if job.provisionID != "" || job.status.IsTerminal() {
		job.mu.Unlock()
		p.runningQueue.Remove(jobID)
		p.releaseAfter(ctx, jobID, provResult.ProvisionID, "unused provision")
		return
	}

	job.provisionID = provResult.ProvisionID
	job.resourcePreparingAt = time.Now().UTC()
	cancelling := job.status == plannerapi.JobStatusCancelling
	if !cancelling {
		job.status = plannerapi.JobStatusResourcePreparing
	}
	job.queue = p.runningQueue
	job.mu.Unlock()
	p.pendingQueue.Remove(jobID)
	// Record ownership even when cancellation raced with Provision.
	p.persistProvisionChange(ctx, job)
	if cancelling {
		handleCleanup(ctx, p, job, plannerapi.JobStatusCancelling, plannerapi.JobStatusCancelled)
	}
}

// handleResourcePreparing queries provision status and records the ready
// allocation. The planning loop still waits for the provision start time before
// submitting the batch to MDS.
func handleResourcePreparing(p *Planner, job *queuedJob) {
	job.mu.RLock()
	jobID := job.req.JobID
	status := job.status
	provisionID := job.provisionID
	if status != plannerapi.JobStatusResourcePreparing {
		job.mu.RUnlock()
		return
	}
	ctx := p.baseCtx
	if p.injector != nil && job.req.InjectionConfig != nil {
		ctx = error_injection.WithInjectionContext(ctx, job.req.InjectionConfig)
	}
	if provisionID == "" {
		job.mu.RUnlock()
		p.markFailed(ctx, job, plannerapi.JobStatusResourceFailed, fmt.Errorf("job %q has no provision ID", jobID))
		return
	}
	job.mu.RUnlock()

	// Query provision status
	provStart := time.Now().UTC()
	filter := &rmtypes.ListOptions{ProvisionIDs: &[]string{provisionID}}
	results, err := p.prov.List(ctx, filter)
	if err != nil {
		klog.Warningf("[planner] list provision failed job_id=%q provision_id=%q: %v", jobID, provisionID, err)
		return
	}
	metrics.Duration(metrics.Emitter, metricConsolePlannerDuration, provStart, metrics.T("method", "provision_list"))

	if len(results) == 0 {
		p.markFailed(ctx, job, plannerapi.JobStatusResourceFailed, fmt.Errorf("provision %q not found", provisionID))
		return
	}

	provResult := results[0]
	switch provResult.Status {
	case rmtypes.ProvisionStatusRunning:
		// Provision is allocated. The planning loop applies the start-time gate
		// before submitting to MDS.
		job.mu.Lock()
		job.allocatedResource = provResult
		if timeWindow := p.backend.AllocationTimeWindow(provResult); timeWindow != nil &&
			timeWindow.EndTime != nil && !timeWindow.EndTime.IsZero() {
			job.expiresAt = timeWindow.EndTime.UTC()
		}
		if !job.status.IsTerminal() && job.status == plannerapi.JobStatusResourcePreparing {
			job.readyToSubmit = true
			if !job.resourcePreparingAt.IsZero() {
				metrics.Duration(metrics.Emitter, metricConsolePlannerDuration, job.resourcePreparingAt, metrics.T("method", "provision"), metrics.T("status", string(provResult.Status)))
			}
			klog.Infof("[planner] job_id=%q provision ready, marked readyToSubmit", jobID)
		}
		job.mu.Unlock()

	case rmtypes.ProvisionStatusFailed, rmtypes.ProvisionStatusReleasing, rmtypes.ProvisionStatusReleased, rmtypes.ProvisionStatusReleaseFailed:
		if !job.resourcePreparingAt.IsZero() {
			metrics.Duration(metrics.Emitter, metricConsolePlannerDuration, job.resourcePreparingAt, metrics.T("method", "provision"), metrics.T("status", string(provResult.Status)))
		}
		metrics.Emitter.Counter(metricConsolePlannerError, 1, metrics.T("method", "handle_provisioning"), metrics.T("reason", string(provResult.Status)))
		p.markFailed(ctx, job, plannerapi.JobStatusResourceFailed, fmt.Errorf("provision failed: %s", provResult.ErrorMessage))

	default:
		// Still pending, wait for next iteration
	}
}

func provisionStartReached(timeWindow *rmtypes.TimeWindow, now time.Time) bool {
	if timeWindow == nil || timeWindow.StartTime.IsZero() {
		return true
	}
	return !now.UTC().Before(timeWindow.StartTime.UTC())
}

func batchParamsForProvisionDeadline(
	params openai.BatchNewParams,
	timeWindow *rmtypes.TimeWindow,
	now time.Time,
) (openai.BatchNewParams, error) {
	if timeWindow == nil || timeWindow.EndTime == nil || timeWindow.EndTime.IsZero() {
		return params, nil
	}

	remaining := timeWindow.EndTime.Sub(now.UTC()).Truncate(time.Minute)
	if remaining < time.Minute {
		return params, fmt.Errorf(
			"provision resource deadline %s has less than 1min remaining",
			timeWindow.EndTime.UTC().Format(time.RFC3339),
		)
	}
	// MDS receives the remaining resource lifetime rounded down to a whole minute.
	completionWindow, err := utils.FormatCompletionWindow(
		remaining,
	)
	if err != nil {
		return params, err
	}
	params.CompletionWindow = openai.BatchNewParamsCompletionWindow(
		completionWindow,
	)
	return params, nil
}

// submitToMDS submits batch to MDS
func submitToMDS(p *Planner, job *queuedJob) {
	job.mu.RLock()
	jobID := job.req.JobID
	status := job.status
	spec := job.scheduledResource
	alloc := job.allocatedResource
	req := job.req
	readyToSubmit := job.readyToSubmit
	if status != plannerapi.JobStatusResourcePreparing {
		job.mu.RUnlock()
		return
	}
	if !readyToSubmit {
		job.mu.RUnlock()
		return // Not ready yet, will be checked in next iteration
	}
	ctx := p.baseCtx
	if p.injector != nil && job.req.InjectionConfig != nil {
		ctx = error_injection.WithInjectionContext(ctx, job.req.InjectionConfig)
	}

	if spec == nil {
		job.mu.RUnlock()
		p.markFailed(ctx, job, plannerapi.JobStatusResourceFailed, fmt.Errorf("job %q has no scheduled resource", jobID))
		return
	}
	if alloc == nil {
		job.mu.RUnlock()
		p.markFailed(ctx, job, plannerapi.JobStatusResourceFailed, fmt.Errorf("job %q has no allocated resource", jobID))
		return
	}
	timeWindow := p.backend.AllocationTimeWindow(alloc)
	if !provisionStartReached(timeWindow, time.Now().UTC()) {
		job.mu.RUnlock()
		return
	}
	job.mu.RUnlock()

	runtime, err := p.backend.BuildRuntime(req, alloc)
	if err != nil {
		klog.Warningf("[planner] BuildRuntime failed job_id=%q: %v", jobID, err)
		p.markFailed(ctx, job, plannerapi.JobStatusResourceFailed, err)
		return
	}

	aibrix := plannerclient.AIBrixExtraBody{
		JobID:              jobID,
		Runtime:            runtime,
		ResourceAllocation: p.backend.BuildResourceAllocation(*spec, alloc),
		ModelTemplate:      req.ModelTemplate,
		Model:              req.Model,
		Client:             req.Client,
	}

	if batchParamsJson, err := json.Marshal(req.BatchParams); err == nil {
		klog.Infof("[planner] BatchParams: %s", batchParamsJson)
	}

	var aibrixBodyJson []byte
	if aibrixBodyJson, err = json.Marshal(aibrix); err == nil {
		klog.Infof("[planner] AIBrixExtraBody: %s", aibrixBodyJson)
	}

	// CheckPoint: planner.submit_batch
	if p.injector != nil {
		if err := p.injector.CheckPoint(ctx, error_injection.POINT_PLANNER_SUBMIT_BATCH); err != nil {
			p.markFailed(ctx, job, plannerapi.JobStatusSubmitFailed, err)
			return
		}
	}

	batchParams, err := batchParamsForProvisionDeadline(
		req.BatchParams,
		timeWindow,
		time.Now().UTC(),
	)
	if err != nil {
		p.markFailed(ctx, job, plannerapi.JobStatusSubmitFailed, err)
		return
	}
	if batchParamsJson, err := json.Marshal(batchParams); err == nil {
		klog.Infof("[planner] effective BatchParams: %s", batchParamsJson)
	}

	submitStart := time.Now().UTC()
	batch, err := p.bc.CreateBatch(ctx, batchParams, aibrix)
	if err != nil {
		klog.Warningf("[planner] CreateBatch failed job_id=%q: %v", jobID, err)
		metrics.Emitter.Counter(metricConsolePlannerError, 1, metrics.T("method", "submit_to_mds"), metrics.T("reason", "create_batch_failed"))
		p.markFailed(ctx, job, plannerapi.JobStatusSubmitFailed, err)
		return
	}

	metrics.Duration(metrics.Emitter, metricConsolePlannerDuration, submitStart, metrics.T("method", "create_batch"))
	klog.Infof("[planner] CreateBatch called job_id=%q batch_id=%q", jobID, batch.ID)

	job.mu.Lock()
	if job.status.IsTerminal() {
		job.mu.Unlock()
		return
	}

	job.batchID = batch.ID
	job.batch = batch
	if batch.ExpiresAt > 0 {
		job.expiresAt = time.Unix(batch.ExpiresAt, 0).UTC()
	}
	job.submittingAt = time.Now().UTC()
	job.readyToSubmit = false // Clear flag after submission
	job.extraBody = aibrixBodyJson
	if job.status == plannerapi.JobStatusCancelling {
		job.mu.Unlock()
		handleCleanup(ctx, p, job, plannerapi.JobStatusCancelling, plannerapi.JobStatusCancelled)
		return
	}

	job.status = plannerapi.JobStatusSubmitting
	job.mu.Unlock()

	p.persist(ctx, job)
}

func handleRunning(p *Planner, job *queuedJob) {
	job.mu.RLock()
	jobID := job.req.JobID
	status := job.status
	batchID := job.batchID
	if !isBatchRunning(status) {
		job.mu.RUnlock()
		return
	}
	ctx := p.baseCtx
	if p.injector != nil && job.req.InjectionConfig != nil {
		ctx = error_injection.WithInjectionContext(ctx, job.req.InjectionConfig)
	}

	if batchID == "" {
		job.mu.RUnlock()
		p.markFailed(ctx, job, plannerapi.JobStatusSubmitFailed, fmt.Errorf("job %q has no batch ID", jobID))
		return
	}
	job.mu.RUnlock()

	batch, err := p.bc.GetBatch(ctx, batchID)
	if err != nil {
		klog.Warningf("[planner] GetBatch failed job_id=%q batch_id=%q: %v", jobID, batchID, err)
		// Don't mark failed, let it be polled again in next iteration
		return
	}

	newStatus := plannerapi.JobStatus(batch.Status)

	job.mu.Lock()
	currentStatus := job.status
	if currentStatus.IsTerminal() || currentStatus == plannerapi.JobStatusCancelling {
		job.mu.Unlock()
		return
	}
	if newStatus.IsTerminal() {
		job.batch = batch
		job.mu.Unlock()
		handleCleanup(ctx, p, job, currentStatus, newStatus)
		return
	}
	updateStatusUnsafe(job, newStatus)
	job.batch = batch // Update in-memory batch with latest from MDS
	rec := jobToModel(job)
	job.mu.Unlock()

	mergeBatchIntoModel(rec, batch)
	if p.store != nil {
		if err := p.store.UpsertJob(ctx, rec); err != nil {
			klog.Warningf("[planner] sync persist job_id=%q: %v", jobID, err)
		}
	}

}
