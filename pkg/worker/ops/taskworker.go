package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/colony-2/c2j/internal/extensioneagain"
	"github.com/colony-2/c2j/internal/jobconfigscope"
	"github.com/colony-2/c2j/internal/jsonexact"
	"github.com/colony-2/c2j/internal/resourceretry"
	"github.com/colony-2/c2j/pkg/configuration"
	"github.com/colony-2/c2j/pkg/contextual"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/extensionwait"
	"github.com/colony-2/c2j/pkg/git/gitstate"
	"github.com/colony-2/c2j/pkg/jobconfig"
	"github.com/colony-2/c2j/pkg/jobsemantics"
	"github.com/colony-2/c2j/pkg/metricsruntime"
	"github.com/colony-2/c2j/pkg/ops"
	extops "github.com/colony-2/c2j/pkg/ops/extensions"
	"github.com/colony-2/c2j/pkg/ops/process"
	"github.com/colony-2/c2j/pkg/permissions"
	"github.com/colony-2/c2j/pkg/secrets"
	coretask "github.com/colony-2/c2j/pkg/task"
	"github.com/colony-2/c2j/pkg/toolenv"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
)

type taskWorker struct {
	name string
	reg  ActivityRegistration
	doer *opExecutor
}

func (t *taskWorker) Name() string {
	return t.name
}

func (t *taskWorker) SupportsTimedEAGAIN() bool {
	return t.reg.Metadata.Type == extops.ExecutionOpType && process.CheckedTreeCleanupSupported
}

func (t *taskWorker) Run(tc jobworkflow.TaskContext, input jobdb.TaskData) (jobdb.TaskData, error) {
	return t.RunTask(tc.Context(), tc, input)
}

func (t *taskWorker) RunTask(local context.Context, ctx jobworkflow.TaskContext, input jobdb.TaskData) (result jobdb.TaskData, runErr error) {
	updateActivity, finishActivity := coretask.BeginActivity(local, t.name)
	defer finishActivity()
	redactor := secrets.RedactorFromContext(local)
	if redactor == nil {
		redactor = secrets.NewRedactor()
		defer redactor.Close()
		local = secrets.WithRedactor(local, redactor)
	}
	session := redactor.NewSession()
	defer session.Close()

	logger := secrets.MaskLogger(ctx.Logger, redactor).With("component", "worker", "purpose", "run",
		"tenant_id", ctx.JobKey.TenantId, "job_id", ctx.JobKey.JobId,
		"task_type", t.name, "op_type", t.reg.Metadata.Type, "step", t.reg.Step.Name,
		"chapter_ordinal", ctx.Step, "invocation_id", ctx.InvocationID)
	if ctx.AttemptNumber > 0 {
		logger = logger.With("attempt", ctx.AttemptNumber)
	}
	started := time.Now()
	logger.Debug("Task attempt started", "event", "task.attempt.started")
	defer func() {
		outcome := "succeeded"
		switch {
		case jobworkflow.IsExecutionSuspended(runErr), execution.IsRequired(runErr), resourceretry.Is(runErr):
			outcome = "waiting"
		case errors.Is(runErr, context.Canceled):
			outcome = "canceled"
		case runErr != nil:
			outcome = "failed"
		}
		logger.Debug("Task attempt finished", "event", "task.attempt.finished", "outcome", outcome,
			"duration_ms", time.Since(started).Milliseconds(), "error", runErr)
	}()
	if err := ctx.Context().Err(); err != nil {
		return nil, err
	}
	d, err := input.GetData()
	if err != nil {
		return nil, err
	}
	air := ActivityInvocationRequest{}
	decode := json.Unmarshal
	if t.reg.Metadata.Type == extops.ExecutionOpType {
		decode = jsonexact.Unmarshal
	}
	if err := decode(d, &air); err != nil {
		return nil, jobdb.ClassifyExecutionInfrastructure(err, jobdb.ExecutionInfrastructureDurableDecode, "c2j.invocation_input", &ctx.JobKey, nil)
	}
	if t.reg.Metadata.Type == jobconfig.OpType && (!air.JobConfigWrite || ctx.InvocationID == "") {
		return nil, jobdb.ErrLeasePermissionDenied
	}
	logger = logger.With("node_path", air.GitTaskContext.NodePath, "invoke_hash", air.GitTaskContext.InvokeHash)
	inArt, err := input.GetArtifacts()
	if err != nil {
		return nil, err
	}
	inArt, err = air.RestoreInput(local, inArt)
	if err != nil {
		return nil, err
	}
	air.timed = extensioneagain.TimedAttemptFrom(local)
	if air.timed != nil && air.timed.Previous != nil {
		previous := air.timed.Previous
		data, err := jobdb.NewTaskData(nil, previous.Artifacts...)
		if err != nil {
			return nil, err
		}
		marker := ContinuationResult{Resume: extensioneagain.Resume{Version: extensioneagain.Version, Mode: previous.Mode, Count: 1}, Attachment: recordName}
		restored, err := ReadContinuation(local, data, marker, ctx.JobKey, 1, air.GitTaskContext, air.Const)
		if err != nil {
			return nil, err
		}
		if restored.Continuation.Selector != previous.Selector || air.Continuation != nil {
			return nil, errors.New("invalid timed extension EAGAIN invocation")
		}
		restored.timed = air.timed
		air = restored
		if restored.Continuation.Pack != nil {
			for _, artifact := range previous.Artifacts {
				if artifact.Name() == thinPackSentinel {
					inArt = append(inArt, artifact)
				}
			}
		}
	}
	selector := ""
	if air.Preparation.Extension != nil {
		selector = air.Preparation.Extension.Selector
	} else if t.reg.Metadata.Type == extops.ExecutionOpType {
		selector, _ = air.Input["selector"].(string)
	}
	if selector != "" {
		updateActivity(extops.DisplaySelector(selector))
	}
	if !t.reg.Step.RoutedInput {
		if err := jobsemantics.CheckOperation(air.JobSemanticsVersion, t.reg.Metadata.Type, air.Input, true); err != nil {
			return nil, err
		}
	}
	local = jobsemantics.WithVersion(local, air.JobSemanticsVersion)
	prepStart := time.Now()
	var configDiag *configuration.Diagnostics
	var resolved *extops.ResolvedOp
	var prepMS int64
	var prepared bool
	defer func() {
		if extensionwait.IsDiscard(runErr) || execution.IsRequired(runErr) || jobworkflow.IsExecutionSuspended(runErr) || resourceretry.Is(runErr) {
			return
		}
		if runErr == nil || (air.Setup == nil && air.Preparation.Extension == nil && len(air.Preparation.Scopes) == 0 && configDiag == nil && !configuration.Contains(air.Input) && !secrets.Contains(air.Input)) {
			return
		}
		if !prepared {
			prepMS = time.Since(prepStart).Milliseconds()
		}
		diagnostic := ActivityInvocationOutput{Configuration: configDiag, Extension: resolved, PreparationMS: prepMS, SecretSetupMS: air.SecretSetupMS}
		if air.Setup != nil {
			air.Setup.Diagnostics.TaskOrdinal = &ctx.Step
			diagnostic.Setup = &air.Setup.Diagnostics
		}
		// Keep preparation evidence attached to the consuming failed outcome.
		runErr = session.Error(runErr)
		if err := session.CheckOutput(diagnostic); err != nil {
			runErr = errors.Join(runErr, err)
			return
		}
		raw, err := json.Marshal(diagnostic)
		if err != nil {
			runErr = errors.Join(runErr, err)
			return
		}
		var artifacts []jobdb.Artifact
		var payload json.RawMessage
		if result != nil {
			payload, err = result.GetData()
			if err != nil {
				runErr = errors.Join(runErr, err)
				return
			}
			artifacts, err = result.GetArtifacts()
			if err != nil {
				runErr = errors.Join(runErr, err)
				return
			}
		}
		artifacts = append(artifacts, jobdb.NewArtifactFromBytes("_c2j/preparation.json", raw))
		result, err = jobdb.NewTaskData(payload, artifacts...)
		runErr = errors.Join(runErr, err)
	}()
	opCtx, cancel := context.WithCancel(local)
	defer cancel()
	access := permissions.FromContext(opCtx)
	if access == nil {
		return nil, errors.New("task requires executionruntime.WrapTaskWorker")
	}
	req, err := ResolveInvocation(opCtx, &air)
	resolved = req.Extension
	if err != nil {
		if retry := toolDiskRestart(opCtx, logger, err); retry != nil {
			return nil, retry
		}
		if opCtx.Err() == nil && resourceretry.CreationFailure(err) {
			return nil, resourceretry.Restart("preparation_diagnostic", "preparation")
		}
		return nil, err
	}
	if req.Extension != nil && req.Extension.Spec.Timeout != "" {
		duration, err := time.ParseDuration(req.Extension.Spec.Timeout)
		if err != nil || duration <= 0 {
			return nil, fmt.Errorf("restricted extension requires a valid positive timeout")
		}
		deadline := time.Now().Add(duration)
		stopAccess := access.LimitDeadline(deadline)
		defer stopAccess()
		var stopOp context.CancelFunc
		opCtx, stopOp = context.WithDeadline(opCtx, deadline)
		defer stopOp()
	}
	finishConfig := metricsruntime.Component(opCtx, "configuration", "none")
	configDiag, err = materializeConfiguration(opCtx, t.reg, &air, air.JobConfig.Overlay(ctx.GetConfiguration))
	finishConfig(err, false)
	if err != nil {
		return nil, err
	}
	if err := validatePreparedInputs(&air, req); err != nil {
		return nil, err
	}
	if err := secrets.ValidateType(t.reg.Step.InputType, air.Input); err != nil {
		return nil, err
	}
	if t.reg.Metadata.Type == extops.ExecutionOpType && secrets.Contains(air.Input["inputs"]) {
		if req.Extension == nil {
			return nil, errors.New("secret extension inputs require a prepared manifest")
		}

	}
	refs, err := secrets.InvocationReferences(t.reg.Step.InputType, air.Input)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(refs))
	for _, ref := range refs {
		// Empty-name references carry literal defaults and never query JobDB.
		if ref.Name != "" {
			names = append(names, ref.Name)
		}
	}
	authorized := append([]string(nil), air.InputSecrets...)
	authorized = append(authorized, access.Grant().Secrets.Resolve...)
	inputAccess := permissions.NewAccess(access.Context(), permissions.JobDB{Secrets: permissions.SecretPermissions{Resolve: authorized}}, nil, nil)
	if err := inputAccess.CheckSecrets(names); err != nil {
		return nil, err
	}
	finishSecrets := metricsruntime.Component(opCtx, "secrets", "none")
	defer func() { finishSecrets(runErr, false) }()
	secretStart := time.Now()
	if len(refs) > 0 {
		err := session.PrepareReferences(opCtx, refs, func(ctx context.Context, names []string) (jobdb.SecretResolveResult, error) {
			return permissions.ResolveInputs(ctx, names, authorized)
		})
		air.SecretSetupMS = time.Since(secretStart).Milliseconds()
		if err != nil {
			return nil, session.Error(err)
		}
	}
	finishSecrets(nil, false)
	opCtx = secrets.WithSession(opCtx, session)
	canContinue := continuationSelector(req.Extension) != "" && resourceretry.Supported(opCtx) && process.CheckedTreeCleanupSupported
	var timedLaunch *extensioneagain.TimedLaunch
	if air.timed != nil && t.SupportsTimedEAGAIN() && continuationSelector(req.Extension) != "" && (air.Continuation == nil || air.timed.Previous != nil) {
		timedLaunch = &extensioneagain.TimedLaunch{Admit: air.timed.Admit}
		if prior := air.timed.Previous; prior != nil {
			canContinue = false
			timedLaunch.Resume = &prior.TimedResume
			timedLaunch.Admit = func(launchCtx context.Context) error {
				if err := air.timed.Admit(launchCtx); err != nil {
					return err
				}
				if time.Now().Before(prior.EligibleAt) {
					return extensioneagain.ErrEarlyAdmission
				}
				return nil
			}
		}
		air.capture = &continuationCapture{}
		opCtx = extensioneagain.WithTimedLaunch(opCtx, timedLaunch)
	}
	if air.Continuation != nil && ((!canContinue && timedLaunch == nil) || !air.Continuation.valid(air.GitTaskContext, ctx.JobKey.JobId)) {
		return nil, errors.New("invalid or unsupported extension EAGAIN invocation")
	}
	if canContinue {
		var resume *extensioneagain.Resume
		if air.Continuation != nil {
			resume = &air.Continuation.Resume
		}
		air.capture = &continuationCapture{}
		opCtx = extensioneagain.WithSupport(opCtx, resume)
	}
	retained := false
	defer func() {
		if air.capture != nil && !retained {
			air.capture.cleanup()
		}
	}()
	if err := opCtx.Err(); err != nil {
		return nil, err
	}
	// Yield acknowledgment can finish the runner before this task unwinds.
	// Emit provenance before admission rather than after the yield returns.
	req.observeRepository = func(provenance *toolenv.RepositoryDiagnostic) {
		// Preserve existing execution logging for repositories without config.
		if provenance.Missing {
			return
		}
		logger.Info("Repository config restored",
			"config_path", provenance.Path, "config_digest", provenance.Digest,
			"workspace_scope", provenance.Scope, "repository", provenance.Repository,
			"restored_revision", provenance.Snapshot)
	}
	jobTool := &ops.TaskBasedJobTool{TaskContext: ctx, Restricted: access}
	if t.reg.Metadata.Type == jobconfig.OpType {
		opCtx = jobconfigscope.WithWrite(opCtx)
	}
	logical := air
	out, outArt, err := t.doer.doPrepared(opCtx, jobTool, air, inArt, logger, func(bodyCtx context.Context, restored *gitstate.GitTaskContext) (context.Context, error) {
		air.GitTaskContext = *restored.GlobalGitTaskContext
		if err := InstallWorkspaceInvocation(bodyCtx, &air, req, restored.WorktreePath, PrepareTools); err != nil {
			if air.Setup != nil && air.Setup.cause != nil {
				if retry := toolDiskRestart(bodyCtx, logger, err); retry != nil {
					return bodyCtx, retry
				}
			}
			return bodyCtx, err
		}
		if air.Setup != nil {
			if air.Setup.Environment != nil {
				bodyCtx = air.Setup.Environment.Bind(bodyCtx)
			}
			if air.Setup.Extension != nil {
				bodyCtx = extops.WithPreparedOp(bodyCtx, air.Setup.Extension)
			}
		}
		prepMS = time.Since(prepStart).Milliseconds()
		prepared = true
		return bodyCtx, nil
	})
	defer func() {
		if result == nil {
			cleanupOutputArtifacts(logger, outArt)
		}
	}()
	if err == nil && air.capture != nil && air.capture.timed != nil && timedLaunch != nil {
		if stop := context.Cause(opCtx); stop != nil {
			return nil, stop
		}
		proposal, err := air.capture.timedProposal(opCtx, logical, req.Extension, timedLaunch.StartedAt)
		if err != nil {
			return nil, err
		}
		air.timed.Proposal = proposal
		retained = true
		return nil, nil
	}
	if err == nil && air.capture != nil && air.capture.request.Valid() {
		if stop := opCtx.Err(); stop != nil {
			return nil, stop
		}
		marker, artifacts, err := air.capture.result(opCtx, logical, req.Extension)
		if err != nil {
			return nil, err
		}
		output := ActivityInvocationOutput{Continuation: marker, WorkspaceScopeID: out.WorkspaceScopeID}
		envelope, err := coretask.NewOutputEnvelope(coretask.OutputKindActivityInvocationOutput, output)
		if err != nil {
			return nil, err
		}
		result, err := jobdb.NewTaskData(envelope, artifacts...)
		retained = err == nil
		return result, err
	}
	if extensionwait.IsDiscard(err) {
		return nil, err
	}
	if execution.IsRequired(err) || jobworkflow.IsExecutionSuspended(err) || resourceretry.Is(err) {
		if stop := opCtx.Err(); stop != nil {
			return nil, stop
		}
		return nil, err
	}
	out.PreparationMS = prepMS
	var diagnostic interface{ FailureAttributes() map[string]any }
	if errors.As(err, &diagnostic) {
		out.FailureAttrs = diagnostic.FailureAttributes()
	}
	out.SecretSetupMS = air.SecretSetupMS
	out.Configuration = configDiag
	if air.Setup != nil {
		out.Extension = air.Setup.Extension
		air.Setup.Diagnostics.TaskOrdinal = &ctx.Step
		out.Setup = &air.Setup.Diagnostics
	}
	err = session.Error(err)
	if e := session.CheckOutput(out); e != nil {
		return nil, e
	}
	if air.Setup != nil {
		out.Setup = &air.Setup.Diagnostics
	}
	if err != nil {
		td, tdErr := failedTaskData(out, outArt)
		if tdErr != nil {
			return nil, errors.Join(err, tdErr)
		}
		if td != nil {
			return td, err
		}
		return nil, err
	}
	out.JobConfigChange = t.reg.Metadata.Type == jobconfig.OpType
	env, err := coretask.NewOutputEnvelope(coretask.OutputKindActivityInvocationOutput, out)
	if err != nil {
		return nil, err
	}
	return jobdb.NewTaskData(env, outArt...)
}

var _ jobworkflow.TaskWorker = &taskWorker{}

func toolDiskRestart(ctx context.Context, logger *slog.Logger, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	path, confirmed := toolenv.DiskExhaustion(err)
	if !confirmed {
		return nil
	}
	logger.Warn("Worker disk exhausted before operation started",
		"event", "task.tool_setup.disk_exhausted", "launch_id", os.Getenv("PULSE_LAUNCH_ID"),
		"path", path, "diagnostic", err.Error())
	return resourceretry.ToolDiskRestart()
}

func failedTaskData(output ActivityInvocationOutput, artifacts []jobdb.Artifact) (jobdb.TaskData, error) {
	if !hasFailedActivityPayload(output, artifacts) {
		return nil, nil
	}
	env, err := coretask.NewOutputEnvelope(coretask.OutputKindActivityInvocationOutput, output)
	if err != nil {
		return nil, err
	}
	return jobdb.NewTaskData(env, artifacts...)
}

func hasFailedActivityPayload(output ActivityInvocationOutput, artifacts []jobdb.Artifact) bool {
	if len(output.FailureAttrs) != 0 {
		return true
	}
	if output.Configuration != nil || output.Extension != nil || output.Setup != nil || output.SecretSetupMS != 0 {
		return true
	}
	if len(artifacts) > 0 {
		return true
	}
	if len(output.OpOutput) > 0 || output.NextTask != "" || len(output.ArtifactRefs) > 0 {
		return true
	}
	if len(output.Jobs.JobIDs) > 0 || len(output.Jobs.Items) > 0 {
		return true
	}
	return output.GitResult != (contextual.GitCommitContext{})
}
