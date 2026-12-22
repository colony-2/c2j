//go:build integration

package jobconfigqualification_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	runtimecore "github.com/colony-2/jobdb/pkg/jobdb/runtime/core"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
	workflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

const (
	tenant   = "contract"
	cell     = "probe"
	repo     = "example.test/probe"
	jobType  = "opaque-payload-probe"
	seedData = `{"ordinaryInput":"visible","proposedConfig":{"color":"blue"}}`
)

func runtime(t *testing.T) (context.Context, *sqlite.Runtime) {
	t.Helper()
	return runtimeAt(t, filepath.Join(t.TempDir(), "jobs.db"), jobdbcelltest.UnrestrictedProjects{})
}

func runtimeAt(t *testing.T, path string, projects jobdb.ProjectControl) (context.Context, *sqlite.Runtime) {
	t.Helper()
	ctx := celltest.Context(t.Context())
	rt, err := sqlite.NewFromConfig(ctx, sqlite.Config{DBPath: path, Projects: projects})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close(context.Background())) })
	celltest.Create(t, rt, tenant, cell, repo)
	return ctx, rt
}

func startRequest(id string) jobdb.SubmitJobRequest {
	return jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{
		TenantId: tenant, JobID: id, JobType: jobType, Cell: cell, CellRepo: repo,
		Data: jobdb.NewTaskDataOrPanic(json.RawMessage(seedData)),
	}}
}

func submit(t *testing.T, ctx context.Context, rt jobdb.ConsumerRuntime, id string) jobdb.JobKey {
	t.Helper()
	h, err := rt.SubmitJob(ctx, startRequest(id))
	require.NoError(t, err)
	return h.JobKey
}

func chapters(t *testing.T, ctx context.Context, rt jobdb.ConsumerRuntime, key jobdb.JobKey) []jobdb.Chapter {
	t.Helper()
	history, err := rt.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: key})
	require.NoError(t, err)
	return history
}

func exactLease(t *testing.T, ctx context.Context, rt jobdb.ConsumerRuntime, key jobdb.JobKey, worker string) jobdb.ExecutionLease {
	t.Helper()
	lease, err := rt.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: key, WorkerID: worker, Routes: []jobdb.Route{{JobType: jobType}}, LeaseDuration: time.Minute})
	require.NoError(t, err)
	require.NotNil(t, lease)
	return lease
}

func TestPinnedJobConfigAdmissionAndAcquisition(t *testing.T) {
	ctx, rt := runtime(t)
	key := submit(t, ctx, rt, "source")

	legacy, err := rt.PollWork(ctx, jobdb.PollWorkRequest{TenantId: tenant, WorkerID: "legacy-shaped", Routes: []jobdb.Route{{JobType: jobType}}, Limit: 1, LeaseDuration: time.Minute})
	require.NoError(t, err)
	require.Len(t, legacy, 1)
	require.Equal(t, key, legacy[0].Job().JobKey)
	start, err := rt.GetChapter(ctx, jobdb.ChapterRef{JobKey: key, Ordinal: 0})
	require.NoError(t, err)
	require.Equal(t, start, chapters(t, ctx, rt, key)[0])
	require.JSONEq(t, seedData, string(start.Body.(jobdb.JobStartChapter).Input.Data))

	require.NoError(t, legacy[0].Reschedule(ctx, jobdb.RescheduleExecutionRequest{NextRoute: legacy[0].Route()}))
	wrongRoute, err := rt.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: key, WorkerID: "wrong-route", Routes: []jobdb.Route{{JobType: "other"}}, LeaseDuration: time.Minute})
	require.NoError(t, err)
	require.Nil(t, wrongRoute)
	next := exactLease(t, ctx, rt, key, "legacy-shaped-exact")
	require.NotEqual(t, legacy[0].LeaseID(), next.LeaseID())

	retried, err := rt.SubmitJob(ctx, startRequest("source"))
	require.NoError(t, err)
	require.Equal(t, key, retried.JobKey)
	changed := startRequest("source")
	changed.Job.Data = jobdb.NewTaskDataOrPanic(map[string]any{"ordinaryInput": "different"})
	_, err = rt.SubmitJob(ctx, changed)
	require.Error(t, err)
	require.Equal(t, []jobdb.Chapter{start}, chapters(t, ctx, rt, key))
	t.Log("ordinal zero was readable at first claim; matching-route acquisition accepted callers without a compatibility assertion, including exact acquisition after reschedule")
}

func TestPinnedJobConfigPublicationFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	ctx, rt := runtimeAt(t, path, jobdbcelltest.UnrestrictedProjects{})
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, `CREATE TRIGGER reject_publication BEFORE INSERT ON jobdb_jobs
		WHEN NEW.job_id = 'publication-probe'
		BEGIN SELECT RAISE(ABORT, 'publication fault probe'); END`)
	require.NoError(t, err)
	request := startRequest("publication-probe")
	key := jobdb.JobKey{TenantId: tenant, JobId: request.Job.JobID}
	_, err = rt.SubmitJob(ctx, request)
	require.ErrorContains(t, err, "publication fault probe")
	_, err = rt.GetJob(ctx, key)
	require.ErrorIs(t, err, jobdb.ErrJobNotFound)
	leases, err := rt.PollWork(ctx, jobdb.PollWorkRequest{TenantId: tenant, WorkerID: "reader", Routes: []jobdb.Route{{JobType: jobType}}, Limit: 1, LeaseDuration: time.Minute})
	require.NoError(t, err)
	require.Empty(t, leases)
	var retained int
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM jobdb_chapter_chapters
		WHERE anthology_id = ? AND story_id = ?`, key.TenantId, key.JobId).Scan(&retained)
	require.NoError(t, err)
	require.Zero(t, retained, "failed publication must roll back chapter zero")

	_, err = db.ExecContext(ctx, `DROP TRIGGER reject_publication`)
	require.NoError(t, err)
	changed := startRequest(request.Job.JobID)
	const changedData = `{"ordinaryInput":"different"}`
	changed.Job.Data = jobdb.NewTaskDataOrPanic(json.RawMessage(changedData))
	handle, err := rt.SubmitJob(ctx, changed)
	require.NoError(t, err)
	require.Equal(t, key, handle.JobKey)
	history := chapters(t, ctx, rt, key)
	require.Len(t, history, 1)
	require.JSONEq(t, changedData, string(history[0].Body.(jobdb.JobStartChapter).Input.Data))
	retry, err := rt.SubmitJob(ctx, changed)
	require.NoError(t, err)
	require.Equal(t, key, retry.JobKey)
	_, err = rt.SubmitJob(ctx, request)
	require.ErrorIs(t, err, jobdb.ErrExistingJobMismatch)
	require.Equal(t, history, chapters(t, ctx, rt, key))
	t.Log("failed publication rolled back the job and start chapter; after publication, only an exact retry reconciled")
}

func TestPinnedJobConfigChapterAppend(t *testing.T) {
	ctx, rt := runtime(t)
	key := submit(t, ctx, rt, "source")
	first := exactLease(t, ctx, rt, key, "first")
	edit := jobdb.PutChapterRequest{
		LeaseID: first.LeaseID(), Ref: jobdb.ChapterRef{JobKey: key, Ordinal: 1},
		Chapter: jobdb.Chapter{Ordinal: 1, TaskType: "probe", Body: jobdb.TaskAttemptOutcomeChapter{
			Outcome: jobdb.ApplicationOutputOutcome{Output: jobdb.ApplicationOutputBytes{Data: []byte(`{"proposedReceipt":"one"}`)}},
		}},
	}
	require.NoError(t, rt.PutChapter(ctx, edit))
	require.ErrorIs(t, rt.PutChapter(ctx, edit), jobdb.ErrConflict)

	require.NoError(t, first.Reschedule(ctx, jobdb.RescheduleExecutionRequest{NextRoute: first.Route()}))
	second := exactLease(t, ctx, rt, key, "second")
	stale := edit
	stale.Ref.Ordinal, stale.Chapter.Ordinal = 2, 2
	require.ErrorIs(t, rt.PutChapter(ctx, stale), jobdb.ErrExecutionLeaseLost)

	read, err := rt.GetChapter(ctx, edit.Ref)
	require.NoError(t, err)
	require.Equal(t, read, chapters(t, ctx, rt, key)[1])
	require.JSONEq(t, `{"proposedReceipt":"one"}`, string(read.Body.(jobdb.TaskAttemptOutcomeChapter).Outcome.(jobdb.ApplicationOutputOutcome).Output.Data))
	stale.LeaseID = second.LeaseID()
	require.NoError(t, rt.PutChapter(ctx, stale), "an ordinal is not a durable edit occurrence ID")
	t.Log("ordinary append is immutable, rejects a lease already lost at entry, and permits generic retrieval but does not bind commits to a durable intent")
}

type pauseAppendKey struct{}

type pausingProjectAdmission struct {
	jobdbcelltest.UnrestrictedProjects
	entered chan struct{}
	release chan struct{}
}

func (gate pausingProjectAdmission) AdmitWrite(ctx context.Context, _ string) error {
	if ctx.Value(pauseAppendKey{}) == true {
		close(gate.entered)
		select {
		case <-gate.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func TestPinnedJobConfigChapterAppendFence(t *testing.T) {
	gate := pausingProjectAdmission{entered: make(chan struct{}), release: make(chan struct{})}
	ctx, rt := runtimeAt(t, filepath.Join(t.TempDir(), "jobs.db"), gate)
	key := submit(t, ctx, rt, "source")
	owner := exactLease(t, ctx, rt, key, "first")
	appendCtx, cancel := context.WithTimeout(context.WithValue(ctx, pauseAppendKey{}, true), 10*time.Second)
	done := make(chan struct{})
	var appendErr error
	go func() {
		defer close(done)
		appendErr = rt.PutChapter(appendCtx, jobdb.PutChapterRequest{
			LeaseID: owner.LeaseID(), Ref: jobdb.ChapterRef{JobKey: key, Ordinal: 1},
			Chapter: jobdb.Chapter{Ordinal: 1, TaskType: "probe", Body: jobdb.TaskAttemptOutcomeChapter{
				Outcome: jobdb.ApplicationOutputOutcome{Output: jobdb.ApplicationOutputBytes{Data: []byte(`{"probe":true}`)}},
			}},
		})
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-gate.entered:
	case <-appendCtx.Done():
		t.Fatal("append did not reach the project admission barrier")
	}
	require.NoError(t, owner.Reschedule(ctx, jobdb.RescheduleExecutionRequest{NextRoute: owner.Route()}))
	newOwner := exactLease(t, ctx, rt, key, "second")
	require.NotEqual(t, owner.LeaseID(), newOwner.LeaseID())
	close(gate.release)
	<-done
	require.NoError(t, appendErr, "the pinned append does not recheck ownership at commit")
	require.Len(t, chapters(t, ctx, rt, key), 2)
	t.Log("an append already past initial lease validation still committed after another owner acquired the job")
}

func TestPinnedJobConfigSchedulerPayloadCAS(t *testing.T) {
	ctx, rt := runtime(t)
	key := submit(t, ctx, rt, "source")
	owner := exactLease(t, ctx, rt, key, "first")
	revision := owner.ClientPayloadRevision()
	before := chapters(t, ctx, rt, key)
	update := jobdb.RescheduleExecutionRequest{NextRoute: owner.Route(), ClientPayloadUpdate: &jobdb.ClientPayloadUpdate{
		Mode: "reset", ExpectedRevision: &revision, Value: json.RawMessage(`{"proposedReceipt":"one","value":"blue"}`),
	}}
	require.NoError(t, owner.Reschedule(ctx, update))
	require.ErrorIs(t, owner.Reschedule(ctx, update), jobdb.ErrExecutionLeaseLost)
	newOwner := exactLease(t, ctx, rt, key, "second")
	require.Equal(t, revision+1, newOwner.ClientPayloadRevision())
	require.JSONEq(t, string(update.ClientPayloadUpdate.Value), string(newOwner.ClientPayload()))
	require.Error(t, newOwner.Reschedule(ctx, update))
	require.Equal(t, before, chapters(t, ctx, rt, key), "the CAS is not a commit on a task chapter")
	cut, err := rt.SubmitRestartJob(ctx, jobdb.SubmitRestartJobRequest{Job: jobdb.SubmitRestartJob{PriorJobKey: key, Cell: cell, CellRepo: repo, LastStepToKeep: 0, JobID: "submission-cut"}})
	require.NoError(t, err)
	require.Empty(t, exactLease(t, ctx, rt, cut.JobKey, "restart-worker").ClientPayload())
	t.Log("the scheduler payload CAS updates across handoff, but leaves no chapter commit or historical restart projection")
}

func TestPinnedJobConfigDelegatedReadCoverage(t *testing.T) {
	ctx, rt := runtime(t)
	handler, err := remote.NewConsumerServerWithOptions(rt, remote.ServerOptions{LeaseTokenSigningKey: []byte(strings.Repeat("t", 32))})
	require.NoError(t, err)
	server := httptest.NewServer(celltest.Handler(handler))
	t.Cleanup(server.Close)
	client, err := remote.New(server.URL, server.Client())
	require.NoError(t, err)
	key := submit(t, ctx, client, "source")
	owner := exactLease(t, ctx, client, key, "owner")
	ownerToken := owner.(interface{ LeaseToken() string }).LeaseToken()
	require.NoError(t, client.PutChapter(ctx, jobdb.PutChapterRequest{
		LeaseID: owner.LeaseID(), LeaseToken: ownerToken, Ref: jobdb.ChapterRef{JobKey: key, Ordinal: 1},
		Chapter: jobdb.Chapter{Ordinal: 1, TaskType: "probe", Body: jobdb.TaskAttemptOutcomeChapter{
			Outcome: jobdb.ApplicationOutputOutcome{Output: jobdb.ApplicationOutputBytes{Data: []byte(`{"ordinaryOutput":true}`)}},
		}},
	}))
	full := chapters(t, ctx, client, key)
	require.Len(t, full, 2)
	generic, err := client.GetChapter(ctx, jobdb.ChapterRef{JobKey: key, Ordinal: 0})
	require.NoError(t, err)
	require.Equal(t, full[0], generic)
	delegated, err := client.CreateDelegation(ctx, owner, jobdb.CreateDelegationRequest{
		Permissions: jobdb.DelegationPermissions{Read: &jobdb.DelegationChapters{Ordinals: []int64{0}}},
	})
	require.NoError(t, err)
	token := delegated.(interface{ LeaseToken() string }).LeaseToken()
	visible, err := client.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: key, LeaseID: delegated.LeaseID(), LeaseToken: token})
	require.NoError(t, err)
	require.Equal(t, full[:1], visible)
	ref := jobdb.ChapterRef{JobKey: key, Ordinal: 0, LeaseID: delegated.LeaseID(), LeaseToken: token}
	single, err := client.GetChapter(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, generic, single)
	ref.Ordinal = 1
	_, err = client.GetChapter(ctx, ref)
	require.ErrorIs(t, err, jobdb.ErrLeasePermissionDenied)
	t.Log("the delegated listing returned a contiguous prefix without indicating the unreadable tail; ordinary bytes on the permitted chapter remained readable")
}

type echoTask func(workflow.TaskContext, jobdb.TaskData) (jobdb.TaskData, error)

func (echoTask) Name() string { return "echo" }
func (task echoTask) Run(ctx workflow.TaskContext, data jobdb.TaskData) (jobdb.TaskData, error) {
	return task(ctx, data)
}

func taskCall(site string) workflow.TaskCall {
	return workflow.TaskCall{Site: site, TaskType: "echo", ContractVersion: 1, Command: json.RawMessage(`{}`)}
}

func run(t *testing.T, ctx context.Context, rt jobdb.ConsumerRuntime, key jobdb.JobKey, id string, worker workflow.ExecutionWorker, task echoTask) workflow.JobRunOutcome {
	t.Helper()
	runnable, err := workflow.GetJobForRun(ctx, rt, workflow.GetJobForRunRequest{
		JobKey: key, JobWorker: worker, TaskWorkers: []workflow.TaskWorker{task}, WorkerID: id, LeaseDuration: time.Minute,
	})
	require.NoError(t, err)
	out, err := runnable.Run(nil)
	require.NoError(t, err)
	return out
}

func TestPinnedJobConfigTaskIdentityAndInputRecovery(t *testing.T) {
	ctx, rt := runtime(t)
	key := submit(t, ctx, rt, "source")
	var builds atomic.Int32
	worker := workflow.ExecutionWorker{JobType: jobType, Execute: func(exec workflow.ExecutionContext, _ jobdb.JobData) (jobdb.JobData, error) {
		return exec.DoTask(taskCall("unfinished"), func(context.Context) (jobdb.TaskData, error) {
			return jobdb.NewTaskData(builds.Add(1))
		})
	}}
	type dispatch struct {
		invocation string
		attempt    int
		input      string
		hasPath    bool
	}
	seen := make(chan dispatch, 2)
	task := func(yield bool) echoTask {
		return func(exec workflow.TaskContext, data jobdb.TaskData) (jobdb.TaskData, error) {
			history, err := rt.ListChapters(exec.Context(), jobdb.ListChaptersRequest{JobKey: key})
			if err != nil {
				return nil, err
			}
			raw, err := json.Marshal(history)
			if err != nil {
				return nil, err
			}
			input, err := data.GetData()
			if err != nil {
				return nil, err
			}
			seen <- dispatch{exec.InvocationID, exec.AttemptNumber, string(input), strings.Contains(string(raw), "unfinished")}
			if yield {
				return nil, exec.Yield(exec.Context(), workflow.YieldRequest{Reschedule: jobdb.RescheduleExecutionRequest{NextRoute: jobdb.Route{JobType: jobType}}})
			}
			return data, nil
		}
	}
	first := run(t, ctx, rt, key, "first", worker, task(true))
	require.Equal(t, workflow.JobRunSuspended, first.Status, "%v", first.JobError)
	require.NotNil(t, first.Handoff)
	require.Len(t, seen, 1)
	before := <-seen
	require.NotEmpty(t, before.invocation)
	require.False(t, before.hasPath, "a fresh local dispatch does not publish its task/attempt chapter first")
	require.Equal(t, workflow.JobRunCompleted, run(t, ctx, rt, key, "second", worker, task(false)).Status)
	require.Len(t, seen, 1)
	after := <-seen
	require.Equal(t, before.invocation, after.invocation)
	require.Equal(t, before.attempt, after.attempt)
	require.Equal(t, "1", before.input)
	require.Equal(t, "2", after.input)

	completed := chapters(t, ctx, rt, key)
	engine, err := workflow.NewEngineBuilder().WithRuntime(rt).WithWorkerTenantId(tenant).PlusWorkers(worker).BuildEngine()
	require.NoError(t, err)
	replayed, err := engine.ReplayJobRun(ctx, workflow.ReplayRunRequest{JobKey: key})
	require.NoError(t, err)
	output, err := replayed.GetData()
	require.NoError(t, err)
	require.JSONEq(t, "2", string(output))
	require.EqualValues(t, 2, builds.Load())
	require.Equal(t, completed, chapters(t, ctx, rt, key))
	t.Log("yield retained the invocation and attempt identity, but rebuilt unfinished local input; completed replay used recorded data without rebuilding it")
}

func TestPinnedJobConfigRestartCut(t *testing.T) {
	ctx, rt := runtime(t)
	key := submit(t, ctx, rt, "source")
	var prefixRuns atomic.Int32
	var suffixRuns atomic.Int32
	var suffixID atomic.Value
	worker := workflow.ExecutionWorker{JobType: jobType, Execute: func(exec workflow.ExecutionContext, input jobdb.JobData) (jobdb.JobData, error) {
		build := func(context.Context) (jobdb.TaskData, error) { return input, nil }
		if _, err := exec.DoTask(taskCall("prefix"), build); err != nil {
			return nil, err
		}
		return exec.DoScope("outer", workflow.ScopeOptions{TotalTimeout: time.Hour}, func(scope workflow.ExecutionContext) (jobdb.JobData, error) {
			return scope.DoTask(taskCall("suffix"), build)
		})
	}}
	task := echoTask(func(exec workflow.TaskContext, input jobdb.TaskData) (jobdb.TaskData, error) {
		if strings.Contains(exec.InvocationID, `task:"suffix"`) {
			suffixID.Store(exec.InvocationID)
			suffixRuns.Add(1)
		} else {
			prefixRuns.Add(1)
		}
		return input, nil
	})
	require.Equal(t, workflow.JobRunCompleted, run(t, ctx, rt, key, "source-worker", worker, task).Status)
	physicalSource := chapters(t, ctx, rt, key)
	cut, err := rt.SubmitRestartJob(ctx, jobdb.SubmitRestartJobRequest{Job: jobdb.SubmitRestartJob{PriorJobKey: key, Cell: cell, CellRepo: repo, LastStepToKeep: 0, JobID: "submission-cut"}})
	require.NoError(t, err)
	cloned := chapters(t, ctx, rt, cut.JobKey)
	require.Len(t, cloned, 1)
	require.Equal(t, physicalSource[0], cloned[0])
	old := exactLease(t, ctx, rt, cut.JobKey, "legacy-shaped-restart")
	require.Equal(t, cut.JobKey, old.Job().JobKey)

	target := strings.TrimSuffix(suffixID.Load().(string), "/attempt:1")
	previous := key
	for _, id := range []string{"scoped-cut", "repeated-cut"} {
		source := chapters(t, ctx, rt, previous)
		request := jobdb.SubmitRestartJobRequest{Job: jobdb.SubmitRestartJob{
			PriorJobKey: previous, Cell: cell, CellRepo: repo, JobID: id,
			ExecutionRestart: &jobdb.ExecutionRestart{ScopeID: target},
		}}
		resolved, restart, err := runtimecore.ResolveExecutionRestart(ctx, rt, request.Job)
		require.NoError(t, err)
		require.NotNil(t, restart)
		var retained []jobdb.ExecutionRecord
		require.NoError(t, json.Unmarshal(restart.Descriptor, &retained))
		if id == "scoped-cut" {
			require.NotEmpty(t, retained, "the first cut retains logical events outside the physical prefix")
			require.Equal(t, "scope", retained[0].Kind)
		}
		for _, entry := range retained {
			require.False(t, entry.Kind == "continuation" && entry.ID == target)
		}
		t.Logf("%s: physical cut %d, retained records at cut %d", id, resolved.LastStepToKeep, len(retained))
		dest, err := rt.SubmitRestartJob(ctx, request)
		require.NoError(t, err)
		destPrefix := chapters(t, ctx, rt, dest.JobKey)
		require.Equal(t, source[0], destPrefix[0])
		if id == "repeated-cut" {
			previousMarker := source[markerOrdinal(t, source, target)]
			require.Equal(t, previousMarker, destPrefix[previousMarker.Ordinal], "the original marker survives replacement of its continuation")
		}
		require.Equal(t, workflow.JobRunCompleted, run(t, ctx, rt, dest.JobKey, id, worker, task).Status)
		require.Equal(t, source, chapters(t, ctx, rt, previous))
		previous = dest.JobKey
	}
	require.EqualValues(t, 1, prefixRuns.Load())
	require.EqualValues(t, 3, suffixRuns.Load())
	require.Equal(t, physicalSource, chapters(t, ctx, rt, key))
	t.Log("the logical task cut retains completed work across repeated restarts; ordinal zero is copied unchanged, not reprojected on the destination")
}

func markerOrdinal(t *testing.T, history []jobdb.Chapter, target string) int64 {
	t.Helper()
	for _, chapter := range history {
		if body, ok := chapter.Body.(jobdb.ExecutionChapter); ok {
			record, err := jobdb.DecodeExecutionRecord(body.Record)
			require.NoError(t, err)
			if record.Kind == "restart" && record.ID == target {
				return chapter.Ordinal
			}
		}
	}
	t.Fatal("no restart marker found")
	return 0
}
