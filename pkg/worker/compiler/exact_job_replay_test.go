package compiler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/contextual"
	coreops "github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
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

func TestExactJobCachedDependencyFailure(t *testing.T) {
	ctx := jobdb.WithPrimaryGoalSelectionAuthorizer(celltest.Context(context.Background()), func(context.Context, jobdb.GoalKey, jobdb.ResolvedCell) error { return nil })
	runtime, err := sqlite.NewFromConfig(ctx, sqlite.Config{DBPath: filepath.Join(t.TempDir(), "jobs.db"), Projects: jobdbcelltest.UnrestrictedProjects{}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, runtime.Close(ctx)) })
	repo := t.TempDir()
	base := workspaceRepo(t, repo, "app")
	celltest.Create(t, runtime, "tenant", "app", celltest.Repo(repo))
	target, err := runtime.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{TenantId: "tenant", JobID: "exact-failed-job", JobType: "work", Cell: "app", Data: jobdb.NewTaskDataOrPanic(nil)}})
	require.NoError(t, err)
	require.NoError(t, runtime.CancelJob(ctx, jobdb.CancelJobRequest{JobKey: target.JobKey}))
	var taskCalls atomic.Int32
	coreops.Register(coreops.NewOp().WithType("exact_job_failure_probe").AddStep("probe", coreops.NewStepWithDeps[struct{}, struct{}](func(deps coreops.OpDependencies, _ context.Context, _ struct{}) (struct{}, error) {
		taskCalls.Add(1)
		waiter := deps.JobTool().(interface {
			AwaitDependencies(...jobdb.Dependency) ([]jobdb.DependencyResolution, error)
		})
		_, err := waiter.AwaitDependencies(jobdb.Dependency{Target: jobdb.DependencyTarget{JobID: target.JobKey.JobId}, Condition: jobdb.JobPrereqSuccess})
		return struct{}{}, err
	})).BuildOrPanic())
	pinned, err := recipe.LoadRecipeFromString([]byte("id: pinned\nversion: '1'\nsequence:\n - id: wait\n   op: exact_job_failure_probe\n   inputs: {}\noutputs: {}\n"))
	require.NoError(t, err)
	prepare := func(id string) jobdb.SubmitJob {
		job, err := starter.PrepareRecipeJob(ctx, workflowctl.StartJob{TenantId: "tenant", JobID: id, RecipeName: "pinned", Cell: "app", CellRepo: celltest.Repo(repo), GitRef: base, JobContext: contextual.JobContext{GitBase: contextual.GitBaseContext{BaseRepo: repo, BaseRef: base, ResolvedBaseHash: base}}}, starter.StartRecipeJobOptions{}, *pinned)
		require.NoError(t, err)
		job.Schema = nil
		return job
	}
	consumer := prepare("retained-consumer")
	consumer.GoalID = target.GoalID // Seed a legacy membership through the serving fixture, not c2j.
	hit, err := runtime.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: consumer})
	require.NoError(t, err)
	require.Equal(t, target.GoalID, hit.GoalID)
	miss, err := runtime.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: prepare("uncached-consumer")})
	require.NoError(t, err)
	failed, err := runGitLifecycleContext(t, ctx, runtime, hit.JobKey)
	require.NoError(t, err)
	if failed.Status == jobworkflow.JobRunSuspended {
		failed, err = runGitLifecycleContext(t, ctx, runtime, hit.JobKey)
		require.NoError(t, err)
	}
	require.Equal(t, jobworkflow.JobRunFailed, failed.Status, "%v", failed.JobError)
	liveCalls := taskCalls.Load()
	require.Positive(t, liveCalls, "%v", failed.JobError)
	list := jobdb.ListJobsRequest{TenantIds: []string{"tenant"}, IncludeHidden: true}
	before, err := runtime.ListJobs(ctx, list)
	require.NoError(t, err)
	chapters := func(key jobdb.JobKey) []jobdb.Chapter {
		out, err := runtime.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: key})
		require.NoError(t, err)
		return out
	}
	beforeHit, beforeMiss := chapters(hit.JobKey), chapters(miss.JobKey)
	var forbidden atomic.Int32
	var deny atomic.Bool
	handler := remote.NewConsumerServer(runtime)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || strings.Contains(r.URL.Path, "/goals") || strings.Contains(r.URL.Path, "/capabilities/") || strings.Contains(r.URL.Path, "/primary-goal") {
			forbidden.Add(1)
			http.Error(w, "unexpected route", http.StatusBadRequest)
			return
		}
		if deny.Load() {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		handler.ServeHTTP(w, r.WithContext(celltest.Context(r.Context())))
	}))
	t.Cleanup(server.Close)
	client, err := remote.New(server.URL, server.Client())
	require.NoError(t, err)
	worker := NewRecipeJobWorker(RecipeJobWorkerOptions{ReadOnlyReplay: true})
	engine, err := jobworkflow.NewEngineBuilder().WithRuntime(client).WithWorkerTenantId("tenant").PlusWorkers(worker).BuildEngine()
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
	require.Equal(t, target.JobKey.JobId, appError.Payload.Attrs["_jobdb_dependency_failure"].(jobdb.GoalFailure).JobID)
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
}
