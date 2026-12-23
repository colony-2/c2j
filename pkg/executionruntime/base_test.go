package executionruntime

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/worker/compiler"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

func baseAllocation(base string) execution.Allocation {
	return execution.Allocation{SchemaVersion: execution.SchemaVersion, Base: base}
}

func TestBaseScopeHandoffAndSuppliedLeaseReplay(t *testing.T) {
	for _, backend := range []string{"toy", "sqlite", "remote"} {
		t.Run(backend, func(t *testing.T) {
			f, tasks := newNodeFixture(t, backend, `id: bases
execution_needs: {base: 'ubuntu*'}
sequence:
 - id: linux
   op: needs_a
 - id: mac
   execution_needs: {base: 'macos*', packages: ['uv:ruff', 'nix:nixpkgs#git', 'uv:ruff'], python: {}}
   op: needs_b
 - id: linux_again
   execution_needs: {packages: ['nix:nixpkgs#jq']}
   op: needs_c
`)
			ctx := celltest.Context(context.Background())
			out, event := runNode(t, f, baseAllocation("ubuntu-26-arm64"), f.tasks)
			require.Equal(t, jobworkflow.JobRunSuspended, out.Status)
			require.NotNil(t, event)
			require.Equal(t, "macos*", *event.Demand.Effective.Base)
			require.Equal(t, "base", event.Mismatches[0].Field)
			require.EqualValues(t, 1, tasks[0].runs.Load())
			require.Zero(t, tasks[1].runs.Load())
			// Claim the published demand, then run precisely that supplied lease.
			supplied, err := f.runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: f.key, WorkerID: "mac-provider", Routes: []jobdb.Route{*out.NextRoute}, LeaseDuration: time.Minute})
			require.NoError(t, err)
			require.NotNil(t, supplied)
			demand, err := execution.PayloadDemand(supplied.ClientPayload())
			require.NoError(t, err)
			require.Equal(t, "macos*", *demand.Effective.Base)
			require.Equal(t, []string{"uv:ruff", "nix:nixpkgs#git"}, demand.Effective.Packages)
			require.NotNil(t, demand.Effective.Python)
			require.Equal(t, event.Demand.Effective, demand.Effective)
			require.JSONEq(t, `{"refs":["uv:ruff","nix:nixpkgs#git","uv:ruff"],"python":{"dependencies":[]}}`, string(readPackageAdvice(t, supplied.ClientPayload())))
			rt := New(f.runtime, baseAllocation("macos-123-456"))
			out, err = runFixtureLease(t, f, rt, supplied, f.tasks)
			require.NoError(t, err)
			require.Equal(t, jobworkflow.JobRunSuspended, out.Status)
			event, err = compiler.ExecutionHandoffFromOutcome(out)
			require.NoError(t, err)
			require.Equal(t, "ubuntu*", *event.Demand.Effective.Base)
			require.EqualValues(t, 1, tasks[1].runs.Load())
			require.Zero(t, tasks[2].runs.Load())
			require.Error(t, supplied.KeepAlive(ctx), "handoff ends the supplied lease")
			returnLease, err := f.runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: f.key, WorkerID: "linux-provider", Routes: []jobdb.Route{*out.NextRoute}, LeaseDuration: time.Minute})
			require.NoError(t, err)
			require.NotNil(t, returnLease)
			require.JSONEq(t, `{"refs":["nix:nixpkgs#jq"]}`, string(readPackageAdvice(t, returnLease.ClientPayload())))
			out, err = runFixtureLease(t, f, New(f.runtime, baseAllocation("ubuntu-26-arm64")), returnLease, f.tasks)
			require.NoError(t, err)
			event, err = compiler.ExecutionHandoffFromOutcome(out)
			require.NoError(t, err)
			require.Equal(t, jobworkflow.JobRunCompleted, out.Status)
			require.Nil(t, event)
			for _, task := range tasks {
				require.EqualValues(t, 1, task.runs.Load())
			}
			// Completed replay must not ask for either historical environment.
			engine, err := jobworkflow.NewEngineBuilder().WithRuntime(f.runtime).WithWorkerTenantId("tenant").PlusWorkers(compiler.NewRecipeJobWorker(compiler.RecipeJobWorkerOptions{ReadOnlyReplay: true})).BuildEngine()
			require.NoError(t, err)
			_, err = engine.ReplayJobRun(ctx, jobworkflow.ReplayRunRequest{JobKey: f.key, JobWorker: compiler.NewRecipeJobWorker(compiler.RecipeJobWorkerOptions{ReadOnlyReplay: true})})
			require.NoError(t, err)
		})
	}
}

func TestPackageAdviceMergedExecutionMatchesDirectOnSQLiteHandoff(t *testing.T) {
	const wantAdvice = `{"refs":["uv:ruff","nix:nixpkgs#git","uv:ruff"],"python":{"dependencies":[]}}`
	var directDemand *execution.Demand
	var directAdvice json.RawMessage
	for _, scenario := range []struct{ name, declaration string }{
		{"direct", "execution: {base: macos, packages: ['uv:ruff', 'nix:nixpkgs#git', 'uv:ruff'], python: {}}\n"},
		{"merged", "<<: {execution: {base: macos, packages: ['uv:ruff', 'nix:nixpkgs#git', 'uv:ruff'], python: {}}}\n"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture, tasks := newNodeFixture(t, "sqlite", "id: merged-advice\n"+scenario.declaration+`sequence:
 - id: linux
   execution_needs: {base: linux}
   op: needs_a
 - id: mac
   op: needs_b
`)
			outcome, event := runNode(t, fixture, baseAllocation("linux"), fixture.tasks)
			require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status)
			require.NotNil(t, event)
			require.True(t, event.Published)
			require.EqualValues(t, 1, tasks[0].runs.Load())
			require.Zero(t, tasks[1].runs.Load())
			ctx := celltest.Context(t.Context())
			next, err := fixture.runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: fixture.key, Routes: []jobdb.Route{*outcome.NextRoute}, WorkerID: "mac", LeaseDuration: time.Minute})
			require.NoError(t, err)
			require.NotNil(t, next)
			demand, err := execution.PayloadDemand(next.ClientPayload())
			require.NoError(t, err)
			require.NotNil(t, demand)
			require.NotNil(t, demand.Effective.Base)
			require.Equal(t, "macos", *demand.Effective.Base)
			require.Equal(t, []string{"uv:ruff", "nix:nixpkgs#git"}, demand.Effective.Packages)
			require.NotNil(t, demand.Effective.Python)
			advice := readPackageAdvice(t, next.ClientPayload())
			t.Logf("persisted SQLite payload: %s", next.ClientPayload())
			if scenario.name == "direct" {
				directDemand, directAdvice = demand, advice
			} else {
				require.Equal(t, directDemand, demand)
				require.Equal(t, directAdvice, advice)
			}
			require.JSONEq(t, wantAdvice, string(advice))
		})
	}
}

func readPackageAdvice(t *testing.T, raw json.RawMessage) json.RawMessage {
	t.Helper()
	var payload struct {
		C2J map[string]json.RawMessage `json:"c2j"`
	}
	require.NoError(t, json.Unmarshal(raw, &payload))
	return payload.C2J["package_advice"]
}

func TestPackageAdviceClearedOnJobDBReschedule(t *testing.T) {
	for _, scenario := range []struct {
		name, needs string
	}{
		{"missing", "{base: macos}"},
		{"legacy pnpm with Python", "{base: macos, packages: ['pnpm:valid@1.2.3'], python: {}}"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture, tasks := newNodeFixture(t, "sqlite", `id: clear-advice
sequence:
 - id: linux
   execution_needs: {base: linux, packages: ['uv:linux-only']}
   op: needs_a
 - id: mac
   execution_needs: `+scenario.needs+`
   op: needs_b
`)
			ctx := celltest.Context(t.Context())
			first, err := fixture.runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: fixture.key, Routes: []jobdb.Route{{JobType: starter.RecipeJobType}}, WorkerID: "seed", LeaseDuration: time.Minute})
			require.NoError(t, err)
			require.NotNil(t, first)
			revision := first.ClientPayloadRevision()
			require.NoError(t, first.Reschedule(ctx, jobdb.RescheduleExecutionRequest{NextRoute: first.Route(), ClientPayloadUpdate: &jobdb.ClientPayloadUpdate{
				Mode: "reset", Value: json.RawMessage(`{"c2j":{"package_advice":{"python":{"dependencies":[]}},"keep":true},"counter":9007199254740993}`), ExpectedRevision: &revision,
			}}))
			outcome, event := runNode(t, fixture, baseAllocation("linux"), fixture.tasks)
			require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status)
			require.True(t, event.Published)
			require.EqualValues(t, 1, tasks[0].runs.Load())
			require.Zero(t, tasks[1].runs.Load())
			next, err := fixture.runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: fixture.key, Routes: []jobdb.Route{*outcome.NextRoute}, WorkerID: "mac", LeaseDuration: time.Minute})
			require.NoError(t, err)
			require.NotNil(t, next)
			require.Equal(t, revision+2, next.ClientPayloadRevision())
			require.Nil(t, readPackageAdvice(t, next.ClientPayload()))
			baseline, err := execution.PayloadWithDemand(json.RawMessage(`{"c2j":{"keep":true},"counter":9007199254740993}`), event.Demand)
			require.NoError(t, err)
			require.Equal(t, string(baseline), string(next.ClientPayload()))
			outcome, err = runFixtureLease(t, fixture, New(fixture.runtime, baseAllocation("macos")), next, fixture.tasks)
			require.NoError(t, err)
			require.Equal(t, jobworkflow.JobRunCompleted, outcome.Status)
			require.EqualValues(t, 1, tasks[1].runs.Load())
		})
	}
}

func TestBaseWildcardWithMissingAllocationAndDurableChange(t *testing.T) {
	f, tasks := newNodeFixture(t, "sqlite", `id: wildcard
execution: {base: '*'}
sequence:
 - id: change
   op: needs_a
 - id: next
   op: needs_b
`)
	tasks[0].patch = &execution.Requirements{Base: str("macos*")}
	out, event := runNode(t, f, baseAllocation(""), f.tasks)
	require.Equal(t, jobworkflow.JobRunSuspended, out.Status)
	require.EqualValues(t, 1, tasks[0].runs.Load())
	require.Zero(t, tasks[1].runs.Load())
	require.Equal(t, "macos*", *event.Demand.Effective.Base)
	require.Equal(t, "unknown_allocation", event.Mismatches[0].Reason)
	out, event = runNode(t, f, baseAllocation("macos-123-456"), f.tasks)
	require.Equal(t, jobworkflow.JobRunCompleted, out.Status)
	require.Nil(t, event)
	require.EqualValues(t, 1, tasks[0].runs.Load(), "cached directive changes requirements without rerunning the task")
	require.EqualValues(t, 1, tasks[1].runs.Load())
}
