package compiler

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/internal/exactjobpairing"
	"github.com/colony-2/c2j/internal/repository"
	"github.com/colony-2/c2j/pkg/contextual"
	"github.com/colony-2/c2j/pkg/jobdbschema"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

func supersessionContext() context.Context {
	allow := func(context.Context, jobdb.JobKey) error { return nil }
	return jobdb.WithJobReadAuthorizer(jobdb.WithJobCancellationAuthorizer(celltest.Context(context.Background()), allow), allow)
}

func expectWaitTargets(t *testing.T, ctx context.Context, db jobdb.ConsumerRuntime, key jobdb.JobKey, condition jobdb.JobPrereqCondition, ids ...string) *jobdb.DependencyWaitInfo {
	t.Helper()
	info, err := db.GetJob(ctx, key)
	require.NoError(t, err)
	require.Equal(t, jobdb.JobStatusPendingJobs, info.Status)
	require.NotNil(t, info.BlockingWait)
	require.Len(t, info.BlockingWait.Dependencies, len(ids))
	for index, id := range ids {
		require.Equal(t, jobdb.ExactDependencyTarget{JobID: id}, info.BlockingWait.Dependencies[index].Target)
		require.Equal(t, condition, info.BlockingWait.Dependencies[index].Condition)
	}
	return info.BlockingWait
}

func submitReplacement(t *testing.T, ctx context.Context, db jobdb.ConsumerRuntime, tenant, id, old string) jobdb.JobKey {
	t.Helper()
	handle, err := db.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{TenantId: tenant, Cell: "test", JobID: id, JobType: "replacement-test-result", Supersede: old, Data: jobdb.NewTaskDataOrPanic(nil)}})
	require.NoError(t, err)
	if old != "" {
		require.NotNil(t, handle.SupersedeOutcome)
		require.Equal(t, jobdb.SupersedeCancelled, handle.SupersedeOutcome.Status)
	}
	return handle.JobKey
}

func completeWaitTarget(t *testing.T, ctx context.Context, db jobdb.ConsumerRuntime, key jobdb.JobKey, jobType string, output jobdb.TaskData, failure error) {
	t.Helper()
	worker := jobworkflow.ExecutionWorker{JobType: jobType, Execute: func(jobworkflow.ExecutionContext, jobdb.JobData) (jobdb.JobData, error) {
		return output, failure
	}}
	run, err := jobworkflow.GetJobForRun(ctx, db, jobworkflow.GetJobForRunRequest{JobKey: key, JobWorker: worker, WorkerID: "replacement-result", LeaseDuration: time.Minute})
	require.NoError(t, err)
	outcome, err := run.Run(nil)
	require.NoError(t, err)
	if failure == nil {
		require.Equal(t, jobworkflow.JobRunCompleted, outcome.Status)
	} else {
		require.Equal(t, jobworkflow.JobRunFailed, outcome.Status)
	}
}

func replacementHistory(t *testing.T, ctx context.Context, db *sqlite.Runtime, key jobdb.JobKey) jobdb.GetJobRunResponse {
	t.Helper()
	history, err := jobdb.GetJobRun(ctx, db, jobdb.GetJobRunRequest{JobKey: key, IncludeInputs: true, IncludeOutputs: true})
	require.NoError(t, err)
	return history
}

func orderedLaunches(t *testing.T, history jobdb.GetJobRunResponse) []string {
	t.Helper()
	for _, entry := range history.Execution {
		if entry.Record.Kind == "result" && strings.Contains(entry.Record.ID, `recipes.run_and_wait:start`) && entry.Record.Output != nil {
			record, err := decodeTaskOutput(entry.Record.Output.Data)
			require.NoError(t, err)
			var launches []string
			for _, id := range record.Activity.OpOutput["job_ids"].([]any) {
				launches = append(launches, id.(string))
			}
			return launches
		}
	}
	t.Fatal("no launch result")
	return nil
}

func restorePreSupersessionWait(t *testing.T) (suspendedReplacementFixture, string) {
	t.Helper()
	return restoreReplacementDatabase(t, "suspended")
}

func restoreReplacementDatabase(t *testing.T, fixtureName string) (suspendedReplacementFixture, string) {
	t.Helper()
	var fixture suspendedReplacementFixture
	manifest := fixtureName
	if fixtureName == "recorded" {
		manifest = "suspended"
	}
	raw, err := os.ReadFile(filepath.Join("testdata/supersession", manifest+".json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &fixture))
	file, err := os.Open(filepath.Join("testdata/supersession", fixtureName+".db.gz"))
	require.NoError(t, err)
	defer file.Close()
	zipped, err := gzip.NewReader(file)
	require.NoError(t, err)
	defer zipped.Close()
	path := filepath.Join(t.TempDir(), "jobs.db")
	destination, err := os.Create(path)
	require.NoError(t, err)
	_, err = io.Copy(destination, zipped)
	require.NoError(t, err)
	require.NoError(t, destination.Close())
	require.NoError(t, celltest.RetireSQLiteFixture(t.Context(), path))
	return fixture, path
}

func TestPreSupersessionWaitResumesOnSameRegistration(t *testing.T) {
	for _, startPending := range []bool{false, true} {
		t.Run(fmt.Sprintf("candidate_starts_pending=%v", startPending), func(t *testing.T) {
			ctx := supersessionContext()
			workspaceTestWorker(t)
			fixture, path := restorePreSupersessionWait(t)
			ctx = preSupersessionTransport(t, ctx, fixture.Repo)
			db := openReplacementDB(t, path)
			key := fixture.Key
			original := fixture.Wait.Dependencies[0].Target.JobID
			require.Equal(t, fixture.Wait, expectWaitTargets(t, ctx, db, key, jobdb.JobPrereqComplete, original))
			before := replacementHistory(t, ctx, db, key)
			var command json.RawMessage
			var attempt jobdb.ExecutionHistoryEntry
			launches := orderedLaunches(t, before)
			for _, entry := range before.Execution {
				if entry.Record.Kind == "task" && strings.Contains(entry.Record.ID, `recipes.run_and_wait:await`) {
					command = entry.Record.Descriptor
				}
				if entry.Record.Kind == "attempt" && strings.Contains(entry.Record.ID, `recipes.run_and_wait:await"`) {
					attempt = entry
				}
			}
			require.NotEmpty(t, command)
			require.NotZero(t, attempt.Ordinal)
			require.Len(t, launches, 3)
			if startPending {
				pending, err := runReplacementWorker(t, ctx, db, db, key)
				require.NoError(t, err)
				require.Equal(t, jobworkflow.JobRunSuspended, pending.Status)
				require.Equal(t, fixture.Wait, expectWaitTargets(t, ctx, db, key, jobdb.JobPrereqComplete, original))
			}
			firstReplacement := submitReplacement(t, ctx, db, key.TenantId, "replacement-A", original)
			resolved, err := db.GetDependencyWait(ctx, jobdb.DependencyWaitKey{JobKey: key, WaitID: fixture.Wait.WaitID})
			require.NoError(t, err)
			require.Equal(t, jobdb.DependencySatisfied, resolved.State)
			resume := func() jobworkflow.JobRunOutcome {
				result, err := runReplacementWorker(t, ctx, db, db, key)
				require.NoError(t, err)
				return result
			}
			outcome := resume()
			require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status, "%v", outcome.JobError)
			info, err := db.GetJob(ctx, key)
			require.NoError(t, err)
			second := info.BlockingWait.Dependencies[0].Target.JobID
			require.NotContains(t, []string{original, firstReplacement.JobId}, second)
			secondReplacement := submitReplacement(t, ctx, db, key.TenantId, "replacement-B", second)
			outcome = resume()
			require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status, "%v", outcome.JobError)
			info, err = db.GetJob(ctx, key)
			require.NoError(t, err)
			third := info.BlockingWait.Dependencies[0].Target.JobID
			require.NotContains(t, []string{original, second, firstReplacement.JobId, secondReplacement.JobId}, third)
			require.Equal(t, []string{original, second, third}, launches)
			completeWaitTarget(t, ctx, db, jobdb.JobKey{TenantId: key.TenantId, JobId: third}, "recipe", jobdb.NewTaskDataOrPanic(map[string]any{}), nil)
			fault := &gitOutcomeInterruption{ConsumerRuntime: db, match: `recipes.run_and_wait:await"`, includeBase: true}
			_, err = runReplacementWorker(t, ctx, fault, db, key)
			require.Error(t, err)
			require.True(t, fault.fired)
			handoff := replacementHistory(t, ctx, db, key)
			var handoffs int
			for _, entry := range handoff.Execution {
				if entry.Record.Output != nil && strings.Contains(string(entry.Record.Output.Data), `"replacement_wait"`) {
					handoffs++
					require.Contains(t, string(entry.Record.Output.Data), `"path":["`+original+`","replacement-A"]`)
					require.Contains(t, string(entry.Record.Output.Data), `"path":["`+second+`","replacement-B"]`)
					require.Contains(t, string(entry.Record.Output.Data), `"result":"`+third+`"`)
				}
				if entry.Record.Kind == "task" {
					require.NotContains(t, entry.Record.ID, "await_replacement")
				}
			}
			require.Equal(t, 1, handoffs)
			require.NoError(t, db.Close(ctx))
			db = openReplacementDB(t, path)
			outcome = resume()
			require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status, "%v", outcome.JobError)
			wait := expectWaitTargets(t, ctx, db, key, jobdb.JobPrereqComplete, firstReplacement.JobId, secondReplacement.JobId)
			require.Equal(t, fixture.Wait.Deadline, wait.Deadline)
			require.NoError(t, db.Close(ctx))
			db = openReplacementDB(t, path)
			defer db.Close(ctx)
			require.Equal(t, wait, expectWaitTargets(t, ctx, db, key, jobdb.JobPrereqComplete, firstReplacement.JobId, secondReplacement.JobId))
			for _, replacement := range []jobdb.JobKey{firstReplacement, secondReplacement} {
				completeWaitTarget(t, ctx, db, replacement, "replacement-test-result", jobdb.NewTaskDataOrPanic(nil), nil)
			}
			final := gitLifecycleOutput(t, resume())
			require.Equal(t, []any{original, second, third}, final["launches"])
			for index, id := range []string{firstReplacement.JobId, secondReplacement.JobId, third} {
				item := final["ordered"].([]any)[index].(map[string]any)
				require.Equal(t, id, item["result"].(map[string]any)["job"])
			}
			after := replacementHistory(t, ctx, db, key)
			var savedCommands, savedAttempts, bindingCount int
			for _, entry := range after.Execution {
				if entry.Record.Kind == "task" && strings.Contains(entry.Record.ID, `recipes.run_and_wait:await"`) {
					savedCommands++
					require.Equal(t, command, entry.Record.Descriptor)
				}
				if entry.Record.Kind == "attempt" && strings.Contains(entry.Record.ID, `recipes.run_and_wait:await"`) {
					savedAttempts++
					require.Equal(t, attempt, entry)
				}
				if entry.Record.Kind == "dependency_binding" {
					bindingCount++
				}
			}
			require.Equal(t, 1, savedCommands)
			require.Equal(t, 1, savedAttempts)
			require.Equal(t, 4, bindingCount, "three original waits and one replacement batch")
			children, err := db.ListJobs(ctx, jobdb.ListJobsRequest{TenantIds: []string{key.TenantId}, ParentJobIDs: []string{key.JobId}})
			require.NoError(t, err)
			require.Len(t, children.Jobs, 3)
		})
	}
}

func TestSupersessionRunAndGetDownstreamResult(t *testing.T) {
	backends := []string{"sqlite"}
	if os.Getenv(exactjobpairing.PostgresURL) != "" {
		backends = append(backends, "postgres")
	}
	for _, backend := range backends {
		t.Run(backend, func(t *testing.T) {
			t.Run("authorized", func(t *testing.T) { checkSupersessionRunAndGetDownstreamResult(t, backend, false) })
			t.Run("withheld", func(t *testing.T) { checkSupersessionRunAndGetDownstreamResult(t, backend, true) })
		})
	}
}

func checkSupersessionRunAndGetDownstreamResult(t *testing.T, backend string, withheld bool) {
	ctx := supersessionContext()
	workspaceTestWorker(t)
	endpoint := exactjobpairing.Open(t, backend)
	db := endpoint.Client(t, nil)
	require.NoError(t, jobdbschema.Register(ctx, db, endpoint.Tenant))
	repo := replacementSource(t, t.TempDir())
	key := submitGitLifecycleTenant(t, db, endpoint.Tenant, repo, `id: downstream
version: "1"
sequence:
- id: build
  op: recipe.run_and_get_result
  timeout: 60s
  inputs: {name: child, wait: {on: job, condition: success}}
- id: fetch
  op: recipe.get_result
  inputs: {target: {job: '${{ sequence.build.outputs.result.job }}'}}
outputs:
  release: ${{ sequence.build.outputs.outputs.release }}
  exact: ${{ sequence.fetch.outputs.outputs.release }}
  result_job: ${{ sequence.build.outputs.result.job }}
  artifacts: ${{ sequence.build.outputs.artifacts }}
  git: ${{ sequence.build.outputs.git }}
`)
	result, err := runReplacementWorker(t, ctx, db, db, key)
	require.NoError(t, err)
	require.Equal(t, jobworkflow.JobRunSuspended, result.Status, "%v", result.JobError)
	info, err := db.GetJob(ctx, key)
	require.NoError(t, err)
	require.NotNil(t, info.BlockingWait.Deadline)
	original := info.BlockingWait.Dependencies[0].Target.JobID
	direct := jobdb.JobKey{TenantId: key.TenantId, JobId: original}
	originalDetail, err := db.GetJob(ctx, direct)
	require.NoError(t, err)
	require.Empty(t, originalDetail.Superseded)
	var completionWait, resultWait jobdb.JobKey
	if !withheld {
		exactWait := func(id string, condition jobdb.JobPrereqCondition) jobdb.JobKey {
			handle, err := db.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{
				TenantId: endpoint.Tenant, JobID: id, JobType: "exact-wait", Cell: "test", Data: jobdb.NewTaskDataOrPanic(nil),
				Dependencies: []jobdb.Dependency{{Target: jobdb.DependencyTarget{JobID: original}, Condition: condition}},
			}})
			require.NoError(t, err)
			info, err := db.GetJob(ctx, handle.JobKey)
			require.NoError(t, err)
			require.NotNil(t, info.BlockingWait)
			require.Len(t, info.BlockingWait.Dependencies, 1)
			require.Equal(t, original, info.BlockingWait.Dependencies[0].Target.JobID)
			return handle.JobKey
		}
		completionWait = exactWait("exact-completion", jobdb.JobPrereqComplete)
		resultWait = exactWait("exact-result", jobdb.JobPrereqSuccess)
	}
	replacement := submitReplacement(t, ctx, db, key.TenantId, "build-replacement", original)
	if withheld {
		reader := endpoint.Client(t, exactjobpairing.TransportFunc(func(request *http.Request) (*http.Response, error) {
			request.Header.Set(exactjobpairing.DenyJobHeader, replacement.JobId)
			require.NotContains(t, request.URL.Path, "/jobs/"+replacement.JobId)
			return http.DefaultTransport.RoundTrip(request)
		}))
		detail, err := reader.GetJob(ctx, direct)
		require.NoError(t, err)
		require.Equal(t, jobdb.JobStatusCancelled, detail.Status)
		require.Empty(t, detail.Superseded)
		result, err := runReplacementWorker(t, ctx, reader, db, key)
		require.NoError(t, err)
		require.Equal(t, jobworkflow.JobRunFailed, result.Status)
		require.Error(t, result.JobError)
		require.NotContains(t, result.JobError.Error(), replacement.JobId)
		return
	}
	result, err = runReplacementWorker(t, ctx, db, db, key)
	require.NoError(t, err)
	require.Equal(t, jobworkflow.JobRunSuspended, result.Status, "%v", result.JobError)
	newWait := expectWaitTargets(t, ctx, db, key, jobdb.JobPrereqSuccess, replacement.JobId)
	require.Equal(t, info.BlockingWait.Deadline, newWait.Deadline)
	completeWaitTarget(t, ctx, db, replacement, "replacement-test-result", jobdb.NewTaskDataOrPanic(map[string]any{
		"output": map[string]any{"release": "v2.1.0"}, "git": map[string]any{"hash": "replacement-hash"},
	}, jobdb.NewArtifactFromBytes("release.txt", []byte("replacement artifact"))), nil)
	result, err = runReplacementWorker(t, ctx, db, db, key)
	require.NoError(t, err)
	final := gitLifecycleOutput(t, result)
	require.Equal(t, "v2.1.0", final["release"])
	require.Equal(t, final["release"], final["exact"])
	require.Equal(t, replacement.JobId, final["result_job"])
	require.Contains(t, final["artifacts"], "release.txt")
	require.Equal(t, "replacement-hash", final["git"].(map[string]any)["hash"])
	exactCompletion, err := db.GetDependencyWait(ctx, jobdb.DependencyWaitKey{JobKey: completionWait, WaitID: "submission"})
	require.NoError(t, err)
	require.Equal(t, jobdb.DependencySatisfied, exactCompletion.State)
	require.Equal(t, original, exactCompletion.Dependencies[0].SatisfiedByJobID)
	exactResult, err := db.GetDependencyWait(ctx, jobdb.DependencyWaitKey{JobKey: resultWait, WaitID: "submission"})
	require.NoError(t, err)
	require.Equal(t, jobdb.DependencyFailed, exactResult.State)
	require.Equal(t, original, exactResult.Failure.JobID)
	originalInfo, err := db.GetJob(ctx, jobdb.JobKey{TenantId: key.TenantId, JobId: original})
	require.NoError(t, err)
	require.Equal(t, jobdb.JobStatusCancelled, originalInfo.Status)
	require.Equal(t, replacement.JobId, originalInfo.Superseded)
	children, err := db.ListJobs(ctx, jobdb.ListJobsRequest{TenantIds: []string{key.TenantId}, ParentJobIDs: []string{key.JobId}})
	require.NoError(t, err)
	require.Len(t, children.Jobs, 1)
	require.Equal(t, original, children.Jobs[0].JobKey.JobId)
}

func TestSupersessionManyOrderedHandoffsSurviveReplay(t *testing.T) {
	if testing.Short() {
		t.Skip("runs 80 original waits and 70 linked cancellations in SQLite")
	}
	ctx := supersessionContext()
	workspaceTestWorker(t)
	path := filepath.Join(t.TempDir(), "jobs.db")
	db := openReplacementDB(t, path)
	defer func() { require.NoError(t, db.Close(ctx)) }()
	require.NoError(t, jobdbschema.Register(ctx, db, "git-tests"))
	repo := replacementSource(t, t.TempDir())
	const children = 80
	const linked = 70
	yaml := `id: many
version: "1"
sequence:
- id: wait
  op: recipes.run_and_wait
  inputs:
    wait: {on: job, condition: complete}
    recipes:
` + strings.Repeat("    - {name: child, wait: {condition: success}}\n", linked) + strings.Repeat("    - {name: child}\n", children-linked) + `outputs:
  ordered: ${{ sequence.wait.outputs.items }}
`
	key := submitGitLifecycle(t, db, repo, yaml)
	resume := func() jobworkflow.JobRunOutcome {
		result, err := runReplacementWorker(t, ctx, db, db, key)
		require.NoError(t, err)
		return result
	}
	require.Equal(t, jobworkflow.JobRunSuspended, resume().Status)
	launches := orderedLaunches(t, replacementHistory(t, ctx, db, key))
	require.Len(t, launches, children)
	resultIDs := append([]string(nil), launches...)
	for index := 0; index < linked; index++ {
		replacement := submitReplacement(t, ctx, db, key.TenantId, fmt.Sprintf("linked-%03d", index), launches[index])
		resultIDs[index] = replacement.JobId
		if index == 0 {
			require.Equal(t, jobworkflow.JobRunSuspended, resume().Status)
			expectWaitTargets(t, ctx, db, key, jobdb.JobPrereqSuccess, replacement.JobId)
		}
		completeWaitTarget(t, ctx, db, replacement, "replacement-test-result", jobdb.NewTaskDataOrPanic(nil), nil)
	}
	for _, original := range launches[linked:] {
		completeWaitTarget(t, ctx, db, jobdb.JobKey{TenantId: key.TenantId, JobId: original}, "recipe", jobdb.NewTaskDataOrPanic(map[string]any{}), nil)
	}
	var result jobworkflow.JobRunOutcome
	for activation := 0; activation <= children+linked+2; activation++ {
		if activation == 40 {
			require.NoError(t, db.Close(ctx))
			db = openReplacementDB(t, path)
		}
		result = resume()
		if result.Status != jobworkflow.JobRunSuspended {
			break
		}
	}
	final := gitLifecycleOutput(t, result)["ordered"].([]any)
	require.Len(t, final, children)
	for index, item := range final {
		value := item.(map[string]any)
		require.Equal(t, launches[index], value["job_id"])
		require.Equal(t, resultIDs[index], value["result"].(map[string]any)["job"])
	}
	history := replacementHistory(t, ctx, db, key)
	var handoffs int
	for _, entry := range history.Execution {
		if entry.Record.Kind == "result" && entry.Record.Output != nil && strings.Contains(string(entry.Record.Output.Data), `"replacement_wait"`) {
			handoffs++
		}
	}
	require.Equal(t, linked, handoffs)
	workers, _, engine := replacementWorker(t, db, db)
	require.NoError(t, engine.RegisterWorkers(workers))
	replayed, err := engine.ReplayJobRun(ctx, jobworkflow.ReplayRunRequest{JobKey: key, JobWorker: workers.JobWorker})
	require.NoError(t, err)
	require.JSONEq(t, string(result.Output.GetDataOrPanic()), string(replayed.GetDataOrPanic()))
}

func TestSupersessionWaitingChildGroup(t *testing.T) {
	for _, replacementFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("required_replacement_fails=%v", replacementFails), func(t *testing.T) {
			ctx := supersessionContext()
			workspaceTestWorker(t)
			db := openReplacementDB(t, filepath.Join(t.TempDir(), "jobs.db"))
			defer db.Close(ctx)
			const tenant = "git-tests"
			require.NoError(t, jobdbschema.Register(ctx, db, tenant))
			repo := replacementSource(t, t.TempDir())
			celltest.Create(t, db, tenant, "test", repo)
			recipe, err := recipe.LoadRecipeFromString([]byte(`id: redirected-group
sequence:
- id: group
  child_group:
    mode: run_and_get_result
    aggregate: {shape: review_pack}
    children:
    - {key: required, recipe: child, cell_name: test}
    - {key: unaffected, recipe: child, cell_name: test}
    - {key: optional, recipe: child, cell_name: test, required: false}
outputs: {group: '${{ sequence.group.outputs }}'}
`))
			require.NoError(t, err)
			_, _, engine := replacementWorker(t, db, db)
			job := contextual.JobContext{Workflow: contextual.WorkflowContext{CellName: "test"}, GitBase: contextual.GitBaseContext{BaseRepo: repo, BaseRef: "main"}}
			parent, err := starter.StartRecipeJob(ctx, workflowctl.StartJob{TenantId: tenant, Cell: "test", CellRepo: repo, RecipeName: "redirected-group", JobContext: job, GitRef: "main"}, engine, *recipe)
			require.NoError(t, err)
			key := parent.Key()
			resume := func() jobworkflow.JobRunOutcome {
				result, err := runReplacementWorker(t, ctx, db, db, key)
				require.NoError(t, err)
				return result
			}
			currentTarget := func() string {
				info, err := db.GetJob(ctx, key)
				require.NoError(t, err)
				require.NotNil(t, info.BlockingWait)
				require.Len(t, info.BlockingWait.Dependencies, 1)
				binding := info.BlockingWait.Dependencies[0]
				require.Equal(t, jobdb.JobPrereqSuccess, binding.Condition)
				return binding.Target.JobID
			}
			outcome := resume()
			require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status, "%v", outcome.JobError)
			original := currentTarget()
			replacement := submitReplacement(t, ctx, db, tenant, "required-result", original)
			outcome = resume()
			require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status, "%v", outcome.JobError)
			require.Equal(t, replacement.JobId, currentTarget())
			failure := &jobdb.AppError{Payload: jobdb.AppErrorPayload{Message: "ordinary failure"}}
			var requiredFailure error
			if replacementFails {
				requiredFailure = failure
			}
			completeWaitTarget(t, ctx, db, replacement, "replacement-test-result", jobdb.NewTaskDataOrPanic(map[string]any{"release": "replacement"}), requiredFailure)
			outcome = resume()
			require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status, "%v", outcome.JobError)
			unaffected := currentTarget()
			completeWaitTarget(t, ctx, db, jobdb.JobKey{TenantId: tenant, JobId: unaffected}, "recipe", jobdb.NewTaskDataOrPanic(map[string]any{"release": "unaffected"}), nil)
			outcome = resume()
			require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status, "%v", outcome.JobError)
			optional := currentTarget()
			completeWaitTarget(t, ctx, db, jobdb.JobKey{TenantId: tenant, JobId: optional}, "recipe", nil, failure)
			group := gitLifecycleOutput(t, resume())["group"].(map[string]any)
			children := group["children"].([]any)
			require.Len(t, children, 3)
			for index, name := range []string{"required", "unaffected", "optional"} {
				child := children[index].(map[string]any)
				require.Equal(t, name, child["key"])
				require.Equal(t, []string{original, unaffected, optional}[index], child["job_id"])
				require.Equal(t, []string{replacement.JobId, unaffected, optional}[index], child["result"].(map[string]any)["job"])
			}
			require.Equal(t, !replacementFails, group["ok"])
			require.Len(t, group["warnings"], 1)
			if replacementFails {
				require.Len(t, group["blocking_issues"], 1)
			} else {
				require.Empty(t, group["blocking_issues"])
				require.Equal(t, "replacement", children[0].(map[string]any)["outputs"].(map[string]any)["release"])
			}
			require.Equal(t, "unaffected", children[1].(map[string]any)["outputs"].(map[string]any)["release"])
		})
	}
}

func preSupersessionTransport(t *testing.T, ctx context.Context, repo string) context.Context {
	t.Helper()
	return supersessionTransport(t, ctx, repo, "source.bundle")
}

func supersessionTransport(t *testing.T, ctx context.Context, repo, source string) context.Context {
	t.Helper()
	bundle, err := filepath.Abs(filepath.Join("testdata/supersession", source))
	require.NoError(t, err)
	return repository.WithRepositoryTransport(ctx, func(locator string) string {
		if locator == repo {
			return bundle
		}
		return ""
	})
}

func TestSupersessionUpgradeBeforeFirstWait(t *testing.T) {
	workspaceTestWorker(t)
	fixture, path := restoreReplacementDatabase(t, "launched")
	ctx := supersessionTransport(t, supersessionContext(), fixture.Repo, "launched-source.bundle")
	db := openReplacementDB(t, path)
	defer db.Close(ctx)
	before := replacementHistory(t, ctx, db, fixture.Key)
	require.Nil(t, before.Job.BlockingWait)
	for _, entry := range before.Execution {
		require.NotContains(t, entry.Record.ID, `recipes.run_and_wait:await`)
	}
	launches := orderedLaunches(t, before)
	require.Len(t, launches, 3)
	replacement := submitReplacement(t, ctx, db, fixture.Key.TenantId, "launched-replacement", launches[0])
	for _, original := range launches[1:] {
		completeWaitTarget(t, ctx, db, jobdb.JobKey{TenantId: fixture.Key.TenantId, JobId: original}, "recipe", jobdb.NewTaskDataOrPanic(map[string]any{}), nil)
	}
	var outcome jobworkflow.JobRunOutcome
	for activation := 0; activation < 5; activation++ {
		var err error
		outcome, err = runReplacementWorker(t, ctx, db, db, fixture.Key)
		require.NoError(t, err)
		require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status, "%v", outcome.JobError)
		info, err := db.GetJob(ctx, fixture.Key)
		require.NoError(t, err)
		if info.BlockingWait != nil {
			expectWaitTargets(t, ctx, db, fixture.Key, jobdb.JobPrereqComplete, replacement.JobId)
			break
		}
	}
	completeWaitTarget(t, ctx, db, replacement, "replacement-test-result", jobdb.NewTaskDataOrPanic(nil), nil)
	outcome, err := runReplacementWorker(t, ctx, db, db, fixture.Key)
	require.NoError(t, err)
	final := gitLifecycleOutput(t, outcome)
	require.Equal(t, []any{launches[0], launches[1], launches[2]}, final["launches"])
	require.Equal(t, replacement.JobId, final["ordered"].([]any)[0].(map[string]any)["result"].(map[string]any)["job"])
}

func TestGenerateRecordedSupersessionWaitFixture(t *testing.T) {
	dir := os.Getenv("C2J_GENERATE_RECORDED_SUPERSESSION_WAIT_FIXTURE")
	if dir == "" {
		t.Skip("generate using the old c2j compiler and a supersession-capable JobDB")
	}
	workspaceTestWorker(t)
	fixture, path := restorePreSupersessionWait(t)
	ctx := preSupersessionTransport(t, supersessionContext(), fixture.Repo)
	db := openReplacementDB(t, path)
	launches := orderedLaunches(t, replacementHistory(t, ctx, db, fixture.Key))
	replacement := submitReplacement(t, ctx, db, fixture.Key.TenantId, "visible-on-replay", launches[0])
	for _, original := range launches[1:] {
		completeWaitTarget(t, ctx, db, jobdb.JobKey{TenantId: fixture.Key.TenantId, JobId: original}, "recipe", jobdb.NewTaskDataOrPanic(map[string]any{}), nil)
	}
	var outcome jobworkflow.JobRunOutcome
	for activation := 0; activation < 4; activation++ {
		var err error
		outcome, err = runReplacementWorker(t, ctx, db, db, fixture.Key)
		require.NoError(t, err)
		if outcome.Status != jobworkflow.JobRunSuspended {
			break
		}
	}
	final := gitLifecycleOutput(t, outcome)
	require.Equal(t, launches[0], final["ordered"].([]any)[0].(map[string]any)["result"].(map[string]any)["job"])
	info, err := db.GetJob(ctx, jobdb.JobKey{TenantId: fixture.Key.TenantId, JobId: launches[0]})
	require.NoError(t, err)
	require.Equal(t, replacement.JobId, info.Superseded)
	require.NoError(t, db.Close(ctx))
	gzipLegacyDatabase(t, path, filepath.Join(dir, "recorded.db.gz"))
}

type replayJobReads struct {
	jobdb.ConsumerRuntime
	reads []jobdb.JobKey
}

func (runtime *replayJobReads) GetJob(ctx context.Context, key jobdb.JobKey) (jobdb.JobInfo, error) {
	runtime.reads = append(runtime.reads, key)
	return runtime.ConsumerRuntime.GetJob(ctx, key)
}

func TestSupersessionReplayRetainsRecordedOutput(t *testing.T) {
	workspaceTestWorker(t)
	fixture, path := restoreReplacementDatabase(t, "recorded")
	ctx := preSupersessionTransport(t, supersessionContext(), fixture.Repo)
	db := openReplacementDB(t, path)
	defer db.Close(ctx)
	history := replacementHistory(t, ctx, db, fixture.Key)
	launches := orderedLaunches(t, history)
	original := jobdb.JobKey{TenantId: fixture.Key.TenantId, JobId: launches[0]}
	linked, err := db.GetJob(ctx, original)
	require.NoError(t, err)
	require.Equal(t, "visible-on-replay", linked.Superseded)
	runtime := &replayJobReads{ConsumerRuntime: db}
	workers, _, engine := replacementWorker(t, runtime, db)
	require.NoError(t, engine.RegisterWorkers(workers))
	replayed, err := engine.ReplayJobRun(ctx, jobworkflow.ReplayRunRequest{JobKey: fixture.Key})
	require.NoError(t, err)
	require.Equal(t, []byte(history.Attempts[0].Output.Data), []byte(replayed.GetDataOrPanic()))
	for _, key := range runtime.reads {
		require.Equal(t, fixture.Key, key, "replay must not inspect a child or its replacement")
	}
	packed, err := json.Marshal(history.Execution)
	require.NoError(t, err)
	require.NotContains(t, string(packed), "await_replacement")
	require.Equal(t, history.Execution, replacementHistory(t, ctx, db, fixture.Key).Execution)
}
