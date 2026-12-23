package compiler

import (
	"testing"

	packages "github.com/colony-2/c2j-packages"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/template"
	"github.com/colony-2/c2j/pkg/toolenv"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

type packageAdviceTestContext struct{ jobworkflow.ExecutionContext }

func (packageAdviceTestContext) GetJobKey() jobdb.JobKey {
	return jobdb.JobKey{TenantId: "test", JobId: "package-advice"}
}

func TestPackageAdviceDependsOnDeclarationProvenance(t *testing.T) {
	source := []byte(`id: provenance
version: "1"
execution: {base: macos, packages: ['uv:one', 'uv:one'], python: {}}
op: command_execution
`)
	for _, scenario := range []struct {
		name         string
		legacyRecipe bool
		jobOverride  []string
		wantAdvice   bool
	}{
		{name: "authored recipe with no job contribution", wantAdvice: true},
		{name: "legacy normalized job override", jobOverride: []string{"uv:override"}},
		{name: "legacy normalized recipe snapshot", legacyRecipe: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			load := recipe.LoadRecipeFromString
			if scenario.legacyRecipe {
				load = recipe.LoadInternalRecipeFromString
			}
			root, err := load(source)
			require.NoError(t, err)
			var staged *packages.Declaration
			var calls int
			session := executionSession{
				ctx:          packageAdviceTestContext{},
				base:         *root.GetMetadata().Execution,
				overrides:    execution.Requirements{Packages: scenario.jobOverride},
				adviceRecipe: *root,
				stageAdvice: func(_ jobdb.JobKey, base *string, declaration *packages.Declaration) {
					calls++
					require.NotNil(t, base)
					require.Equal(t, "macos", *base)
					staged = declaration
				},
			}
			session.stageResolved(&template.ResolutionContext{ToolScopes: []toolenv.Scope{
				{ID: "recipe", Packages: session.base.Packages, Python: session.base.Python, Literal: root.LiteralPackages()},
				{ID: "job"},
			}}, nil)
			require.Equal(t, 1, calls)
			if scenario.wantAdvice {
				require.Equal(t, &packages.Declaration{Packages: []string{"uv:one", "uv:one"}, Python: &packages.Python{Dependencies: []string{}}}, staged)
			} else {
				require.Nil(t, staged)
			}
		})
	}
}

func TestPackageAdviceBaseSelection(t *testing.T) {
	for _, test := range []struct {
		name, selected, otherSelector, otherNeeds string
		want                                      string
	}{
		{"exact scopes aggregate", "linux", "linux", "packages: ['uv:other']", `{"refs":["uv:one","uv:one","uv:other"],"python":{"dependencies":[]}}`},
		{"conflicting Python", "linux", "linux", "python: {dependencies: [requests]}", ""},
		{"disjoint selectors", "linux*", "macos*", "packages: ['uv:other']", `{"refs":["uv:one","uv:one"],"python":{"dependencies":[]}}`},
		{"overlapping selectors", "linux*", "linux*arm64", "packages: ['uv:other']", ""},
		{"unbound is not default", "default", "*", "packages: ['uv:other']", `{"refs":["uv:one","uv:one"],"python":{"dependencies":[]}}`},
		{"unconstrained placement differs", "*", "linux", "packages: ['uv:other']", ""},
		{"exact selector skips unresolved packages", "linux", "${{ inputs.base }}", "packages: ['uv:unknown']", `{"refs":["uv:one","uv:one","uv:later"],"python":{"dependencies":[]}}`},
		{"unresolved alternate selector", "linux*", "${{ inputs.base }}", "packages: ['uv:other']", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			later := ""
			if test.name == "exact selector skips unresolved packages" {
				later = `  - id: later
    execution_needs: {base: linux, packages: ['uv:later']}
    op: command_execution
`
			}
			root, err := recipe.LoadRecipeFromString([]byte(`id: advice
version: "1"
sequence:
  - id: here
    execution_needs: {base: '` + test.selected + `', packages: ['uv:one', 'uv:one'], python: {}}
    op: command_execution
  - id: parent
    execution_needs: {base: '` + test.selected + `'}
    sequence:
      - id: there
        execution_needs: {base: '` + test.otherSelector + `', ` + test.otherNeeds + `}
        op: command_execution
` + later))
			require.NoError(t, err)
			session := executionSession{adviceRecipe: *root}
			live := &packages.Declaration{Packages: []string{"uv:one", "uv:one"}, Python: &packages.Python{Dependencies: []string{}}}
			selected := session.selectPackageAdvice(&test.selected, live, nil)
			if test.want == "" {
				require.Nil(t, selected)
				return
			}
			block, legacy, err := packages.FromLegacy(*selected)
			require.NoError(t, err)
			require.Nil(t, legacy)
			raw, err := packages.EncodeAdvice(block)
			require.NoError(t, err)
			require.JSONEq(t, test.want, string(raw))
		})
	}
}
