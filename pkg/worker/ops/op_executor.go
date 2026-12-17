package ops

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/colony-2/c2j/internal/dispatchtest"
	"github.com/colony-2/c2j/internal/extensioneagain"
	"github.com/colony-2/c2j/internal/joblabelscope"
	"github.com/colony-2/c2j/internal/preparedtest"
	"github.com/colony-2/c2j/internal/resourceretry"
	"github.com/colony-2/c2j/internal/workerscratch"
	recipeartifacts "github.com/colony-2/c2j/pkg/artifacts"
	"github.com/colony-2/c2j/pkg/childbroker"
	"github.com/colony-2/c2j/pkg/contextual"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/extensionwait"
	"github.com/colony-2/c2j/pkg/git/common"
	"github.com/colony-2/c2j/pkg/git/gitcommit"
	"github.com/colony-2/c2j/pkg/git/gitstate"
	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/c2j/pkg/jobref"
	"github.com/colony-2/c2j/pkg/metricsruntime"
	"github.com/colony-2/c2j/pkg/objects"
	"github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/c2j/pkg/ops/process"
	"github.com/colony-2/c2j/pkg/secrets"
	"github.com/colony-2/c2j/pkg/starter"
	coretask "github.com/colony-2/c2j/pkg/task"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/c2j/pkg/workspacesubmit"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
)

type opExecutor struct {
	deps          ops.ServiceDependencies2
	reg           ActivityRegistration
	controller    workspaceController
	removeWaitDir func(string) error
}

type workspaceController interface {
	Restore(context.Context, *gitstate.GitTaskContext, jobdb.Artifact) error
	PersistWithDiffs(context.Context, *gitstate.GitTaskContext) (*gitcommit.PersistWithDiffsOutput, []jobdb.Artifact, error)
}

type nextTaskOverride interface {
	NextTaskType() (string, bool)
}

func unchangedGitResult(input gitstate.GlobalGitTaskContext) contextual.GitCommitContext {
	if input.PersistHash != "" {
		return contextual.GitCommitContext{
			PersistHash: input.PersistHash,
			ParentHash:  input.ParentHash,
		}
	}
	return contextual.GitCommitContext{
		ParentRef: input.BaseRef,
	}
}

func currentGitResult(task *gitstate.GitTaskContext) contextual.GitCommitContext {
	parentRef := ""
	if task.PersistHash == "" {
		parentRef = task.BaseRef
	}
	return contextual.GitCommitContext{
		PersistHash: task.PersistHash,
		ParentHash:  task.ParentHash,
		ParentRef:   parentRef,
	}
}

func currentJobContext(jobKey jobdb.JobKey, reg ActivityRegistration, task gitstate.GlobalGitTaskContext) jobcontext.Current {
	repo := strings.TrimSpace(task.RecipeSourceRepo)
	if repo == "" {
		repo = strings.TrimSpace(task.BaseRepo)
	}
	gitRef := strings.TrimSpace(task.RecipeSourceRef)
	if gitRef == "" {
		gitRef = strings.TrimSpace(task.BaseRef)
	}
	return jobcontext.Current{
		TenantID:           strings.TrimSpace(jobKey.TenantId),
		JobID:              strings.TrimSpace(jobKey.JobId),
		JobType:            starter.RecipeJobType,
		OpType:             strings.TrimSpace(reg.Metadata.Type),
		OpStep:             strings.TrimSpace(reg.Step.Name),
		OpTaskType:         strings.TrimSpace(reg.TaskType),
		CellName:           strings.TrimSpace(task.CellName),
		RepositorySource:   repo,
		GitRef:             gitRef,
		InvocationPath:     strings.TrimSpace(task.NodePath),
		InvocationSequence: task.InvokeSeq,
		InvocationHash:     strings.TrimSpace(task.InvokeHash),
	}
}

type leaseChildJobSubmitter interface {
	SubmitJobRef(context.Context, jobdb.SubmitJob) (jobref.Ref, error)
}

type childJobLister interface {
	ListJobs(ctx context.Context, request jobdb.ListJobsRequest) (jobs []workflowctl.JobItem, nextPage string, err error)
}

func collectStartedJobs(ctx context.Context, lister childJobLister, current jobcontext.Current) (jobcontext.StartedJobsContext, error) {
	if lister == nil || !current.HasJob() || strings.TrimSpace(current.InvocationHash) == "" {
		return jobcontext.StartedJobsContext{}, nil
	}
	metadataFilter, err := jobdb.Metadata().EqualFilter(starter.MetaFieldParentInvocationHash, current.InvocationHash)
	if err != nil {
		return jobcontext.StartedJobsContext{}, err
	}
	req := jobdb.ListJobsRequest{
		TenantIds:      []string{current.TenantID},
		Stores:         []jobdb.JobStore{jobdb.JobStoreActive, jobdb.JobStoreArchived},
		JobTypes:       []string{starter.RecipeJobType},
		ParentJobIDs:   []string{current.JobID},
		MetadataFilter: metadataFilter,
	}
	out := jobcontext.StartedJobsContext{
		JobIDs: []string{},
		Items:  []jobcontext.StartedJobContext{},
	}
	for {
		items, nextPage, err := lister.ListJobs(ctx, req)
		if err != nil {
			return jobcontext.StartedJobsContext{}, err
		}
		for _, item := range items {
			summary := item.JobSummary
			jobID := strings.TrimSpace(summary.JobKey.JobId)
			if jobID == "" {
				continue
			}
			out.JobIDs = append(out.JobIDs, jobID)
			out.Items = append(out.Items, jobcontext.StartedJobContext{
				Cell: summary.Cell, CellID: summary.CellID, CellRepo: summary.CellRepo,
				TenantID:             summary.JobKey.TenantId,
				JobID:                jobID,
				RecipeName:           recipeNameFromMetadata(summary.Metadata),
				SubmitterDependency:  submitterDependencyFromMetadata(summary.Metadata),
				Status:               string(summary.Status),
				ParentInvocationHash: current.InvocationHash,
			})
		}
		if strings.TrimSpace(nextPage) == "" {
			break
		}
		req.PageToken = nextPage
	}
	return out, nil
}

func submitterDependencyFromMetadata(raw json.RawMessage) *bool {
	var meta struct {
		SubmitterDependency *bool `json:"submitter_dependency"`
	}
	if json.Unmarshal(raw, &meta) != nil {
		return nil
	}
	return meta.SubmitterDependency
}

func recipeNameFromMetadata(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var meta starter.JobMetadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		return ""
	}
	return meta.RecipeName
}

// MergeStartedJobs retains all children produced by the steps of an op.
func MergeStartedJobs(primary, secondary jobcontext.StartedJobsContext) (jobcontext.StartedJobsContext, error) {
	return jobcontext.MergeStartedJobs(primary, secondary)
}

func (t opExecutor) do(ctx context.Context, jobTool ops.JobTool, req ActivityInvocationRequest, inputArtifacts []jobdb.Artifact) (output ActivityInvocationOutput, outputArtifacts []jobdb.Artifact, err error) {
	return t.doLogged(ctx, jobTool, req, inputArtifacts, nil)
}

func (t opExecutor) doLogged(ctx context.Context, jobTool ops.JobTool, req ActivityInvocationRequest, inputArtifacts []jobdb.Artifact, baseLogger *slog.Logger) (output ActivityInvocationOutput, outputArtifacts []jobdb.Artifact, err error) {
	return t.doPrepared(ctx, jobTool, req, inputArtifacts, baseLogger, nil)
}

// prepare runs after workspace restore. Its returned context belongs only to
// the op body; persistence and other worker infrastructure keep the base tools.
func (t opExecutor) doPrepared(ctx context.Context, jobTool ops.JobTool, req ActivityInvocationRequest, inputArtifacts []jobdb.Artifact, baseLogger *slog.Logger, prepare func(context.Context, *gitstate.GitTaskContext) (context.Context, error)) (output ActivityInvocationOutput, outputArtifacts []jobdb.Artifact, err error) {
	deps := t.deps
	controller := t.controller
	reg := t.reg

	var zero ActivityInvocationOutput

	logger := secrets.MaskLogger(baseLogger, secrets.RedactorFromContext(ctx)).With(
		"component", "worker", "purpose", "run",
		"task_type", reg.TaskType,
		"op_type", reg.Metadata.Type,
		"step", reg.Step.Name,
		"step_index", reg.StepIndex,
		"cell_name", req.GitTaskContext.CellName,
		"node_path", req.GitTaskContext.NodePath,
		"invoke_seq", req.GitTaskContext.InvokeSeq,
		"invoke_hash", req.GitTaskContext.InvokeHash,
		"input_artifact_count", len(inputArtifacts),
		"artifact_key_count", len(req.ArtifactKeys),
		"artifact_binding_count", len(req.Artifacts),
	)
	if jobTool != nil {
		key := jobTool.GetJobKey()
		logger = logger.With("tenant_id", key.TenantId, "job_id", key.JobId)
	}
	if ws := req.GitTaskContext.Workspace; ws != nil {
		logger = logger.With("workspace_cell", ws.Cell, "workspace_scope_id", ws.ScopeID, "workspace_initial_hash", ws.InitialHash, "workspace_repo", req.GitTaskContext.BaseRepo, "workspace_ref", req.GitTaskContext.BaseRef)
	}
	start := time.Now()
	phase := "prepare_workspace"

	finishWorkspace := metricsruntime.Component(ctx, "workspace", "none")
	defer func() { finishWorkspace(err, false) }()
	// Create temporary worktree directory for this invocation
	scratch, err := workerscratch.New("attempt")
	if err != nil {
		return zero, nil, fmt.Errorf("create temp worktree: %w", err)
	}
	workDir := scratch.Path
	worktreePath := filepath.Join(workDir, "worktree")
	ctx = scratch.Context(ctx)
	if jobTool != nil {
		ctx = gitstate.WithBaseScope(ctx, jobTool.GetJobKey())
	}
	var fullContext *gitstate.GitTaskContext
	var thinPackArtifact jobdb.Artifact
	defer func() {
		cleanup := func() error {
			err := scratch.Close()
			if fullContext != nil {
				fullContext.ReleaseBase(ctx, err == nil)
			}
			if err != nil {
				logger.Warn("Could not clean task scratch", "error", err)
			}
			return err
		}
		if extensionwait.IsDiscard(err) {
			cleanupOutputArtifacts(logger, outputArtifacts)
			output, outputArtifacts = zero, nil
			if t.removeWaitDir != nil {
				err = extensionwait.Cleaned(err, t.removeWaitDir(workDir))
			}
			err = extensionwait.Cleaned(err, cleanup())
			return
		}
		if resourceretry.Is(err) || execution.IsRequired(err) || jobworkflow.IsExecutionSuspended(err) {
			cleanupOutputArtifacts(logger, outputArtifacts)
			outputArtifacts = nil
			_ = cleanup()
			return
		}
		var sealErr error
		outputArtifacts, sealErr = sealOutputArtifacts(context.WithoutCancel(ctx), logger, outputArtifacts, thinPackArtifact)
		if sealErr != nil {
			err = errors.Join(err, secrets.FromContext(ctx).Error(sealErr))
		}
		if req.capture != nil && req.capture.request.Valid() {
			_ = cleanup()
			return
		}
		dispatchtest.Cleanup(ctx, func() { _ = cleanup() })
	}()

	defer func() {
		if err == nil {
			return
		}
		err = resourceretry.Redact(err, secrets.FromContext(ctx).Error)
		logger.Debug("Task operation processing stopped",
			"event", "op.processing.stopped", "phase", phase,
			"duration_ms", time.Since(start).Milliseconds(),
			"work_dir", workDir,
			"worktree_path", worktreePath,
			"error", err,
		)
	}()

	inbox := filepath.Join(workDir, "inbox")
	err = os.Mkdir(inbox, 0o755)
	if err != nil {
		return zero, nil, err
	}
	outbox := filepath.Join(workDir, "outbox")
	err = os.Mkdir(outbox, 0o755)
	if err != nil {
		return zero, nil, err
	}
	operationPaths := ops.OperationPaths{
		Workdir:      workDir,
		WorktreePath: worktreePath,
		Inbox:        inbox,
		Outbox:       outbox,
	}

	if jobTool == nil {
		return zero, nil, fmt.Errorf("job tool is required")
	}
	currentJob := currentJobContext(jobTool.GetJobKey(), reg, req.GitTaskContext)
	if refTool, ok := jobTool.(interface{ GetJobRef() jobref.Ref }); ok {
		ref := refTool.GetJobRef()
		currentJob.CellID, currentJob.CellName, currentJob.CellRepo = ref.CellID, ref.Cell, ref.CellRepo
	}
	if id := jobTool.InvocationID(); id != "" {
		currentJob.InvocationHash = fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
	}
	replacements := map[string]string{
		contextual.WorktreePathSentinel:   worktreePath,
		contextual.WorkdirPathSentinel:    workDir,
		contextual.ArtifactInboxSentinel:  inbox,
		contextual.ArtifactOutboxSentinel: outbox,
		contextual.JobIdSentinel:          jobTool.GetJobKey().JobId,
	}
	defaultOpReplacements := map[string]string{
		contextual.OpWorktreePathSentinel:   worktreePath,
		contextual.OpWorkdirPathSentinel:    workDir,
		contextual.OpArtifactInboxSentinel:  inbox,
		contextual.OpArtifactOutboxSentinel: outbox,
	}

	incomingGitContext := req.GitTaskContext
	if resume := req.Continuation; resume != nil {
		if !resume.valid(req.GitTaskContext, jobTool.GetJobKey().JobId) {
			return zero, nil, fmt.Errorf("invalid extension EAGAIN workspace state")
		}
		req.WorkspaceManaged, req.RestoreArtifact = true, resume.Pack
		req.GitTaskContext.PersistHash = resume.Checkout.HeadCommit
		req.GitTaskContext.ParentHash = resume.Checkout.BaseCommit
		req.GitTaskContext.ResolvedBaseHash = resume.Checkout.BaseCommit
	}
	if req.GitTaskContext.Workspace != nil {
		defer func() { output.WorkspaceScopeID = req.GitTaskContext.Workspace.ScopeID }()
	}

	// Build full GitTaskContext for controller from global context + local worktree path
	fullContext = &gitstate.GitTaskContext{
		GlobalGitTaskContext: &req.GitTaskContext,
		WorktreePath:         worktreePath,
	}
	if fullContext.GlobalGitTaskContext == nil {
		return zero, nil, fmt.Errorf("git task context is required")
	}

	// Rehydrate referenced artifacts from keys.
	if len(req.ArtifactKeys) > 0 {

		ctl := deps.WorkflowControl()
		if ctl == nil {
			return zero, nil, fmt.Errorf("workflow control is required for artifact resolution")
		}
		rehydrated := make([]jobdb.Artifact, 0, len(req.ArtifactKeys))
		for _, key := range req.ArtifactKeys {
			artifact := ctl.GetArtifactLazy(ctx, jobTool.GetJobKey().TenantId, key)
			rehydrated = append(rehydrated, artifact)
		}
		inputArtifacts = append(inputArtifacts, rehydrated...)
	}

	if req.WorkspaceManaged && req.RestoreArtifact != nil {
		found := false
		for _, art := range inputArtifacts {
			key, e := art.ArtifactKey()
			if e == nil && reflect.DeepEqual(key, *req.RestoreArtifact) {
				found = true
				break
			}
		}
		if !found {
			ctl := deps.WorkflowControl()
			if ctl == nil {
				return zero, nil, fmt.Errorf("workflow control required for workspace snapshot")
			}
			inputArtifacts = append(inputArtifacts, ctl.GetArtifactLazy(ctx, jobTool.GetJobKey().TenantId, *req.RestoreArtifact))
		}
	}
	artifactByKey := indexArtifactsByKey(inputArtifacts)
	objectRefs, objectErr := objects.Collect(req.Input)
	if objectErr != nil {
		return zero, nil, objectErr
	}
	for _, ref := range objectRefs {
		if jobTool == nil || ref.TenantID != jobTool.GetJobKey().TenantId {
			return zero, nil, fmt.Errorf("object belongs to another tenant")
		}
	}
	var objectArtifacts []jobdb.Artifact
	var objectMu sync.Mutex
	var objectJob jobdb.JobKey
	var objectOrdinal int64
	if jobTool != nil {
		objectJob = jobTool.GetJobKey()
	}
	if task, ok := jobTool.(interface{ TaskOrdinal() int64 }); ok {
		objectOrdinal = task.TaskOrdinal()
	}
	objectConfig := objects.Config{Workdir: workDir, JobKey: objectJob, TaskOrdinal: objectOrdinal,
		GetArtifact: func(key jobdb.ArtifactKey) (jobdb.Artifact, error) {
			// Publications in this invocation have not reached JobDB yet, but are
			// already sealed and can be opened without exposing their source files.
			if key.JobId == objectJob.JobId && key.TaskOrdinal == objectOrdinal {
				objectMu.Lock()
				var pending jobdb.Artifact
				for _, art := range objectArtifacts {
					if art.Name() == key.Name {
						pending = art
						break
					}
				}
				objectMu.Unlock()
				if pending != nil {
					return pending, nil
				}
			}
			if art := artifactByKey[artifactKeyIdentity(key)]; art != nil {
				return art, nil
			}
			if deps.WorkflowControl() == nil || jobTool == nil {
				return nil, fmt.Errorf("object artifact resolver unavailable")
			}
			return deps.WorkflowControl().GetArtifactLazy(ctx, jobTool.GetJobKey().TenantId, key), nil
		},
		AddArtifact: func(art jobdb.Artifact) error {
			objectMu.Lock()
			defer objectMu.Unlock()
			objectArtifacts = append(objectArtifacts, art)
			return nil
		},
	}
	objectStore := objects.NewStore(objectConfig)
	defer func() {
		if req.capture == nil || !req.capture.request.Valid() {
			outputArtifacts = append(outputArtifacts, objectArtifacts...)
		}
	}()
	if dispatchtest.Enabled(ctx) {
		ctx = preparedtest.WithBindings(ctx, req.Artifacts, inbox)
	}
	if resume := req.Continuation; resume != nil {
		control := deps.WorkflowControl()
		if control == nil && (req.timed == nil || req.timed.Previous == nil) {
			return zero, nil, fmt.Errorf("workflow control required for extension EAGAIN restore")
		}
		tenant := jobTool.GetJobKey().TenantId
		get := func(key jobdb.ArtifactKey) jobdb.Artifact {
			if req.timed != nil && req.timed.Previous != nil {
				for _, artifact := range req.timed.Previous.Artifacts {
					stored, err := artifact.ArtifactKey()
					if err == nil && stored == key {
						return artifact
					}
				}
				return nil
			}
			return control.GetArtifactLazy(ctx, tenant, key)
		}
		if err := restoreContinuationFiles(ctx, get(resume.Inbox), inbox); err != nil {
			return zero, nil, fmt.Errorf("restore extension EAGAIN inbox: %w", err)
		}
		if resume.Outbox != nil {
			if err := restoreContinuationFiles(ctx, get(*resume.Outbox), outbox); err != nil {
				return zero, nil, fmt.Errorf("restore extension EAGAIN outbox: %w", err)
			}
		}
	} else if len(req.Artifacts) > 0 {
		if err := materializeArtifactBindings(ctx, inbox, req.Artifacts, artifactByKey); err != nil {
			return zero, nil, err
		}
	}

	// Find and filter input thin pack artifact
	var nonThinPackArtifacts []jobdb.Artifact

	for _, art := range inputArtifacts {
		if objects.IsInternalArtifact(art.Name()) {
			continue
		}
		isRestore := art.Name() == gitstate.ThinPackArtifactName
		if req.WorkspaceManaged {
			key, keyErr := art.ArtifactKey()
			isRestore = req.RestoreArtifact != nil && keyErr == nil && reflect.DeepEqual(key, *req.RestoreArtifact)
		}
		if isRestore {
			if thinPackArtifact != nil && req.WorkspaceManaged {
				return zero, nil, fmt.Errorf("multiple workspace restore artifacts")
			}
			thinPackArtifact = art
		} else {
			nonThinPackArtifacts = append(nonThinPackArtifacts, art)
		}
	}

	if req.WorkspaceManaged && req.RestoreArtifact != nil && thinPackArtifact == nil {
		return zero, nil, fmt.Errorf("workspace restore artifact missing")
	}
	// Call Restore with full context (includes WorktreePath)
	phase = "restore_git_state"
	if err := controller.Restore(ctx, fullContext, thinPackArtifact); err != nil {
		if ctx.Err() == nil && resourceretry.CreationFailure(err) {
			return zero, nil, resourceretry.Restart("preparation_diagnostic", "preparation")
		}
		return zero, nil, err
	}
	// Persist observations separately from GitResult: observing a floating ref
	ctx = fullContext.BaseContext(ctx)
	// must not pin subsequent execution, but inspection needs the exact checkout.
	observedHead, observeErr := common.HeadCommit(ctx, fullContext.WorktreePath, fullContext.Workspace.HasEmptyBase(fullContext.ResolvedBaseHash, fullContext.ParentHash))
	if observeErr != nil {
		if ctx.Err() == nil && resourceretry.CreationFailure(observeErr) {
			return zero, nil, resourceretry.Restart("preparation_diagnostic", "preparation")
		}
		return zero, nil, observeErr
	}
	before := coretask.WorkspaceState{Repository: fullContext.BaseRepo, Cell: fullContext.GetWorkspaceCellName(), BaseRef: fullContext.BaseRef, BaseCommit: fullContext.ResolvedBaseHash, HeadCommit: observedHead, EmptyBase: fullContext.Workspace.HasEmptyBase(fullContext.ResolvedBaseHash, fullContext.ParentHash)}
	if fullContext.Workspace != nil {
		before.ScopeID = fullContext.Workspace.ScopeID
	}
	if resume := req.Continuation; resume != nil && (before.HeadCommit != resume.Checkout.HeadCommit || before.BaseCommit != resume.Checkout.BaseCommit || before.EmptyBase != resume.Checkout.EmptyBase) {
		return zero, nil, fmt.Errorf("restored checkout does not match extension EAGAIN state")
	}
	defer func() {
		if resourceretry.Is(err) {
			return
		}
		output.WorkspaceBefore = &before
		if req.Const || output.GitResult != (contextual.GitCommitContext{}) {
			after := before
			after.BaseCommit = fullContext.ResolvedBaseHash
			if output.GitResult.PersistHash != "" {
				after.HeadCommit = output.GitResult.PersistHash
			}
			after.EmptyBase = after.BaseCommit == "" && before.EmptyBase
			output.WorkspaceAfter = &after
		}
	}()
	opCtx := ctx
	finishWorkspace(nil, false)
	if prepare != nil {
		phase = "prepare_packages"
		opCtx, err = prepare(ctx, fullContext)
		if err != nil {
			return zero, nil, err
		}
	}
	phase = "prepare_op_input"
	// Check confirmations before task-time Git references can become actual
	// restored hashes. An older compiler must not turn defaults into consent.
	if err := ops.ValidateDeclaredOpInputType(reg.Step.InputType, req.Input, false); err != nil {
		return zero, nil, err
	}
	if req.Const && (reg.Metadata.Type == "rebase" || reg.Metadata.Type == "thinpackrebase") {
		if _, adoption := req.Input["resolution"]; adoption {
			return zero, nil, fmt.Errorf("resolved-tree adoption requires workspace persistence; const operations discard changes")
		}
	}

	hasGitExecutionReference := containsGitExecutionReference(req.Input)
	if hasGitExecutionReference {
		headHash, err := common.HeadCommit(ctx, fullContext.WorktreePath, fullContext.Workspace.HasEmptyBase(fullContext.ResolvedBaseHash, fullContext.ParentHash))
		if err != nil {
			return zero, nil, err
		}
		replacements[contextual.GitExecutionBaseSentinel] = fullContext.ResolvedBaseHash
		replacements[contextual.GitExecutionHeadSentinel] = headHash
	}

	// CRITICAL: Hydrate sentinel values in input with actual worktree path
	// Templates like {{ environment.worktree_path }} resolved to sentinel at compile time
	// Now replace with real local path
	finishInput := metricsruntime.Component(ctx, "input", "none")
	defer func() { finishInput(err, false) }()
	hydratedInput := replaceSentinels(req.Input, replacements)
	hydratedInput = replaceSentinels(hydratedInput, defaultOpReplacements)
	if process.ContainsOpVisibleSentinel(hydratedInput) {
		return zero, nil, fmt.Errorf("op-visible path resolution failed: operation %q does not support context.environment.op.*", reg.Metadata.Type)
	}

	protectedEnv := jobcontext.EnvForCurrent(currentJob)
	allocationJSON, err := json.Marshal(execution.CurrentEnvironment(opCtx))
	if err != nil {
		return zero, nil, err
	}
	protectedEnv[execution.AllocationEnv] = string(allocationJSON)
	protectedEnv[extensionwait.CapabilityEnv] = "0"
	if process.CheckedTreeCleanupSupported {
		protectedEnv[extensionwait.CapabilityEnv] = "1"
	}
	protectedEnv["C2J_WORKSPACE_CELL_NAME"] = req.GitTaskContext.GetWorkspaceCellName()
	protectedEnv[jobcontext.ChildJobLabelTokenEnv] = ""
	if req.GitTaskContext.Workspace != nil {
		protectedEnv["C2J_WORKSPACE_SCOPE_ID"] = req.GitTaskContext.Workspace.ScopeID
	}
	var broker *childbroker.Server
	if currentJob.HasJob() {
		submitter, _ := jobTool.(leaseChildJobSubmitter)
		broker, err = childbroker.Start(ctx, childbroker.Options{
			Current:   currentJob,
			Workspace: &workspacesubmit.Source{Git: *fullContext.GlobalGitTaskContext, Worktree: worktreePath, Artifact: thinPackArtifact, RestoreArtifact: req.RestoreArtifact},
			Submitter: submitter,
			Self:      invocationSelf(opCtx, currentJob, operationPaths, *fullContext.GlobalGitTaskContext, submitter != nil),
		})
		if err != nil {
			return zero, nil, fmt.Errorf("start child job broker: %w", err)
		}
		defer func() {
			if closeErr := broker.Close(); closeErr != nil && (extensionwait.IsDiscard(err) || resourceretry.Is(err) || (req.capture != nil && req.capture.request.Valid())) {
				err = errors.Join(err, errors.New("restart control broker cleanup failed"))
			}
		}()
		ctx = childbroker.WithLocalSubmitter(ctx, broker)
		opCtx = childbroker.WithLocalSubmitter(opCtx, broker)
		protectedEnv = jobcontext.MergeProtectedEnv(protectedEnv, broker.Env())
		if grant := joblabelscope.ExtensionGrant(opCtx); grant.Edit != nil && extensionHasNoEnvOverride(hydratedInput) {
			opCtx = joblabelscope.WithLaunch(opCtx, func(call context.Context, selector string) (map[string]string, func(), error) {
				if selector != grant.Selector {
					return nil, nil, jobdb.ErrLeasePermissionDenied
				}
				return broker.BeginLabelSession(call, grant.Edit)
			})
		}
	}

	// Build OpDependencies with WorktreePath and filtered artifacts (thin pack hidden from operation)
	db := deps.Database()
	if tx, ok := jobdb.TxFromCtx(ctx); ok && tx != nil {
		db = tx
	}
	opDeps := ops.NewOpDependenciesBuilder().
		WithObjects(objectStore).
		WithArtifacts(nonThinPackArtifacts).
		WithJobTool(jobTool).
		WithDatabase(db).
		WithWorkflowControl(deps.WorkflowControl()).
		WithOperationPaths(operationPaths).
		WithGitContext(ops.GitExecutionContext{
			Const:     req.Const,
			Workspace: fullContext.Workspace, CellResolution: fullContext.CellResolution, RestoreArtifact: req.RestoreArtifact,
			BaseRepo:         fullContext.GetBaseRepo(),
			BaseRef:          fullContext.GetBaseRef(),
			ResolvedBaseHash: fullContext.GetResolvedBaseHash(),
			RecipeSourceRepo: fullContext.GetRecipeSourceRepo(),
			RecipeSourceRef:  fullContext.GetRecipeSourceRef(),
			PersistHash:      fullContext.GetPersistHash(),
			ParentHash:       fullContext.GetParentHash(),
			CellName:         fullContext.GetCellName(),
			GitAuthor:        fullContext.GetGitAuthor(),
			NodePath:         fullContext.GetNodePath(),
			InvokeSeq:        fullContext.GetInvokeSeq(),
			InvokeHash:       req.GitTaskContext.InvokeHash,
			WorktreePath:     fullContext.WorktreePath,
		}).
		WithCurrentJobContext(currentJob).
		WithProtectedEnv(protectedEnv).
		WithWorktreePath(fullContext.WorktreePath).
		Build()

	// Ensure artifacts are collected on both success and failure paths
	defer func() {
		artifacts := opDeps.GetOutputArtifacts()
		outputArtifacts = append(outputArtifacts, artifacts...)
	}()

	// Materialize only the transient invocation, after all durable input handling.
	session := secrets.FromContext(ctx)
	hasOmission := secrets.HasOmission(hydratedInput)
	transient, unsetEnv, secretErr := secrets.MaterializeInputWithUnsetEnv(session, reg.Step.InputType, hydratedInput)
	if secretErr != nil {
		return zero, nil, secretErr
	}
	hydratedInput, _ = transient.(map[string]interface{})
	if err := ops.ValidateDeclaredOpInputType(reg.Step.InputType, hydratedInput, false); err != nil {
		return zero, nil, session.Error(err)
	}
	if hasOmission || hasGitExecutionReference {
		if err := ops.ValidateMaterializedOpInputType(reg.Step.InputType, hydratedInput); err != nil {
			return zero, nil, session.Error(err)
		}
	}
	// Protected runner metadata retains precedence over user-supplied env.
	var unset []string
	for _, name := range unsetEnv {
		if _, protected := protectedEnv[name]; !protected && name != extensioneagain.CapabilityEnv && name != extensioneagain.ResumeEnv && name != extensioneagain.TimedCapabilityEnv {
			unset = append(unset, name)
		}
	}
	opCtx = process.WithUnsetEnv(opCtx, unset)
	// Execute operation with HYDRATED input (sentinels replaced)
	phase = "invoke_op"
	if err := opCtx.Err(); err != nil {
		return zero, nil, err
	}
	var inboxCaptureErr error
	if req.capture != nil {
		req.capture.inbox, inboxCaptureErr = snapshotContinuationFiles(opCtx, inbox, inboxName, false)
	}
	finishInput(nil, false)
	metricsruntime.Execution(opCtx)
	logger.Debug("Op body started", "event", "op.body.started")
	outputData, stepErr := reg.Step.Invoke(opDeps, opCtx, hydratedInput)
	var timedControl *extensioneagain.TimedControl
	if errors.As(stepErr, &timedControl) {
		if stepErr != timedControl || req.timed == nil || req.capture == nil {
			return zero, nil, fmt.Errorf("timed extension EAGAIN did not complete cleanly: %w", stepErr)
		}
		if stop := context.Cause(opCtx); stop != nil {
			return zero, nil, stop
		}
		if inboxCaptureErr != nil {
			return zero, nil, fmt.Errorf("record timed extension EAGAIN inbox: %w", inboxCaptureErr)
		}
		request := extensioneagain.Request{Version: extensioneagain.Version, Mode: timedControl.Request.Mode, NextInputs: timedControl.Request.NextInputs}
		if err := validateContinuationInputs(request, workDir, secrets.FromContext(opCtx)); err != nil {
			return zero, nil, err
		}
		if req.timed.Previous == nil {
			original := req
			original.capture = &continuationCapture{inbox: req.capture.inbox}
			req.capture.original = original.capture
			if err := captureContinuation(opCtx, controller, fullContext, before, thinPackArtifact, outbox, original, extensioneagain.Request{Version: extensioneagain.Version, Mode: extensioneagain.Abandon}); err != nil {
				return zero, nil, err
			}
		}
		if request.Mode == extensioneagain.Persist {
			if err := captureContinuation(opCtx, controller, fullContext, before, thinPackArtifact, outbox, req, request); err != nil {
				return zero, nil, err
			}
		}
		req.capture.timed, req.capture.request = &timedControl.Request, request
		return zero, nil, nil
	}
	var expired *extensioneagain.AdmissionExpired
	if errors.As(stepErr, &expired) || errors.Is(stepErr, extensioneagain.ErrEarlyAdmission) {
		return zero, nil, stepErr
	}
	var continuation *extensioneagain.Control
	if errors.As(stepErr, &continuation) {
		if stepErr != continuation || req.capture == nil {
			return zero, nil, fmt.Errorf("extension EAGAIN did not complete cleanly: %w", stepErr)
		}
		if err := opCtx.Err(); err != nil {
			return zero, nil, err
		}
		if inboxCaptureErr != nil {
			return zero, nil, fmt.Errorf("record extension EAGAIN inbox: %w", inboxCaptureErr)
		}
		if err := validateContinuationInputs(continuation.Request, workDir, secrets.FromContext(opCtx)); err != nil {
			return zero, nil, err
		}
		if err := captureContinuation(opCtx, controller, fullContext, before, thinPackArtifact, outbox, req, continuation.Request); err != nil {
			return zero, nil, err
		}
		return zero, nil, nil
	}
	if resourceretry.Is(stepErr) {
		if stop := context.Cause(opCtx); stop != nil {
			return zero, nil, stop
		}
		return zero, nil, stepErr
	}
	if extensionwait.IsDiscard(stepErr) || execution.IsRequired(stepErr) {
		return zero, nil, stepErr
	}
	phase = "process_op_output"
	// Save safe failure metadata before fail-closed redaction can discard an
	// unsafe cause chain. Never retain that chain merely for its diagnostics.
	var diagnostic interface{ FailureAttributes() map[string]any }
	if errors.As(stepErr, &diagnostic) {
		attrs := diagnostic.FailureAttributes()
		if err := session.CheckOutput(attrs); err != nil {
			return zero, nil, err
		}
		defer func() {
			if err != nil {
				output.FailureAttrs = attrs
			}
		}()
	}
	stepErr = session.Error(stepErr)
	if err := session.CheckOutput(outputData); err != nil {
		return zero, nil, err
	}
	outputRefs, objectErr := objects.Collect(outputData)
	if objectErr == nil {
		for _, ref := range outputRefs {
			if jobTool == nil || ref.TenantID != jobTool.GetJobKey().TenantId {
				objectErr = fmt.Errorf("output object belongs to another tenant")
				break
			}
		}
	}
	if objectErr != nil {
		stepErr = errors.Join(stepErr, fmt.Errorf("invalid object output: %w", objectErr))
	}

	defer func() {
		if source, ok := opDeps.(interface {
			NextTaskAlternate() *jobworkflow.TaskAlternateAfter
		}); ok {
			output.NextTaskAlternate = source.NextTaskAlternate()
		}
		if source, ok := opDeps.(interface {
			ExecutionRequirements() *execution.Requirements
		}); ok {
			output.Execution = source.ExecutionRequirements()
		}
	}()
	nextTask := reg.NextTaskType
	if override, ok := opDeps.(nextTaskOverride); ok {
		if overrideValue, set := override.NextTaskType(); set {
			nextTask = overrideValue
		}
	}
	startedJobs := jobcontext.StartedJobsContext{}
	if broker != nil {
		startedJobs = broker.StartedJobs()
	}
	if reporter, ok := jobTool.(interface {
		StartedJobs() jobcontext.StartedJobsContext
	}); ok {
		var mergeErr error
		startedJobs, mergeErr = MergeStartedJobs(startedJobs, reporter.StartedJobs())
		stepErr = errors.Join(stepErr, mergeErr)
	}
	listedJobs, collectErr := collectStartedJobs(ctx, deps.WorkflowControl(), currentJob)
	if collectErr != nil {
		stepErr = errors.Join(stepErr, fmt.Errorf("collect started jobs: %w", collectErr))
	} else {
		var mergeErr error
		startedJobs, mergeErr = MergeStartedJobs(startedJobs, listedJobs)
		stepErr = errors.Join(stepErr, mergeErr)
	}
	if err := filepath.WalkDir(outbox, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(outbox, path)
		if err != nil {
			return err
		}
		if req.WorkspaceManaged && (rel == gitstate.ThinPackArtifactName || rel == "diff_from_parent.diff" || rel == "diff_from_base.diff") {
			return fmt.Errorf("outbox name %q is reserved for workspace snapshots", rel)
		}
		artifact, err := jobdb.NewArtifactFromFile(rel, path)
		if err != nil {
			return err
		}
		outputArtifacts = append(outputArtifacts, artifact)
		return nil
	}); err != nil {
		if stepErr != nil {
			return ActivityInvocationOutput{
				OpOutput:     outputData,
				NextTask:     nextTask,
				ArtifactRefs: opDeps.GetExternalArtifacts(),
				Jobs:         startedJobs,
			}, outputArtifacts, errors.Join(stepErr, fmt.Errorf("collect outbox artifacts: %w", err))
		}
		return zero, outputArtifacts, err
	}

	if req.Const {
		if thinPackArtifact != nil {
			outputArtifacts = append(outputArtifacts, thinPackArtifact)
		}
		output = ActivityInvocationOutput{
			OpOutput:     outputData,
			GitResult:    unchangedGitResult(incomingGitContext),
			NextTask:     nextTask,
			ArtifactRefs: opDeps.GetExternalArtifacts(),
			Jobs:         startedJobs,
		}
		if stepErr != nil {
			return output, outputArtifacts, stepErr
		}
		return output, outputArtifacts, nil
	}

	rebasedBase := ""
	if source, ok := opDeps.(interface{ WorkspaceBase() string }); ok && stepErr == nil {
		rebasedBase = source.WorkspaceBase()
		if rebasedBase != "" {
			if err := fullContext.PinBase(ctx, rebasedBase); err != nil {
				return zero, outputArtifacts, err
			}
			fullContext.ParentHash = rebasedBase
			fullContext.ResolvedBaseHash = rebasedBase
			// Persist just the pending commits on top of the new base.
			fullContext.PersistHash = rebasedBase
		}
	}

	// Call PersistWithDiffs with full context
	persistOutput, persistArtifacts, err := controller.PersistWithDiffs(ctx, fullContext)
	if err != nil {
		if stepErr != nil {
			return ActivityInvocationOutput{
				OpOutput:     outputData,
				NextTask:     nextTask,
				ArtifactRefs: opDeps.GetExternalArtifacts(),
				Jobs:         startedJobs,
			}, outputArtifacts, errors.Join(stepErr, fmt.Errorf("persist workspace changes: %w", err))
		}
		return zero, outputArtifacts, err
	}

	gitResult := currentGitResult(fullContext)

	// Handle artifact pass-through logic
	if persistOutput != nil && persistOutput.HasChanges {
		// PersistWithDiffs created artifacts (changes were made)
		// Append all artifacts (thin pack + diffs) to output
		outputArtifacts = append(outputArtifacts, persistArtifacts...)
		if err := fullContext.PinBase(ctx, fullContext.ParentHash); err != nil {
			return zero, outputArtifacts, errors.Join(stepErr, err)
		}
	} else if rebasedBase != "" {
		// A refresh with no pending commits still commits to this exact base.
		// It needs no snapshot: the base is available from the repository.
		gitResult = contextual.GitCommitContext{PersistHash: rebasedBase, ParentHash: rebasedBase}
	} else {
		// Preserve input git state for unchanged tasks so hash-mode never regresses to ref-mode.
		gitResult = unchangedGitResult(incomingGitContext)
		if thinPackArtifact != nil {
			// No changes, but we had an input thin pack - pass through the SAME artifact
			// This avoids re-uploading; SWF can reuse the existing artifact
			outputArtifacts = append(outputArtifacts, thinPackArtifact)
			if req.Continuation != nil {
				gitResult = contextual.GitCommitContext{PersistHash: before.HeadCommit, ParentHash: before.BaseCommit}
			}
		}
	}

	output = ActivityInvocationOutput{
		OpOutput:     outputData,
		GitResult:    gitResult,
		NextTask:     nextTask,
		ArtifactRefs: opDeps.GetExternalArtifacts(),
		Jobs:         startedJobs,
	}
	if stepErr != nil {
		return output, outputArtifacts, stepErr
	}
	return output, outputArtifacts, nil
}

func extensionHasNoEnvOverride(input map[string]interface{}) bool {
	switch env := input["env"].(type) {
	case nil:
		return true
	case map[string]interface{}:
		return len(env) == 0
	case map[string]string:
		return len(env) == 0
	default:
		return false
	}
}

// replaceSentinels recursively walks the input map and replaces sentinel values with actual worktree path
func replaceSentinels(input map[string]interface{}, replacements map[string]string) map[string]interface{} {
	result := make(map[string]interface{})
	for k, v := range input {
		result[replaceValue(k, replacements)] = replaceSentinelValue(v, replacements)
	}
	return result
}

func replaceValue(val string, replacements map[string]string) string {
	if replacement, exists := replacements[val]; exists {
		return replacement
	}
	for sentinel, replacement := range replacements {
		if strings.Contains(val, sentinel) {
			val = strings.ReplaceAll(val, sentinel, replacement)
		}
	}
	return val
}

// replaceSentinelValue handles different types recursively
func replaceSentinelValue(value interface{}, replacements map[string]string) interface{} {
	switch v := value.(type) {
	case string:
		return replaceValue(v, replacements)
	case map[string]interface{}:
		return replaceSentinels(v, replacements)
	case []interface{}:
		result := make([]interface{}, len(v))
		for i, item := range v {
			result[i] = replaceSentinelValue(item, replacements)
		}
		return result
	default:
		return v
	}
}

func indexArtifactsByKey(artifacts []jobdb.Artifact) map[string]jobdb.Artifact {
	index := make(map[string]jobdb.Artifact, len(artifacts))
	for _, artifact := range artifacts {
		key, err := artifact.ArtifactKey()
		if err != nil {
			continue
		}
		index[artifactKeyIdentity(key)] = artifact
	}
	return index
}

func materializeArtifactBindings(ctx context.Context, inbox string, bindings map[string]recipeartifacts.Ref, artifactsByKey map[string]jobdb.Artifact) error {
	for name, artifactRef := range bindings {
		if err := validateBindingName(name); err != nil {
			return fmt.Errorf("invalid artifact binding %q: %w", name, err)
		}

		if key, ok := artifactRef.StoredKey(); ok {
			artifact, found := artifactsByKey[artifactKeyIdentity(key)]
			if !found {
				return fmt.Errorf("artifact binding %q refers to missing artifact %s", name, artifactKeyIdentity(key))
			}
			if err := materializeStoredArtifactBinding(ctx, inbox, name, artifact); err != nil {
				return fmt.Errorf("artifact binding %q save failed: %w", name, err)
			}
			continue
		}
		if artifactRef.Kind == recipeartifacts.RefKindValue {
			data, err := artifactRef.ValueBytes()
			if err != nil {
				return fmt.Errorf("artifact binding %q: %w", name, err)
			}
			if err := materializeStoredArtifactBinding(ctx, inbox, name, jobdb.NewArtifactFromBytes(artifactRef.NameValue(), data)); err != nil {
				return fmt.Errorf("artifact binding %q: %w", name, err)
			}
			continue
		}

		if artifactRef.External != nil {
			if err := materializeExternalArtifactBinding(ctx, inbox, name, artifactRef); err != nil {
				return fmt.Errorf("artifact binding %q materialization failed: %w", name, err)
			}
			continue
		}

		return fmt.Errorf("artifact binding %q has unsupported ref kind %q", name, artifactRef.Kind)
	}
	return nil
}

func materializeStoredArtifactBinding(ctx context.Context, inbox string, name string, artifact jobdb.Artifact) error {
	destPath, err := bindingDestination(inbox, name, artifact.Name())
	if err != nil {
		return fmt.Errorf("invalid destination: %w", err)
	}
	if err := ensureDestinationAbsent(destPath); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return fmt.Errorf("mkdir failed: %w", err)
	}
	if err := artifact.SaveToFile(ctx, destPath); err != nil {
		return err
	}
	return nil
}

func materializeExternalArtifactBinding(ctx context.Context, inbox string, name string, artifactRef recipeartifacts.Ref) error {
	if artifactRef.External == nil {
		return fmt.Errorf("missing external payload")
	}
	parsed, err := url.Parse(artifactRef.External.URL)
	if err != nil {
		return fmt.Errorf("parse url: %w", err)
	}

	switch parsed.Scheme {
	case "file":
		return materializeFileURLBinding(inbox, name, artifactRef, parsed)
	case "http", "https":
		return materializeHTTPBinding(ctx, inbox, name, artifactRef, parsed.String())
	default:
		return fmt.Errorf("unsupported url scheme %q", parsed.Scheme)
	}
}

func materializeFileURLBinding(inbox string, name string, artifactRef recipeartifacts.Ref, parsed *url.URL) error {
	sourcePath := parsed.Path
	if sourcePath == "" {
		return fmt.Errorf("file url path cannot be empty")
	}
	info, err := os.Stat(sourcePath)
	if err != nil {
		return err
	}

	if info.IsDir() {
		destRoot, err := expandedBindingDestination(inbox, name)
		if err != nil {
			return err
		}
		if err := ensureDestinationAbsent(destRoot); err != nil {
			return err
		}
		return copyDirectory(sourcePath, destRoot)
	}

	if artifactRef.External.Expand {
		destRoot, err := expandedBindingDestination(inbox, name)
		if err != nil {
			return err
		}
		if err := ensureDestinationAbsent(destRoot); err != nil {
			return err
		}
		return extractArchive(sourcePath, destRoot)
	}

	destPath, err := bindingDestination(inbox, name, artifactRef.NameValue())
	if err != nil {
		return err
	}
	if err := ensureDestinationAbsent(destPath); err != nil {
		return err
	}
	return copyFile(sourcePath, destPath)
}

func materializeHTTPBinding(ctx context.Context, inbox string, name string, artifactRef recipeartifacts.Ref, sourceURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	if artifactRef.External != nil && artifactRef.External.Expand {
		tmpDir, err := os.MkdirTemp(workerscratch.TempDir(ctx), "external-artifact-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpDir)

		tmpPath := filepath.Join(tmpDir, archiveTempName(artifactRef, sourceURL))
		if err := copyReaderToFile(resp.Body, tmpPath); err != nil {
			return err
		}

		destRoot, err := expandedBindingDestination(inbox, name)
		if err != nil {
			return err
		}
		if err := ensureDestinationAbsent(destRoot); err != nil {
			return err
		}
		return extractArchive(tmpPath, destRoot)
	}

	destPath, err := bindingDestination(inbox, name, artifactRef.NameValue())
	if err != nil {
		return err
	}
	if err := ensureDestinationAbsent(destPath); err != nil {
		return err
	}
	return copyReaderToFile(resp.Body, destPath)
}

func archiveTempName(artifactRef recipeartifacts.Ref, rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err == nil {
		if base := path.Base(parsed.Path); base != "" && base != "." && base != "/" {
			return base
		}
	}
	name := strings.TrimSpace(artifactRef.NameValue())
	if name == "" {
		return "artifact.bin"
	}
	return name
}

func copyReaderToFile(r io.Reader, destPath string) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	f, err := os.Create(destPath)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(f, r); err != nil {
		return err
	}
	return nil
}

func copyFile(sourcePath string, destPath string) error {
	in, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer in.Close()
	return copyReaderToFile(in, destPath)
}

func copyDirectory(sourceRoot string, destRoot string) error {
	if err := os.MkdirAll(destRoot, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(sourceRoot, func(current string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(sourceRoot, current)
		if err != nil {
			return err
		}
		target := filepath.Join(destRoot, rel)
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFile(current, target)
	})
}

func extractArchive(sourcePath string, destRoot string) error {
	lower := strings.ToLower(sourcePath)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return extractZip(sourcePath, destRoot)
	case strings.HasSuffix(lower, ".tar"):
		return extractTarArchive(sourcePath, destRoot)
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return extractTarGzArchive(sourcePath, destRoot)
	default:
		return fmt.Errorf("unsupported archive format: %s", filepath.Base(sourcePath))
	}
}

func extractZip(sourcePath string, destRoot string) error {
	r, err := zip.OpenReader(sourcePath)
	if err != nil {
		return err
	}
	defer r.Close()

	if err := os.MkdirAll(destRoot, 0o755); err != nil {
		return err
	}
	for _, file := range r.File {
		target, err := archiveTargetPath(destRoot, file.Name)
		if err != nil {
			return err
		}
		if file.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		rc, err := file.Open()
		if err != nil {
			return err
		}
		err = copyReaderToFile(rc, target)
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func extractTarArchive(sourcePath string, destRoot string) error {
	f, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer f.Close()
	return extractTarStream(f, destRoot)
}

func extractTarGzArchive(sourcePath string, destRoot string) error {
	f, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gzr.Close()
	return extractTarStream(gzr, destRoot)
}

func extractTarStream(r io.Reader, destRoot string) error {
	if err := os.MkdirAll(destRoot, 0o755); err != nil {
		return err
	}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target, err := archiveTargetPath(destRoot, hdr.Name)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := copyReaderToFile(tr, target); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported tar entry type %d", hdr.Typeflag)
		}
	}
}

func archiveTargetPath(destRoot string, entryName string) (string, error) {
	cleanName := filepath.Clean(entryName)
	if cleanName == "." || cleanName == "" {
		return destRoot, nil
	}
	target := filepath.Clean(filepath.Join(destRoot, cleanName))
	if !strings.HasPrefix(target, destRoot+string(filepath.Separator)) && target != destRoot {
		return "", fmt.Errorf("archive entry escapes destination")
	}
	return target, nil
}

func ensureDestinationAbsent(destPath string) error {
	if _, err := os.Stat(destPath); err == nil {
		return fmt.Errorf("would overwrite %s", destPath)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat failed: %w", err)
	}
	return nil
}

func validateBindingName(name string) error {
	if name == "" {
		return fmt.Errorf("name cannot be empty")
	}
	if filepath.IsAbs(name) {
		return fmt.Errorf("name must be relative")
	}
	for _, segment := range splitPathSegments(name) {
		if segment == ".." {
			return fmt.Errorf("name must not contain '..' segments")
		}
	}
	return nil
}

func bindingDestination(inbox, name, artifactName string) (string, error) {
	if hasTrailingSlash(name) {
		trimmed := strings.TrimRight(name, "/\\")
		if trimmed == "" {
			return "", fmt.Errorf("name cannot be root")
		}
		name = filepath.Join(trimmed, artifactName)
	}
	destPath := filepath.Clean(filepath.Join(inbox, name))
	if !strings.HasPrefix(destPath, inbox+string(filepath.Separator)) && destPath != inbox {
		return "", fmt.Errorf("destination escapes inbox")
	}
	return destPath, nil
}

func expandedBindingDestination(inbox string, name string) (string, error) {
	trimmed := strings.TrimRight(name, "/\\")
	if trimmed == "" {
		return "", fmt.Errorf("name cannot be root")
	}
	destPath := filepath.Clean(filepath.Join(inbox, trimmed))
	if !strings.HasPrefix(destPath, inbox+string(filepath.Separator)) && destPath != inbox {
		return "", fmt.Errorf("destination escapes inbox")
	}
	return destPath, nil
}

func splitPathSegments(name string) []string {
	return strings.FieldsFunc(name, func(r rune) bool {
		return r == '/' || r == '\\'
	})
}

func hasTrailingSlash(name string) bool {
	return strings.HasSuffix(name, "/") || strings.HasSuffix(name, "\\")
}

func artifactKeyIdentity(key jobdb.ArtifactKey) string {
	return fmt.Sprintf("%s:%d:%s", key.JobId, key.TaskOrdinal, key.Name)
}

func containsGitExecutionReference(value any) bool {
	switch v := value.(type) {
	case string:
		return strings.Contains(v, contextual.GitExecutionBaseSentinel) || strings.Contains(v, contextual.GitExecutionHeadSentinel)
	case map[string]any:
		for _, item := range v {
			if containsGitExecutionReference(item) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if containsGitExecutionReference(item) {
				return true
			}
		}
	}
	return false
}
