package executionruntime

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/toolenv"
	"github.com/colony-2/c2j/pkg/worker/compiler"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPackageAdviceLookaheadOnSQLite(t *testing.T) {
	for _, scenario := range []struct {
		name, middle, later, finalBase string
		handoffs                       int
		hintAt                         []int
	}{
		{"same_base", "macos", "macos", "macos", 1, []int{0}},
		{"other_base", "macos", "linux", "linux", 2, []int{1}},
		{"return_to_base", "linux", "macos", "macos", 3, []int{0, 2}},
		{"known_later_after_unrelated_dynamic", "${{ vars.middle_base }}", "macos", "macos", 3, []int{0, 2}},
		{"unresolved", "macos", "${{ vars.late_base }}", "macos", 1, nil},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			controlDemands := make([]*execution.Demand, scenario.handoffs)
			controlRevisions := make([]uint64, scenario.handoffs)
			for _, withPackage := range []bool{false, true} {
				t.Run(fmt.Sprintf("later_package_%t", withPackage), func(t *testing.T) {
					suffix := ""
					if withPackage {
						suffix = ", packages: ['uv:ruff']"
					}
					source := fmt.Sprintf(`id: lookahead
sequence:
 - id: initial_linux
   execution_needs: {base: linux}
   op: needs_a
 - id: receiving_first
   execution_needs: {base: macos}
   op: needs_b
 - id: filler_one
   execution_needs: {base: macos}
   op: needs_a
 - id: filler_two
   vars: {middle_base: linux}
   execution_needs: {base: '%s'}
   op: needs_a
 - id: filler_three
   execution_needs: {base: macos}
   op: needs_a
 - id: fourth_later
   vars: {late_base: macos}
   execution_needs: {base: '%s'%s}
   op: needs_c
`, scenario.middle, scenario.later, suffix)
					fixture, tasks := newNodeFixture(t, "sqlite", source)
					outcome, handoff := runNode(t, fixture, baseAllocation("linux"), fixture.tasks)
					receivingBase := "macos"
					ctx := celltest.Context(t.Context())
					for index := range scenario.handoffs {
						require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status)
						require.NotNil(t, handoff)
						lease, err := fixture.runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: fixture.key, WorkerID: "inspect-lookahead", Routes: []jobdb.Route{*outcome.NextRoute}, LeaseDuration: time.Minute})
						require.NoError(t, err)
						require.NotNil(t, lease)
						raw := lease.ClientPayload()
						demand, err := execution.PayloadDemand(raw)
						require.NoError(t, err)
						require.NotNil(t, demand)
						require.Equal(t, handoff.Demand, *demand)
						require.Equal(t, receivingBase, *demand.Effective.Base)
						advice := readPackageAdvice(t, raw)
						t.Logf("handoff=%d receiving=%s revision=%d prior_runs=%d/%d/%d payload=%s", index+1, receivingBase, lease.ClientPayloadRevision(), tasks[0].runs.Load(), tasks[1].runs.Load(), tasks[2].runs.Load(), raw)
						if !withPackage {
							controlDemands[index] = demand
							controlRevisions[index] = uint64(lease.ClientPayloadRevision())
						} else if index == 0 || scenario.name != "other_base" {
							require.NotNil(t, controlDemands[index])
							require.Equal(t, *controlDemands[index], *demand, "lookahead must not change demand at this handoff")
							require.EqualValues(t, controlRevisions[index], lease.ClientPayloadRevision())
						}
						if index == 0 {
							require.EqualValues(t, 1, tasks[0].runs.Load())
							require.Zero(t, tasks[1].runs.Load())
							require.Zero(t, tasks[2].runs.Load())
							require.Empty(t, demand.Effective.Packages)
							require.Nil(t, demand.Effective.Python)
						}
						if withPackage && slices.Contains(scenario.hintAt, index) {
							assert.JSONEq(t, `{"refs":["uv:ruff"]}`, string(advice))
						} else {
							require.Empty(t, advice)
						}
						outcome, err = runFixtureLease(t, fixture, New(fixture.runtime, baseAllocation(receivingBase)), lease, fixture.tasks)
						require.NoError(t, err)
						handoff, err = compiler.ExecutionHandoffFromOutcome(outcome)
						require.NoError(t, err)
						if handoff != nil {
							receivingBase = *handoff.Demand.Effective.Base
						}
					}
					require.Equal(t, jobworkflow.JobRunCompleted, outcome.Status)
					require.EqualValues(t, 4, tasks[0].runs.Load())
					require.EqualValues(t, 1, tasks[1].runs.Load())
					require.EqualValues(t, 1, tasks[2].runs.Load())
					first, ok := tasks[1].packages.Load().([]toolenv.Scope)
					require.True(t, ok)
					last, ok := tasks[2].packages.Load().([]toolenv.Scope)
					require.True(t, ok)
					marshal := func(scopes []toolenv.Scope) string {
						buf, err := json.Marshal(scopes)
						require.NoError(t, err)
						return string(buf)
					}
					t.Logf("completion: base=%s runs=%d/%d/%d first_receiving_scopes=%s late_scopes=%s", scenario.finalBase, tasks[0].runs.Load(), tasks[1].runs.Load(), tasks[2].runs.Load(), marshal(first), marshal(last))
					for _, scope := range first {
						require.Empty(t, scope.Packages)
						require.Nil(t, scope.Python)
					}
					if withPackage {
						require.Equal(t, []toolenv.Scope{{ID: "lookahead/fourth_later", Packages: []string{"uv:ruff"}}}, last)
					} else {
						require.Empty(t, last)
					}
				})
			}
		})
	}
}
