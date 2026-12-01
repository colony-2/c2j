package compiler

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVerifyHookOnlyBoundsLiveCommands(t *testing.T) {
	machine := loadVerifyHook(t)
	require.Zero(t, machine.Timeout)
	commands, _ := verifyHookBranches(t)
	for name, command := range commands {
		require.Zero(t, command.Timeout, "a recovered command must not expire at %s", name)
		budget := "60m"
		switch name {
		case "macos_arm64_heavy", "macos_arm64_complement", "macos_arm64_packages":
			budget = "75m"
		case "check_environment":
			budget = "2m"
		case "check_modules", "check_skills":
			budget = "5m"
		case "target_runtime", "target_scenarios":
			budget = "120m"
		}
		require.Equal(t, budget, command.Inputs["timeout"], name)
	}
}
