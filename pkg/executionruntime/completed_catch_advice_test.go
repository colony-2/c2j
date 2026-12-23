package executionruntime

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

const catchAdviceRecipe = `id: completed-catch-advice
state:
  initial: first
  states:
    first:
      execution_needs: {base: linux, packages: [%q]}
      op: needs_a
      transitions: [{to: second}]
    second:
      sequence:
        - id: nested
          sequence:
            - id: before
              execution_needs: {base: macos}
              op: needs_b%s
            - id: returning
              execution_needs: {base: linux, packages: ['uv:ruff']}
              op: needs_c%s
`

const catchToFirst = `
              catch: [{when: true, to: first}]`

func claimCatchAdviceLease(test *testing.T, fixture *fixture, outcome jobworkflow.JobRunOutcome, revision int) jobdb.ExecutionLease {
	test.Helper()
	require.Equal(test, jobworkflow.JobRunSuspended, outcome.Status)
	require.NotNil(test, outcome.NextRoute)
	lease, err := fixture.runtime.GetJobLease(celltest.Context(test.Context()), jobdb.GetJobLeaseRequest{
		JobKey: fixture.key, WorkerID: "catch-advice", Routes: []jobdb.Route{*outcome.NextRoute}, LeaseDuration: time.Minute,
	})
	require.NoError(test, err)
	require.NotNil(test, lease)
	require.EqualValues(test, revision, lease.ClientPayloadRevision())
	return lease
}

func TestPackageAdviceIgnoresCompletedSequenceCatchOnSQLite(test *testing.T) {
	var control execution.Demand
	for _, scenario := range []struct{ name, ref, handler string }{
		{"no_catch", "uv:httpie", ""},
		{"completed_uv", "uv:httpie", catchToFirst},
		{"completed_pnpm", "pnpm:fixture@1.0.0", catchToFirst},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			fixture, tasks := newNodeFixture(test, "sqlite", fmt.Sprintf(catchAdviceRecipe, scenario.ref, scenario.handler, ""))
			outcome, _ := runNode(test, fixture, baseAllocation("linux"), fixture.tasks)
			first := claimCatchAdviceLease(test, fixture, outcome, 1)
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			test.Cleanup(func() { slog.SetDefault(previous) })
			outcome, err := runFixtureLease(test, fixture, New(fixture.runtime, baseAllocation("macos")), first, fixture.tasks)
			require.NoError(test, err)
			returning := claimCatchAdviceLease(test, fixture, outcome, 2)
			payload := returning.ClientPayload()
			demand, err := execution.PayloadDemand(payload)
			require.NoError(test, err)
			require.NotNil(test, demand)
			require.Equal(test, "linux", *demand.Effective.Base)
			require.Equal(test, []string{"uv:ruff"}, demand.Effective.Packages)
			if scenario.handler == "" {
				control = *demand
			} else {
				require.Equal(test, control, *demand)
			}
			warned := bytes.Contains(logs.Bytes(), []byte("omitting package advice: selected base uses legacy pnpm"))
			test.Logf("revision=%d payload=%s warning=%t", returning.ClientPayloadRevision(), payload, warned)
			outcome, err = runFixtureLease(test, fixture, New(fixture.runtime, baseAllocation("linux")), returning, fixture.tasks)
			require.NoError(test, err)
			require.Equal(test, jobworkflow.JobRunCompleted, outcome.Status)
			for _, task := range tasks {
				require.EqualValues(test, 1, task.runs.Load(), task.Name())
			}
			test.Log("body counts=[1,1,1]")
			require.JSONEq(test, `{"refs":["uv:ruff"]}`, string(readPackageAdvice(test, payload)))
			require.False(test, warned)
		})
	}
}

type failAdviceOccurrence struct {
	*nodeTask
	failAt int32
}

func (worker failAdviceOccurrence) Run(ctx jobworkflow.TaskContext, input jobdb.TaskData) (jobdb.TaskData, error) {
	output, err := worker.nodeTask.Run(ctx, input)
	if err == nil && worker.runs.Load() == worker.failAt {
		return nil, errors.New("trigger the catch on this occurrence")
	}
	return output, err
}

func TestPackageAdviceKeepsUnfinishedCatchesAndReentryOnSQLite(test *testing.T) {
	const catchToSecond = `
              catch: [{when: true, to: second}]`
	fixture, tasks := newNodeFixture(test, "sqlite", fmt.Sprintf(catchAdviceRecipe, "uv:httpie", catchToFirst, catchToSecond))
	fixture.tasks[1] = failAdviceOccurrence{tasks[1], 2}
	fixture.tasks[2] = failAdviceOccurrence{tasks[2], 1}
	outcome, _ := runNode(test, fixture, baseAllocation("linux"), fixture.tasks)
	for index, step := range []struct {
		base, ref string
		counts    []int32
	}{
		{"macos", "", []int32{1, 1, 0}},
		{"linux", "uv:ruff", []int32{1, 1, 1}},
		{"macos", "", []int32{1, 2, 1}},
		{"linux", "uv:httpie", []int32{2, 2, 1}},
		{"macos", "", []int32{2, 3, 1}},
		{"linux", "uv:ruff", []int32{2, 3, 2}},
	} {
		lease := claimCatchAdviceLease(test, fixture, outcome, index+1)
		payload := lease.ClientPayload()
		demand, err := execution.PayloadDemand(payload)
		require.NoError(test, err)
		require.NotNil(test, demand)
		require.Equal(test, step.base, *demand.Effective.Base)
		if step.ref != "" {
			require.Equal(test, []string{step.ref}, demand.Effective.Packages)
			require.JSONEq(test, `{"refs":["uv:httpie","uv:ruff"]}`, string(readPackageAdvice(test, payload)))
		} else {
			require.Empty(test, readPackageAdvice(test, payload))
		}
		outcome, err = runFixtureLease(test, fixture, New(fixture.runtime, baseAllocation(step.base)), lease, fixture.tasks)
		require.NoError(test, err)
		counts := []int32{tasks[0].runs.Load(), tasks[1].runs.Load(), tasks[2].runs.Load()}
		require.Equal(test, step.counts, counts)
		test.Logf("revision=%d payload=%s body counts=%v", lease.ClientPayloadRevision(), payload, counts)
	}
	require.Equal(test, jobworkflow.JobRunCompleted, outcome.Status)
}

func TestPackageAdviceFollowsEnclosingStateCatchOnSQLite(test *testing.T) {
	const source = `id: enclosing-state-catch-advice
state:
  initial: first
  states:
    first:
      execution_needs: {base: linux, packages: [%q]}
      op: needs_a
      transitions: [{to: second}]
    second:
      catch: [{id: return_to_first, when: true, to: first}]
      state:
        initial: before
        states:
          first:
            execution_needs: {base: linux, packages: ['pnpm:unreachable@1.0.0']}
            op: needs_a
          before:
            execution_needs: {base: macos}
            op: needs_b
            transitions: [{to: returning}]
          returning:
            execution_needs: {base: linux, packages: ['uv:ruff']}
            op: needs_c
`
	steps := []struct {
		base   string
		counts []int32
	}{
		{"macos", []int32{1, 1, 0}},
		{"linux", []int32{2, 1, 1}},
		{"macos", []int32{2, 2, 1}},
		{"linux", []int32{2, 2, 2}},
	}
	control := make([]execution.Demand, len(steps))
	for _, scenario := range []struct {
		name, ref string
		legacy    bool
	}{
		{"uv", "uv:httpie", false},
		{"legacy_pnpm", "pnpm:typescript@5.8.2", true},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			fixture, tasks := newNodeFixture(test, "sqlite", fmt.Sprintf(source, scenario.ref))
			fixture.tasks[2] = failAdviceOccurrence{tasks[2], 1}
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			test.Cleanup(func() { slog.SetDefault(previous) })
			outcome, _ := runNode(test, fixture, baseAllocation("linux"), fixture.tasks)
			for index, step := range steps {
				lease := claimCatchAdviceLease(test, fixture, outcome, index+1)
				payload := lease.ClientPayload()
				demand, err := execution.PayloadDemand(payload)
				require.NoError(test, err)
				require.NotNil(test, demand)
				require.Equal(test, step.base, *demand.Effective.Base)
				if scenario.legacy {
					require.Equal(test, control[index], *demand)
				} else {
					control[index] = *demand
				}
				warned := bytes.Contains(logs.Bytes(), []byte("omitting package advice: selected base uses legacy pnpm"))
				advice := readPackageAdvice(test, payload)
				if step.base == "linux" {
					require.Equal(test, []string{"uv:ruff"}, demand.Effective.Packages)
					if scenario.legacy {
						require.Empty(test, advice)
					} else {
						require.JSONEq(test, `{"refs":["uv:httpie","uv:ruff"]}`, string(advice))
					}
				} else {
					require.Empty(test, advice)
				}
				require.Equal(test, step.base == "linux" && scenario.legacy, warned)
				if warned {
					require.Contains(test, logs.String(), "base=linux")
				}
				logs.Reset()
				outcome, err = runFixtureLease(test, fixture, New(fixture.runtime, baseAllocation(step.base)), lease, fixture.tasks)
				require.NoError(test, err)
				counts := []int32{tasks[0].runs.Load(), tasks[1].runs.Load(), tasks[2].runs.Load()}
				require.Equal(test, step.counts, counts)
				test.Logf("revision=%d payload=%s warning=%t body counts=%v", lease.ClientPayloadRevision(), payload, warned, counts)
			}
			require.Equal(test, jobworkflow.JobRunCompleted, outcome.Status)
		})
	}
}
