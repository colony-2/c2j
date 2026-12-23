package executionruntime

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/toolenv"
	"github.com/colony-2/c2j/pkg/worker/compiler"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

func TestPackageAdviceLegacyPnpmWithUnresolvedPlacementOnSQLite(t *testing.T) {
	const source = `id: selected-base-legacy
sequence:
 - id: linux
   execution_needs: {base: linux}
   op: needs_a
 - id: macos-python
   execution_needs: {base: macos, python: {}}
   op: needs_b
`
	const sameBase = ` - id: macos-legacy
   execution_needs: {base: macos, packages: ['pnpm:fixture@1.0.0']}
   op: needs_c
`
	const unrelated = ` - id: later-linux
   vars: {another_base: linux}
   execution_needs: {base: '${{ vars.another_base }}'}
   op: needs_a
`
	const disjoint = ` - id: linux-legacy
   execution_needs: {base: linux, packages: ['pnpm:fixture@1.0.0']}
   op: needs_c
`
	const unresolved = ` - id: macos-parent
   execution_needs: {base: macos}
   sequence:
    - id: linux-legacy
      vars: {another_base: linux}
      execution_needs: {base: '${{ vars.another_base }}', packages: ['pnpm:fixture@1.0.0']}
      op: needs_c
`
	const resolvedOverride = ` - id: dynamic-parent
   vars: {another_base: linux}
   execution_needs: {base: '${{ vars.another_base }}'}
   sequence:
    - id: macos-legacy
      execution_needs: {base: macos, packages: ['pnpm:fixture@1.0.0']}
      op: needs_c
`
	const diagnostic = "omitting package advice: selected base uses legacy pnpm"
	staticDemands := make(map[string]*execution.Demand)
	for _, scenario := range []struct {
		name, selector, suffix string
		warn, advise           bool
	}{
		{"all_static", "macos", sameBase, true, false},
		{"unrelated_templated_linux", "macos", sameBase + unrelated, true, false},
		{"disjoint_linux_pnpm", "macos", disjoint + unrelated, false, true},
		{"unresolved_pnpm_does_not_inherit_static_macos", "macos", unresolved, false, true},
		{"static_macos_override_of_dynamic_parent", "macos", resolvedOverride, true, false},
		{"wildcard_static", "macos-*", strings.ReplaceAll(sameBase, "base: macos,", "base: macos-*,"), true, false},
		{"wildcard_with_unrelated_template", "macos-*", strings.ReplaceAll(sameBase, "base: macos,", "base: macos-*,") + unrelated, true, false},
		{"wildcard_merely_overlaps", "macos-*", strings.ReplaceAll(sameBase, "base: macos,", "base: macos-*-arm64,") + unrelated, false, false},
		{"wildcard_disjoint", "macos-*", disjoint + unrelated, false, false},
		{"wildcard_unresolved", "macos-*", strings.ReplaceAll(unresolved, "base: macos}", "base: macos-*}"), false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture, tasks := newNodeFixture(t, "sqlite", strings.ReplaceAll(source, "base: macos,", "base: "+scenario.selector+",")+scenario.suffix)
			ctx := celltest.Context(t.Context())
			seed, err := fixture.runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: fixture.key, Routes: []jobdb.Route{{JobType: starter.RecipeJobType}}, WorkerID: "seed", LeaseDuration: time.Minute})
			require.NoError(t, err)
			require.NotNil(t, seed)
			revision := seed.ClientPayloadRevision()
			require.NoError(t, seed.Reschedule(ctx, jobdb.RescheduleExecutionRequest{NextRoute: seed.Route(), ClientPayloadUpdate: &jobdb.ClientPayloadUpdate{
				Mode: "reset", Value: json.RawMessage(`{"c2j":{"package_advice":{"refs":["uv:stale"],"python":{"dependencies":[]}}}}`), ExpectedRevision: &revision,
			}}))

			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			outcome, event := runNode(t, fixture, baseAllocation("linux"), fixture.tasks)
			require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status)
			require.NotNil(t, event)
			require.True(t, event.Published)
			require.Equal(t, scenario.selector, *event.Demand.Effective.Base)
			require.EqualValues(t, 1, tasks[0].runs.Load())
			require.Zero(t, tasks[1].runs.Load())
			next, err := fixture.runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: fixture.key, Routes: []jobdb.Route{*outcome.NextRoute}, WorkerID: "macos", LeaseDuration: time.Minute})
			require.NoError(t, err)
			require.NotNil(t, next)
			require.Equal(t, revision+2, next.ClientPayloadRevision())
			demand, err := execution.PayloadDemand(next.ClientPayload())
			require.NoError(t, err)
			require.NotNil(t, demand)
			require.Equal(t, event.Demand, *demand)
			if staticDemands[scenario.selector] == nil {
				staticDemands[scenario.selector] = demand
			}
			require.Equal(t, staticDemands[scenario.selector], demand)
			advice := readPackageAdvice(t, next.ClientPayload())
			t.Logf("selected=%s revision=%d advice=%s diagnosed=%t", *demand.Effective.Base, next.ClientPayloadRevision(), advice, bytes.Contains(logs.Bytes(), []byte(diagnostic)))
			if scenario.advise {
				require.JSONEq(t, `{"python":{"dependencies":[]}}`, string(advice))
			} else {
				require.Nil(t, advice)
			}
			if scenario.warn {
				require.Contains(t, logs.String(), diagnostic)
				require.NotContains(t, logs.String(), "pnpm:fixture@1.0.0")
			} else {
				require.NotContains(t, logs.String(), diagnostic)
			}
		})
	}
}

func TestPackageAdviceLegacyPnpmInResolvedInlineOnSQLite(t *testing.T) {
	const rootSource = `id: inline-legacy
sequence:
 - id: linux
   execution_needs: {base: linux}
   op: needs_a
 - id: macos-python
   execution_needs: {base: macos, python: {}}
   op: needs_b
 - id: include-legacy
   include: ./legacy.yaml
   perms: {limit: {jobdb: {}}}
`
	const diagnostic = "omitting package advice: selected base uses legacy pnpm"
	const legacyRef = "pnpm:fixture@1.0.0"
	for _, scenario := range []struct {
		name, inlineBase, bodyNeeds string
		priorOverride               bool
	}{
		{name: "selected_inline", inlineBase: "macos"},
		{name: "inline_overrides_body_base", inlineBase: "macos", bodyNeeds: "linux"},
		{name: "inline_overrides_templated_body_base", inlineBase: "macos", bodyNeeds: "${{ vars.another_base }}"},
		{name: "disjoint_inline_overrides_job_and_body_base", inlineBase: "linux", bodyNeeds: "macos", priorOverride: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := celltest.Context(t.Context())
			fixture, tasks := newNodeFixture(t, "sqlite", "id: scaffold\nop: needs_a\n")
			dir := t.TempDir()
			child := "id: legacy\nexecution: {base: " + scenario.inlineBase + ", packages: ['" + legacyRef + "']}\nsequence:\n - id: body\n   op: needs_c\n"
			if scenario.bodyNeeds != "" {
				child += "   vars: {another_base: linux}\n   execution_needs: {base: '" + scenario.bodyNeeds + "'}\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "legacy.yaml"), []byte(child), 0600))
			root, err := recipe.LoadRecipeFromString([]byte(rootSource))
			require.NoError(t, err)
			expanded, err := compiler.ResolveInlineRecipes(ctx, *root, compiler.InlineResolutionOptions{RootFile: filepath.Join(dir, "root.yaml")})
			require.NoError(t, err)
			submitNodeRecipe(t, fixture, expanded.Recipe)
			if scenario.priorOverride {
				tasks[0].patch = &execution.Requirements{Base: str("macos")}
			}

			seed, err := fixture.runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: fixture.key, Routes: []jobdb.Route{{JobType: starter.RecipeJobType}}, WorkerID: "seed", LeaseDuration: time.Minute})
			require.NoError(t, err)
			require.NotNil(t, seed)
			revision := seed.ClientPayloadRevision()
			require.NoError(t, seed.Reschedule(ctx, jobdb.RescheduleExecutionRequest{NextRoute: seed.Route(), ClientPayloadUpdate: &jobdb.ClientPayloadUpdate{
				Mode: "reset", Value: json.RawMessage(`{"c2j":{"package_advice":{"refs":["uv:stale"]}}}`), ExpectedRevision: &revision,
			}}))
			var logs bytes.Buffer
			original := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(original) })
			outcome, event := runNode(t, fixture, baseAllocation("linux"), fixture.tasks)
			require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status)
			require.NotNil(t, event)
			require.True(t, event.Published)
			require.Equal(t, "macos", *event.Demand.Effective.Base)
			require.Zero(t, tasks[1].runs.Load())
			require.Zero(t, tasks[2].runs.Load())
			next, err := fixture.runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: fixture.key, Routes: []jobdb.Route{*outcome.NextRoute}, WorkerID: "inspect", LeaseDuration: time.Minute})
			require.NoError(t, err)
			require.NotNil(t, next)
			require.Equal(t, revision+2, next.ClientPayloadRevision())
			demand, err := execution.PayloadDemand(next.ClientPayload())
			require.NoError(t, err)
			require.NotNil(t, demand)
			require.Equal(t, event.Demand, *demand)
			advice := readPackageAdvice(t, next.ClientPayload())
			t.Logf("selected=%s revision=%d advice=%s diagnosed=%t", *demand.Effective.Base, next.ClientPayloadRevision(), advice, strings.Contains(logs.String(), diagnostic))
			if scenario.inlineBase == "macos" {
				require.Nil(t, advice)
				require.Contains(t, logs.String(), diagnostic)
				require.NotContains(t, logs.String(), legacyRef)
			} else {
				require.JSONEq(t, `{"python":{"dependencies":[]}}`, string(advice))
				require.NotContains(t, logs.String(), diagnostic)
			}

			require.NoError(t, next.Reschedule(ctx, jobdb.RescheduleExecutionRequest{NextRoute: next.Route()}))
			outcome, event = runNode(t, fixture, baseAllocation("macos"), fixture.tasks)
			if scenario.inlineBase == "linux" {
				require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status)
				require.NotNil(t, event)
				require.Equal(t, "linux", *event.Demand.Effective.Base)
				require.Zero(t, tasks[2].runs.Load())
				outcome, _ = runNode(t, fixture, baseAllocation("linux"), fixture.tasks)
			}
			require.Equal(t, jobworkflow.JobRunCompleted, outcome.Status)
			for _, task := range tasks {
				require.EqualValues(t, 1, task.runs.Load())
			}
			scopes := tasks[2].packages.Load().([]toolenv.Scope)
			require.NotEmpty(t, scopes)
			require.Equal(t, []string{legacyRef}, scopes[len(scopes)-1].Packages)
			t.Logf("included operation retained its pnpm scope on %s", scenario.inlineBase)
		})
	}
}
