package recipetest

import (
	"context"
	"os"
	"testing"

	"github.com/colony-2/c2j/pkg/execution"
	coreops "github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/worker/commandop"
	"github.com/stretchr/testify/require"
)

func TestPnpmVerifyHook(t *testing.T) {
	body, err := os.ReadFile("../../.c2/recipes/hooks/build/verify.yaml")
	require.NoError(t, err)
	rec, err := recipe.LoadRecipeFromString(body)
	require.NoError(t, err)
	metadata := rec.GetMetadata()
	require.Nil(t, metadata.Execution)
	require.NotNil(t, metadata.ExecutionNeeds)
	require.Equal(t, "ubuntu*arm64", metadata.ExecutionNeeds.Base)
	machine := rec.RecipeImpl.(*recipe.RecipeState)
	parallel := machine.States.States["checks"].NodeImpl.(*recipe.NodeParallel)
	require.Equal(t, recipe.ParallelWaitAll, parallel.Parallel.Mode)
	expected := map[string]string{
		"ubuntu_arm64": "ubuntu*arm64", "ubuntu_amd64_compiler": "ubuntu*amd64", "ubuntu_amd64_packages": "ubuntu*amd64",
		"macos_arm64_heavy": "macos*arm64", "macos_arm64_complement": "macos*arm64", "macos_arm64_packages": "macos*arm64",
	}
	var packages []string
	for _, branch := range parallel.Parallel.Branches {
		meta := branch.GetMetadata()
		if meta.ID == "targeted" {
			require.Equal(t, "ubuntu*arm64", meta.ExecutionNeeds.Base)
			node := branch.NodeImpl.(*recipe.NodeState)
			require.Len(t, node.States.States["targeted_checks"].NodeImpl.(*recipe.NodeParallel).Parallel.Branches, 2)
			continue
		}
		name := meta.ID
		require.Contains(t, expected, name)
		require.Equal(t, expected[name], meta.ExecutionNeeds.Base)
		require.Len(t, meta.ExecutionNeeds.Packages, 4)
		if packages == nil {
			packages = meta.ExecutionNeeds.Packages
		}
		require.Equal(t, packages, meta.ExecutionNeeds.Packages)
		node := branch.NodeImpl.(*recipe.NodeOp)
		require.Equal(t, "60m", node.Inputs["timeout"])
		require.Contains(t, node.Inputs["run"], "node .c2/recipes/hooks/build/verify-matrix.cjs")
		env := node.Inputs["env"].(map[string]any)
		require.Equal(t, "1", env["C2J_TEST_REAL_PNPM"])
		wantTimeout := "30m"
		if expected[name] == "macos*arm64" {
			require.Equal(t, "0", env["C2J_REQUIRE_NATIVE_PNPM"])
			if name == "macos_arm64_packages" {
				wantTimeout = "35m"
			} else {
				wantTimeout = "45m"
			}
		} else {
			require.Equal(t, "1", env["C2J_REQUIRE_NATIVE_PNPM"])
		}
		require.Equal(t, wantTimeout, env["TEST_GO_TIMEOUT"], name)
		delete(expected, name)
	}
	require.Empty(t, expected)
}

func TestRuntimeSyntheticAllocationAdmission(t *testing.T) {
	withRegisteredCoreOps(t, commandop.GetOp())
	target := TargetRecipe{Mode: "inline_recipe", Format: "yaml", Content: "id: fixed\nexecution: {base: ubuntu-26.04-amd64}\nop: command_execution\ninputs: {run: 'exit 99'}\noutputs: {value: '${{ outputs.value }}'}\n"}
	for _, base := range []string{"ubuntu-26.04-amd64", "ubuntu-26.04-arm64"} {
		t.Run(base, func(t *testing.T) {
			c := Case{ID: "allocation", Type: "integration_case", Runtime: &RuntimeCase{Allocation: &execution.Allocation{SchemaVersion: execution.SchemaVersion, Base: base}}, Mocks: Mocks{Ops: []OpMock{{Match: OpMockMatch{Op: "command_execution"}, Behavior: MockBehavior{Mode: "return", Outputs: map[string]any{"value": "mocked"}}}}}}
			result := RunCase(context.Background(), HarnessOptions{Deps: coreops.NewServiceDepsBuilder().Build(), WorkRoot: t.TempDir()}, "allocation", target, c, ExecutionOptions{Timeout: "20s"})
			if base == "ubuntu-26.04-amd64" {
				require.Equal(t, "passed", result.Status, result.FailureReason)
				require.Equal(t, "mocked", result.Outputs["value"])
				require.Equal(t, c.Runtime.Allocation, result.Runtime.FixtureAllocation)
			} else {
				require.Equal(t, "failed", result.Status)
				require.Empty(t, result.Diagnostics.Calls, "incompatible allocation must not invoke even the mock")
			}
		})
	}
	issues := validateRuntimeCase(HarnessOptions{}, Case{Runtime: &RuntimeCase{Allocation: &execution.Allocation{SchemaVersion: execution.SchemaVersion, Base: "ubuntu*"}}})
	require.NotEmpty(t, issues, "allocation facts must use a concrete base")
}
