package compiler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/executionruntime"
	"github.com/colony-2/c2j/pkg/jobconfig"
	"github.com/colony-2/c2j/pkg/jobdbschema"
	"github.com/colony-2/c2j/pkg/jobrestart"
	coreops "github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/c2j/pkg/ops/jobconfigop"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/starter"
	workerops "github.com/colony-2/c2j/pkg/worker/ops"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	workflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

type jobConfigConflictRuntime struct {
	jobdb.ConsumerRuntime
	lease    jobdb.ExecutionLease
	conflict error
}

func (runtime *jobConfigConflictRuntime) GetJobLease(ctx context.Context, req jobdb.GetJobLeaseRequest) (jobdb.ExecutionLease, error) {
	lease, err := runtime.ConsumerRuntime.GetJobLease(ctx, req)
	runtime.lease = lease
	return lease, err
}

func (runtime *jobConfigConflictRuntime) PutChapter(ctx context.Context, req jobdb.PutChapterRequest) error {
	if body, ok := req.Chapter.Body.(jobdb.ExecutionChapter); ok && runtime.conflict == nil {
		record, err := jobdb.DecodeExecutionRecord(body.Record)
		if err != nil {
			return err
		}
		if record.Kind == "result" && record.Output != nil && bytes.Contains(record.Output.Data, []byte(`"job_config_change":true`)) {
			winner := req
			record.Output.Data = bytes.Replace(record.Output.Data, []byte(`"edited"`), []byte(`"winner"`), 1)
			raw, err := json.Marshal(record)
			if err != nil {
				return err
			}
			winner.Chapter.Body = jobdb.ExecutionChapter{Record: raw}
			if err := runtime.ConsumerRuntime.PutChapter(ctx, winner); err != nil {
				return err
			}
			runtime.conflict = runtime.ConsumerRuntime.PutChapter(ctx, req)
			if !errors.Is(runtime.conflict, jobdb.ErrConflict) {
				return fmt.Errorf("second commit did not conflict: %v", runtime.conflict)
			}
			if err := runtime.lease.Reschedule(ctx, jobdb.RescheduleExecutionRequest{NextRoute: runtime.lease.Route()}); err != nil {
				return err
			}
			return runtime.conflict
		}
	}
	return runtime.ConsumerRuntime.PutChapter(ctx, req)
}

const configRecipe = `id: config
sequence:
- id: before
  op: config_echo
  inputs: {value: '${{ context.config.?color.orValue("fallback") }}'}
- id: set
  op: job_config_set
  perms: {job_config_set: true}
  inputs: {set: {color: edited}}
- id: boundary
  sequence:
  - id: observe
    op: config_echo
    inputs: {value: '${{ context.config.?color.orValue("fallback") }}'}
  outputs: {value: '${{ sequence.observe.outputs.value }}'}
- id: later
  op: config_echo
  inputs: {value: '${{ context.config.?color.orValue("fallback") }}'}
- id: remove
  op: job_config_set
  perms: {job_config_set: true}
  inputs: {remove: [color]}
- id: after
  op: config_echo
  inputs: {value: '${{ context.config.?color.orValue("fallback") }}'}
outputs:
  before: '${{ sequence.before.outputs.value }}'
  boundary: '${{ sequence.boundary.outputs.value }}'
  later: '${{ sequence.later.outputs.value }}'
  after: '${{ sequence.after.outputs.value }}'
`

func TestJobConfigStartEditReplayAndRestart(t *testing.T) {
	for _, backend := range []string{"sqlite", "remote"} {
		t.Run(backend, func(t *testing.T) {
			ctx := celltest.Context(t.Context())
			var calls atomic.Int32
			var observedMu sync.Mutex
			var observed []string
			type probe struct {
				Value string `json:"value"`
			}
			echo := coreops.NewActivityMappedOpV2[probe, probe](coreops.OpMetadata{Type: "config_echo"}, func(_ coreops.OpDependencies, _ context.Context, input probe) (probe, error) {
				observedMu.Lock()
				observed = append(observed, input.Value)
				observedMu.Unlock()
				calls.Add(1)
				return input, nil
			})
			withRegisteredOps(t, echo, jobconfigop.GetOp())
			runtime := newTimeoutReproRuntime(t, backend).ConsumerRuntime
			guard := executionruntime.New(runtime, execution.Allocation{SchemaVersion: 1})
			registry, err := workerops.NewActivityRegistry()
			require.NoError(t, err)
			workers, err := NewRecipeWorker(coreops.NewServiceDepsBuilder().Build(), registry)
			require.NoError(t, err)
			engine, err := workflow.NewEngineBuilder().WithRuntime(guard).WithWorkerTenantId("config").PlusWorkers(workers.JobWorker).BuildEngine()
			require.NoError(t, err)
			engine = jobdbschema.WorkflowEngine{Engine: engine, Registry: runtime.(jobdb.JobSchemaRegistry)}
			job, git := GenerateTestContext()
			repository := celltest.Repo(job.GitBase.BaseRepo)
			celltest.Create(t, runtime, "config", "test", repository)
			_, err = runtime.(jobdb.ConfigurationAdmin).SetTenantConfigurationValue(ctx, jobdb.SetTenantConfigurationValueRequest{TenantID: "config", Name: "color", Value: json.RawMessage(`"tenant"`)})
			require.NoError(t, err)
			submit := func(yaml string, config jobconfig.Values) jobdb.JobKey {
				rec, err := recipe.LoadRecipeFromString([]byte(yaml))
				require.NoError(t, err)
				ref, err := starter.StartRecipeJob(ctx, workflowctl.StartJob{TenantId: "config", RecipeName: "config", JobContext: job, GitRef: git.ParentRef, Cell: "test", CellRepo: repository, Config: config}, engine, *rec)
				require.NoError(t, err)
				return ref.Key()
			}
			var tasks []workflow.TaskWorker
			for _, worker := range workers.TaskWorkers {
				tasks = append(tasks, guard.WrapTaskWorker(worker))
			}
			run := func(key jobdb.JobKey) workflow.JobRunOutcome {
				runnable, err := workflow.GetJobForRun(ctx, guard, workflow.GetJobForRunRequest{JobKey: key, JobWorker: workers.JobWorker, TaskWorkers: tasks, WorkerID: "config-test", LeaseDuration: time.Minute})
				require.NoError(t, err)
				out, err := runnable.Run(nil)
				require.NoError(t, err)
				return out
			}
			check := func(key jobdb.JobKey, expected string) {
				out := run(key)
				require.Equal(t, workflow.JobRunCompleted, out.Status, "%v", out.JobError)
				raw, err := out.Output.GetData()
				require.NoError(t, err)
				requireJobOutputJSONEq(t, expected, raw)
			}
			start := submit(configRecipe, jobconfig.Values{"color": json.RawMessage(`"start"`)})
			check(start, `{"before":"start","boundary":"edited","later":"edited","after":"tenant"}`)
			sourceHistory, err := runtime.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: start})
			require.NoError(t, err)
			history, err := engine.GetJobRun(ctx, jobdb.GetJobRunRequest{JobKey: start, IncludeOutputs: true})
			require.NoError(t, err)
			var scopeID string
			for _, event := range history.Execution {
				if event.Record.Kind == "scope" && strings.HasSuffix(event.Record.ID, `scope:"sequence:boundary"#1`) {
					scopeID = event.Record.ID
				}
			}
			require.NotEmpty(t, scopeID)
			changes := 0
			for _, task := range executionTaskRuns(history) {
				if task.TaskType == "job_config_set:job_config_set" {
					for _, attempt := range task.Attempts {
						require.NotNil(t, attempt.Output)
						_, err := configChangeFromOutcome(attempt.Output.Data)
						require.NoError(t, err)
						changes++
					}
				}
			}
			require.Equal(t, 2, changes)
			restart := func(source jobdb.JobKey, scope string, id string, config jobconfig.Values) jobdb.JobKey {
				ref, err := starter.RestartRecipeJob(ctx, engine, source, scope, nil, starter.RestartOptions{RequestID: id, Config: config})
				require.NoError(t, err)
				return ref.Key()
			}
			without := restart(start, scopeID, "without-config", nil)
			check(without, `{"before":"start","boundary":"edited","later":"edited","after":"tenant"}`)
			with := restart(start, scopeID, "with-config", jobconfig.Values{"color": json.RawMessage(`"override"`)})
			check(with, `{"before":"start","boundary":"override","later":"override","after":"tenant"}`)
			withHistory, err := engine.GetJobRun(ctx, jobdb.GetJobRunRequest{JobKey: with})
			require.NoError(t, err)
			var laterScope string
			for _, event := range withHistory.Execution {
				if event.Record.Kind == "scope" && strings.HasSuffix(event.Record.ID, `scope:"op:later"#1`) {
					laterScope = event.Record.ID
				}
			}
			require.NotEmpty(t, laterScope)
			retained := restart(with, laterScope, "keep-config", nil)
			check(retained, `{"before":"start","boundary":"override","later":"override","after":"tenant"}`)
			repeated := restart(with, scopeID, "replace-config", nil)
			check(repeated, `{"before":"start","boundary":"edited","later":"edited","after":"tenant"}`)
			physical, err := runtime.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: repeated})
			require.NoError(t, err)
			var oldMarker, newMarker *jobdb.Chapter
			for _, chapter := range physical {
				body, ok := chapter.Body.(jobdb.ExecutionChapter)
				if !ok {
					continue
				}
				record, err := jobdb.DecodeExecutionRecord(body.Record)
				require.NoError(t, err)
				if record.Kind != "restart" || record.ID != scopeID || record.Source == nil {
					continue
				}
				switch *record.Source {
				case start:
					oldMarker = &chapter
					require.Contains(t, string(record.Payload), `"color":"override"`)
				case with:
					newMarker = &chapter
					require.Empty(t, record.Payload)
				}
			}
			require.NotNil(t, oldMarker, "replaced marker remains in the physical chapter log")
			require.NotNil(t, newMarker)
			require.Less(t, oldMarker.Ordinal, newMarker.Ordinal)
			marker, err := runtime.GetChapter(ctx, jobdb.ChapterRef{JobKey: repeated, Ordinal: oldMarker.Ordinal})
			require.NoError(t, err)
			require.Equal(t, oldMarker.Body, marker.Body)
			fromSubmission := restart(with, starter.SubmissionRestartScopeID, "at-start", nil)
			check(fromSubmission, `{"before":"start","boundary":"edited","later":"edited","after":"tenant"}`)
			restartSubmission := restart(fromSubmission, starter.SubmissionRestartScopeID, "repeat-start", nil)
			check(restartSubmission, `{"before":"start","boundary":"edited","later":"edited","after":"tenant"}`)
			scopedAfterSubmission := restart(fromSubmission, scopeID, "scoped-after-submission", nil)
			check(scopedAfterSubmission, `{"before":"start","boundary":"edited","later":"edited","after":"tenant"}`)
			startAfterScoped := restart(scopedAfterSubmission, starter.SubmissionRestartScopeID, "start-after-scoped", nil)
			check(startAfterScoped, `{"before":"start","boundary":"edited","later":"edited","after":"tenant"}`)

			callsBeforeReplay := calls.Load()
			replayer := NewRecipeJobWorker(RecipeJobWorkerOptions{ReadOnlyReplay: true})
			result, err := engine.ReplayJobRun(ctx, workflow.ReplayRunRequest{JobKey: start, JobWorker: replayer})
			require.NoError(t, err)
			raw, err := result.GetData()
			require.NoError(t, err)
			requireJobOutputJSONEq(t, `{"before":"start","boundary":"edited","later":"edited","after":"tenant"}`, raw)
			require.Equal(t, callsBeforeReplay, calls.Load())
			after, err := runtime.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: start})
			require.NoError(t, err)
			require.Equal(t, sourceHistory, after)
			denied := submit(strings.ReplaceAll(configRecipe, "  perms: {job_config_set: true}\n", ""), nil)
			out := run(denied)
			require.NotEqual(t, workflow.JobRunCompleted, out.Status)
			require.ErrorContains(t, out.JobError, "requires perms.job_config_set")

			if backend != "sqlite" {
				return
			}
			conflicted := submit(configRecipe, nil)
			fault := &jobConfigConflictRuntime{ConsumerRuntime: runtime}
			faultGuard := executionruntime.New(fault, execution.Allocation{SchemaVersion: 1})
			faultTasks := make([]workflow.TaskWorker, 0, len(workers.TaskWorkers))
			for _, worker := range workers.TaskWorkers {
				faultTasks = append(faultTasks, faultGuard.WrapTaskWorker(worker))
			}
			runnable, err := workflow.GetJobForRun(ctx, faultGuard, workflow.GetJobForRunRequest{JobKey: conflicted, JobWorker: workers.JobWorker, TaskWorkers: faultTasks, WorkerID: "competing-commit", LeaseDuration: time.Minute})
			require.NoError(t, err)
			observedMu.Lock()
			observed = nil
			observedMu.Unlock()
			interrupted, runErr := runnable.Run(nil)
			t.Logf("ordinary conflict returned status %s, error %v", interrupted.Status, runErr)
			require.ErrorIs(t, fault.conflict, jobdb.ErrConflict)
			check(conflicted, `{"before":"tenant","boundary":"winner","later":"winner","after":"tenant"}`)
			observedMu.Lock()
			defer observedMu.Unlock()
			require.NotContains(t, observed, "edited", "no task observes the losing config return")
		})
	}
}

type jobConfigYieldWorker struct {
	workflow.TaskWorker
}

func (worker jobConfigYieldWorker) Run(ctx workflow.TaskContext, input jobdb.TaskData) (jobdb.TaskData, error) {
	if strings.Contains(ctx.InvocationID, `scope:"op:after"#1`) && !bytes.Contains(ctx.ClientPayload(), []byte(`"phase":"resumed"`)) {
		revision := ctx.ClientPayloadRevision()
		return nil, ctx.Yield(ctx.Context(), workflow.YieldRequest{Reschedule: jobdb.RescheduleExecutionRequest{
			NextRoute: jobdb.Route{JobType: starter.RecipeJobType},
			ClientPayloadUpdate: &jobdb.ClientPayloadUpdate{Mode: "patch", ExpectedRevision: &revision,
				Value: json.RawMessage(`{"phase":"resumed","c2j_submission_config_v1":{"color":"scheduler"}}`)},
		}})
	}
	return worker.TaskWorker.Run(ctx, input)
}

func TestJobConfigAdmissionSurvivesClientPayloadYield(t *testing.T) {
	const source = `id: config
sequence:
- id: before
  op: config_echo
  inputs: {value: '${{ context.config.?color.orValue("fallback") }}'}
- id: after
  op: config_echo
  inputs: {value: '${{ context.config.?color.orValue("fallback") }}'}
outputs:
  before: '${{ sequence.before.outputs.value }}'
  after: '${{ sequence.after.outputs.value }}'
`
	for _, backend := range []string{"sqlite", "remote"} {
		t.Run(backend, func(t *testing.T) {
			ctx := celltest.Context(t.Context())
			type echo struct {
				Value string `json:"value"`
			}
			withRegisteredOps(t, coreops.NewActivityMappedOpV2[echo, echo](coreops.OpMetadata{Type: "config_echo"}, func(_ coreops.OpDependencies, _ context.Context, input echo) (echo, error) {
				return input, nil
			}))
			runtime := newTimeoutReproRuntime(t, backend).ConsumerRuntime
			guard := executionruntime.New(runtime, execution.Allocation{SchemaVersion: 1})
			registry, err := workerops.NewActivityRegistry()
			require.NoError(t, err)
			workers, err := NewRecipeWorker(coreops.NewServiceDepsBuilder().Build(), registry)
			require.NoError(t, err)
			engine, err := workflow.NewEngineBuilder().WithRuntime(guard).WithWorkerTenantId("config").PlusWorkers(workers.JobWorker).BuildEngine()
			require.NoError(t, err)
			submitter := jobdbschema.WorkflowEngine{Engine: engine, Registry: runtime.(jobdb.JobSchemaRegistry)}
			job, git := GenerateTestContext()
			repository := celltest.Repo(job.GitBase.BaseRepo)
			celltest.Create(t, runtime, "config", "test", repository)
			rec, err := recipe.LoadRecipeFromString([]byte(source))
			require.NoError(t, err)
			initial, err := starter.StartRecipeJob(ctx, workflowctl.StartJob{TenantId: "config", RecipeName: "config", JobContext: job, GitRef: git.ParentRef, Cell: "test", CellRepo: repository,
				Config: jobconfig.Values{"color": json.RawMessage(`"start"`)}}, submitter, *rec)
			require.NoError(t, err)
			run := func(key jobdb.JobKey, yield bool) workflow.JobRunOutcome {
				var tasks []workflow.TaskWorker
				for _, worker := range workers.TaskWorkers {
					worker = guard.WrapTaskWorker(worker)
					if yield && worker.Name() == "config_echo:config_echo" {
						worker = jobConfigYieldWorker{worker}
					}
					tasks = append(tasks, worker)
				}
				runnable, err := workflow.GetJobForRun(ctx, guard, workflow.GetJobForRunRequest{JobKey: key, JobWorker: workers.JobWorker, TaskWorkers: tasks, WorkerID: "config-test", LeaseDuration: time.Minute})
				require.NoError(t, err)
				outcome, err := runnable.Run(nil)
				require.NoError(t, err)
				return outcome
			}
			restart := func(key jobdb.JobKey, scope, request, override string) jobdb.JobKey {
				var config jobconfig.Values
				if override != "" {
					config = jobconfig.Values{"color": json.RawMessage(override)}
				}
				ref, err := starter.RestartRecipeJob(ctx, submitter, key, scope, nil, starter.RestartOptions{RequestID: request, Config: config})
				require.NoError(t, err)
				require.NotEqual(t, key, ref.Key())
				info, err := runtime.GetJob(ctx, ref.Key())
				require.NoError(t, err)
				require.NotContains(t, string(info.ClientPayload), `"c2j_submission_config_v1"`)
				return ref.Key()
			}
			check := func(path string, outcome workflow.JobRunOutcome, before, after string) {
				t.Helper()
				require.Equal(t, workflow.JobRunCompleted, outcome.Status, "%v", outcome.JobError)
				raw, err := outcome.Output.GetData()
				require.NoError(t, err)
				var output struct{ Before, After string }
				require.NoError(t, json.Unmarshal(raw, &output))
				if output.Before != before || output.After != after {
					t.Errorf("%s from %q config: got (%q, %q), want (%q, %q)", path, before, output.Before, output.After, before, after)
				}
			}
			key := initial.Key()
			first := run(key, true)
			require.Equal(t, workflow.JobRunSuspended, first.Status, "%v", first.JobError)
			info, err := runtime.GetJob(ctx, key)
			require.NoError(t, err)
			var payload map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(info.ClientPayload, &payload))
			require.JSONEq(t, `"resumed"`, string(payload["phase"]))
			require.JSONEq(t, `{"color":"scheduler"}`, string(payload["c2j_submission_config_v1"]))
			check("same-ID resume", run(key, true), "start", "start")
			history, err := engine.GetJobRun(ctx, jobdb.GetJobRunRequest{JobKey: key})
			require.NoError(t, err)
			var scope string
			for _, event := range history.Execution {
				if event.Record.Kind == "scope" && strings.HasSuffix(event.Record.ID, `scope:"op:after"#1`) {
					scope = event.Record.ID
				}
			}
			require.NotEmpty(t, scope)
			check("scoped restart", run(restart(key, scope, "scoped-no-override", ""), false), "start", "start")
			check("scoped restart with override", run(restart(key, scope, "scoped", `"override"`), false), "start", "override")
			check("submission-cut restart", run(restart(key, starter.SubmissionRestartScopeID, "at-start", ""), false), "start", "start")

			list := jobdb.ListJobsRequest{
				TenantIds: []string{key.TenantId}, IncludeHidden: true,
				Stores: []jobdb.JobStore{jobdb.JobStoreActive, jobdb.JobStoreArchived},
			}
			before, err := runtime.ListJobs(ctx, list)
			require.NoError(t, err)
			require.Len(t, before.Jobs, 4)
			ref, err := starter.RestartRecipeJob(ctx, submitter, key, starter.SubmissionRestartScopeID, nil, starter.RestartOptions{
				RequestID: "invalid-at-start", Config: jobconfig.Values{"color": json.RawMessage(`"override"`)},
			})
			require.ErrorIs(t, err, jobrestart.ErrSubmissionConfigOverride)
			require.Empty(t, ref)
			after, err := runtime.ListJobs(ctx, list)
			require.NoError(t, err)
			require.Equal(t, before, after, "rejected override must not create a job")
		})
	}
}
