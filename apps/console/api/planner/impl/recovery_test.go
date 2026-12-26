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
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"

	plannerapi "github.com/vllm-project/aibrix/apps/console/api/planner/api"
	"github.com/vllm-project/aibrix/apps/console/api/store"
	"github.com/vllm-project/aibrix/apps/console/api/store/models"
)

// Only queued jobs trigger planning on startup. Drive other cycles explicitly
// so the restart boundary cannot race with a timer.
func recoverPlanner(t *testing.T, cfg PlannerConfig) *Planner {
	t.Helper()
	cfg.PolicyType = PlanningPolicyTypeSimple
	cfg.PlanningInterval = time.Hour
	cfg.WorkerCount = 1
	p := NewPlanner(cfg)
	if err := p.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func runCycle(p *Planner) {
	p.planningLoop.planOnce()
	p.planningLoop.workerPool.Wait()
}

func storedJob(t *testing.T, st store.Store, id string) *models.Job {
	t.Helper()
	row, err := st.GetJob(context.Background(), id)
	if err != nil || row == nil {
		t.Fatalf("GetJob(%q) = %v, %v", id, row, err)
	}
	return row
}

func TestListJobsRestartReleasesProvision(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore(nil)
	t.Cleanup(func() { _ = st.Close() })
	rec := &models.Job{ID: "job", BatchID: "batch", Status: "in_progress", ProvisionID: "prov"}
	if err := st.UpsertJob(ctx, rec); err != nil {
		t.Fatal(err)
	}
	prov := &fakeProvisioner{}
	bc := &fakeBatchClient{GetFn: func(context.Context, string) (*openai.Batch, error) {
		return &openai.Batch{ID: "batch", Status: openai.BatchStatusCompleted, OutputFileID: testOutputFileID}, nil
	}}
	cfg := PlannerConfig{Store: st, Provisioner: prov, BatchClient: bc}
	p := recoverPlanner(t, cfg)
	resp, err := p.ListJobs(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 1 || resp.Data[0].Batch.Status != openai.BatchStatusCompleted || resp.Data[0].Batch.OutputFileID != testOutputFileID {
		t.Fatalf("ListJobs did not return the final MDS batch: %+v", resp.Data)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if _, released, _ := prov.snapshot(); len(released) != 0 {
		t.Fatalf("ListJobs released %v", released)
	}
	row := storedJob(t, st, rec.ID)
	if row.Status != "in_progress" || row.ProvisionID != "prov" {
		t.Errorf("before restart: status=%q provision=%q, want in_progress with prov", row.Status, row.ProvisionID)
	}
	restarted := recoverPlanner(t, cfg)
	runCycle(restarted)
	_, released, _ := prov.snapshot()
	if !slices.Equal(released, []string{"prov"}) {
		t.Fatalf("releases after restart = %v, want [prov]", released)
	}
	row = storedJob(t, st, rec.ID)
	if row.Status != "completed" || row.ProvisionID != "" || row.BatchID != "batch" || row.OutputDataset != testOutputFileID {
		t.Fatalf("unexpected persisted state after cleanup: %+v", row)
	}
}

func TestRecoverRetriesTerminalReleaseOnly(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore(nil)
	t.Cleanup(func() { _ = st.Close() })
	// Older consoles could persist a completed job before releasing its pod.
	for _, rec := range []*models.Job{
		{ID: "done", Status: "completed", BatchID: "batch", ProvisionID: "prov", OutputDataset: testOutputFileID, Name: "retained"},
		{ID: "released", Status: "cancelled"},
		{ID: "deleted", Status: "failed", ProvisionID: "other", Deleted: true},
	} {
		if err := st.UpsertJob(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	bc := &fakeBatchClient{GetFn: func(context.Context, string) (*openai.Batch, error) {
		t.Error("terminal cleanup polled MDS")
		return nil, errors.New("unexpected poll")
	}}
	attempts := 0
	prov := &fakeProvisioner{ReleaseFn: func(ctx context.Context, id string) error {
		attempts++
		if attempts == 1 {
			return errors.New("temporary provider failure")
		}
		return nil
	}}
	cfg := PlannerConfig{Store: st, Provisioner: prov, BatchClient: bc}
	p := recoverPlanner(t, cfg)
	runCycle(p)
	runCycle(p)
	runCycle(p)
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	runCycle(recoverPlanner(t, cfg))
	if created, released, _ := prov.snapshot(); len(created) != 0 || !slices.Equal(released, []string{"prov", "prov"}) {
		t.Fatalf("provisions = %v, releases = %v, want no provisions and two release attempts", created, released)
	}
	if created, cancelled := bc.snapshot(); len(created)+len(cancelled) != 0 {
		t.Fatalf("unexpected batch creates %v cancels %v", created, cancelled)
	}
	row := storedJob(t, st, "done")
	if row.Status != "completed" || row.ProvisionID != "" || row.Name != "retained" || row.OutputDataset != testOutputFileID {
		t.Fatalf("cleanup changed terminal data or left a pending release: %+v", row)
	}
}

func TestReleaseFailureSurvivesRestart(t *testing.T) {
	for _, target := range []plannerapi.JobStatus{plannerapi.JobStatusSubmitFailed, plannerapi.JobStatusCancelled} {
		t.Run(string(target), func(t *testing.T) {
			ctx := context.Background()
			st := store.NewMemoryStore(nil)
			t.Cleanup(func() { _ = st.Close() })
			job := &queuedJob{req: validReq("job"), status: plannerapi.JobStatusResourcePreparing, provisionID: "prov"}
			if target == plannerapi.JobStatusCancelled {
				job.status = plannerapi.JobStatusCancelling
			}
			workerCtx, stop := context.WithCancel(ctx)
			defer stop()
			prov := &fakeProvisioner{ReleaseFn: func(ctx context.Context, id string) error {
				stop() // Shutdown while Release is in flight.
				if _, ok := ctx.Deadline(); !ok {
					t.Error("release has no deadline")
				}
				if err := ctx.Err(); err != nil {
					t.Errorf("release context: %v", err)
				}
				row, err := st.GetJob(context.Background(), "job")
				if err != nil || row == nil || row.ProvisionID != id {
					t.Errorf("provision %q not tracked during Release: %v", id, err)
				}
				return errors.New("release failed")
			}}
			p := &Planner{store: st, prov: prov}
			p.persist(ctx, job)
			if target == plannerapi.JobStatusSubmitFailed {
				p.markFailed(workerCtx, job, target, errors.New("create failed"))
			} else {
				handleCleanup(workerCtx, p, job, job.status, target)
			}
			row := storedJob(t, st, "job")
			if row.ProvisionID != "prov" || row.Status != string(target) {
				t.Errorf("after failed release: status=%q provision=%q, want %s with prov", row.Status, row.ProvisionID, target)
			}
			prov.ReleaseFn = nil
			runCycle(recoverPlanner(t, PlannerConfig{Store: st, Provisioner: prov, BatchClient: &fakeBatchClient{}}))
			if _, released, _ := prov.snapshot(); !slices.Equal(released, []string{"prov", "prov"}) {
				t.Fatalf("release attempts = %v, want retry after restart", released)
			}
			row = storedJob(t, st, "job")
			if row.ProvisionID != "" || row.Status != string(target) {
				t.Fatalf("after retry: status=%q provision=%q", row.Status, row.ProvisionID)
			}
		})
	}
}

func TestPlannerReleaseInterruptedBatchCancellation(t *testing.T) {
	ctx := context.Background()
	worker, shutdown := context.WithCancel(ctx)
	defer shutdown()
	st := store.NewMemoryStore(nil)
	t.Cleanup(func() { _ = st.Close() })
	prov := &fakeProvisioner{ReleaseFn: func(context.Context, string) error {
		shutdown()
		return nil
	}}
	bc := &fakeBatchClient{
		CancelFn: func(ctx context.Context, id string) (*openai.Batch, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return &openai.Batch{ID: id, Status: openai.BatchStatusCancelled}, nil
		},
		GetFn: func(ctx context.Context, id string) (*openai.Batch, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return &openai.Batch{ID: id, Status: openai.BatchStatusInProgress}, nil
		},
	}
	p := &Planner{store: st, prov: prov, bc: bc}
	job := &queuedJob{req: validReq("job"), status: plannerapi.JobStatusCancelling, batchID: "batch", provisionID: "prov"}
	p.persist(ctx, job)
	handleCleanup(worker, p, job, job.status, plannerapi.JobStatusCancelled)
	// Reading the still-running batch must not overwrite the pending cancel.
	if _, err := p.ListJobs(ctx, nil); err != nil {
		t.Fatal(err)
	}
	row := storedJob(t, st, "job")
	if row.Status != "cancelling" || row.ProvisionID != "" {
		t.Fatalf("after shutdown: status=%q provision=%q", row.Status, row.ProvisionID)
	}
	runCycle(recoverPlanner(t, PlannerConfig{Store: st, Provisioner: prov, BatchClient: bc}))
	_, releases, _ := prov.snapshot()
	_, cancels := bc.snapshot()
	if !slices.Equal(releases, []string{"prov"}) || !slices.Equal(cancels, []string{"batch", "batch"}) {
		t.Fatalf("releases=%v cancellations=%v, want only the batch cancellation retried", releases, cancels)
	}
	row = storedJob(t, st, "job")
	if row.Status != "cancelled" || row.ProvisionID != "" || row.BatchID != "batch" {
		t.Fatalf("unexpected cancellation after restart: %+v", row)
	}
}
