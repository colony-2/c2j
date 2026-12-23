package executionruntime

import (
	"bytes"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/toolenv"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPackageAdviceResolvedReceivingPlacementOnSQLite(t *testing.T) {
	literalDemand := make(map[int]execution.Demand)
	for _, spec := range []struct {
		name, firstBase string
		wantAdvice      bool
	}{
		{"literal_with_later_package", "macos", true},
		{"template_with_later_package", "${{ vars.receiving_base }}", true},
	} {
		t.Run(spec.name, func(t *testing.T) {
			suffix := ""
			if spec.wantAdvice {
				suffix = ", packages: ['uv:ruff']"
			}
			f, tasks := newNodeFixture(t, "sqlite", fmt.Sprintf(`id: dynamic-receiver
sequence:
 - id: completed_linux
   execution_needs: {base: linux}
   op: needs_a
 - id: first_mac
   vars: {receiving_base: macos}
   execution_needs: {base: '%s'}
   op: needs_b
 - id: intervening_linux_1
   execution_needs: {base: linux}
   op: needs_a
 - id: intervening_linux_2
   execution_needs: {base: linux}
   op: needs_a
 - id: intervening_linux_3
   execution_needs: {base: linux}
   op: needs_a
 - id: four_later_mac
   execution_needs: {base: macos%s}
   op: needs_c
`, spec.firstBase, suffix))
			out, _ := runNode(t, f, baseAllocation("linux"), f.tasks)
			for index, base := range []string{"macos", "linux", "macos"} {
				require.Equal(t, jobworkflow.JobRunSuspended, out.Status)
				lease, err := f.runtime.GetJobLease(celltest.Context(t.Context()), jobdb.GetJobLeaseRequest{JobKey: f.key, WorkerID: "inspect-placement", Routes: []jobdb.Route{*out.NextRoute}, LeaseDuration: time.Minute})
				require.NoError(t, err)
				require.NotNil(t, lease)
				require.EqualValues(t, index+1, lease.ClientPayloadRevision())
				raw := lease.ClientPayload()
				demand, err := execution.PayloadDemand(raw)
				require.NoError(t, err)
				require.Equal(t, base, *demand.Effective.Base)
				if spec.name == "literal_with_later_package" {
					literalDemand[index] = *demand
				} else {
					require.Equal(t, literalDemand[index], *demand)
				}
				advice := readPackageAdvice(t, raw)
				t.Logf("revision=%d base=%s payload=%s", lease.ClientPayloadRevision(), base, raw)
				if index != 1 && spec.wantAdvice {
					assert.JSONEq(t, `{"refs":["uv:ruff"]}`, string(advice))
				} else {
					assert.Empty(t, advice)
				}
				out, err = runFixtureLease(t, f, New(f.runtime, baseAllocation(base)), lease, f.tasks)
				require.NoError(t, err)
			}
			require.Equal(t, jobworkflow.JobRunCompleted, out.Status)
			require.Equal(t, []int32{4, 1, 1}, []int32{tasks[0].runs.Load(), tasks[1].runs.Load(), tasks[2].runs.Load()})
			require.Empty(t, tasks[1].packages.Load().([]toolenv.Scope))
			t.Logf("completed; registered body counts=%d/%d/%d", tasks[0].runs.Load(), tasks[1].runs.Load(), tasks[2].runs.Load())
		})
	}
}

func TestPackageAdviceCompletedStateOnSQLite(t *testing.T) {
	control := make(map[int]execution.Demand)
	for _, scenario := range []struct{ name, completed, pending string }{
		{"control", "", ", packages: ['uv:ruff']"},
		{"completed_uv", ", packages: ['uv:httpie']", ", packages: ['uv:ruff']"},
		{"completed_pnpm", ", packages: ['pnpm:typescript@5.9.3']", ", packages: ['uv:ruff']"},
		{"no_pending_packages", ", packages: ['uv:httpie']", ""},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture, tasks := newNodeFixture(t, "sqlite", fmt.Sprintf(`id: completed-state-advice
state:
  initial: {to: completed}
  states:
    completed:
      execution_needs: {base: macos%s}
      op: needs_a
      transitions: [{to: linux}]
    linux:
      execution_needs: {base: linux}
      op: needs_b
      transitions: [{to: returning}]
    returning:
      execution_needs: {base: macos%s}
      op: needs_c
`, scenario.completed, scenario.pending))
			outcome, _ := runNode(t, fixture, baseAllocation("macos"), fixture.tasks)
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			for index, base := range []string{"linux", "macos"} {
				require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status)
				lease, err := fixture.runtime.GetJobLease(celltest.Context(t.Context()), jobdb.GetJobLeaseRequest{JobKey: fixture.key, WorkerID: "inspect-state", Routes: []jobdb.Route{*outcome.NextRoute}, LeaseDuration: time.Minute})
				require.NoError(t, err)
				require.NotNil(t, lease)
				require.EqualValues(t, index+1, lease.ClientPayloadRevision())
				payload := lease.ClientPayload()
				t.Logf("revision=%d base=%s payload=%s", lease.ClientPayloadRevision(), base, payload)
				demand, err := execution.PayloadDemand(payload)
				require.NoError(t, err)
				require.Equal(t, base, *demand.Effective.Base)
				switch {
				case scenario.name == "control":
					control[index] = *demand
				case scenario.pending != "" || index == 0:
					require.Equal(t, control[index], *demand)
				}
				if index == 1 && scenario.pending != "" {
					require.Equal(t, []string{"uv:ruff"}, demand.Effective.Packages)
					assert.JSONEq(t, `{"refs":["uv:ruff"]}`, string(readPackageAdvice(t, payload)))
				} else {
					assert.Empty(t, readPackageAdvice(t, payload))
					assert.Empty(t, demand.Effective.Packages)
				}
				outcome, err = runFixtureLease(t, fixture, New(fixture.runtime, baseAllocation(base)), lease, fixture.tasks)
				require.NoError(t, err)
			}
			require.Equal(t, jobworkflow.JobRunCompleted, outcome.Status)
			require.Equal(t, []int32{1, 1, 1}, []int32{tasks[0].runs.Load(), tasks[1].runs.Load(), tasks[2].runs.Load()})
			require.NotContains(t, logs.String(), "omitting package advice: selected base uses legacy pnpm")
			t.Logf("completed; registered body counts=%d/%d/%d", tasks[0].runs.Load(), tasks[1].runs.Load(), tasks[2].runs.Load())
		})
	}
}

func TestPackageAdviceRevisitsNestedStateOnSQLite(t *testing.T) {
	fixture, tasks := newNodeFixture(t, "sqlite", `id: revisitable-state-advice
state:
  initial: collect
  states:
    collect:
      state:
        initial: gather
        states:
          gather:
            execution_needs: {base: macos, packages: ['uv:httpie']}
            op: needs_a
      transitions: [{to: across}]
    across:
      execution_needs: {base: linux}
      op: needs_b
      transitions: [{to: returning}]
    returning:
      execution_needs: {base: macos, packages: ['uv:ruff']}
      op: needs_c
      transitions: [{to: collect, when: 'outputs.count < 2'}]
`)
	outcome, _ := runNode(t, fixture, baseAllocation("macos"), fixture.tasks)
	for index, base := range []string{"linux", "macos", "linux", "macos"} {
		require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status)
		lease, err := fixture.runtime.GetJobLease(celltest.Context(t.Context()), jobdb.GetJobLeaseRequest{JobKey: fixture.key, WorkerID: "inspect-revisit", Routes: []jobdb.Route{*outcome.NextRoute}, LeaseDuration: time.Minute})
		require.NoError(t, err)
		require.NotNil(t, lease)
		require.EqualValues(t, index+1, lease.ClientPayloadRevision())
		payload := lease.ClientPayload()
		t.Logf("revision=%d base=%s payload=%s", lease.ClientPayloadRevision(), base, payload)
		demand, err := execution.PayloadDemand(payload)
		require.NoError(t, err)
		require.Equal(t, base, *demand.Effective.Base)
		if base == "macos" {
			require.Equal(t, []string{"uv:ruff"}, demand.Effective.Packages)
			require.JSONEq(t, `{"refs":["uv:httpie","uv:ruff"]}`, string(readPackageAdvice(t, payload)))
		} else {
			require.Empty(t, readPackageAdvice(t, payload))
		}
		outcome, err = runFixtureLease(t, fixture, New(fixture.runtime, baseAllocation(base)), lease, fixture.tasks)
		require.NoError(t, err)
		occurrence := int32(index/2 + 1)
		switch index {
		case 0, 2:
			require.Equal(t, []int32{occurrence, occurrence, occurrence - 1}, []int32{tasks[0].runs.Load(), tasks[1].runs.Load(), tasks[2].runs.Load()})
		case 1:
			require.Equal(t, []int32{2, 1, 1}, []int32{tasks[0].runs.Load(), tasks[1].runs.Load(), tasks[2].runs.Load()})
		case 3:
			require.Equal(t, []int32{2, 2, 2}, []int32{tasks[0].runs.Load(), tasks[1].runs.Load(), tasks[2].runs.Load()})
		}
	}
	require.Equal(t, jobworkflow.JobRunCompleted, outcome.Status)
}
