package compiler

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/colony-2/c2j/pkg/ops"
	recipeops "github.com/colony-2/c2j/pkg/ops/recipe"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/jobdb/pkg/jobdb"
	wf "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

func TestExactJobSnapshotVersion(t *testing.T) {
	for _, version := range []string{"", `,"job_semantics_version":1`, `,"job_semantics_version":2`} {
		start, _, err := decodeRecipeInput([]byte(`{"tenantId":"t","recipe":"build"`+version+`}`), nil)
		require.NoError(t, err)
		if version == "" {
			require.Zero(t, start.JobSemanticsVersion)
		} else {
			require.NotZero(t, start.JobSemanticsVersion)
		}
		require.Equal(t, start.JobSemanticsVersion, start.JobContext.JobSemanticsVersion)
	}
	for _, version := range []string{`null`, `"2"`, `2.0`, `3`, `true`} {
		_, _, err := decodeRecipeInput([]byte(`{"job_semantics_version":`+version+`}`), nil)
		require.Error(t, err)
	}
	_, _, err := decodeRecipeInput([]byte(`{"job_semantics_version":2,"context":{"job_semantics_version":1}}`), nil)
	require.ErrorContains(t, err, "contradictory")
}

func TestExactJobStaticSyntax(t *testing.T) {
	noop := ops.NewOp().WithType("noop").AddStep("noop", ops.NewStep(func(context.Context, map[string]any) (map[string]any, error) { return nil, nil })).BuildOrPanic()
	withRegisteredOps(t, append(recipeops.GetOps(), noop)...)

	for _, test := range []struct {
		name, body, wantError string
	}{
		{"target", "id: test\nsequence:\n - id: earlier\n   op: noop\n - id: invalid\n   op: recipe.await_result\n   inputs: {target: {goal: G}}\n", "goal targets are unsupported"},
		{"wait", "id: test\nop: recipe.await_result\ninputs: {target: {job: A}, wait: {on: goal}}\n", "goal or unknown wait policy is unsupported"},
		{"child-wait", "id: test\nop: recipes.run\ninputs: {recipes: [{name: echo, wait: {on: goal}}]}\n", "goal or unknown wait policy is unsupported"},
		{"template", "id: test\nop: noop\ninputs: {goal: '${{ context.workflow.goal_id }}'}\n", "retired live goal context"},
		{"nested-inputs-template", "id: test\nop: recipes.run\ninputs: {recipes: [{name: echo, inputs: '${{ {\"value\": context.workflow.goal_id} }}'}]}\n", "retired live goal context"},
	} {
		t.Run(test.name, func(t *testing.T) {
			rec, err := recipe.LoadRecipeFromString([]byte(test.body))
			require.NoError(t, err)
			require.ErrorContains(t, recipe.ValidateJobSemantics(*rec, 2), test.wantError)
		})
	}
	rec, err := recipe.LoadRecipeFromString([]byte(`id: app
op: noop
inputs:
  application: {op: recipe.await_result, inputs: {goal_id: opaque}}
  scalar: {op: recipe.await_result, inputs: opaque}
`))
	require.NoError(t, err)
	require.NoError(t, recipe.ValidateJobSemantics(*rec, 2))
}

func TestExactJobFreshNestedRecipesRunInputs(t *testing.T) {
	withRegisteredOps(t, recipeops.GetOps()...)
	const parentRecipe = `id: parent
perms: {jobdb: {jobs: {submit: true, cellNames: [test]}}}
sequence:
- id: spawn
  op: recipes.run
  inputs:
    git_ref: main
    recipes:
    - name: echo
      cell_name: test
      inputs: '${{ EXPR }}'
`
	for _, test := range []struct {
		name, expr string
		validMap   bool
	}{
		{"map-reaches-child", `{"value": "from-parent"}`, true},
		{"non-map-fails-at-runtime", `"from-parent"`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newGroupingFixture(t, "sqlite", strings.Replace(parentRecipe, "EXPR", test.expr, 1))
			fixture.installChildren(t, map[string]string{"echo": `id: echo
input_schema:
  value: {type: string, required: true}
inputs:
  value: '${{ inputs.value }}'
sequence: []
outputs:
  received: '${{ inputs.value }}'
`})
			parent := fixture.startParent(t)
			outcome := fixture.run(t, parent.Key(), nil)
			jobs, err := fixture.rt.ListJobs(fixture.ctx, jobdb.ListJobsRequest{TenantIds: []string{"tenant"}})
			require.NoError(t, err)
			if !test.validMap {
				require.Equal(t, wf.JobRunFailed, outcome.Status)
				require.ErrorContains(t, outcome.JobError, "cannot unmarshal string")
				require.ErrorContains(t, outcome.JobError, "recipes.inputs")
				require.Len(t, jobs.Jobs, 1, "invalid resolved inputs must not submit a child")
				return
			}
			require.Equal(t, wf.JobRunCompleted, outcome.Status, "%v", outcome.JobError)
			require.Len(t, jobs.Jobs, 2)
			for _, job := range jobs.Jobs {
				if job.JobKey == parent.Key() {
					continue
				}
				child := fixture.run(t, job.JobKey, nil)
				require.Equal(t, wf.JobRunCompleted, child.Status, "%v", child.JobError)
				var outputs map[string]any
				require.NoError(t, json.Unmarshal(child.Output.GetDataOrPanic(), &outputs))
				require.Equal(t, "from-parent", outputs["received"])
			}
		})
	}
}
