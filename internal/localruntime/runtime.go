// Package localruntime installs trusted local-administrator cell authority for
// embedded development runtimes. Remote clients never use this wrapper.
package localruntime

import (
	"context"

	"github.com/colony-2/jobdb/pkg/jobdb"
)

func Context(ctx context.Context) context.Context {
	ctx = jobdb.WithProjectAdministration(ctx, func(context.Context) error { return nil })
	return jobdb.WithCellAuthority(ctx, jobdb.CellAuthority{Principal: "c2j-local-admin", TenantID: "*", Permissions: map[string]bool{
		"cells.create": true, "cells.get": true, "cells.list": true, "cells.update": true, "cells.retire": true, "jobs.submit": true, "jobs.list": true, "jobs.acquire": true,
	}})
}

type Runtime struct {
	jobdb.ConsumerRuntime
	jobdb.JobSchemaRegistry
	jobdb.JobDeletionRuntime
}

func New(rt jobdb.ConsumerRuntime) Runtime {
	schema, _ := rt.(jobdb.JobSchemaRegistry)
	deletion, _ := rt.(jobdb.JobDeletionRuntime)
	return Runtime{ConsumerRuntime: rt, JobSchemaRegistry: schema, JobDeletionRuntime: deletion}
}

func (r Runtime) CreateCell(ctx context.Context, req jobdb.CreateCellRequest) (jobdb.Cell, error) {
	return r.ConsumerRuntime.CreateCell(Context(ctx), req)
}
func (r Runtime) GetCell(ctx context.Context, req jobdb.CellKey) (jobdb.Cell, error) {
	return r.ConsumerRuntime.GetCell(Context(ctx), req)
}
func (r Runtime) ListCells(ctx context.Context, req jobdb.ListCellsRequest) (jobdb.ListCellsResponse, error) {
	return r.ConsumerRuntime.ListCells(Context(ctx), req)
}
func (r Runtime) UpdateCell(ctx context.Context, req jobdb.UpdateCellRequest) (jobdb.Cell, error) {
	return r.ConsumerRuntime.UpdateCell(Context(ctx), req)
}
func (r Runtime) RetireCell(ctx context.Context, req jobdb.RetireCellRequest) (jobdb.Cell, error) {
	return r.ConsumerRuntime.RetireCell(Context(ctx), req)
}
func (r Runtime) SubmitJob(ctx context.Context, req jobdb.SubmitJobRequest) (jobdb.JobHandle, error) {
	if req.Job.GoalID != "" {
		return jobdb.JobHandle{}, jobdb.ErrPrimaryGoalSelectionUnsupported
	}
	return r.ConsumerRuntime.SubmitJob(Context(ctx), req)
}
func (r Runtime) SubmitRestartJob(ctx context.Context, req jobdb.SubmitRestartJobRequest) (jobdb.JobHandle, error) {
	if req.Job.ShareGoal {
		return jobdb.JobHandle{}, jobdb.ErrJobGoalSemanticsUnsupported
	}
	return r.ConsumerRuntime.SubmitRestartJob(Context(ctx), req)
}
func (r Runtime) ListJobs(ctx context.Context, req jobdb.ListJobsRequest) (jobdb.ListJobsResponse, error) {
	return r.ConsumerRuntime.ListJobs(Context(ctx), req)
}
func (r Runtime) GetJob(ctx context.Context, key jobdb.JobKey) (jobdb.JobInfo, error) {
	if _, scoped := jobdb.CellAuthorityFromContext(ctx); !scoped {
		ctx = jobdb.WithCellAuthority(ctx, jobdb.CellAuthority{Principal: "c2j-local-admin", TenantID: key.TenantId, Permissions: map[string]bool{"jobs.list": true}})
	}
	return r.ConsumerRuntime.GetJob(ctx, key)
}
func (r Runtime) GetJobLease(ctx context.Context, req jobdb.GetJobLeaseRequest) (jobdb.ExecutionLease, error) {
	return r.ConsumerRuntime.GetJobLease(Context(ctx), req)
}
func (r Runtime) PollWork(ctx context.Context, req jobdb.PollWorkRequest) ([]jobdb.ExecutionLease, error) {
	return r.ConsumerRuntime.PollWork(Context(ctx), req)
}

func (r Runtime) ListLeaseEvents(ctx context.Context, req jobdb.ListLeaseEventsRequest) (jobdb.ListLeaseEventsResponse, error) {
	return jobdb.ListLeaseEvents(Context(ctx), r.ConsumerRuntime, req)
}

func (r Runtime) EditJobMetadata(ctx context.Context, job jobdb.JobKey, edit jobdb.JobMetadataEdit) (jobdb.JobMetadataEntry, error) {
	port, ok := r.ConsumerRuntime.(jobdb.JobMetadataRuntime)
	if !ok {
		return jobdb.JobMetadataEntry{}, jobdb.ErrJobMetadataUnsupported
	}
	return port.EditJobMetadata(ctx, job, edit)
}
