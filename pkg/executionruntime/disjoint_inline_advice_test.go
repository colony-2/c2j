package executionruntime

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/worker/compiler"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

func TestPackageAdviceDisjointResolvedInlineOnSQLite(test *testing.T) {
	const beforeHandoff = `id: disjoint-inline-control
sequence:
 - id: linux
   execution_needs: {base: linux}
   op: needs_a
 - id: macos-packages
   execution_needs: {base: `
	const macosLater = ` - id: macos-later
   execution_needs: {base: macos, packages: ['uv:uvicorn']}
   op: needs_b
`
	const direct = ` - id: disjoint-legacy
   execution_needs: {base: linux, packages: ['pnpm:fixture@1.0.0']}
   op: needs_c
`
	const include = ` - id: disjoint-legacy
   include: ./linux.yaml
   perms: {limit: {jobdb: {}}}
`
	const child = `id: disjoint-legacy
execution: {base: linux, packages: ['pnpm:fixture@1.0.0']}
sequence:
 - id: body
   vars: {body_base: macos}
   execution_needs: {base: '${{ vars.body_base }}'}
   op: needs_c
`
	const liveAdvice = `{"refs":["uv:ruff","uv:ruff"],"python":{"dependencies":[]}}`
	const completeAdvice = `{"refs":["uv:ruff","uv:ruff","uv:uvicorn"],"python":{"dependencies":[]}}`
	controlPayloads := make(map[string]json.RawMessage)
	for _, scenario := range []struct {
		name, selector, steps, wantAdvice string
		inline                            bool
	}{
		{"wildcard/direct", "macos-*", direct, liveAdvice, false},
		{"wildcard/resolved_inline", "macos-*", include, liveAdvice, true},
		{"concrete/direct", "macos", macosLater + direct, completeAdvice, false},
		{"concrete/resolved_inline", "macos", macosLater + include, completeAdvice, true},
		{"concrete/possibly_affected_later_sibling", "macos", include + macosLater, liveAdvice, true},
	} {
		test.Run(scenario.name, func(subtest *testing.T) {
			ctx := celltest.Context(subtest.Context())
			fixture, tasks := newNodeFixture(subtest, "sqlite", "id: scaffold\nop: needs_a\n")
			dir := subtest.TempDir()
			require.NoError(subtest, os.WriteFile(filepath.Join(dir, "linux.yaml"), []byte(child), 0600))
			source := beforeHandoff + scenario.selector + ", packages: ['uv:ruff', 'uv:ruff'], python: {}}\n   op: needs_b\n" + scenario.steps
			root, err := recipe.LoadRecipeFromString([]byte(source))
			require.NoError(subtest, err)
			expanded, err := compiler.ResolveInlineRecipes(ctx, *root, compiler.InlineResolutionOptions{RootFile: filepath.Join(dir, "root.yaml")})
			require.NoError(subtest, err)
			if scenario.inline {
				nodes := expanded.Recipe.RecipeImpl.(*recipe.RecipeSequence).Sequence
				var resolved bool
				for _, node := range nodes {
					meta := node.GetMetadata()
					resolved = resolved || (meta.Internal != nil && meta.Internal.Inline != nil)
				}
				require.True(subtest, resolved)
			}
			submitNodeRecipe(subtest, fixture, expanded.Recipe)
			seed, err := fixture.runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: fixture.key, Routes: []jobdb.Route{{JobType: starter.RecipeJobType}}, WorkerID: "seed", LeaseDuration: time.Minute})
			require.NoError(subtest, err)
			require.NotNil(subtest, seed)
			revision := seed.ClientPayloadRevision()
			require.NoError(subtest, seed.Reschedule(ctx, jobdb.RescheduleExecutionRequest{NextRoute: seed.Route(), ClientPayloadUpdate: &jobdb.ClientPayloadUpdate{
				Mode: "reset", Value: json.RawMessage(`{"c2j":{"package_advice":{"refs":["uv:stale"]}}}`), ExpectedRevision: &revision,
			}}))
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			subtest.Cleanup(func() { slog.SetDefault(previous) })
			outcome, event := runNode(subtest, fixture, baseAllocation("linux"), fixture.tasks)
			require.Equal(subtest, jobworkflow.JobRunSuspended, outcome.Status)
			require.NotNil(subtest, event)
			require.True(subtest, event.Published)
			require.EqualValues(subtest, 1, tasks[0].runs.Load())
			require.Zero(subtest, tasks[1].runs.Load())
			require.Zero(subtest, tasks[2].runs.Load())
			next, err := fixture.runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: fixture.key, Routes: []jobdb.Route{*outcome.NextRoute}, WorkerID: "inspect", LeaseDuration: time.Minute})
			require.NoError(subtest, err)
			require.NotNil(subtest, next)
			require.Equal(subtest, revision+2, next.ClientPayloadRevision())
			demand, err := execution.PayloadDemand(next.ClientPayload())
			require.NoError(subtest, err)
			require.NotNil(subtest, demand)
			require.Equal(subtest, scenario.selector, *demand.Effective.Base)
			require.Equal(subtest, event.Demand, *demand)
			payload := next.ClientPayload()
			advice := readPackageAdvice(subtest, payload)
			subtest.Logf("persisted payload at revision %d: %s", next.ClientPayloadRevision(), payload)
			require.NotContains(subtest, logs.String(), "omitting package advice: selected base uses legacy pnpm")
			require.JSONEq(subtest, scenario.wantAdvice, string(advice))
			if !scenario.inline {
				controlPayloads[scenario.selector] = bytes.Clone(payload)
			} else if scenario.steps != include+macosLater {
				require.JSONEq(subtest, string(controlPayloads[scenario.selector]), string(payload))
			}
		})
	}
}
