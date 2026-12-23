package executionruntime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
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

func TestReturningLeaseOmitsCompletedPackageAdviceOnSQLite(t *testing.T) {
	const source = `id: returning-advice
sequence:
 - id: completed-linux
   execution_needs: {base: linux, packages: %s}
   op: needs_a
 - id: middle-macos
   execution_needs: {base: macos, packages: ['uv:uvicorn']}
   op: needs_b
 - id: returning-linux
   execution_needs: {base: linux, packages: %s}
   op: needs_c
`
	const diagnostic = "omitting package advice: selected base uses legacy pnpm"
	for _, scenario := range []struct {
		name, completed, pending, expected string
		warn, nested                       bool
	}{
		{"completed_uv", "uv:httpie", "uv:ruff", `{"refs":["uv:ruff"]}`, false, false},
		{"completed_pnpm", "pnpm:fixture@1.0.0", "uv:ruff", `{"refs":["uv:ruff"]}`, false, false},
		{"no_pending_packages", "uv:httpie", "", "", false, false},
		{"pending_pnpm", "uv:httpie", "pnpm:fixture@1.0.0", "", true, false},
		{"nested_completed_pnpm", "pnpm:fixture@1.0.0", "uv:ruff", `{"refs":["uv:ruff"]}`, false, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			refs := func(ref string) string {
				if ref == "" {
					return "[]"
				}
				return fmt.Sprintf("[%q]", ref)
			}
			definition := fmt.Sprintf(source, refs(scenario.completed), refs(scenario.pending))
			nodePath := "returning-advice/returning-linux"
			if scenario.nested {
				header, steps, ok := strings.Cut(definition, "sequence:\n")
				require.True(t, ok)
				definition = header + "sequence:\n - id: nested\n   sequence:\n   " + strings.ReplaceAll(strings.TrimSuffix(steps, "\n"), "\n", "\n   ") + "\n"
				nodePath = "returning-advice/nested/returning-linux"
			}
			fixture, tasks := newNodeFixture(t, "sqlite", definition)
			ctx := celltest.Context(t.Context())
			getLease := func(outcome jobworkflow.JobRunOutcome, worker string) jobdb.ExecutionLease {
				t.Helper()
				require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status)
				require.NotNil(t, outcome.NextRoute)
				lease, err := fixture.runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: fixture.key, WorkerID: worker, Routes: []jobdb.Route{*outcome.NextRoute}, LeaseDuration: time.Minute})
				require.NoError(t, err)
				require.NotNil(t, lease)
				return lease
			}
			outcome, _ := runNode(t, fixture, baseAllocation("linux"), fixture.tasks)
			macOS := getLease(outcome, "macos")
			firstRevision := macOS.ClientPayloadRevision()
			require.JSONEq(t, `{"refs":["uv:uvicorn"]}`, string(readPackageAdvice(t, macOS.ClientPayload())))
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			outcome, err := runFixtureLease(t, fixture, New(fixture.runtime, baseAllocation("macos")), macOS, fixture.tasks)
			require.NoError(t, err)
			handoff, err := compiler.ExecutionHandoffFromOutcome(outcome)
			require.NoError(t, err)
			require.NotNil(t, handoff)
			returning := getLease(outcome, "returning-linux")
			require.Equal(t, firstRevision+1, returning.ClientPayloadRevision())
			payload := returning.ClientPayload()
			demand, err := execution.PayloadDemand(payload)
			require.NoError(t, err)
			require.NotNil(t, demand)
			require.Equal(t, handoff.Demand, *demand)
			require.Equal(t, "linux", *demand.Effective.Base)
			if scenario.pending == "" {
				require.Empty(t, demand.Effective.Packages)
			} else {
				require.Equal(t, []string{scenario.pending}, demand.Effective.Packages)
			}
			require.Nil(t, demand.Effective.Python)
			require.EqualValues(t, 1, tasks[0].runs.Load())
			require.EqualValues(t, 1, tasks[1].runs.Load())
			require.Zero(t, tasks[2].runs.Load())
			advice := readPackageAdvice(t, payload)
			warned := bytes.Contains(logs.Bytes(), []byte(diagnostic))
			t.Logf("return revision=%d advice=%s warning=%t", returning.ClientPayloadRevision(), advice, warned)
			assert.Equal(t, scenario.warn, warned)
			if scenario.expected == "" {
				assert.Equal(t, json.RawMessage(nil), advice)
			} else {
				assert.JSONEq(t, scenario.expected, string(advice))
			}
			outcome, err = runFixtureLease(t, fixture, New(fixture.runtime, baseAllocation("linux")), returning, fixture.tasks)
			require.NoError(t, err)
			require.Equal(t, jobworkflow.JobRunCompleted, outcome.Status)
			for _, task := range tasks {
				require.EqualValues(t, 1, task.runs.Load())
			}
			scopes := tasks[2].packages.Load().([]toolenv.Scope)
			if scenario.pending == "" {
				require.Empty(t, scopes)
			} else {
				require.Equal(t, []toolenv.Scope{{ID: nodePath, Packages: []string{scenario.pending}}}, scopes)
			}
		})
	}
}
