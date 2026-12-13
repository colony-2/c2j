package executionruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/colony-2/c2j/internal/dispatchtest"
	"github.com/colony-2/c2j/internal/jsonexact"
	"github.com/colony-2/c2j/pkg/executioncatalog"
	"github.com/colony-2/c2j/pkg/hookpolicy"
	"github.com/colony-2/c2j/pkg/jobdbschema"
	"github.com/colony-2/c2j/pkg/jobinputs"
	"github.com/colony-2/c2j/pkg/jobinspect"
	"github.com/colony-2/c2j/pkg/jobref"
	"github.com/colony-2/c2j/pkg/jobrestart"
	"github.com/colony-2/c2j/pkg/permissions"
	"github.com/colony-2/c2j/pkg/secrets"
	"github.com/colony-2/c2j/pkg/selfinfo"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
)

func labelPolicyAllows(policy permissions.State) bool {
	return policy.Version == permissions.Version && policy.Grant == nil && policy.Limit == nil && policy.ChildGrant == nil && len(policy.Overrides) == 0 && !policy.HasHookLineage() && (policy.Inputs == nil || !policy.Inputs.Foreign)
}

func (r *Runtime) restrictedAccess(parent context.Context, tc jobworkflow.TaskContext, original *lease, grant permissions.JobDB, fresh permissions.ResolveFunc, policies ...permissions.State) (*permissions.Access, context.Context, context.CancelFunc, error) {
	// Keep the live TaskContext: JobDB attaches its authoritative execution
	// bounds when creating a child. Embedded execution uses in-process guards.
	ctx, cancel := context.WithCancel(parent)
	ctx = dispatchtest.WithIdentity(ctx, dispatchtest.Attempt{JobID: tc.JobKey.JobId, InvocationID: tc.InvocationID, Attempt: tc.AttemptNumber, ResultOrdinal: tc.Step})
	var access *permissions.Access
	var delegationMu sync.Mutex
	var child jobdb.ExecutionLease
	var issuedDelegation atomic.Pointer[jobdb.DelegationInfo]
	resolve := fresh
	createCell := permissions.CreateCellFunc(func(call context.Context, req jobdb.CreateCellRequest) (jobdb.Cell, error) {
		r.mu.Lock()
		current := r.leases[tc.JobKey]
		r.mu.Unlock()
		if current == nil || current.leaseState != original.leaseState || tc.Context().Err() != nil {
			return jobdb.Cell{}, jobdb.ErrExecutionLeaseLost
		}
		return current.ExecutionLease.CreateCell(call, req)
	})
	var authority permissions.State
	if len(policies) > 0 {
		authority = policies[0]
	}
	hookChild := authority.HasHookLineage()
	constrain := func(call context.Context, job jobdb.SubmitJob) (jobdb.SubmitJob, error) {
		owner := tc.Job()
		if job.TenantId != owner.JobKey.TenantId {
			return job, jobdb.ErrLeasePermissionDenied
		}
		target, err := original.LookupCell(call, job.Cell)
		if err != nil {
			return job, err
		}
		if target.CellID != owner.CellID || target.CellRepo != owner.CellRepo {
			return job, fmt.Errorf("hook child must use the owning cell and repository: %w", jobdb.ErrLeasePermissionDenied)
		}
		if job.CellRepo != "" {
			asserted, err := jobdb.NormalizeCellRepo(job.CellRepo)
			if err != nil || asserted != owner.CellRepo {
				return job, fmt.Errorf("hook child repository differs from the owning cell: %w", jobdb.ErrLeasePermissionDenied)
			}
		}
		job.Cell, job.CellRepo = target.Cell, target.CellRepo
		childGrant := grant
		if authority.ChildGrant != nil {
			childGrant = hookpolicy.Intersect(grant, *authority.ChildGrant)
		}
		return constrainHookChild(job, childGrant, authority)
	}
	submit := permissions.SubmitFunc(func(call context.Context, job jobdb.SubmitJob) (jobref.Ref, error) {
		if hookChild {
			var err error
			job, err = constrain(call, job)
			if err != nil {
				return jobref.Ref{}, err
			}
		}
		h, err := r.submitOnCurrentLease(call, tc, original, job)
		if err != nil {
			return jobref.Ref{}, err
		}
		return jobref.FromHandle(h)
	})
	appendJob := permissions.AppendFunc(func(call context.Context, req jobdb.StartOrAppendJob) (jobref.Ref, error) {
		if req.Job.TenantId != tc.JobKey.TenantId {
			return jobref.Ref{}, jobdb.ErrLeasePermissionDenied
		}
		if hookChild {
			var err error
			req.Job, err = constrain(call, req.Job)
			if err != nil {
				return jobref.Ref{}, err
			}
		}
		r.mu.Lock()
		current := r.leases[tc.JobKey]
		r.mu.Unlock()
		if current == nil || current.leaseState != original.leaseState || tc.Context().Err() != nil {
			return jobref.Ref{}, jobdb.ErrExecutionLeaseLost
		}
		handle, err := r.appendOnLease(current.submissionContext(call), current.ExecutionLease, req)
		if err != nil {
			return jobref.Ref{}, err
		}
		return jobref.FromHandle(handle)
	})
	// Delegated JobDB tokens explicitly exclude restart. Keep this action in
	// the trusted controller, behind Access.Restart's grant/cell checks and the
	// current owner lease, just like controller-managed hook child submissions.
	restart := permissions.RestartFunc(func(call context.Context, req jobdb.SubmitRestartJobRequest) (jobref.Ref, error) {
		if hookChild {
			return jobref.Ref{}, fmt.Errorf("restart submission unavailable under inherited hook policy; restart from an authorized operator context")
		}
		r.mu.Lock()
		current := r.leases[tc.JobKey]
		r.mu.Unlock()
		if current == nil || current.leaseState != original.leaseState || tc.Context().Err() != nil {
			return jobref.Ref{}, jobdb.ErrExecutionLeaseLost
		}
		if req.Job.PriorJobKey.TenantId != tc.JobKey.TenantId {
			return jobref.Ref{}, jobdb.ErrLeasePermissionDenied
		}
		if err := executioncatalog.CheckRestart(current.submissionContext(call), req); err != nil {
			return jobref.Ref{}, err
		}
		handle, err := current.ExecutionLease.SubmitRestartJob(call, req)
		if err != nil {
			return jobref.Ref{}, err
		}
		return jobref.FromHandle(handle)
	})

	if len(grant.Secrets.Resolve) != 0 || grant.Jobs.Submit || grant.Cells.Create {
		if r.Issuer != nil {
			var issuedDeadline time.Time
			get := func(call context.Context) (jobdb.ExecutionLease, error) {
				delegationMu.Lock()
				defer delegationMu.Unlock()
				// Only the operation scope can narrow the credential. A short
				// helper/RPC call deadline controls that call's cancellation.
				d, _ := access.Context().Deadline()
				if child == nil || (!d.IsZero() && (issuedDeadline.IsZero() || d.Before(issuedDeadline))) {
					r.mu.Lock()
					owner := r.leases[tc.JobKey]
					r.mu.Unlock()
					if owner == nil || owner.leaseState != original.leaseState || tc.Context().Err() != nil {
						return nil, jobdb.ErrExecutionLeaseLost
					}
					var err error
					delegatedGrant := grant
					// Hook child jobs must go through the controller's submission
					// path, which installs the ceiling. A raw token cannot bypass it.
					if hookChild {
						delegatedGrant.Jobs.Submit = false
						delegatedGrant.Jobs.CellNames = nil
					}
					child, err = r.Issuer.IssueRestrictedLease(call, tc, delegatedGrant, d)
					if err != nil {
						return nil, err
					}
					issuedDeadline = d
					if metadata, ok := child.(interface{ Delegation() *jobdb.DelegationInfo }); ok {
						issuedDelegation.Store(metadata.Delegation())
					}
				}
				return child, nil
			}
			resolve = func(call context.Context, names []string) (jobdb.SecretResolveResult, error) {
				child, err := get(call)
				if err != nil {
					return jobdb.SecretResolveResult{}, err
				}
				return child.ResolveSecrets(call, names)
			}
			createCell = func(call context.Context, req jobdb.CreateCellRequest) (jobdb.Cell, error) {
				child, err := get(call)
				if err != nil {
					return jobdb.Cell{}, err
				}
				return child.CreateCell(call, req)
			}
			if !hookChild {
				appendJob = func(call context.Context, req jobdb.StartOrAppendJob) (jobref.Ref, error) {
					if req.Job.TenantId != tc.JobKey.TenantId {
						return jobref.Ref{}, jobdb.ErrLeasePermissionDenied
					}
					child, err := get(call)
					if err != nil {
						return jobref.Ref{}, err
					}
					handle, err := r.appendOnLease(original.submissionContext(call), child, req)
					if err != nil {
						return jobref.Ref{}, err
					}
					return jobref.FromHandle(handle)
				}

				submit = func(call context.Context, job jobdb.SubmitJob) (jobref.Ref, error) {
					child, err := get(call)
					if err != nil {
						return jobref.Ref{}, err
					}
					if err := executioncatalog.CheckSubmission(original.submissionContext(call), job); err != nil {
						return jobref.Ref{}, err
					}
					handle, err := child.SubmitJob(call, jobdb.SubmitJobRequest{Job: job})
					if err != nil {
						return jobref.Ref{}, err
					}
					return jobref.FromHandle(handle)
				}
			}
		} else if original.LeaseToken() != "" {
			cancel()
			return nil, nil, nil, fmt.Errorf("remote restricted execution requires a delegation issuer")
		}
		// Embedded runtimes are trusted in-process APIs. They use the same
		// per-call guard, but do not claim to mint or isolate a bearer credential.
	}
	if redactor := secrets.RedactorFromContext(parent); redactor != nil && resolve != nil {
		inner := resolve
		resolve = func(ctx context.Context, names []string) (jobdb.SecretResolveResult, error) {
			result, err := inner(ctx, names)
			if err != nil {
				return jobdb.SecretResolveResult{}, err
			}
			for _, name := range names {
				if value, ok := result.Secrets[name]; ok {
					if err := redactor.Register(value.Value); err != nil {
						return jobdb.SecretResolveResult{}, err
					}
				}
			}
			return result, nil
		}
	}
	access = permissions.NewAccess(ctx, grant, resolve, submit, createCell).WithRestart(restart).WithAppend(appendJob)
	// Inspection must not wait for an in-flight delegation RPC. The issuer
	// publishes only completed, noncredential metadata.
	provider := r.selfProvider(tc, original, access, policies, issuedDelegation.Load)
	inspectionCtx := jobinspect.WithAPI(permissions.WithAccess(ctx, access), r.inspection(access, tc, original))
	inspectionCtx = jobrestart.WithAPI(inspectionCtx, r.restartInspection(access, tc, original))
	inspectionCtx = jobinputs.WithFactory(inspectionCtx, func() (jobinputs.API, error) {
		if r.InputHistory == nil {
			return nil, nil
		}
		guard := r.inspection(access, tc, original).(*jobinspect.Service).Authorize
		return r.InputHistory(jobinputs.Authority{Tenant: tc.JobKey.TenantId, Guard: guard, Bind: func(call context.Context) (context.Context, context.CancelFunc) {
			return r.bindHistory(call, access, tc, original)
		}})
	})
	return access, selfinfo.WithProvider(inspectionCtx, provider), cancel, nil
}

func constrainHookChild(job jobdb.SubmitJob, grant permissions.JobDB, authority permissions.State) (jobdb.SubmitJob, error) {
	if job.JobType != "recipe" {
		return job, fmt.Errorf("hook child submission requires a recipe job that enforces inherited permissions")
	}
	if job.Data == nil {
		return job, fmt.Errorf("hook child job data is required")
	}
	raw, err := job.Data.GetData()
	if err != nil {
		return job, err
	}
	var start workflowctl.StartJob
	decode := json.Unmarshal
	if authority.ChildHookLineage != nil {
		if err := authority.ChildHookLineage.Validate(); err != nil {
			return job, err
		}
		decode = jsonexact.Unmarshal
	}
	if err = decode(raw, &start); err != nil {
		return job, err
	}
	// Replace any claimed lineage authority, rather than merging untrusted input.
	state := &permissions.State{Version: permissions.Version, Grant: &grant, Limit: &grant, Inputs: &permissions.InputPolicy{Foreign: true, Allowed: append([]string(nil), grant.Secrets.Resolve...)}}
	start.JobContext.InheritedPermissions = state
	start.HookPolicyVersion = 0
	if authority.ChildHookLineage != nil {
		start.HookPolicyVersion = workflowctl.ExecutionHookPolicyVersion
		state.ChildHookLineage = authority.ChildHookLineage
	} else {
		state.ChildPolicy = append(json.RawMessage(nil), authority.ChildPolicy...)
	}
	arts, err := job.Data.GetArtifacts()
	if err != nil {
		return job, err
	}
	job.Data, err = jobdb.NewTaskData(start, arts...)
	return job, err
}

type leaseAppender struct{ jobdb.ExecutionLease }

func (l leaseAppender) StartOrAppendJob(ctx context.Context, req jobdb.StartOrAppendJob) (jobdb.JobHandle, error) {
	return l.ExecutionLease.StartOrAppendJob(ctx, jobdb.StartOrAppendJobRequest{Job: req})
}
func (r *Runtime) appendOnLease(ctx context.Context, lease jobdb.ExecutionLease, req jobdb.StartOrAppendJob) (jobdb.JobHandle, error) {
	if err := executioncatalog.CheckSubmission(ctx, req.Job); err != nil {
		return jobdb.JobHandle{}, err
	}
	registry, _ := r.ConsumerRuntime.(jobdb.JobSchemaRegistry)
	return jobdbschema.Append(ctx, leaseAppender{lease}, registry, req)
}
