package compiler

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/internal/exactjobpairing"
	"github.com/colony-2/c2j/pkg/contextual"
	coreops "github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

type replayedTaskErrors struct{ errors []error }

func (*replayedTaskErrors) OnJobStart(jobworkflow.JobStartEvent)   {}
func (*replayedTaskErrors) OnTaskStart(jobworkflow.TaskStartEvent) {}
func (*replayedTaskErrors) OnJobEnd(jobworkflow.JobEndEvent)       {}
func (seen *replayedTaskErrors) OnTaskEnd(event jobworkflow.TaskEndEvent) {
	if event.Err != nil {
		seen.errors = append(seen.errors, event.Err)
	}
}

func TestExactDependencyFailureRejectsMalformedEnvelopes(t *testing.T) {
	for _, attrs := range []map[string]any{
		{"_jobdb_dependency_failure": map[string]string{"code": "job_dependency_failed", "jobId": "exact"}},
		{"_jobdb_dependency_failure": map[string]string{"code": "goal_failed", "jobId": "exact", "message": "wrong code"}},
		{"_jobdb_goal_failure": map[string]string{"code": "job_dependency_failed", "jobId": "exact", "message": "wrong envelope"}},
	} {
		err, exact := jobdb.DependencyFailureFromAppError(jobdb.AppErrorPayload{Attrs: attrs})
		require.False(t, exact)
		require.NoError(t, err)
	}
}

func TestExactJobCachedDependencyFailure(t *testing.T) {
	backends := []string{"sqlite"}
	if os.Getenv(exactjobpairing.PostgresURL) != "" {
		backends = append(backends, "postgres")
	}
	for _, backend := range backends {
		t.Run(backend, func(t *testing.T) { checkExactJobCachedDependencyFailure(t, backend) })
	}
}

func checkExactJobCachedDependencyFailure(t *testing.T, backend string) {
	ctx := celltest.Context(t.Context())
	endpoint := exactjobpairing.Open(t, backend)
	runtime, tenant := endpoint.Client(t, nil), endpoint.Tenant
	repo := t.TempDir()
	base := workspaceRepo(t, repo, "app")
	celltest.Create(t, runtime, tenant, "app", celltest.Repo(repo))
	target, err := runtime.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{TenantId: tenant, JobID: "exact-failed-job", JobType: "work", Cell: "app", Data: jobdb.NewTaskDataOrPanic(nil)}})
	require.NoError(t, err)
	require.NoError(t, runtime.CancelJob(ctx, jobdb.CancelJobRequest{JobKey: target.JobKey}))
	var taskCalls atomic.Int32
	previousOps := coreops.List()
	t.Cleanup(func() { coreops.Replace(previousOps...) })
	coreops.Register(coreops.NewOp().WithType("exact_job_failure_probe").AddStep("probe", coreops.NewStepWithDeps[struct{}, struct{}](func(deps coreops.OpDependencies, _ context.Context, _ struct{}) (struct{}, error) {
		taskCalls.Add(1)
		if deps.JobTool().GetJobKey().JobId == "historical-consumer" {
			return struct{}{}, &jobdb.AppError{Payload: jobdb.AppErrorPayload{Message: "recorded historical goal failure", Attrs: map[string]any{
				"_jobdb_goal_failure": map[string]any{"code": "goal_failed", "goalId": "retired", "jobId": target.JobKey.JobId, "message": "recorded historical goal failure"},
			}}}
		}
		waiter := deps.JobTool().(interface {
			AwaitDependencies(...jobdb.Dependency) ([]jobdb.DependencyResolution, error)
		})
		_, err := waiter.AwaitDependencies(jobdb.Dependency{Target: jobdb.DependencyTarget{JobID: target.JobKey.JobId}, Condition: jobdb.JobPrereqSuccess})
		return struct{}{}, err
	})).BuildOrPanic())
	pinned, err := recipe.LoadRecipeFromString([]byte("id: pinned\nversion: '1'\nsequence:\n - id: wait\n   op: exact_job_failure_probe\n   inputs: {}\noutputs: {}\n"))
	require.NoError(t, err)
	prepare := func(id string) jobdb.SubmitJob {
		job, err := starter.PrepareRecipeJob(ctx, workflowctl.StartJob{TenantId: tenant, JobID: id, RecipeName: "pinned", Cell: "app", CellRepo: celltest.Repo(repo), GitRef: base, JobContext: contextual.JobContext{GitBase: contextual.GitBaseContext{BaseRepo: repo, BaseRef: base, ResolvedBaseHash: base}}}, starter.StartRecipeJobOptions{}, *pinned)
		require.NoError(t, err)
		job.Schema = nil
		return job
	}
	consumer := prepare("retained-consumer")
	hit, err := runtime.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: consumer})
	require.NoError(t, err)
	miss, err := runtime.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: prepare("uncached-consumer")})
	require.NoError(t, err)
	failed, err := runGitLifecycleContext(t, ctx, runtime, hit.JobKey)
	require.NoError(t, err)
	if failed.Status == jobworkflow.JobRunSuspended {
		failed, err = runGitLifecycleContext(t, ctx, runtime, hit.JobKey)
		require.NoError(t, err)
	}
	require.Equal(t, jobworkflow.JobRunFailed, failed.Status, "%v", failed.JobError)
	historical, err := runtime.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: prepare("historical-consumer")})
	require.NoError(t, err)
	historicalRun, err := runGitLifecycleContext(t, ctx, runtime, historical.JobKey)
	require.NoError(t, err)
	require.Equal(t, jobworkflow.JobRunFailed, historicalRun.Status)
	liveCalls := taskCalls.Load()
	require.Positive(t, liveCalls, "%v", failed.JobError)
	list := jobdb.ListJobsRequest{TenantIds: []string{tenant}, IncludeHidden: true}
	before, err := runtime.ListJobs(ctx, list)
	require.NoError(t, err)
	chapters := func(key jobdb.JobKey) []jobdb.Chapter {
		out, err := runtime.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: key})
		require.NoError(t, err)
		return out
	}
	beforeHit, beforeMiss, beforeHistorical := chapters(hit.JobKey), chapters(miss.JobKey), chapters(historical.JobKey)
	var forbidden atomic.Int32
	var deny atomic.Bool
	client := endpoint.Client(t, exactjobpairing.TransportFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || strings.Contains(r.URL.Path, "/goals") || strings.Contains(r.URL.Path, "/capabilities/") || strings.Contains(r.URL.Path, "/primary-goal") {
			forbidden.Add(1)
			return nil, errors.New("unexpected replay route")
		}
		if deny.Load() {
			return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody, Header: make(http.Header)}, nil
		}
		return http.DefaultTransport.RoundTrip(r)
	}))
	worker := NewRecipeJobWorker(RecipeJobWorkerOptions{ReadOnlyReplay: true})
	engine, err := jobworkflow.NewEngineBuilder().WithRuntime(client).WithWorkerTenantId(tenant).PlusWorkers(worker).BuildEngine()
	require.NoError(t, err)
	observer := &replayedTaskErrors{}
	_, err = engine.ReplayJobRun(ctx, jobworkflow.ReplayRunRequest{JobKey: hit.JobKey, JobWorker: worker, Observer: observer})
	require.Error(t, err)
	var exactFailure error
	for _, err := range observer.errors {
		var appError *jobdb.AppError
		if errors.As(err, &appError) && appError.Payload.Attrs["_jobdb_dependency_failure"] != nil {
			exactFailure = err
		}
	}
	require.NotNil(t, exactFailure, "replay must restore the exact-job failure envelope: %v", observer.errors)
	var nonRetryable interface{ NonRetryable() bool }
	require.ErrorAs(t, exactFailure, &nonRetryable)
	require.True(t, nonRetryable.NonRetryable())
	var appError *jobdb.AppError
	require.ErrorAs(t, exactFailure, &appError)
	decoded, ok := jobdb.DependencyFailureFromAppError(appError.Payload)
	require.True(t, ok)
	var failure *jobdb.DependencyFailedError
	require.ErrorAs(t, decoded, &failure)
	require.Equal(t, target.JobKey.JobId, failure.Failure.JobID)
	require.ErrorAs(t, exactFailure, &failure)
	historicalObserver := &replayedTaskErrors{}
	_, err = engine.ReplayJobRun(ctx, jobworkflow.ReplayRunRequest{JobKey: historical.JobKey, JobWorker: worker, Observer: historicalObserver})
	require.Error(t, err)
	foundHistorical := false
	for _, err := range historicalObserver.errors {
		var historicalApp *jobdb.AppError
		if errors.As(err, &historicalApp) && historicalApp.Payload.Attrs["_jobdb_goal_failure"] != nil {
			foundHistorical = true
			_, exact := jobdb.DependencyFailureFromAppError(historicalApp.Payload)
			require.False(t, exact)
			require.False(t, errors.As(err, &failure))
		}
	}
	require.True(t, foundHistorical, "%v", historicalObserver.errors)
	_, err = engine.ReplayJobRun(ctx, jobworkflow.ReplayRunRequest{JobKey: miss.JobKey, JobWorker: worker})
	var cacheMiss jobworkflow.ReplayCacheMissError
	require.ErrorAs(t, err, &cacheMiss)
	deny.Store(true)
	denied := &replayedTaskErrors{}
	_, err = engine.ReplayJobRun(ctx, jobworkflow.ReplayRunRequest{JobKey: hit.JobKey, JobWorker: worker, Observer: denied})
	require.ErrorIs(t, err, jobdb.ErrLeasePermissionDenied)
	require.NotContains(t, err.Error(), target.JobKey.JobId)
	require.Empty(t, denied.errors)
	require.Zero(t, forbidden.Load())
	require.Equal(t, liveCalls, taskCalls.Load())
	after, err := runtime.ListJobs(ctx, list)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, beforeHit, chapters(hit.JobKey))
	require.Equal(t, beforeMiss, chapters(miss.JobKey))
	require.Equal(t, beforeHistorical, chapters(historical.JobKey))
}
