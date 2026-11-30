//go:build integration

package executionruntime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/internal/extensioneagain"
	"github.com/colony-2/c2j/pkg/contextual"
	"github.com/colony-2/c2j/pkg/execution"
	coreops "github.com/colony-2/c2j/pkg/ops"
	extops "github.com/colony-2/c2j/pkg/ops/extensions"
	"github.com/colony-2/c2j/pkg/ops/process"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/worker/commandop"
	"github.com/colony-2/c2j/pkg/worker/compiler"
	workerops "github.com/colony-2/c2j/pkg/worker/ops"
	workerworkflow "github.com/colony-2/c2j/pkg/worker/workflow"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
	wf "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

const (
	timedAcceptanceJobDB  = "f1491c13eb5092d2985882a0ee052829d030479d"
	timedAcceptanceModule = "github.com/colony-2/jobdb v0.0.99-0.20261128034740-f1491c13eb50"
	timedFixtureSelector  = "./ops/timed"
)

type timedAcceptanceCase struct {
	name     string
	floor    int
	cutoff   int
	age      time.Duration
	maxDraw  bool
	ordinary bool
}

func TestExtensionEAGAINTimedContinuationSQLite(t *testing.T) {
	cases := []timedAcceptanceCase{
		{name: "pacing_below_300s", age: 300*time.Second - time.Nanosecond},
		{name: "pacing_at_300s", age: 300 * time.Second},
		{name: "pacing_above_300s", age: 300*time.Second + time.Nanosecond},
		{name: "capped_jitter"},
		{name: "provider_floor_in_band", floor: 14},
		{name: "provider_floor_overtakes_band", floor: 16},
		{name: "provider_floor_below_cap", floor: 299},
		{name: "provider_floor_at_cap", floor: 300},
		{name: "provider_floor_above_cap", floor: 420},
		{name: "provider_floor_reaches_cutoff", floor: 420},
		{name: "cancel_parked"}, {name: "cancel_queued"},
		{name: "expire_parked"}, {name: "expire_queued"}, {name: "expire_at_launch"},
		{name: "shorter_enclosing_deadline"}, {name: "healthy_admitted_past_cutoff"},
		{name: "lease_release_and_blocked_dependents"},
		{name: "persist_replacement"}, {name: "abandon_replacement"},
		{name: "interrupted_timer_commit"}, {name: "lost_handoff_ack"},
		{name: "unsupported_initial_route"}, {name: "unsupported_resume_route"},
	}
	require.True(t, process.CheckedTreeCleanupSupported, "timed acceptance requires checked process cleanup")
	root := t.TempDir()
	head := timedGit(t, ".", "rev-parse", "HEAD")
	dirty := timedGit(t, "../..", "status", "--porcelain", "--untracked-files=normal") != ""
	if candidate := os.Getenv("C2J_TIMED_EAGAIN_CANDIDATE"); candidate != "" {
		require.Regexp(t, `^[0-9a-f]{40}$`, candidate)
		require.Equal(t, candidate, head)
		require.False(t, dirty, "managed verification requires clean candidate source")
	}
	module, err := exec.CommandContext(t.Context(), "go", "list", "-mod=readonly", "-m", "github.com/colony-2/jobdb").CombinedOutput()
	require.NoError(t, err, "%s", module)
	require.Equal(t, timedAcceptanceModule, strings.TrimSpace(string(module)))
	build, ok := debug.ReadBuildInfo()
	require.True(t, ok)
	for _, dep := range build.Deps {
		if dep.Path == "github.com/colony-2/jobdb" {
			require.Nil(t, dep.Replace)
			require.Equal(t, timedAcceptanceModule, dep.Path+" "+dep.Version)
		}
	}
	previous := coreops.List()
	coreops.Register(extops.GetExecutionOp(), commandop.GetOp())
	t.Cleanup(func() { coreops.Replace(previous...) })
	t.Logf("timed-eagain provenance build=%s dirty=%t jobdb=%s backend=sqlite", head, dirty, timedAcceptanceJobDB)
	workers := make(chan struct{}, 8)
	for _, scenario := range cases {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			workers <- struct{}{}
			defer func() { <-workers }()
			runTimedAcceptanceCase(t, root, timedFixtureSelector, scenario)
			if strings.HasPrefix(scenario.name, "provider_floor_") && scenario.name != "provider_floor_reaches_cutoff" {
				scenario.maxDraw = true
				runTimedAcceptanceCase(t, t.TempDir(), timedFixtureSelector, scenario)
				if scenario.name == "provider_floor_above_cap" {
					scenario.cutoff = 421
					runTimedAcceptanceCase(t, t.TempDir(), timedFixtureSelector, scenario)
				}
			}
			if scenario.name == "provider_floor_reaches_cutoff" {
				scenario.cutoff = scenario.floor - 1
				runTimedAcceptanceCase(t, t.TempDir(), timedFixtureSelector, scenario)
			}
			if scenario.name == "unsupported_resume_route" {
				scenario.ordinary = true
				runTimedAcceptanceCase(t, t.TempDir(), timedFixtureSelector, scenario)
			}
		})
	}
}

func timedGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

type timedAcceptanceWorker struct {
	wf.TaskWorker
	unsupported    bool
	clock          *atomic.Int64
	expireAtLaunch time.Time
	age            time.Duration
	request        extensioneagain.TimedRequest
	maxDraw        bool
	ran            bool
	draws          int
}

func (worker *timedAcceptanceWorker) SupportsTimedEAGAIN() bool {
	return !worker.unsupported && worker.TaskWorker.(interface{ SupportsTimedEAGAIN() bool }).SupportsTimedEAGAIN()
}

func (worker *timedAcceptanceWorker) RunTask(local context.Context, task wf.TaskContext, input jobdb.TaskData) (jobdb.TaskData, error) {
	worker.ran = true
	attempt := extensioneagain.TimedAttemptFrom(local)
	if attempt != nil && attempt.Previous != nil && !worker.expireAtLaunch.IsZero() {
		admit := attempt.Admit
		attempt.Admit = func(ctx context.Context) error {
			worker.clock.Store(worker.expireAtLaunch.UnixNano())
			return admit(ctx)
		}
	}
	out, err := worker.TaskWorker.(interface {
		RunTask(context.Context, wf.TaskContext, jobdb.TaskData) (jobdb.TaskData, error)
	}).RunTask(local, task, input)
	if attempt != nil && attempt.Proposal != nil {
		worker.request = attempt.Proposal.Request
		if worker.age > 0 {
			attempt.Proposal.StartedAt = worker.request.FailedAt.Add(-worker.age)
		}
	}
	return out, err
}

type timedAcceptanceDB struct {
	*sqlite.Runtime
	fault   string
	tripped bool
}

func (db *timedAcceptanceDB) GetJobLease(ctx context.Context, req jobdb.GetJobLeaseRequest) (jobdb.ExecutionLease, error) {
	lease, err := db.Runtime.GetJobLease(ctx, req)
	if err != nil || db.fault == "" || db.tripped || lease == nil {
		return lease, err
	}
	return &timedAcceptanceLease{ExecutionLease: lease, db: db}, nil
}

type timedAcceptanceLease struct {
	jobdb.ExecutionLease
	db *timedAcceptanceDB
}

func (lease *timedAcceptanceLease) LeaseToken() string {
	if token, ok := lease.ExecutionLease.(interface{ LeaseToken() string }); ok {
		return token.LeaseToken()
	}
	return ""
}

func (lease *timedAcceptanceLease) Reschedule(ctx context.Context, req jobdb.RescheduleExecutionRequest) error {
	if req.WaitUntil == nil || req.ClientPayloadUpdate == nil || !strings.Contains(string(req.ClientPayloadUpdate.Value), timedKey) {
		return lease.ExecutionLease.Reschedule(ctx, req)
	}
	lease.db.tripped = true
	if lease.db.fault == "interrupted_timer_commit" {
		if err := lease.ExecutionLease.Reschedule(ctx, jobdb.RescheduleExecutionRequest{NextRoute: req.NextRoute}); err != nil {
			return fmt.Errorf("release interrupted worker's lease: %w", err)
		}
		return errors.New("test interruption after chapter commit, before timer publication")
	}
	if err := lease.ExecutionLease.Reschedule(ctx, req); err != nil {
		return err
	}
	return errors.New("test lost acknowledgement after timer publication")
}

func timedActivation(t *testing.T, db *timedAcceptanceDB, key jobdb.JobKey, workerID string, enable, supplied bool, probe *timedAcceptanceWorker) (wf.JobRunOutcome, error) {
	t.Helper()
	ctx := celltest.Context(t.Context())
	allocation := execution.Allocation{SchemaVersion: 2}
	guard := New(db, allocation)
	guard.EnableTimedEAGAIN = enable
	guard.timedJitterDraw = func(bound int64) int64 {
		probe.draws++
		if probe.maxDraw {
			return bound - 1
		}
		return 0
	}
	guard.timedAdmissionClock = func() time.Time {
		if instant := probe.clock.Load(); instant != 0 {
			return time.Unix(0, instant)
		}
		return time.Now()
	}
	registry, err := workerops.NewActivityRegistry()
	require.NoError(t, err)
	engine, err := wf.NewEngineBuilder().WithRuntime(db).BuildEngine()
	require.NoError(t, err)
	deps := coreops.NewServiceDepsBuilder().WithWorkflowControl(&workerworkflow.SWFWorkflowControl{Engine: engine}).Build()
	set, err := compiler.NewRecipeWorkerWithOptions(deps, registry, compiler.RecipeJobWorkerOptions{
		Allocation: allocation, StageExecution: guard.Stage, ContinuationRoute: guard.ContinuationRoute,
		WrapTaskWorker: func(worker wf.TaskWorker) wf.TaskWorker {
			if worker.Name() == "extension_execution:extension_execution" {
				probe.TaskWorker = worker
				return guard.WrapTaskWorker(probe)
			}
			return guard.WrapTaskWorker(worker)
		},
	})
	require.NoError(t, err)
	var tasks []wf.TaskWorker
	t.Cleanup(func() {
		if probe.ran {
			t.Logf("timed-eagain roles orchestrator=%s task_worker=%s", set.JobWorker.Name(), probe.Name())
		}
	})
	for _, worker := range set.TaskWorkers {
		tasks = append(tasks, worker)
	}
	request := wf.GetJobForRunRequest{JobKey: key, JobWorker: set.JobWorker, TaskWorkers: tasks, WorkerID: workerID, LeaseDuration: time.Minute}
	if supplied {
		lease, err := db.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: key, Routes: []jobdb.Route{{JobType: "recipe"}}, WorkerID: workerID, LeaseDuration: time.Minute})
		require.NoError(t, err)
		require.NotNil(t, lease)
		return guard.RunWithLease(ctx, lease, request, nil)
	}
	run, err := wf.GetJobForRun(ctx, guard, request)
	if err != nil {
		return wf.JobRunOutcome{}, err
	}
	return run.Run(nil)
}

func timedChaptersFor(t *testing.T, db *timedAcceptanceDB, key jobdb.JobKey) ([]jobdb.Chapter, []timedRecord) {
	t.Helper()
	chapters, err := db.ListChapters(celltest.Context(t.Context()), jobdb.ListChaptersRequest{JobKey: key})
	require.NoError(t, err)
	var records []timedRecord
	for _, chapter := range chapters {
		record, err := timedRecordFor(chapter, key)
		require.NoError(t, err)
		if record != nil {
			records = append(records, *record)
		}
	}
	return chapters, records
}

func timedError(t *testing.T, db *timedAcceptanceDB, key jobdb.JobKey, saved timedRecord, code string) jobdb.AppErrorPayload {
	t.Helper()
	chapters, _ := timedChaptersFor(t, db, key)
	var results []jobdb.AppErrorPayload
	for _, chapter := range chapters {
		body, ok := chapter.Body.(jobdb.ExecutionChapter)
		if !ok {
			continue
		}
		record, err := jobdb.DecodeExecutionRecord(body.Record)
		require.NoError(t, err)
		if record.Kind == "result" && record.ID == saved.attemptID() {
			var result jobdb.AppErrorPayload
			require.NoError(t, json.Unmarshal(record.Error, &result))
			require.Equal(t, code, result.Attrs["code"])
			results = append(results, result)
		}
	}
	require.Len(t, results, 1)
	return results[0]
}

func timedWaitReady(t *testing.T, db *timedAcceptanceDB, key jobdb.JobKey, limit time.Duration) {
	t.Helper()
	require.Eventually(t, func() bool {
		state, err := jobdb.GetJobRun(celltest.Context(t.Context()), db, jobdb.GetJobRunRequest{JobKey: key})
		return err == nil && state.Job.Status == jobdb.JobStatusReady
	}, limit, 100*time.Millisecond)
}

func runTimedAcceptanceCase(t *testing.T, root, selector string, scenario timedAcceptanceCase) {
	t.Helper()
	name := scenario.name
	path := filepath.Join(root, name)
	require.NoError(t, os.Mkdir(path, 0700))
	repo := filepath.Join(path, "repo")
	require.NoError(t, os.Mkdir(repo, 0700))
	timedGit(t, repo, "init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "tracked-retry-marker"), []byte("original\n"), 0600))
	op := filepath.Join(repo, "ops", "timed")
	require.NoError(t, os.MkdirAll(op, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(op, "op.yaml"), []byte(timedFixtureManifest), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(op, "fixture.cjs"), []byte(timedFixtureScript), 0600))
	timedGit(t, repo, "add", ".")
	timedGit(t, repo, "-c", "user.email=fixture@example.invalid", "-c", "user.name=Fixture", "commit", "-m", "Fixture checkout")
	cutoff := 21600
	if name == "expire_parked" || name == "expire_queued" || name == "healthy_admitted_past_cutoff" {
		cutoff = 20
	}
	if name == "provider_floor_reaches_cutoff" {
		cutoff = scenario.floor
	}
	if scenario.cutoff != 0 {
		cutoff = scenario.cutoff
	}
	leading := filepath.Join(path, "launches")
	dependent := filepath.Join(path, "dependent")
	ctx := celltest.Context(t.Context())
	config := sqlite.Config{DBPath: filepath.Join(path, "jobs.db"), Projects: jobdbcelltest.UnrestrictedProjects{}}
	db := &timedAcceptanceDB{}
	open := func() {
		var err error
		db.Runtime, err = sqlite.NewFromConfig(ctx, config)
		require.NoError(t, err)
	}
	closeDB := func() { require.NoError(t, db.Close(context.Background())) }
	open()
	t.Cleanup(closeDB)
	if name == "interrupted_timer_commit" || name == "lost_handoff_ack" {
		db.fault = name
	}
	celltest.Create(t, db, "timed-tests", "test", repo)
	timeout := ""
	if name == "shorter_enclosing_deadline" {
		timeout = "    timeout: 20s\n"
	}
	recipe := fmt.Sprintf(`id: timed-eagain-real
workspace: {cell: test, ref: main}
sequence:
  - id: codex
    op: %s
%s    inputs:
      root: '${{ context.environment.op.worktree_path }}'
      fixture: %q
      scenario: %q
      floor: %d
      cutoff: %d
      cursor: original
  - id: dependent
    op: command_execution
    inputs:
      env: {MARKER: %q}
      run: 'touch "$MARKER"'
outputs: {result: '${{ sequence.codex.outputs }}'}
`, selector, timeout, path, name, scenario.floor, cutoff, dependent)
	job := contextual.JobContext{Workflow: contextual.WorkflowContext{CellName: "test"}, GitBase: contextual.GitBaseContext{BaseRepo: repo, BaseRef: "main"}}
	data := jobdb.NewTaskDataOrPanic(workflowctl.StartJob{TenantId: "timed-tests", RecipeName: "timed-eagain-real", JobContext: job, GitRef: "main", Cell: "test", CellRepo: celltest.Repo(repo)}, jobdb.NewArtifactFromBytes("timed-eagain-real"+starter.RecipeArtifactSuffix, []byte(recipe)))
	jobHandle, err := db.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{TenantId: "timed-tests", JobType: "recipe", Data: data, RunPolicy: jobdb.RunPolicy{Retry: jobdb.RetryPolicy{MaximumAttempts: 1}}, Cell: "test", CellRepo: celltest.Repo(repo)}})
	require.NoError(t, err)
	key := jobHandle.JobKey
	var clock atomic.Int64
	first := &timedAcceptanceWorker{clock: &clock, maxDraw: scenario.maxDraw, unsupported: name == "unsupported_initial_route"}
	capped := name == "capped_jitter" || name == "provider_floor_below_cap" || name == "provider_floor_at_cap"
	if capped {
		first.age = time.Second
	}
	launches := func(want int) []string {
		bytes, err := os.ReadFile(leading)
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(string(bytes)), "\n")
		require.Len(t, lines, want)
		return lines
	}
	outcome, err := timedActivation(t, db, key, "initial", true, false, first)
	if _, launchErr := os.Stat(leading); launchErr != nil {
		t.Fatalf("fixture did not launch: run=%v status=%s task=%v launch log=%v", err, outcome.Status, outcome.JobError, launchErr)
	}
	chapters, records := timedChaptersFor(t, db, key)
	launches(1)
	if name == "unsupported_initial_route" {
		require.NoError(t, err)
		require.Empty(t, records)
		require.NoError(t, outcome.JobError)
		require.Equal(t, wf.JobRunCompleted, outcome.Status)
		require.FileExists(t, dependent)
		return
	}
	require.NoFileExists(t, dependent)
	require.Len(t, records, 1)
	saved := records[0]
	for _, chapter := range chapters {
		if body, ok := chapter.Body.(jobdb.ExecutionChapter); ok {
			record, err := jobdb.DecodeExecutionRecord(body.Record)
			require.NoError(t, err)
			require.False(t, record.Kind == "result" && record.ID == saved.attemptID(), "park must not publish the original task result")
		}
	}
	require.EqualValues(t, 1, saved.Count)
	require.Contains(t, saved.Selector, "/ops/timed")
	require.False(t, saved.RetryBefore.After(first.request.RetryBefore))
	if db.fault == "" {
		require.NoError(t, err)
		require.Equal(t, wf.JobRunSuspended, outcome.Status, "%v", outcome.JobError)
	} else {
		require.True(t, db.tripped)
		require.Condition(t, func() bool { return err != nil || outcome.JobError != nil })
	}
	if timedFixturePersists(name) {
		require.Equal(t, extensioneagain.Persist, saved.Mode)
		bytes, err := os.ReadFile(filepath.Join(path, "expected.bin"))
		require.NoError(t, err)
		require.Greater(t, len(bytes), 128*1024)
		require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(bytes)), saved.CheckpointID)
		var largeOutbox bool
		for _, chapter := range chapters {
			if chapter.Ordinal == saved.Checkpoint {
				for _, artifact := range chapter.Artifacts {
					largeOutbox = largeOutbox || (artifact.Name == "_c2j/eagain-outbox.tar" && artifact.Size > 128*1024 && artifact.Digest != "")
				}
			}
		}
		require.True(t, largeOutbox, "checkpoint must include a durable SQLite outbox artifact")
	} else {
		require.Equal(t, extensioneagain.Abandon, saved.Mode)
	}
	floorCase := strings.HasPrefix(name, "provider_floor_")
	noLegalTime := name == "provider_floor_reaches_cutoff"
	assertFloor := func(record timedRecord, probe *timedAcceptanceWorker) {
		require.NotNil(t, probe.request.NotBefore)
		floor := *probe.request.NotBefore
		require.Equal(t, time.Duration(scenario.floor)*time.Second, floor.Sub(record.FailedAt))
		require.False(t, record.EligibleAt.Before(floor))
		want := time.Duration(scenario.floor) * time.Second
		if scenario.maxDraw {
			want = map[string]time.Duration{
				"provider_floor_in_band":        15 * time.Second,
				"provider_floor_overtakes_band": 17500 * time.Millisecond,
				"provider_floor_below_cap":      300 * time.Second,
				"provider_floor_at_cap":         300 * time.Second,
				"provider_floor_above_cap":      421500 * time.Millisecond,
			}[name]
			if scenario.cutoff == 421 {
				want = 421*time.Second - time.Nanosecond
			}
		}
		require.Equal(t, want, record.EligibleAt.Sub(record.FailedAt), "sealed SQLite eligibility")
	}
	if floorCase && !noLegalTime && !capped {
		assertFloor(saved, first)
	}
	if name == "shorter_enclosing_deadline" {
		require.True(t, saved.EligibleAt.Before(saved.RetryBefore))
		require.LessOrEqual(t, saved.RetryBefore.Sub(saved.FailedAt), 20*time.Second)
		require.True(t, saved.RetryBefore.Before(first.request.RetryBefore))
	}
	if capped {
		for index, delay := range []time.Duration{27 * time.Second, 54 * time.Second, 108 * time.Second, 216 * time.Second, 270 * time.Second, 300 * time.Second} {
			timedWaitReady(t, db, key, 5*time.Second)
			probe := &timedAcceptanceWorker{clock: &clock, age: time.Second, maxDraw: index == 5 && (name == "capped_jitter" || scenario.maxDraw)}
			out, err := timedActivation(t, db, key, "pacing", false, index%2 == 0, probe)
			require.NoError(t, err)
			require.Equal(t, wf.JobRunSuspended, out.Status, "%v", out.JobError)
			_, history := timedChaptersFor(t, db, key)
			require.Len(t, history, index+2)
			next := history[len(history)-1]
			require.Equal(t, min(index+1, 5), next.Step)
			require.EqualValues(t, index+2, next.Count)
			require.Equal(t, saved.Invocation, next.Invocation)
			require.Equal(t, saved.Attempt, next.Attempt)
			require.Equal(t, saved.RetryBefore, next.RetryBefore)
			if floorCase && index == 5 {
				assertFloor(next, probe)
				state, err := db.GetJob(ctx, key)
				require.NoError(t, err)
				require.Equal(t, jobdb.JobStatusAwaitingFuture, state.Status)
			} else {
				require.Equal(t, delay, next.EligibleAt.Sub(next.FailedAt))
			}
		}
		launches(7)
		require.NoFileExists(t, dependent)
		return
	}
	info, err := db.GetJob(ctx, key)
	require.NoError(t, err)
	pointer, err := getTimedPointer(info.ClientPayload)
	require.NoError(t, err)
	if name == "interrupted_timer_commit" {
		require.Zero(t, pointer)
	} else {
		require.Equal(t, saved.Ordinal, pointer)
	}
	if name != "interrupted_timer_commit" && !noLegalTime {
		require.Equal(t, jobdb.JobStatusAwaitingFuture, info.Status)
		require.Equal(t, &jobdb.Route{JobType: "recipe"}, info.NextRoute)
		state, err := jobdb.GetJobRun(ctx, db, jobdb.GetJobRunRequest{JobKey: key})
		require.NoError(t, err)
		require.WithinDuration(t, saved.EligibleAt, state.Job.AvailableAt, time.Millisecond, "SQLite wake must match committed eligibility")
		lease, err := db.Runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: key, Routes: []jobdb.Route{{JobType: "recipe"}}, WorkerID: "early", LeaseDuration: time.Minute})
		require.NoError(t, err)
		require.Nil(t, lease)
	}
	stopParked := name == "cancel_parked" || (floorCase && !noLegalTime)
	if stopParked {
		require.NoError(t, db.CancelJob(ctx, jobdb.CancelJobRequest{JobKey: key, Reason: "fixture cleanup"}))
	}
	closeDB()
	open()
	if stopParked {
		info, err := db.GetJob(ctx, key)
		require.NoError(t, err)
		require.Equal(t, jobdb.JobStatusCancelled, info.Status)
		_, retained := timedChaptersFor(t, db, key)
		require.Equal(t, []timedRecord{saved}, retained)
		launches(1)
		return
	}
	if name == "interrupted_timer_commit" {
		timedWaitReady(t, db, key, 5*time.Second)
		probe := &timedAcceptanceWorker{clock: &clock}
		repark, err := timedActivation(t, db, key, "recover-before-timer", false, true, probe)
		require.NoError(t, err)
		require.Equal(t, wf.JobRunSuspended, repark.Status, "%v", repark.JobError)
		require.False(t, probe.ran, "no process before saved eligibility")
		require.Zero(t, probe.draws)
		_, retained := timedChaptersFor(t, db, key)
		require.Equal(t, []timedRecord{saved}, retained)
		launches(1)
	}
	if noLegalTime {
		require.True(t, saved.EligibleAt.IsZero())
		clock.Store(saved.RetryBefore.UnixNano())
	}
	if name == "expire_parked" || name == "shorter_enclosing_deadline" {
		time.Sleep(time.Until(saved.RetryBefore))
	}
	timedWaitReady(t, db, key, 85*time.Second)
	if name == "cancel_queued" {
		require.NoError(t, db.CancelJob(ctx, jobdb.CancelJobRequest{JobKey: key, Reason: "cancel queued retry"}))
		lease, err := db.Runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: key, Routes: []jobdb.Route{{JobType: "recipe"}}, WorkerID: "after-cancel", LeaseDuration: time.Minute})
		require.NoError(t, err)
		require.Nil(t, lease)
		closeDB()
		open()
		info, err := db.GetJob(ctx, key)
		require.NoError(t, err)
		require.Equal(t, jobdb.JobStatusCancelled, info.Status)
		_, retained := timedChaptersFor(t, db, key)
		require.Equal(t, []timedRecord{saved}, retained)
		launches(1)
		require.NoFileExists(t, dependent)
		return
	}
	if name == "expire_queued" {
		require.True(t, time.Now().Before(saved.RetryBefore), "observe real readiness before cutoff")
		time.Sleep(time.Until(saved.RetryBefore))
	}
	replacement := &timedAcceptanceWorker{clock: &clock, age: scenario.age, unsupported: name == "unsupported_resume_route"}
	if name == "expire_at_launch" {
		replacement.expireAtLaunch = saved.RetryBefore
	}
	if name == "healthy_admitted_past_cutoff" {
		done := make(chan struct{})
		defer close(done)
		go func() {
			tick := time.NewTicker(25 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-done:
					return
				case <-tick.C:
					if _, err := os.Stat(filepath.Join(path, "admitted")); err == nil {
						if !time.Now().Before(saved.RetryBefore) {
							_ = os.WriteFile(filepath.Join(path, "continue"), nil, 0600)
							return
						}
					}
				}
			}
		}()
	}
	outcome, err = timedActivation(t, db, key, "replacement", false, !scenario.ordinary, replacement)
	require.NoError(t, err)
	if name == "shorter_enclosing_deadline" {
		var timeout jobdb.TimeoutError
		require.ErrorAs(t, outcome.JobError, &timeout)
		closeDB()
		open()
		run, err := jobdb.GetJobRun(ctx, db, jobdb.GetJobRunRequest{JobKey: key, IncludeOutputs: true})
		require.NoError(t, err)
		require.NotEmpty(t, run.Attempts)
		last := run.Attempts[len(run.Attempts)-1]
		require.NotNil(t, last.Outcome.Error)
		require.Equal(t, jobdb.TaskErrorKindTimeout, last.Outcome.Error.Kind)
		_, retained := timedChaptersFor(t, db, key)
		require.Equal(t, []timedRecord{saved}, retained)
		launches(1)
		require.NoFileExists(t, dependent)
		return
	}
	if name == "unsupported_resume_route" {
		require.ErrorContains(t, outcome.JobError, "timed_eagain_incompatible")
		timedError(t, db, key, saved, "timed_eagain_incompatible")
		_, retained := timedChaptersFor(t, db, key)
		require.Equal(t, []timedRecord{saved}, retained)
		require.Zero(t, replacement.draws)
		launches(1)
		require.NoFileExists(t, dependent)
		return
	}
	if strings.HasPrefix(name, "expire_") || noLegalTime {
		require.ErrorContains(t, outcome.JobError, extensioneagain.ExpiredMessage)
		closeDB()
		open()
		failure := timedError(t, db, key, saved, "provider_retry_exhausted")
		require.Equal(t, extensioneagain.ExpiredMessage, failure.Message)
		require.Equal(t, "retry_admission", failure.Attrs["stage"])
		require.EqualValues(t, 1, failure.Attrs["retry_count"])
		require.Equal(t, saved.RetryBefore.Format(time.RFC3339Nano), failure.Attrs["retry_before"])
		_, retained := timedChaptersFor(t, db, key)
		require.Equal(t, []timedRecord{saved}, retained)
		launches(1)
		require.NoFileExists(t, dependent)
		return
	}
	lines := launches(2)
	var resume extensioneagain.TimedResume
	resumeJSON, err := os.ReadFile(filepath.Join(path, "resume.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(resumeJSON, &resume))
	require.Equal(t, saved.TimedResume, resume)
	if name == "lost_handoff_ack" || name == "interrupted_timer_commit" {
		require.Zero(t, replacement.draws)
		_, retained := timedChaptersFor(t, db, key)
		require.Equal(t, []timedRecord{saved}, retained)
	}
	require.NotEqual(t, strings.SplitN(lines[0], "|", 2)[0], strings.SplitN(lines[1], "|", 2)[0])
	if scenario.age > 0 {
		require.Equal(t, wf.JobRunSuspended, outcome.Status, "%v", outcome.JobError)
		_, records = timedChaptersFor(t, db, key)
		require.Len(t, records, 2)
		require.Equal(t, saved.Invocation, records[1].Invocation)
		require.Equal(t, saved.Attempt, records[1].Attempt)
		require.Equal(t, saved.RetryBefore, records[1].RetryBefore)
		require.EqualValues(t, 2, records[1].Count)
		step := 1
		minDelay, maxDelay := 27*time.Second, 30*time.Second
		if scenario.age > 300*time.Second {
			step, minDelay, maxDelay = 0, 13500*time.Millisecond, 15*time.Second
			require.Equal(t, extensioneagain.Abandon, records[1].Mode)
			require.Equal(t, saved.Checkpoint, records[1].Checkpoint)
		}
		require.Equal(t, step, records[1].Step)
		delay := records[1].EligibleAt.Sub(records[1].FailedAt)
		require.GreaterOrEqual(t, delay, minDelay)
		require.LessOrEqual(t, delay, maxDelay)
		require.NoFileExists(t, dependent)
		require.NoError(t, db.CancelJob(ctx, jobdb.CancelJobRequest{JobKey: key, Reason: "fixture cleanup"}))
		return
	}
	require.NoError(t, outcome.JobError)
	require.Equal(t, wf.JobRunCompleted, outcome.Status)
	require.FileExists(t, dependent)
	if timedFixturePersists(name) {
		require.Contains(t, lines[1], "|resumed")
	} else {
		require.Contains(t, lines[1], "|original")
	}
	if name == "healthy_admitted_past_cutoff" {
		require.False(t, time.Now().Before(saved.RetryBefore))
	}
}

func timedFixturePersists(name string) bool {
	return name != "abandon_replacement" && name != "unsupported_initial_route"
}

const timedFixtureManifest = `name: timed
shell: sh
run: node fixture.cjs
input_schema: {type: object, required: [root, fixture, scenario, floor, cutoff, cursor]}
output_schema: {type: object, required: [done]}
`

const timedFixtureScript = `const assert = require('node:assert/strict');
const fs = require('node:fs');
const { createHash, randomBytes } = require('node:crypto');
const { dirname, join } = require('node:path');
const { setTimeout: delay } = require('node:timers/promises');
const { root, fixture, scenario: name, floor, cutoff, cursor } = JSON.parse(fs.readFileSync(0, 'utf8'));
const marker = join(root, 'tracked-retry-marker');
const checkpoint = join(dirname(root), 'outbox', 'checkpoint.bin');
const expected = join(fixture, 'expected.bin');
const envelope = process.env.C2J_EXTENSION_EAGAIN_RESUME;
const version = process.env.C2J_EXTENSION_EAGAIN_TIMED_VERSION;
const digest = bytes => createHash('sha256').update(bytes).digest('hex');
const done = () => console.log(JSON.stringify({output: {done: true}}));

async function run() {
  fs.appendFileSync(join(fixture, 'launches'), root + '|' + cursor + '\n');
  if (name === 'unsupported_initial_route') {
    assert.notEqual(version, '2');
    assert.equal(envelope, undefined);
    return done();
  }
  assert.equal(version, '2');
  const resume = envelope && JSON.parse(envelope);
  const cappedFloor = ['provider_floor_below_cap', 'provider_floor_at_cap'].includes(name);
  if (resume) {
    fs.writeFileSync(join(fixture, 'resume.json'), envelope);
    assert.equal(resume.version, 2);
    if (name === 'abandon_replacement') {
      assert.equal(fs.readFileSync(marker, 'utf8'), 'original\n');
      assert.equal(cursor, 'original');
      assert.equal(fs.existsSync(checkpoint), false);
      assert.equal(resume.mode, 'abandon');
      assert.equal(resume.checkpoint_id, undefined);
    } else {
      assert.equal(fs.readFileSync(marker, 'utf8'), 'retained\n');
      assert.equal(cursor, 'resumed');
      const bytes = fs.readFileSync(checkpoint);
      assert.deepEqual(bytes, fs.readFileSync(expected));
      assert.equal(resume.mode, 'persist');
      assert.equal(resume.checkpoint_id, digest(bytes));
    }
    if (name === 'healthy_admitted_past_cutoff') {
      fs.writeFileSync(join(fixture, 'admitted'), '');
      for (let count = 0; !fs.existsSync(join(fixture, 'continue')); count++) {
        assert.ok(count < 300, 'release barrier timed out');
        await delay(50);
      }
    }
    if (!name.startsWith('pacing_') && name !== 'capped_jitter' && !cappedFloor) return done();
  }
  fs.writeFileSync(marker, 'retained\n');
  const bytes = randomBytes(132 * 1024);
  bytes.write('timed\0checkpoint');
  fs.writeFileSync(checkpoint, bytes);
  fs.writeFileSync(expected, bytes);
  const backdate = name === 'capped_jitter' || (cappedFloor && (!resume || resume.count < 6));
  const failed = Date.now() - (backdate ? 310000 : 0);
  const at = seconds => new Date(failed + seconds * 1000).toISOString();
  const eagain = {version: 2, mode: 'abandon', failed_at: at(0), retry_before: at(cutoff)};
  if (!backdate && floor > 0) eagain.not_before = at(floor);
  if (name !== 'abandon_replacement' && !(name === 'pacing_above_300s' && resume)) {
    Object.assign(eagain, {mode: 'persist', next_inputs: {cursor: 'resumed'}, checkpoint_id: digest(bytes)});
  }
  console.log(JSON.stringify({eagain}));
  process.exitCode = 77;
}
run().catch(error => { console.error(error); process.exitCode = 1; });
`
