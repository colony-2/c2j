package runjob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/colony-2/c2j/pkg/executionruntime"
	"github.com/colony-2/c2j/pkg/input/historybridge"
	restartservice "github.com/colony-2/c2j/pkg/jobrestart/service"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/colony-2/c2j/cmd/c2j/internal/c2jops"
	"github.com/colony-2/c2j/cmd/c2j/internal/defaults"
	"github.com/colony-2/c2j/cmd/c2j/internal/jobutil"
	"github.com/colony-2/c2j/cmd/c2j/internal/swfruntime"
	"github.com/colony-2/c2j/pkg/input"
	coreops "github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/c2j/pkg/recipe"
	storylive "github.com/colony-2/c2j/pkg/story/live"
	"github.com/colony-2/c2j/pkg/template"
	"github.com/colony-2/c2j/pkg/template/colonycel"
	"github.com/colony-2/c2j/pkg/worker/compiler"
	workerops "github.com/colony-2/c2j/pkg/worker/ops"
	workerworkflow "github.com/colony-2/c2j/pkg/worker/workflow"
	"github.com/colony-2/jobdb/pkg/jobdb"
	remoteruntime "github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
)

const (
	exitCodeFailure         = 1
	exitCodeWaitTimeout     = 2
	exitCodeInputRequired   = 3
	exitCodeNotRunnable     = 4
	exitCodeInvalidIdentity = 5
)

func Run(ctx context.Context, opts Options) (runErr error) {
	started := time.Now()
	if err := opts.Complete(ctx); err != nil {
		return exitError{code: exitCodeFailure, err: err}
	}
	if err := opts.Validate(); err != nil {
		return exitError{code: exitCodeInvalidIdentity, err: err}
	}

	ctx, health, err := startHealth(ctx, opts, started)
	if err != nil {
		return exitError{code: exitCodeFailure, err: err}
	}
	defer func() { runErr = health.close(runErr) }()
	build := opts.buildDependencies
	if build == nil {
		build = buildDeps
	}
	deps, cleanup, err := build(ctx, opts)
	if err != nil {
		return reportExecutionFailure(ctx, opts, nil, exitError{code: exitCodeFailure, err: err})
	}
	defer cleanup()
	health.attach(deps.executionRuntime)
	defer func() { runErr = reportExecutionFailure(ctx, opts, deps.runtime, runErr) }()

	jobKey := jobdb.JobKey{TenantId: opts.TenantID, JobId: opts.JobID}
	var toolDiskHandoff atomic.Bool
	if deps.executionRuntime != nil {
		deps.executionRuntime.OnToolDiskHandoff = func(key jobdb.JobKey) {
			if key == jobKey {
				toolDiskHandoff.Store(true)
			}
		}
	}
	if err := configureJobLabelEdits(deps.executionRuntime, jobKey, opts); err != nil {
		return exitError{code: exitCodeInvalidIdentity, err: err}
	}
	renderer := newStoryProgressRenderer(opts.Stdout, "cached", !opts.CI && isTerminalWriter(opts.Stdout))

	if err := replayCachedHistory(ctx, deps, jobKey, renderer, opts.Stderr); err != nil {
		return exitError{code: exitCodeFailure, err: err}
	}
	renderer.Flush()
	renderer.SetMode("live")

	deadline := time.Now().Add(opts.WaitTimeout)
	for {
		liveRecorder := storylive.NewRecorder(storylive.Options{
			JobKey:   jobKey,
			OnChange: renderer.Render,
		})
		liveWorker := newStoryJobWorker(deps, liveRecorder)

		runnable, err := jobworkflow.GetJobForRun(ctx, deps.runtime, jobworkflow.GetJobForRunRequest{
			ConsumerVersions: compiler.ExecutionConsumerVersions(nil),
			JobKey:           jobKey,
			JobWorker:        liveWorker,
			TaskWorkers:      deps.taskWorkers,
			WorkerID:         opts.WorkerID,
			LeaseDuration:    opts.LeaseDuration,
			AwaitThreshold:   opts.AwaitThreshold,
			Logger:           slog.Default(),
		})
		if err != nil {
			return exitError{code: exitCodeFailure, err: err}
		}

		if outcome, ok := runnable.Outcome(); ok {
			if event, err := compiler.ExecutionHandoffFromOutcome(outcome); err != nil {
				return exitError{code: exitCodeFailure, err: err}
			} else if event != nil {
				return json.NewEncoder(opts.Stdout).Encode(event)
			}
			wait, err := handleOutcome(ctx, opts, deps, jobKey, outcome, deadline)
			if err != nil {
				return err
			}
			if !wait {
				return nil
			}
			continue
		}

		outcome, err := runnable.Run(liveRecorder.Observer())
		liveRecorder.CloseNotifications()
		renderer.Render(liveRecorder.Finalize(err))
		renderer.Flush()
		if err != nil {
			return exitError{code: exitCodeFailure, err: err}
		}
		if outcome.Status == jobworkflow.JobRunSuspended && toolDiskHandoff.Load() {
			return writeSuspendedOutcome(opts.Stdout, jobKey, outcome)
		}
		if event, err := compiler.ExecutionHandoffFromOutcome(outcome); err != nil {
			return exitError{code: exitCodeFailure, err: err}
		} else if event != nil {
			return json.NewEncoder(opts.Stdout).Encode(event)
		}

		wait, err := handleOutcome(ctx, opts, deps, jobKey, outcome, deadline)
		if err != nil {
			return err
		}
		if !wait {
			return nil
		}
	}
}

func configureJobLabelEdits(runtime *executionruntime.Runtime, job jobdb.JobKey, opts Options) error {
	if opts.AllowJobLabelNode == "" && opts.AllowJobLabelExtension == "" {
		return nil
	}
	if opts.AllowJobLabelExtension == "" {
		return runtime.ConfigureJobLabelEdits(job, opts.AllowJobLabelNode, "")
	}
	node, selector, found := strings.Cut(opts.AllowJobLabelExtension, "=")
	if !found || selector == "" || opts.AllowJobLabelNode != "" {
		return fmt.Errorf("use exactly one job label grant; extension grants require NODE=PINNED_GIT_SELECTOR")
	}
	return runtime.ConfigureJobLabelEdits(job, node, selector)
}

type runnerDeps struct {
	importLease      func(context.Context, remoteruntime.LeaseCapability) (jobdb.RenewableExecutionLease, error)
	executionRuntime *executionruntime.Runtime
	runtime          jobdb.ConsumerRuntime
	engine           jobworkflow.Engine
	taskWorkers      []jobworkflow.TaskWorker
	celProvider      template.CELOptionsProvider
	rootResolver     compiler.RecipeSourceResolver
	inputRuntime     *input.Runtime
	stopRegistry     func()
	stopRuntime      func() error
}

func buildDeps(ctx context.Context, opts Options) (*runnerDeps, func(), error) {
	policy, err := defaults.ExecutionBasePolicy(opts.SWFURL, opts.TenantID, nil)
	if err != nil {
		return nil, nil, err
	}
	handle, err := swfruntime.OpenWorker(ctx, opts.SWFURL, opts.TenantID)
	if err != nil {
		return nil, nil, fmt.Errorf("open JobDB runtime: %w", err)
	}
	ready := false
	var activityRegistry *workerops.ActivityRegistry
	defer func() {
		if !ready {
			_ = handle.Cleanup()
			if activityRegistry != nil {
				activityRegistry.Close()
			}
		}
	}()

	c2jops.Register()

	recipeSourceResolver, stopRegistry, err := jobutil.BuildRecipeSourceResolver()
	if err != nil {
		return nil, nil, err
	}

	ctl := &workerworkflow.SWFWorkflowControl{
		Engine:                        handle.Engine,
		PreferRuntimeRecipeResolution: true,
	}
	serviceDeps := coreops.NewServiceDepsBuilder().WithWorkflowControl(ctl).Build()

	activityRegistry, err = workerops.NewActivityRegistry()
	if err != nil {
		if stopRegistry != nil {
			stopRegistry()
		}
		return nil, nil, fmt.Errorf("create activity registry: %w", err)
	}
	activityRegistry.SetDependencies(serviceDeps)

	celProvider := colonycel.NewBuilder(colonycel.Options{})
	workset, err := compiler.NewRecipeWorkerWithOptions(serviceDeps, activityRegistry, compiler.RecipeJobWorkerOptions{
		CELOptionsProvider: celProvider,
		RootSourceResolver: recipeSourceResolver,
	})
	if err != nil {
		if stopRegistry != nil {
			stopRegistry()
		}
		return nil, nil, fmt.Errorf("create recipe worker: %w", err)
	}
	if err := handle.Engine.RegisterWorkers(workset); err != nil {
		if stopRegistry != nil {
			stopRegistry()
		}
		return nil, nil, fmt.Errorf("register workers: %w", err)
	}

	inputRuntime, err := input.NewRuntime(ctl, nil)
	if err != nil {
		if stopRegistry != nil {
			stopRegistry()
		}
		return nil, nil, err
	}

	deps := &runnerDeps{
		importLease:  handle.ImportLease,
		runtime:      handle.Runtime,
		engine:       handle.Engine,
		taskWorkers:  taskWorkersFromWorkSet(workset),
		celProvider:  celProvider,
		rootResolver: recipeSourceResolver,
		inputRuntime: inputRuntime,
		stopRegistry: stopRegistry,
		stopRuntime:  handle.Cleanup,
	}
	deps.executionRuntime = executionruntime.New(handle.Runtime, opts.Allocation)
	deps.executionRuntime.BaseCatalog = policy
	deps.executionRuntime.InputHistory = historybridge.Factory(handle.Runtime, &workerworkflow.SWFWorkflowControl{Engine: handle.Engine})
	deps.executionRuntime.RestartAPI = &restartservice.Service{Engine: handle.Engine, Tenant: opts.TenantID, Provider: celProvider, Resolver: recipeSourceResolver, Submit: (restartservice.TaskSubmitter{Engine: handle.Engine, Registry: handle.Runtime.(jobdb.JobSchemaRegistry)}).Submit}
	for i, worker := range deps.taskWorkers {
		deps.taskWorkers[i] = deps.executionRuntime.WrapTaskWorker(worker)
	}
	deps.runtime = deps.executionRuntime
	ready = true
	return deps, func() {
		if deps.stopRuntime != nil {
			_ = deps.stopRuntime()
		}
		activityRegistry.Close()
		if deps.stopRegistry != nil {
			deps.stopRegistry()
		}
	}, nil
}

func taskWorkersFromWorkSet(workset *jobworkflow.WorkSet) []jobworkflow.TaskWorker {
	if workset == nil || len(workset.TaskWorkers) == 0 {
		return nil
	}
	taskWorkers := make([]jobworkflow.TaskWorker, 0, len(workset.TaskWorkers))
	for _, taskWorker := range workset.TaskWorkers {
		taskWorkers = append(taskWorkers, taskWorker)
	}
	return taskWorkers
}

func newStoryJobWorker(deps *runnerDeps, recorder *storylive.Recorder, replay ...bool) jobworkflow.JobWorker {
	return compiler.NewRecipeJobWorker(compiler.RecipeJobWorkerOptions{
		Allocation:             deps.executionRuntime.Allocation,
		StageExecution:         deps.executionRuntime.Stage,
		StagePackageAdvice:     deps.executionRuntime.StagePackageAdvice,
		ContinuationRoute:      deps.executionRuntime.ContinuationRoute,
		WrapTaskWorker:         deps.executionRuntime.WrapTaskWorker,
		ReadOnlyReplay:         len(replay) > 0 && replay[0],
		CELOptionsProvider:     deps.celProvider,
		RootSourceResolver:     deps.rootResolver,
		OnRecipeLoaded:         recorder.OnRecipeLoaded,
		OnRecipeSourceResolved: recorder.OnRecipeSourceResolved,
		ExecutorFactory:        recorder.ExecutorFactory(),
	})
}

func replayCachedHistory(ctx context.Context, deps *runnerDeps, jobKey jobdb.JobKey, renderer storyProgressRenderer, stderr io.Writer) error {
	run, err := deps.engine.GetJobRun(ctx, jobdb.GetJobRunRequest{JobKey: jobKey})
	if err != nil {
		if errors.Is(err, jobdb.ErrJobNotFound) {
			return fmt.Errorf("job %s/%s not found", jobKey.TenantId, jobKey.JobId)
		}
		if !jobdb.IsExecutionInfrastructureError(err) {
			fmt.Fprintf(stderr, "warning: unable to inspect prior run history: %v\n", err)
		}
		return nil
	}
	if len(run.Attempts) == 0 {
		return nil
	}

	cachedRecorder := storylive.NewRecorder(storylive.Options{
		JobKey:   jobKey,
		OnChange: renderer.Render,
	})
	replayWorker := newStoryJobWorker(deps, cachedRecorder, true)

	_, err = deps.engine.ReplayJobRun(ctx, jobworkflow.ReplayRunRequest{
		JobKey:    jobKey,
		Observer:  cachedRecorder.Observer(),
		JobWorker: replayWorker,
	})
	renderer.Render(cachedRecorder.Finalize(err))
	renderer.Flush()
	if err == nil {
		return nil
	}

	if errors.Is(err, jobdb.ErrJobNotFound) {
		return fmt.Errorf("job %s/%s not found", jobKey.TenantId, jobKey.JobId)
	}

	var cacheMiss jobworkflow.ReplayCacheMissError
	if errors.As(err, &cacheMiss) {
		return nil
	}
	if strings.Contains(err.Error(), "leaseId is required") || strings.Contains(err.Error(), "lease is required") {
		return nil
	}

	// A replayed compact failure is the expected saved outcome, printed once
	// by the caller. It is not an unavailable-history diagnostic.
	if _, ok := recipe.CompactErrorMessage(err); ok {
		return nil
	}
	if !jobdb.IsExecutionInfrastructureError(err) {
		fmt.Fprintf(stderr, "warning: replay unavailable: %v\n", err)
	}
	return nil
}

func writeSuspendedOutcome(w io.Writer, jobKey jobdb.JobKey, outcome jobworkflow.JobRunOutcome) error {
	return json.NewEncoder(w).Encode(map[string]any{
		"kind": "job_suspended", "job_id": jobKey.JobId, "tenant_id": jobKey.TenantId,
		"outcome": outcome,
	})
}

func handleOutcome(ctx context.Context, opts Options, deps *runnerDeps, jobKey jobdb.JobKey, outcome jobworkflow.JobRunOutcome, deadline time.Time) (bool, error) {
	switch outcome.Status {
	case jobworkflow.JobRunCompleted:
		return false, nil
	case jobworkflow.JobRunFailed:
		jobErr := outcome.JobError
		if jobErr == nil {
			jobErr = fmt.Errorf("job failed")
		}
		return false, exitError{code: exitCodeFailure, err: jobErr}
	case jobworkflow.JobRunSuspended, jobworkflow.JobRunNotLeaseable:
		if outcome.MissingRoute != nil && deps.executionRuntime != nil {
			pending, err := deps.executionRuntime.PendingTimedEAGAIN(ctx, jobKey)
			if err == nil && pending {
				return false, exitError{code: exitCodeNotRunnable, err: fmt.Errorf("[timed_eagain_incompatible] Job %s has a saved timed extension retry but no compatible runner for %s", jobKey.JobId, jobutil.FormatRoute(*outcome.MissingRoute))}
			}
		}
		handled, err := handlePendingInput(ctx, opts, deps.inputRuntime, jobKey)
		if err != nil {
			return false, err
		}
		if handled {
			return true, nil
		}
		if shouldFailNotReady(opts.OnNotReady, outcome) {
			return false, exitError{code: exitCodeNotRunnable, err: fmt.Errorf("job is not runnable: %s", describeBlocking(outcome))}
		}
		if time.Now().After(deadline) {
			return false, exitError{code: exitCodeWaitTimeout, err: fmt.Errorf("timed out waiting: %s", describeBlocking(outcome))}
		}
		fmt.Fprintf(opts.Stdout, "waiting: %s\n", describeBlocking(outcome))
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(opts.PollInterval):
		}
		return true, nil
	default:
		return false, exitError{code: exitCodeFailure, err: fmt.Errorf("unexpected job outcome %s", outcome.Status)}
	}
}

func handlePendingInput(ctx context.Context, opts Options, runtime *input.Runtime, jobKey jobdb.JobKey) (bool, error) {
	details, err := runtime.GetDetails(ctx, jobKey.TenantId, jobKey.JobId)
	if err != nil {
		if errors.Is(err, input.ErrInputNotPending) {
			return false, nil
		}
		return false, exitError{code: exitCodeFailure, err: err}
	}

	switch opts.InputMode {
	case "fail":
		return false, exitError{code: exitCodeInputRequired, err: fmt.Errorf("input required for job %s", jobKey.JobId)}
	case "ops":
		payload := map[string]any{
			"kind":      "input_required",
			"job_id":    jobKey.JobId,
			"tenant_id": jobKey.TenantId,
			"form":      details.Form,
			"blocking":  true,
		}
		if err := json.NewEncoder(opts.Stdout).Encode(payload); err != nil {
			return false, exitError{code: exitCodeFailure, err: err}
		}
		return false, exitError{code: exitCodeInputRequired, err: fmt.Errorf("input required for job %s", jobKey.JobId)}
	default:
		if details.Form.RequestId != nil && *details.Form.RequestId != "" {
			return false, exitError{code: exitCodeInputRequired, err: fmt.Errorf("review or structured input required for job %s; use --input-mode ops to read the form and an input client to respond", jobKey.JobId)}
		}
		resp, err := promptForInput(ctx, opts.Stdin, opts.Stdout, details)
		if err != nil {
			return false, exitError{code: exitCodeFailure, err: err}
		}
		if err := runtime.SubmitResponse(ctx, jobKey.TenantId, jobKey.JobId, resp); err != nil {
			return false, exitError{code: exitCodeFailure, err: err}
		}
		fmt.Fprintf(opts.Stdout, "[live] input submitted for job %s\n", jobKey.JobId)
		return true, nil
	}
}

func shouldFailNotReady(policy string, outcome jobworkflow.JobRunOutcome) bool {
	switch policy {
	case "fail":
		return true
	case "fail-on-lease":
		return outcome.JobStatus != nil && (*outcome.JobStatus == jobdb.JobStatusActive || *outcome.JobStatus == jobdb.JobStatusCrashConcern)
	case "fail-on-pending-jobs":
		return outcome.JobStatus != nil && *outcome.JobStatus == jobdb.JobStatusPendingJobs
	case "fail-on-future":
		return outcome.JobStatus != nil && *outcome.JobStatus == jobdb.JobStatusAwaitingFuture
	case "fail-on-missing-capability":
		return outcome.MissingRoute != nil
	default:
		return false
	}
}

func describeBlocking(outcome jobworkflow.JobRunOutcome) string {
	parts := make([]string, 0, 4)
	if outcome.JobStatus != nil {
		parts = append(parts, "status="+string(*outcome.JobStatus))
	}
	if outcome.MissingRoute != nil {
		parts = append(parts, "missing_route="+jobutil.FormatRoute(*outcome.MissingRoute))
	}
	if outcome.BlockingWait != nil {
		parts = append(parts, "wait_id="+outcome.BlockingWait.WaitID)
		for _, dependency := range outcome.BlockingWait.Dependencies {
			if dependency.Target.JobID != "" {
				parts = append(parts, "job="+dependency.Target.JobID)
			}
		}
	}
	if len(outcome.WaitForJobIDs) > 0 {
		parts = append(parts, "wait_for="+strings.Join(outcome.WaitForJobIDs, ","))
	}
	if outcome.NextRoute != nil {
		parts = append(parts, "next_route="+jobutil.FormatRoute(*outcome.NextRoute))
	}
	if len(parts) == 0 {
		return string(outcome.Status)
	}
	return strings.Join(parts, " ")
}
