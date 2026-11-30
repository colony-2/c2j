package compiler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/stretchr/testify/require"
)

const (
	timedGateCandidate = "1111111111111111111111111111111111111111"
)

func timedEAGAINGateEvidence(t *testing.T, mode string) []byte {
	t.Helper()
	const suite = "TestExtensionEAGAINTimedContinuationSQLite"
	pkg := "github.com/colony-2/c2j/pkg/executionruntime"
	if mode == "wrong_package" {
		pkg += "/wrong"
	}
	var output bytes.Buffer
	write := func(test, action, line string) {
		require.NoError(t, json.NewEncoder(&output).Encode(map[string]string{
			"Package": pkg, "Test": test, "Action": action, "Output": line,
		}))
	}
	write("", "start", "")
	if mode != "missing_parent" {
		write(suite, "run", "")
	}
	for _, name := range strings.Fields(`
		pacing_below_300s pacing_at_300s pacing_above_300s capped_jitter
		provider_floor_in_band provider_floor_overtakes_band provider_floor_below_cap
		provider_floor_at_cap provider_floor_above_cap provider_floor_reaches_cutoff
		cancel_parked cancel_queued expire_parked expire_queued expire_at_launch
		shorter_enclosing_deadline healthy_admitted_past_cutoff lease_release_and_blocked_dependents
		persist_replacement abandon_replacement interrupted_timer_commit lost_handoff_ack
		unsupported_initial_route unsupported_resume_route`) {
		test := suite + "/" + name
		if name == "expire_at_launch" && mode == "missing" {
			continue
		}
		if name == "expire_at_launch" && mode == "reordered" {
			write(test, "pass", "")
			write(test, "run", "")
			continue
		}
		write(test, "run", "")
		if name == "expire_at_launch" && mode == "duplicate" {
			write(test, "run", "")
		}
		if name == "expire_at_launch" && mode == "skipped" {
			write(test, "skip", "")
		} else if name == "expire_at_launch" && mode == "failed" {
			write(test, "fail", "")
		} else {
			write(test, "pass", "")
		}
	}
	build := timedGateCandidate
	if mode == "different_build" {
		build = strings.Repeat("3", 40)
	}
	if mode != "missing_provenance" {
		pin := "f1491c13eb5092d2985882a0ee052829d030479d"
		if mode == "wrong_jobdb_provenance" {
			pin = strings.Repeat("4", 40)
		}
		write(suite, "output", fmt.Sprintf("timed-eagain provenance build=%s dirty=%t jobdb=%s backend=sqlite\n", build, mode == "dirty", pin))
	}
	if mode != "missing_worker" {
		worker := "extension_execution:extension_execution"
		if mode == "different_worker" {
			worker = "command_execution"
		}
		write(suite+"/persist_replacement", "output", "timed-eagain roles orchestrator=recipe task_worker="+worker+"\n")
	}
	write(suite, "pass", "")
	if mode != "missing_package" {
		write("", "pass", "")
	}
	if mode == "malformed" {
		output.WriteString("{unfinished\n")
	}
	if mode == "non_event" {
		output.WriteString("[]\n")
	}
	return output.Bytes()
}

func TestVerifyHookTimedEAGAINEvidenceGuard(t *testing.T) {
	data, err := os.ReadFile("../../../.c2/recipes/hooks/build/verify.yaml")
	require.NoError(t, err)
	recipeFile, err := recipe.LoadRecipeFromString(data)
	require.NoError(t, err)
	node := recipeFile.RecipeImpl.(*recipe.RecipeState).States.States["test_integration"].Node.NodeImpl.(*recipe.NodeOp)
	shell := node.Inputs["run"].(string)
	_, script, found := strings.Cut(shell, "node - \"$scratch/timed-eagain.jsonl\" <<'JS'\n")
	require.True(t, found)
	script, _, found = strings.Cut(script, "\nJS\n")
	require.True(t, found)
	for _, mode := range []string{"passed", "missing", "missing_parent", "missing_package", "skipped", "duplicate", "reordered", "failed", "malformed", "non_event", "wrong_package", "different_build", "dirty", "missing_worker", "different_worker", "missing_provenance", "wrong_jobdb_provenance", "different_jobdb"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.jsonl")
			require.NoError(t, os.WriteFile(path, timedEAGAINGateEvidence(t, mode), 0600))
			jobdb := "github.com/colony-2/jobdb v0.0.99-0.20261128034740-f1491c13eb50"
			if mode == "different_jobdb" {
				jobdb += " => ../jobdb"
			}
			cmd := exec.Command("node", "-", path)
			cmd.Stdin = strings.NewReader(script)
			cmd.Env = append(os.Environ(), "C2J_TIMED_EAGAIN_CANDIDATE="+timedGateCandidate, "C2J_TIMED_EAGAIN_JOBDB="+jobdb)
			output, err := cmd.CombinedOutput()
			if mode == "passed" {
				require.NoError(t, err, string(output))
			} else {
				require.Error(t, err, string(output))
			}
		})
	}
}
