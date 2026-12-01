package compiler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/worker/commandop"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

func loadVerifyHook(t *testing.T) *recipe.RecipeState {
	t.Helper()
	data, err := os.ReadFile("../../../.c2/recipes/hooks/build/verify.yaml")
	require.NoError(t, err)
	loaded, err := recipe.LoadRecipeFromString(data)
	require.NoError(t, err)
	return loaded.RecipeImpl.(*recipe.RecipeState)
}

func verifyHookBranches(t *testing.T) (map[string]*recipe.NodeOp, *recipe.NodeState) {
	t.Helper()
	machine := loadVerifyHook(t)
	checks := machine.States.States["checks"].NodeImpl.(*recipe.NodeParallel)
	require.Zero(t, checks.Timeout)
	require.Len(t, checks.Parallel.Branches, 7)
	commands := make(map[string]*recipe.NodeOp)
	var targeted *recipe.NodeState
	for _, branch := range checks.Parallel.Branches {
		switch node := branch.NodeImpl.(type) {
		case *recipe.NodeOp:
			commands[node.ID] = node
		case *recipe.NodeState:
			targeted = node
		}
	}
	require.NotNil(t, targeted)
	blocks := targeted.States.States["targeted_checks"].NodeImpl.(*recipe.NodeParallel)
	require.Zero(t, blocks.Timeout)
	require.Len(t, blocks.Parallel.Branches, 2)
	for _, branch := range blocks.Parallel.Branches {
		commands[branch.GetMetadata().ID] = branch.NodeImpl.(*recipe.NodeOp)
	}
	for _, name := range []string{"check_environment", "check_modules", "check_skills"} {
		commands[name] = targeted.States.States[name].NodeImpl.(*recipe.NodeOp)
	}
	return commands, targeted
}

func verifyHookTarget(t *testing.T, name string) *recipe.NodeOp {
	t.Helper()
	commands, _ := verifyHookBranches(t)
	require.Contains(t, commands, name)
	return commands[name]
}

func TestVerifyHookCancellation(t *testing.T) {
	withRegisteredOps(t, commandop.GetOp())
	data, err := os.ReadFile("../../../.c2/recipes/hooks/build/verify.yaml")
	require.NoError(t, err)
	loaded, err := recipe.LoadRecipeFromString(data)
	require.NoError(t, err)
	jobCtx, gitCtx := GenerateTestContext()
	script := &catchScriptedJobContext{jobKey: jobdb.JobKey{TenantId: "tenant", JobId: "verify-cancel"}, results: []catchTaskResult{{err: context.Canceled}}}
	inputs := map[string]any{"api_version": "c2.build-hook/v1", "request": "verify", "target_directory": ".", "candidate": "candidate", "base": "base", "documents": map[string]any{}}
	out, _, runErr := ExecuteRecipe(catchWorkflowContext(script), *loaded, inputs, jobCtx, gitCtx)
	require.ErrorIs(t, runErr, context.Canceled)
	require.Empty(t, out)
	require.Equal(t, 1, script.calls, "cancellation must not run reporting")
}

func TestVerifyHookReport(t *testing.T) {
	helper, err := filepath.Abs("../../../.c2/recipes/hooks/build/verify-summary.cjs")
	require.NoError(t, err)
	root := t.TempDir()
	inbox, outbox := filepath.Join(root, "inbox"), filepath.Join(root, "outbox")
	require.NoError(t, os.Mkdir(inbox, 0700))
	require.NoError(t, os.Mkdir(outbox, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(inbox, "environment.log"), []byte("Go 1.26.1\nNode v24.0.0\nOptional Docker absent\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(inbox, "target_runtime.log"), []byte(strings.Repeat("large output\n", 10000)+"--- SKIP: TestDocker (0.00s)\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(inbox, "ubuntu_amd64_compiler.log"), []byte(`{"Action":"skip","Test":"TestOptionalAMD64"}`+"\n"), 0600))
	cmd := exec.Command("node", helper)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "INBOX="+inbox, "OUTBOX="+outbox, "CANDIDATE=candidate; $(touch never-execute)", "BASE=base", "API_VERSION=c2.build-hook/v1", "CHECKS={}", "JOIN_ERROR=fixture launch failed")
	stdout, err := cmd.CombinedOutput()
	require.NoError(t, err, string(stdout))
	require.LessOrEqual(t, len(stdout), 8192)
	report, err := os.ReadFile(filepath.Join(outbox, "summary.md"))
	require.NoError(t, err)
	for _, text := range []string{"candidate; $(touch never-execute)", "--- SKIP: TestDocker", "TestOptionalAMD64", "check_modules: failed or not run (log unavailable)", "check_skills: failed or not run (log unavailable)", "Parallel join failed: fixture launch failed"} {
		require.Contains(t, string(report), text)
	}
	evidence, err := os.ReadFile(filepath.Join(outbox, "tests.log"))
	require.NoError(t, err)
	require.Contains(t, string(evidence), strings.Repeat("large output\n", 10000))
	require.Contains(t, string(evidence), "Incomplete composite")
	_, err = os.Stat(filepath.Join(root, "never-execute"))
	require.True(t, os.IsNotExist(err), "candidate input must be treated as data")
}

func TestVerifyHookScratchCleanup(t *testing.T) {
	commands, _ := verifyHookBranches(t)
	const trapLine = `trap "$VERIFY_CLEANUP" EXIT`
	var cleanup string
	for name, command := range commands {
		if name == "check_environment" {
			continue
		}
		inputs := command.Inputs
		require.Contains(t, inputs["run"], trapLine, name)
		trap := inputs["env"].(map[string]any)["VERIFY_CLEANUP"].(string)
		require.NotEmpty(t, trap, name)
		if cleanup == "" {
			cleanup = trap
		}
		require.Equal(t, cleanup, trap, name)
	}
	for _, test := range []struct {
		name        string
		command     string
		cleanupFail bool
		exitCode    int
	}{
		{"success", "true", false, 0},
		{"suite failure", "exit 42", false, 42},
		{"cleanup failure", "true", true, 1},
		{"both fail", "exit 42", true, 42},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			scratch := filepath.Join(root, "scratch")
			module := filepath.Join(scratch, "go-mod", "module@v1")
			outside := filepath.Join(root, "outside")
			require.NoError(t, os.MkdirAll(module, 0755))
			require.NoError(t, os.WriteFile(filepath.Join(module, "go.mod"), []byte("test"), 0444))
			require.NoError(t, os.Chmod(module, 0555))
			t.Cleanup(func() { _ = os.Chmod(module, 0755) })
			require.NoError(t, os.Mkdir(outside, 0500))
			require.NoError(t, os.Symlink(outside, filepath.Join(scratch, "outside")))
			script := "set -eu\n" + trapLine + "\n" + test.command
			if test.cleanupFail {
				script = "find() { return 99; }\n" + script
			}
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(), "scratch="+scratch, "VERIFY_CLEANUP="+cleanup)
			out, err := cmd.CombinedOutput()
			if test.exitCode == 0 {
				require.NoError(t, err, string(out))
			} else {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit, string(out))
				require.Equal(t, test.exitCode, exit.ExitCode(), string(out))
			}
			if test.cleanupFail {
				require.Contains(t, string(out), "Could not clean verification scratch directory")
			} else {
				require.NoDirExists(t, scratch)
			}
			info, err := os.Stat(outside)
			require.NoError(t, err)
			require.Zero(t, info.Mode().Perm()&0200)
		})
	}
}

func TestVerifyHookChildWorkspaceEvidenceGuard(t *testing.T) {
	cmd := exec.Command("node", "--test", "../../../testdata/recipes/verify-hook/matrix.test.cjs")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

func TestVerifyHookSubmissionEnvironmentAndGate(t *testing.T) {
	node := verifyHookTarget(t, "target_runtime")
	scenarios := verifyHookTarget(t, "target_scenarios")
	require.Equal(t, "120m", node.Inputs["timeout"])
	for _, fixture := range []struct {
		name                     string
		failGate                 string
		missingWait              bool
		retiredWaitGoal          bool
		missingCompilerReadiness bool
		unexpectedTimedJobDB     bool
	}{
		{name: "healthy"},
		{name: "timed-eagain-jobdb-drift", unexpectedTimedJobDB: true},
		{name: "clone-gate", failGate: "^TestCloneDuringRepack$"},
		{name: "broker-gate", failGate: "TestBrokerOnlyCLI"},
		{name: "helper-gate", failGate: "TestLeaseBoundRestartHelperSubmission"},
		{name: "inspection-gate", failGate: "TestTaskInspectionUsesBackendReadPermissions"},
		{name: "health-gate", failGate: "^TestHealth"},
		{name: "recipe-status-gate", failGate: "^TestRecipeStatus"},
		{name: "job-config-gate", failGate: "^TestJobConfig"},
		{name: "resource-preparation-gate", failGate: "TestResourceRetryValidation"},
		{name: "resource-backoff-gate", failGate: "./internal/resourceretry"},
		{name: "tool-disk-gate", failGate: "^TestToolDisk"},
		{name: "project-admission-gate", failGate: "./internal/localruntime"},
		{name: "managed-regressions-gate", failGate: "^Test(JobInspectionExpiredLifetimeBeforeDispatch"},
		{name: "quoted-marker-gate", failGate: "^TestExactJobQuotedMarker"},
		{name: "sequence-when-gate", failGate: "^TestSequenceNodeWhen"},
		{name: "exact-job-gate", failGate: "^TestExactJob|"},
		{name: "scenario-receipt-gate", failGate: "^TestScenarioSubmissionRefContract"},
		{name: "exact-job-consumer-gate", failGate: "^TestNativeRuntimeSubmitsAndAwaitsChild$"},
		{name: "extension-wait-gate", failGate: "^TestExtensionWait"},
		{name: "timed-eagain-gate", failGate: "^TestExtensionEAGAINTimedContinuationSQLite$"},
		{name: "git-cleanup-gate", failGate: "^TestChanges"},
		{name: "native-hook-gate", failGate: "^TestVerifyHook"},
		{name: "scenario-gate", failGate: "TestPnpmVerifyHook"},
		{name: "catalog-gate", failGate: "TestExecutionBaseCatalog"},
		{name: "submission-inputs-gate", failGate: "^TestRecipeSubmissionInputs"},
		{name: "compact-gate", failGate: "Test(Compact|ExecutionFailurePresentation"},
		{name: "cli-process-gate", failGate: "^Test(ReleaseBuildRecordsConsumerVersions|WithLeaseCLIErrorOutput)$"},
		{name: "fixture-gate", failGate: "Run_EmbedExtensionFailureCompletesWithOriginalError"},
		{name: "artifact-file-gate", failGate: "TestArtifactFile"},
		{name: "artifact-metadata-gate", failGate: "TestNixOpDescriptionDoesNotInstall"},
		{name: "packaged-artifact-gate", failGate: "TestRealNixArtifactFiles"},
		{name: "fixture-source-gate", failGate: "Test(FixtureSource|NativeRuntimeFixtureSourceModes)"},
		{name: "parentage-gate", failGate: "TestLeaseParentage"},
		{name: "parallel-gate", failGate: "^TestParallel(LaunchErrorClassification"},
		{name: "response-legacy-isolation-gate", failGate: "TestResponsePersistenceLegacyIsolation"},
		{name: "missing-wait-help", missingWait: true},
		{name: "retired-wait-help", retiredWaitGoal: true},
		{name: "missing-compiler-readiness", missingCompilerReadiness: true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			root := t.TempDir()
			bin := filepath.Join(root, "bin")
			outbox := filepath.Join(root, "outbox")
			require.NoError(t, os.Mkdir(bin, 0700))
			require.NoError(t, os.Mkdir(outbox, 0700))
			// Run the hook's actual shell with a recording Go command. It rejects leaked
			// live routing and proves a failed process gate prevents later checks.
			// A successful build installs the same recorder as the scenario CLI.
			mock := `#!/bin/bash
set -eu
for variable in ${!C2J_CURRENT_@} ${!C2J_CHILD_JOB_@} ${!C2J_WORKSPACE_@}; do exit 91; done
test -z "${C2J_JOBDB+x}${C2J_TENANT_ID+x}${C2J_OBJECT_OUTBOX+x}${C2J_REQUIRE_EXECUTION_BASE_CATALOG+x}"
if [ -n "${C2J_TEST_SUBMIT_BINARY+x}" ]; then
  [[ "$*" == *TestLeaseParentage* ]]
  [[ "$C2J_TEST_SUBMIT_BINARY" == */c2j-parentage ]]
fi
test "$GOWORK" = off
printf '%s %s\n' "${0##*/}" "$*" >> "$COMMANDS"
if [ -n "$FAIL_GATE" ] && [[ "$*" == *"$FAIL_GATE"* ]]; then
  printf 'failed gate stdout: %s\n' "$FAIL_GATE"
  printf 'failed gate stderr: %s\n' "$FAIL_GATE" >&2
  exit 42
fi
if [[ "$*" == *'-run ^TestCloneDuringRepack$' ]]; then
  cat "$CLONE_GATE_EVENTS"
fi
if [[ "$*" == *'-run ^TestExecutionBaseCatalog' ]]; then
  cat "$CATALOG_GATE_EVENTS"
fi
if [[ "$*" == *'TestHistory|TestInputHistory'* ]]; then
  cat "$HISTORY_GATE_EVENTS"
fi
if [[ "$*" == 'list -mod=readonly -m github.com/colony-2/jobdb' ]]; then
  printf '%s\n' "$TIMED_EAGAIN_JOBDB_FIXTURE"
fi
if [[ "$*" == *'-run ^TestExtensionEAGAINTimedContinuationSQLite$' ]]; then
  cat "$TIMED_EAGAIN_EVENTS"
fi
if [[ "$*" == *'-run ^TestExtensionWait' ]]; then
  for pkg in extensionwait ops/extensions worker/ops metricsruntime secrets executionruntime worker/compiler childbroker recipetest; do
    printf '{"Action":"run","Package":"github.com/colony-2/c2j/pkg/%s","Test":"TestExtensionWaitFixture"}\n' "$pkg"
    printf '{"Action":"pass","Package":"github.com/colony-2/c2j/pkg/%s","Test":"TestExtensionWaitFixture"}\n' "$pkg"
  done
  for test_name in TestExtensionWaitCompilerBeyond64 TestExtensionWaitCompilerReadiness; do
    if [ "$MISSING_COMPILER_READINESS" = true ] && [ "$test_name" = TestExtensionWaitCompilerReadiness ]; then continue; fi
    for action in run pass; do
      printf '{"Action":"%s","Package":"github.com/colony-2/c2j/pkg/worker/compiler","Test":"%s"}\n' "$action" "$test_name"
    done
  done
  for backend in toy sqlite remote; do
    for target in job_target goal_target; do
      for action in run pass; do
        printf '{"Action":"%s","Package":"github.com/colony-2/c2j/pkg/executionruntime","Test":"TestExtensionWaitBindingAdmission/%s/%s"}\n' "$action" "$backend" "$target"
      done
    done
  done
fi
if [[ "$*" == *TestLeaseParentage* ]]; then
  for item in cmd/c2j/internal/submitjob:TestLeaseParentageMissingBroker cmd/c2j/internal/submitjob:TestLeaseParentageStandalone cmd/c2j/internal/submitjob:TestLeaseParentageBrokerBoundaries cmd/c2j/internal/submitjob:TestSubmissionWaitBrokerLeaseRoutes cmd/c2j/internal/submitjob:TestRun_BrokerSubmissionAndConfiguredImmediateExecution pkg/childbroker:TestBrokerOnlyCLI pkg/childbroker:TestLeaseParentageLostOrdinaryResponse pkg/executionruntime:TestLeaseParentageSuppliedLease pkg/worker/compiler:TestLeaseParentageWorkerCLI pkg/worker/compiler:TestWorkerBrokerSubmitsIncomingAndLiveWorkspace cmd/c2j/internal/cmd:TestSubmitHelpPromotesConventions \
    cmd/c2j/internal/submitjob:TestSubmitterDependencyOptions pkg/childbroker:TestSubmitterDependencyBrokerValidation pkg/childbroker:TestSubmitterDependencyCLI pkg/childbroker:TestSubmitterDependencyRouteUsesURLPath \
    pkg/worker/compiler:TestSubmitterDependencyTaskContext pkg/worker/compiler:TestSubmitterDependencyWorkspace pkg/jobcontext:TestSubmitterDependencyMerge pkg/worker/ops:TestSubmitterDependencyCollection; do
    pkg="${item%%:*}"; test_name="${item#*:}"
    printf '{"Action":"run","Package":"github.com/colony-2/c2j/%s","Test":"%s"}\n' "$pkg" "$test_name"
    printf '{"Action":"pass","Package":"github.com/colony-2/c2j/%s","Test":"%s"}\n' "$pkg" "$test_name"
  done
fi
if [[ "$*" == *TestWorkspaceDiff* ]]; then
  for pkg in pkg/jobinspect pkg/childbroker cmd/c2j/internal/cmd cmd/c2j pkg/worker/compiler; do
    case "$pkg" in
      pkg/jobinspect) test_name=TestWorkspaceDiffNativeProbe ;;
      pkg/childbroker) test_name=TestWorkspaceDiffHelperProbe ;;
      cmd/c2j/internal/cmd) test_name=TestWorkspaceDiffCLI_Probe ;;
      cmd/c2j) test_name=TestWorkspaceDiffCLIProcessProbe ;;
      pkg/worker/compiler) test_name=TestWorkspaceDiffCompilerProbe ;;
    esac
    printf '{"Action":"run","Package":"github.com/colony-2/c2j/%s","Test":"%s"}\n' "$pkg" "$test_name"
    printf '{"Action":"pass","Package":"github.com/colony-2/c2j/%s","Test":"%s"}\n' "$pkg" "$test_name"
  done
  for item in pkg/jobinspect:TestWorkspaceDiffPatchlessObserverEvidence pkg/jobinspect:TestWorkspaceDiffNativePatchlessObservers pkg/jobinspect:TestWorkspaceDiffNativePatchlessObserverRejections pkg/jobinspect:TestWorkspaceDiffNativePatchlessObserverSources pkg/jobinspect:TestWorkspaceDiffNativePatchlessObserverAttemptsAndCutoffs pkg/worker/compiler:TestWorkspaceDiffCompilerReviewScopeWorkspace pkg/worker/compiler:TestWorkspaceDiffCompilerReviewFailedScope pkg/childbroker:TestWorkspaceDiffHelperReviewResponseContract \
    pkg/jobinspect:TestWorkspaceDiffNativeSerialHandoff/default pkg/jobinspect:TestWorkspaceDiffNativeSerialHandoff/main pkg/jobinspect:TestWorkspaceDiffNativeSerialHandoffRejections; do
    pkg="${item%%:*}"; test_name="${item#*:}"
    printf '{"Action":"run","Package":"github.com/colony-2/c2j/%s","Test":"%s"}\n' "$pkg" "$test_name"
    printf '{"Action":"pass","Package":"github.com/colony-2/c2j/%s","Test":"%s"}\n' "$pkg" "$test_name"
  done
  for backend in SQLite HTTP; do
    for variant in omitted-parent parent-present; do
      for selection in producer observer-one observer-two latest; do
        test_name="TestWorkspaceDiffNativePatchlessObservers/$backend/$variant/$selection"
        printf '{"Action":"run","Package":"github.com/colony-2/c2j/pkg/jobinspect","Test":"%s"}\n' "$test_name"
        printf '{"Action":"pass","Package":"github.com/colony-2/c2j/pkg/jobinspect","Test":"%s"}\n' "$test_name"
      done
    done
  done
fi
if [ "$1" = build ]; then
  shift
  if [ "$1" = -buildvcs=false ] || [ "$1" = -mod=readonly ]; then shift; fi
  test "$#" = 3 && test "$1" = -o && test "$3" = ./cmd/c2j
  cp -- "$0" "$2"
  chmod 0700 "$2"
fi
if [[ "$*" == *standalone-squash-history.test.json* ]]; then
  test "$GIT_TEMPLATE_DIR" = "$PWD/pkg/recipetest/testdata/native-scenarios/standalone-squash-template"
fi
if [[ "$*" == *'test run --file testdata/repros/native-response-persistence/unexpected-error.test.yaml'* ]]; then
  test "${@: -2:1}" = --out-dir
  mkdir -p "${@: -1}"
  printf '%s\n' '{"results":[{"status":"failed","run":{"runtime":{"submissions":[{"attempted":true,"api_error":{"kind":"storage"},"complete":false,"durable":{"status":"absent"},"fault":{"removed":true,"hits":1}}]}}}]}' > "${@: -1}/summary.json"
  exit 4
fi
if [ "$1" = submit ]; then
  test "$#" = 2 && test "$2" = --help
  for flag in --wait-job --wait-job-success --wait-until --submitter-dependency; do
    if [ "$MISSING_WAIT" = true ] && [ "$flag" = --wait-job-success ]; then continue; fi
    printf '  %s value\n' "$flag"
  done
  if [ "$RETIRED_WAIT_GOAL" = true ]; then printf '  --wait-goal  obsolete\n'; fi
fi
`
			catalogEvents := filepath.Join(root, "catalog-events.json")
			require.NoError(t, os.WriteFile(catalogEvents, catalogGateEvidence(t, node.Inputs["run"].(string)), 0600))
			historyEvents := filepath.Join(root, "history-events.json")
			require.NoError(t, os.WriteFile(historyEvents, inputHistoryGateEvidence("passed"), 0600))
			cloneEvents := filepath.Join(root, "clone-events.json")
			require.NoError(t, os.WriteFile(cloneEvents, cloneGateEvidence("passed"), 0600))
			timedEvents := filepath.Join(root, "timed-eagain-events.jsonl")
			require.NoError(t, os.WriteFile(timedEvents, timedEAGAINGateEvidence(t, "passed"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/bash\ntest \"$*\" = 'rev-parse HEAD' || exit 2\nprintf '%s\\n' \"$C2J_TIMED_EAGAIN_CANDIDATE\"\n"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "go"), []byte(mock), 0700))
			commands := filepath.Join(root, "commands")
			// The worker provenance preamble is exercised by the real native hook.
			// This fixture swaps only that preamble so it can run with a recording Go binary.
			fixtureShell := func(command *recipe.NodeOp) string {
				source := command.Inputs["run"].(string)
				start := strings.Index(source, `test "$(uname -s -m)"`)
				end := strings.Index(source, "# Tests create their own embedded jobs")
				require.Greater(t, end, start)
				return source[:start] + source[end:]
			}
			cmd := exec.Command("bash", "-c", fixtureShell(node))
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "TEST_LOG=tests.log", "PATH="+bin+":"+os.Getenv("PATH"), "OUTBOX="+outbox, "COMMANDS="+commands, "FAIL_GATE="+fixture.failGate, fmt.Sprintf("MISSING_WAIT=%t", fixture.missingWait), fmt.Sprintf("RETIRED_WAIT_GOAL=%t", fixture.retiredWaitGoal), fmt.Sprintf("MISSING_COMPILER_READINESS=%t", fixture.missingCompilerReadiness), "C2J_CURRENT_JOB_ID=live", "C2J_CHILD_JOB_TOKEN=live", "C2J_WORKSPACE_ROOT=live", "C2J_JOBDB=embed:///", "C2J_TENANT_ID=live", "C2J_OBJECT_OUTBOX=live", "C2J_TEST_SUBMIT_BINARY=/stale/c2j", "C2J_REQUIRE_EXECUTION_BASE_CATALOG=true")
			cmd.Env = append(cmd.Env, "VERIFY_CLEANUP="+node.Inputs["env"].(map[string]any)["VERIFY_CLEANUP"].(string))
			cmd.Env = append(cmd.Env, "HISTORY_GATE_EVENTS="+historyEvents, "CATALOG_GATE_EVENTS="+catalogEvents, "CLONE_GATE_EVENTS="+cloneEvents)
			cmd.Env = append(cmd.Env, "TIMED_EAGAIN_EVENTS="+timedEvents, "C2J_TIMED_EAGAIN_CANDIDATE="+timedGateCandidate)
			jobdbModule := "github.com/colony-2/jobdb v0.0.99-0.20261129203413-96420cb21738"
			if fixture.unexpectedTimedJobDB {
				jobdbModule = "github.com/colony-2/jobdb v0.0.99-0.20261129203331-fe46fe5432a1"
			}
			cmd.Env = append(cmd.Env, "TIMED_EAGAIN_JOBDB_FIXTURE="+jobdbModule)
			out, err := cmd.CombinedOutput()
			log, logErr := os.ReadFile(filepath.Join(outbox, "tests.log"))
			require.NoError(t, logErr)
			if err == nil {
				second := exec.Command("bash", "-c", fixtureShell(scenarios))
				second.Dir = cmd.Dir
				second.Env = append(cmd.Env, "TEST_LOG=scenarios.log")
				cmd = second
				out, err = cmd.CombinedOutput()
				nextLog, readErr := os.ReadFile(filepath.Join(outbox, "scenarios.log"))
				require.NoError(t, readErr)
				log = append(log, nextLog...)
			}
			if fixture.unexpectedTimedJobDB {
				require.Error(t, err)
				require.Equal(t, 1, cmd.ProcessState.ExitCode())
				require.Contains(t, string(log), "the checkout resolves "+jobdbModule+". The SQLite suite was not run.")
				raw, readErr := os.ReadFile(commands)
				require.NoError(t, readErr)
				require.NotContains(t, string(raw), "-run ^TestExtensionEAGAINTimedContinuationSQLite$")
				return
			}
			if fixture.failGate != "" {
				require.Error(t, err)
				require.Contains(t, string(log), "failed gate stdout: "+fixture.failGate)
				require.Contains(t, string(log), "failed gate stderr: "+fixture.failGate)
				expectedExit := 42
				if fixture.failGate == "^TestExtensionWait" || fixture.failGate == "^TestCloneDuringRepack$" || fixture.failGate == "^TestExtensionEAGAINTimedContinuationSQLite$" {
					expectedExit = 1
				}
				require.Equal(t, expectedExit, cmd.ProcessState.ExitCode(), "%s\n%s", out, log)
			} else if fixture.missingWait || fixture.retiredWaitGoal || fixture.missingCompilerReadiness {
				require.Error(t, err)
				require.Equal(t, 1, cmd.ProcessState.ExitCode())
			} else {
				require.NoError(t, err, "%s\n%s", out, log)
			}
			raw, err := os.ReadFile(commands)
			require.NoError(t, err)
			cloneGate := "go test -mod=readonly -race -count=1 -json -timeout=5m ./pkg/git/gitshallow -run ^TestCloneDuringRepack$\n"
			require.True(t, strings.HasPrefix(string(raw), cloneGate), "clone maintenance must run before later gates")
			raw = bytes.TrimPrefix(raw, []byte(cloneGate))
			if fixture.failGate == "^TestCloneDuringRepack$" {
				require.Empty(t, raw, "failed clone regression must prevent every later command")
				return
			}
			if fixture.missingCompilerReadiness {
				require.Contains(t, string(log), "Compiler scheduler readiness acceptance missing: TestExtensionWaitCompilerReadiness")
				lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
				require.Contains(t, lines[len(lines)-1], "-run ^TestExtensionWait")
				require.NotContains(t, string(raw), "-tags=integration -p 2", "missing readiness evidence must stop later checks")
				return
			}
			// Retained history precedes the existing regression chain, using the
			// built executable and then the race checks. Keep all legacy gate
			// ordering and stop-on-failure assertions below.
			if fixture.name == "healthy" {
				require.Contains(t, string(raw), "go test -mod=readonly -race -count=1 -v -timeout=5m ./internal/resourceretry ./pkg/ops/process ./pkg/ops/extensions ./pkg/worker/ops ./pkg/worker/compiler ./pkg/executionruntime ./pkg/metricsruntime -run ^TestResourceRetry\n")
				require.Contains(t, string(raw), "|WithLeaseCLIErrorOutput|VerifyHook)", "lease-error CLI regressions must run before the broad suite")
				require.Contains(t, string(raw), "go test -mod=readonly -count=3 -v -tags=integration -timeout=5m ./pkg/childbroker ./pkg/worker/compiler ./pkg/executionruntime -run ^Test(JobInspectionExpiredLifetimeBeforeDispatch|MetricsHelperAuthenticationExactnessAndIncompleteHistory|ExtensionWaitManifestTimeout|InputHistoryHelperExpiredLifetimeBeforeDispatch|ExtensionWaitReadinessClockRecheck)$\n")
			}
			lines := strings.SplitN(string(raw), "\n", 4)
			require.Len(t, lines, 4)
			require.True(t, strings.HasPrefix(lines[0], "go build -mod=readonly -o "))
			require.True(t, strings.HasSuffix(lines[0], "/c2j-input-history ./cmd/c2j"))
			require.Contains(t, lines[1], "-run ^(TestHistory|TestInputHistory)")
			require.Contains(t, lines[2], "go test -race -mod=readonly")
			require.True(t, strings.HasSuffix(lines[2], "-run ^TestInputHistory"))
			raw = []byte(lines[3])
			helperGate := "go test -mod=readonly -count=1 -v -timeout=5m ./pkg/executionruntime -run ^TestLeaseBoundRestartHelperSubmission$\n"
			inspectionGate := "go test -mod=readonly -count=1 -v -timeout=5m ./pkg/executionruntime -run ^TestTaskInspectionUsesBackendReadPermissions$\n"
			healthGate := "go test -mod=readonly -race -count=1 -v -timeout=10m ./cmd/c2j/internal/cmd ./cmd/c2j/internal/runjob ./pkg/task ./pkg/executionruntime ./pkg/worker/ops ./pkg/ops/extensions -run ^TestHealth|^TestPrompt\n"
			jobConfigGate := "go test -mod=readonly -race -count=1 -v -timeout=5m ./pkg/jobconfig ./pkg/worker/compiler ./cmd/c2j/internal/cmd -run ^TestJobConfig"
			require.True(t, strings.HasPrefix(string(raw), helperGate), "helper regression must run first, after identity isolation")
			gates := []string{
				"TestLeaseBoundRestartHelperSubmission$",
				"TestTaskInspectionUsesBackendReadPermissions$",
				"^TestHealth",
				"go test -mod=readonly -count=1 -v -timeout=5m ./pkg/recipe ./pkg/task ./pkg/jobdbschema ./pkg/starter ./pkg/worker/compiler -run ^TestRecipeStatus",
				jobConfigGate,
				"TestResourceRetryValidation",
				"./internal/resourceretry",
				"^TestToolDisk",
				"^Test(JobInspectionExpiredLifetimeBeforeDispatch",
				"^TestExactJobQuotedMarker|^TestSequenceNodeWhen",
				"^TestExactJob|",
				"^TestScenarioSubmissionRefContract$|^TestScenarioBindingRejectsUnprovedIdentity$",
				"^TestNativeRuntimeSubmitsAndAwaitsChild$|^TestOrderingUnreachableGateWithoutBarrier$|^TestSubmission(RestartRerunsSetup|OnlyRestartExecution)$|^TestCommandExecutionActivity_Execute_InjectsProtectedCurrentJobEnv$",
				"^TestExtensionWait",
				"^TestExtensionEAGAINTimedContinuationSQLite$",
				"^TestChanges(J30J32GitDiagnosticIdentity|J32L07GitProcessGroupCleanup|J30L07RepositoryTransferCleanup|ProcessExitObservation)$",
				"^TestVerifyHook",
				"^TestPnpmVerifyHook$",
				"^TestExecutionBaseCatalog",
				"^TestRecipeSubmissionInputs",
				"Test(Compact|ExecutionFailurePresentation",
				"^Test(ReleaseBuildRecordsConsumerVersions|WithLeaseCLIErrorOutput)$",
				"^Test(Run_EmbedExtensionFailureCompletesWithOriginalError|RecipeFixtures)",
				"^TestArtifactFile|^TestNixOpDescriptionDoesNotInstall$",
				"^TestRealNixArtifactFiles$",
				"^TestBrokerOnlyCLI",
				"^Test(FixtureSource|NativeRuntimeFixtureSourceModes)",
				"^(TestSubmitterDependency|TestLeaseParentage|",
				"./internal/localruntime ./cmd/c2j/internal/swfruntime ./cmd/c2j/internal/deletejobs",
				"^TestParallel\n",
				"^TestParallel(LaunchErrorClassification|RetriesUnavailableLaunchPreflight|InheritsTransition|InheritsScopedExecutionNeeds)$",
			}
			previous, stopped := -1, false
			for _, gate := range gates {
				if stopped {
					require.NotContains(t, string(raw), gate, "failed gate must prevent every later gate")
					continue
				}
				position := strings.Index(string(raw), gate)
				require.Greater(t, position, previous, "regression gates must run in order: %s", gate)
				previous = position
				if fixture.failGate != "" && strings.Contains(gate, fixture.failGate) {
					stopped = true
					lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
					require.Contains(t, lines[len(lines)-1], gate, "failed gate must be the last command")
				}
			}
			if strings.Contains(string(raw), "^TestExactJobQuotedMarker") {
				require.Contains(t, string(raw), "go test -mod=readonly -count=1 -v -timeout=5m ./pkg/jobsemantics ./pkg/recipe ./pkg/template ./pkg/starter ./pkg/worker/compiler ./pkg/recipetest -run ^TestExactJobQuotedMarker|^TestSequenceNodeWhen\n", "marker regressions must exercise admission, evaluation, saved backend execution and both recipe-test runners")
			}
			if strings.Contains(string(raw), "^TestExactJob|") {
				require.Contains(t, string(raw), "./pkg/jobdbschema ./cmd/c2j/internal/swfruntime", "exact-job admission and runtime wiring must gate verification")
				require.Contains(t, string(raw), "./pkg/jobref ./pkg/jobsemantics ./pkg/recipe ./pkg/jobcontext", "exact-job gate must collect typed raw-CEL regressions alongside submission/replay checks")
			}
			if fixture.failGate == "TestLeaseBoundRestartHelperSubmission" {
				require.Equal(t, helperGate, string(raw), "failed helper regression must prevent every later command")
			} else {
				require.True(t, strings.HasPrefix(string(raw), helperGate+inspectionGate), "inspection compatibility must run before later checks")
				if fixture.failGate == "TestTaskInspectionUsesBackendReadPermissions" {
					require.Equal(t, helperGate+inspectionGate, string(raw), "failed inspection regression must prevent every later command")
				} else {
					require.True(t, strings.HasPrefix(string(raw), helperGate+inspectionGate+healthGate), "health race checks must follow helper and inspection regressions")
					if fixture.failGate == "^TestHealth" {
						require.Equal(t, helperGate+inspectionGate+healthGate, string(raw), "failed health regression must prevent every later command")
					}
				}
			}
			if fixture.failGate == "TestLeaseParentage" {
				require.Contains(t, string(raw), "go build -mod=readonly -o ")
				require.NotContains(t, string(raw), "./internal/pathutil")
				require.NotContains(t, string(raw), "./internal/retirementcheck")
				require.NotContains(t, string(raw), "-tags=integration -p 2")
			} else if fixture.failGate == "^TestParallel(LaunchErrorClassification" {
				lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
				require.Contains(t, lines[len(lines)-1], "go test -mod=readonly -race -count=1")
				require.NotContains(t, string(raw), "-tags=integration -p 2")
			} else if fixture.failGate == "TestResponsePersistenceLegacyIsolation" {
				lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
				require.Contains(t, lines[len(lines)-1], "-run ^(TestResponsePersistenceLegacyIsolation|TestResponsePersistenceScopeOnlyAfterLegacyWait|TestResponsePersistenceRootBeforeControlledChild|TestResponsePersistenceChildBeforeControlledGrandchild|TestResponsePersistenceLateChildLegacyIsolation|TestResponseSubmissionLegacyCannotBypassGate)$")
				require.NotContains(t, string(raw), "./pkg/recipetest ./cmd/c2j/internal/testjob -run ^(TestResponsePersistence|TestResponseSubmission)")
				require.NotContains(t, string(raw), "-tags=integration -p 2")
			} else if fixture.failGate != "" {
				require.NotContains(t, string(raw), "-tags=integration -p 2")
				require.NotContains(t, string(raw), "./internal/retirementcheck")
				if fixture.failGate != "./internal/localruntime" && fixture.failGate != "TestLeaseParentage" {
					require.NotContains(t, string(raw), "go build")
				} else {
					require.NotContains(t, string(raw), "go build -buildvcs=false", "failed late gate must prevent the later CLI build")
				}
				require.NotContains(t, string(raw), "c2j test")
			} else {
				require.Contains(t, string(raw), "Test(Compact|ExecutionFailurePresentation")
				require.Contains(t, string(raw), "./pkg/ops/executiondiag ./pkg/ops/process ./pkg/recipe")
				require.Contains(t, string(raw), "go test -count=1 -v -tags=integration -timeout=10m ./cmd/c2j/internal/submitjob ./pkg/input/test-fixtures -run ^Test(Run_EmbedExtensionFailureCompletesWithOriginalError|RecipeFixtures)")
				require.Contains(t, string(raw), "-run ^TestSubmission")
				require.Contains(t, string(raw), "go test -count=1 -v -timeout=10m ./internal/retirementcheck")
				require.Less(t, strings.Index(string(raw), "-run ^TestSubmission"), strings.Index(string(raw), "./internal/retirementcheck"))
				require.Contains(t, string(raw), "go test -count=1 -v -timeout=10m ./internal/pathutil ./internal/portability ./pkg/shellcmd ./pkg/toolenv")
				require.Contains(t, string(raw), "go test -count=1 -v -timeout=10m ./pkg/worker/compiler -run ^TestRealRepositoryNativePackages$")
				require.Contains(t, string(raw), "./pkg/git/squashrebasemerge ./pkg/worker/compiler -run ^TestStandaloneSquash")
				require.NotContains(t, string(raw), "-tags=integration -p 2", "the matrix owns the full suite")
				require.Contains(t, string(raw), "TestWorkspaceDiff|ExampleWorkspaceDiff")
				require.Contains(t, string(raw), "go build -buildvcs=false -o ")
				require.Contains(t, string(raw), "c2j submit --help\n")
				require.Contains(t, string(raw), "./pkg/recipetest ./cmd/c2j/internal/testjob -run ^Test(FixtureSource|NativeRuntimeFixtureSourceModes)")
				require.Contains(t, string(raw), "c2j test validate --file testdata/repros/fixture-source-modes/modes.test.yaml\n")
				require.Contains(t, string(raw), "c2j test run --file testdata/repros/fixture-source-modes/modes.test.yaml --out-dir ")
				require.Equal(t, 6, strings.Count(string(raw), "c2j test validate --file "))
				require.Equal(t, 6, strings.Count(string(raw), "c2j test run --file "))
				// Reconciliation must retain the upstream preservation gates alongside
				// the candidate's response controls.
				require.Contains(t, string(raw), "-run ^(TestReplayWrongWorker|TestExecutionDiagnostic|TestInfrastructure|TestCheckpointInfrastructure|TestInvocationInfrastructure)")
				require.Contains(t, string(raw), "-run ^TestGrouping(SuccessorWaitsAndNoWriteLease|BackendRejectionsNeverFallBack|TransportFailureDoesNotResubmit)$")
				require.Contains(t, string(raw), "TestC05RetainedServerCapabilities")
				require.Less(t, strings.Index(string(raw), "-run ^(TestReplayWrongWorker"), strings.Index(string(raw), "-run ^(TestResponsePersistence"))
				require.Contains(t, string(raw), "./pkg/recipetest ./cmd/c2j/internal/testjob -run ^(TestResponsePersistence|TestResponseSubmission)")
				require.Contains(t, string(raw), "./pkg/recipetest -run ^(TestResponsePersistenceLegacyIsolation|TestResponsePersistenceScopeOnlyAfterLegacyWait|TestResponsePersistenceRootBeforeControlledChild|TestResponsePersistenceChildBeforeControlledGrandchild|TestResponsePersistenceLateChildLegacyIsolation|TestResponseSubmissionLegacyCannotBypassGate)$")
				require.Contains(t, string(raw), "go test -mod=readonly -race -count=1 -timeout=10m ./pkg/recipetest -run ^(TestResponsePersistence|TestResponseSubmission)")
				require.Contains(t, string(raw), "c2j-input-history test validate --file testdata/repros/native-response-persistence/response-persistence.test.yaml")
				require.Contains(t, string(raw), "c2j-input-history test run --file testdata/repros/native-response-persistence/response-persistence.test.yaml")
				require.Contains(t, string(raw), "c2j-input-history test run --file testdata/repros/native-response-persistence/unexpected-error.test.yaml")

				for _, suite := range []string{"admission-ordering", "advancement", "cancellation", "worker-recovery", "standalone-squash-history"} {
					fixture := "pkg/recipetest/testdata/native-scenarios/" + suite + ".test.json"
					require.Contains(t, string(raw), "c2j test validate --file "+fixture+"\n")
					timeout := "90s"
					if suite == "standalone-squash-history" {
						timeout = "3m"
					}
					require.Contains(t, string(raw), "c2j test run --file "+fixture+" --parallelism 1 --case-timeout "+timeout+" --out-dir ")
				}
			}
		})
	}
}

func inputHistoryGateEvidence(mode string) []byte {
	var evidence strings.Builder
	for pkg, names := range map[string][]string{
		"pkg/jobinputs":           {"TestInputHistoryProtocol", "TestInputHistoryVerifiedBytes", "TestInputHistoryBlockedCancellation"},
		"pkg/input":               {"TestHistorySQLiteRetainedWaitSnapshotsAndProducerBytes"},
		"pkg/input/historybridge": {"TestInputHistoryAdapterSnapshotsAndAuthority", "TestInputHistoryPrivateRestoreFailures", "TestInputHistoryConcurrentReaderIsolation"},
		"pkg/executionruntime":    {"TestInputHistoryLeaseLifetime", "TestInputHistoryRenewalPreservesAuthority", "TestInputHistoryActiveTaskCancellation", "TestInputHistoryCachedOperationsLifetime"},
		"pkg/childbroker":         {"TestInputHistoryHelperAuthenticationAndClaims", "TestInputHistoryHelperFinalAuthority", "TestInputHistoryHelperTransport", "TestInputHistoryHelperExpiredLifetimeBeforeDispatch", "TestInputHistoryHelperExpiredLifetimeBeforeDispatch/request-canceled/list", "TestInputHistoryHelperExpiredLifetimeBeforeDispatch/request-canceled/show", "TestInputHistoryHelperExpiredLifetimeBeforeDispatch/request-canceled/artifact"},
		"cmd/c2j/internal/cmd":    {"TestInputHistoryAtomicFiles", "TestInputHistoryCLIValidation"},
		"cmd/c2j/internal/runjob": {"TestInputHistoryRunnerComposition"},
		"pkg/recipetest":          {"TestInputHistoryRecipeTestComposition"},
		"cmd/c2j":                 {"TestInputHistoryCLIProcessRetainedRecords", "TestInputHistoryCLIProcessTransport", "TestInputHistoryCLIProcessAuthorityBeforeCompletion", "TestInputHistoryCLIProcessRemoteOrigin", "TestInputHistoryCLIProcessRetainedRecords/published-http", "TestInputHistoryCLIProcessRemoteOrigin/denied", "TestInputHistoryCLIProcessRemoteOrigin/wrapped-denied", "TestInputHistoryCLIProcessRemoteOrigin/producer-denied", "TestInputHistoryCLIProcessRemoteOrigin/producer-open-denied", "TestInputHistoryCLIProcessRemoteOrigin/short", "TestInputHistoryCLIProcessRemoteOrigin/legacy-server-denial"},
	} {
		for _, name := range names {
			if (mode == "missing" && name == "TestInputHistoryCLIProcessRemoteOrigin") || (mode == "missing-published-server" && name == "TestInputHistoryCLIProcessRetainedRecords/published-http") || (mode == "missing-history-lifetime" && strings.HasPrefix(name, "TestInputHistoryHelperExpiredLifetimeBeforeDispatch")) {
				continue
			}
			fmt.Fprintf(&evidence, "{\"Action\":\"run\",\"Package\":\"github.com/colony-2/c2j/%s\",\"Test\":%q}\n", pkg, name)
			if mode != "unfinished" {
				action := "pass"
				if name == "TestInputHistoryCLIProcessRemoteOrigin" {
					if mode == "skipped" {
						action = "skip"
					}
					if mode == "failed" {
						action = "fail"
					}
				}
				fmt.Fprintf(&evidence, "{\"Action\":%q,\"Package\":\"github.com/colony-2/c2j/%s\",\"Test\":%q}\n", action, pkg, name)
			}
		}
	}
	if mode == "skipped-child" || mode == "failed-child" {
		action := "skip"
		if mode == "failed-child" {
			action = "fail"
		}
		fmt.Fprintf(&evidence, "{\"Action\":%q,\"Package\":\"github.com/colony-2/c2j/cmd/c2j\",\"Test\":\"TestInputHistoryCLIProcessRemoteOrigin/read\"}\n", action)
	}
	if mode == "malformed" {
		evidence.WriteString("not JSON\n")
	}
	return []byte(evidence.String())
}

func TestVerifyHookInputHistoryEvidenceGuard(t *testing.T) {
	node := verifyHookTarget(t, "target_runtime")
	shell := node.Inputs["run"].(string)
	marker := "node - \"$scratch/input-history.json\" <<'JS'\n"
	start := strings.Index(shell, marker)
	require.NotEqual(t, -1, start)
	code := shell[start+len(marker):]
	end := strings.Index(code, "\nJS\n")
	require.NotEqual(t, -1, end)
	code = code[:end]
	for _, mode := range []string{"passed", "missing", "missing-published-server", "missing-history-lifetime", "skipped", "failed", "unfinished", "skipped-child", "failed-child", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.json")
			require.NoError(t, os.WriteFile(path, inputHistoryGateEvidence(mode), 0600))
			cmd := exec.Command("node", "-", path)
			cmd.Stdin = strings.NewReader(code)
			out, err := cmd.CombinedOutput()
			if mode == "passed" {
				require.NoError(t, err, string(out))
			} else {
				require.Error(t, err, string(out))
			}
		})
	}
}

func TestVerifyHookWorkspaceDiffEvidenceGuard(t *testing.T) {
	node := verifyHookTarget(t, "target_runtime")
	shell := node.Inputs["run"].(string)
	start := strings.Index(shell, "node - \"$scratch/saved-diff.json\" <<'JS'\n")
	require.NotEqual(t, -1, start)
	code := shell[start+len("node - \"$scratch/saved-diff.json\" <<'JS'\n"):]
	end := strings.Index(code, "\nJS\n")
	require.NotEqual(t, -1, end)
	code = code[:end]
	modes := []string{"passed", "missing", "skipped", "failed", "malformed", "missing-native", "unfinished", "missing-regression", "skipped-regression", "missing-observer", "skipped-observer-selection", "failed-observer-selection", "unfinished-observer-selection", "missing-serial-handoff"}
	var observerSelections []string
	for _, backend := range []string{"SQLite", "HTTP"} {
		for _, variant := range []string{"omitted-parent", "parent-present"} {
			for _, selection := range []string{"producer", "observer-one", "observer-two", "latest"} {
				name := "TestWorkspaceDiffNativePatchlessObservers/" + backend + "/" + variant + "/" + selection
				observerSelections = append(observerSelections, name)
				modes = append(modes, "missing-selection/"+name)
			}
		}
	}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			var evidence strings.Builder
			for _, pkg := range []string{"pkg/jobinspect", "pkg/childbroker", "cmd/c2j/internal/cmd", "cmd/c2j", "pkg/worker/compiler"} {
				if mode == "missing" && pkg == "cmd/c2j" {
					continue
				}
				action := "pass"
				if mode == "skipped" && pkg == "pkg/childbroker" {
					action = "skip"
				}
				if mode == "failed" && pkg == "pkg/jobinspect" {
					action = "fail"
				}
				testName := map[string]string{"pkg/jobinspect": "TestWorkspaceDiffNativeProbe", "pkg/childbroker": "TestWorkspaceDiffHelperProbe", "cmd/c2j/internal/cmd": "TestWorkspaceDiffCLI_Probe", "cmd/c2j": "TestWorkspaceDiffCLIProcessProbe", "pkg/worker/compiler": "TestWorkspaceDiffCompilerProbe"}[pkg]
				if mode == "missing-native" {
					testName = "TestWorkspaceDiffRequest"
				}
				fmt.Fprintf(&evidence, "{\"Action\":\"run\",\"Package\":\"github.com/colony-2/c2j/%s\",\"Test\":%q}\n", pkg, testName)
				if mode != "unfinished" {
					fmt.Fprintf(&evidence, "{\"Action\":%q,\"Package\":\"github.com/colony-2/c2j/%s\",\"Test\":%q}\n", action, pkg, testName)
				}
			}
			if mode != "missing-regression" {
				for pkg, names := range map[string][]string{
					"pkg/jobinspect":      {"TestWorkspaceDiffPatchlessObserverEvidence", "TestWorkspaceDiffNativePatchlessObservers", "TestWorkspaceDiffNativePatchlessObserverRejections", "TestWorkspaceDiffNativePatchlessObserverSources", "TestWorkspaceDiffNativePatchlessObserverAttemptsAndCutoffs", "TestWorkspaceDiffNativeSerialHandoff/default", "TestWorkspaceDiffNativeSerialHandoff/main", "TestWorkspaceDiffNativeSerialHandoffRejections"},
					"pkg/worker/compiler": {"TestWorkspaceDiffCompilerReviewScopeWorkspace", "TestWorkspaceDiffCompilerReviewFailedScope"},
					"pkg/childbroker":     {"TestWorkspaceDiffHelperReviewResponseContract"},
				} {
					for _, name := range names {
						if mode == "missing-observer" && name == "TestWorkspaceDiffPatchlessObserverEvidence" ||
							mode == "missing-serial-handoff" && name == "TestWorkspaceDiffNativeSerialHandoff/main" {
							continue
						}
						action := "pass"
						if mode == "skipped-regression" {
							action = "skip"
						}
						fmt.Fprintf(&evidence, "{\"Action\":\"run\",\"Package\":\"github.com/colony-2/c2j/%s\",\"Test\":%q}\n", pkg, name)
						fmt.Fprintf(&evidence, "{\"Action\":%q,\"Package\":\"github.com/colony-2/c2j/%s\",\"Test\":%q}\n", action, pkg, name)
					}
				}
			}
			for _, name := range observerSelections {
				if mode == "missing-selection/"+name {
					continue
				}
				action := "pass"
				if name == "TestWorkspaceDiffNativePatchlessObservers/HTTP/omitted-parent/latest" {
					switch mode {
					case "skipped-observer-selection":
						action = "skip"
					case "failed-observer-selection":
						action = "fail"
					case "unfinished-observer-selection":
						action = "run"
					}
				}
				fmt.Fprintf(&evidence, "{\"Action\":\"run\",\"Package\":\"github.com/colony-2/c2j/pkg/jobinspect\",\"Test\":%q}\n", name)
				if action != "run" {
					fmt.Fprintf(&evidence, "{\"Action\":%q,\"Package\":\"github.com/colony-2/c2j/pkg/jobinspect\",\"Test\":%q}\n", action, name)
				}
			}
			if mode == "malformed" {
				evidence.WriteString("not JSON\n")
			}
			path := filepath.Join(t.TempDir(), "events.json")
			require.NoError(t, os.WriteFile(path, []byte(evidence.String()), 0600))
			cmd := exec.Command("node", "-", path)
			cmd.Stdin = strings.NewReader(code)
			out, err := cmd.CombinedOutput()
			if mode == "passed" {
				require.NoError(t, err, string(out))
			} else {
				require.Error(t, err, string(out))
				if mode == "missing-observer" {
					require.Contains(t, string(out), "Saved workspace-diff review regression missing: TestWorkspaceDiffPatchlessObserverEvidence")
				} else if mode == "missing-serial-handoff" {
					require.Contains(t, string(out), "Saved workspace-diff review regression missing: TestWorkspaceDiffNativeSerialHandoff/main")
				} else if name, missing := strings.CutPrefix(mode, "missing-selection/"); missing {
					require.Contains(t, string(out), "Patchless observer recovery missing: "+name)
				} else if strings.HasSuffix(mode, "-observer-selection") {
					require.Contains(t, string(out), "Saved workspace-diff acceptance missing, skipped or failed: github.com/colony-2/c2j/pkg/jobinspect")
				}
			}
		})
	}
}

func TestVerifyHookLeaseParentageEvidenceGuard(t *testing.T) {
	node := verifyHookTarget(t, "target_runtime")
	shell := node.Inputs["run"].(string)
	marker := "node - \"$scratch/parentage.json\" <<'JS'\n"
	start := strings.Index(shell, marker)
	require.NotEqual(t, -1, start)
	code := shell[start+len(marker):]
	end := strings.Index(code, "\nJS\n")
	require.NotEqual(t, -1, end)
	code = code[:end]
	required := map[string][]string{
		"cmd/c2j/internal/submitjob": {"TestLeaseParentageMissingBroker", "TestLeaseParentageStandalone", "TestLeaseParentageBrokerBoundaries", "TestSubmissionWaitBrokerLeaseRoutes", "TestRun_BrokerSubmissionAndConfiguredImmediateExecution", "TestSubmitterDependencyOptions"},
		"pkg/childbroker":            {"TestBrokerOnlyCLI", "TestLeaseParentageLostOrdinaryResponse", "TestSubmitterDependencyBrokerValidation", "TestSubmitterDependencyCLI", "TestSubmitterDependencyRouteUsesURLPath"},
		"pkg/executionruntime":       {"TestLeaseParentageSuppliedLease"},
		"pkg/worker/compiler":        {"TestLeaseParentageWorkerCLI", "TestWorkerBrokerSubmitsIncomingAndLiveWorkspace", "TestSubmitterDependencyTaskContext", "TestSubmitterDependencyWorkspace"},
		"cmd/c2j/internal/cmd":       {"TestSubmitHelpPromotesConventions"},
		"pkg/jobcontext":             {"TestSubmitterDependencyMerge"},
		"pkg/worker/ops":             {"TestSubmitterDependencyCollection"},
	}
	for _, mode := range []string{"passed", "missing", "skipped", "failed", "unfinished", "subcase-skipped", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			var evidence strings.Builder
			for pkg, names := range required {
				for _, name := range names {
					action := "pass"
					if name == "TestSubmitterDependencyTaskContext" {
						switch mode {
						case "missing":
							continue
						case "skipped":
							action = "skip"
						case "failed":
							action = "fail"
						case "unfinished":
							action = "run"
						}
					}
					fmt.Fprintf(&evidence, "{\"Action\":%q,\"Package\":%q,\"Test\":%q}\n", action, "github.com/colony-2/c2j/"+pkg, name)
				}
			}
			if mode == "subcase-skipped" {
				evidence.WriteString("{\"Action\":\"skip\",\"Package\":\"github.com/colony-2/c2j/pkg/childbroker\",\"Test\":\"TestSubmitterDependencyCLI/no-downgrade/true/307\"}\n")
			}
			if mode == "malformed" {
				evidence.WriteString("{bad json\n")
			}
			path := filepath.Join(t.TempDir(), "events.json")
			require.NoError(t, os.WriteFile(path, []byte(evidence.String()), 0600))
			cmd := exec.Command("node", "-", path)
			cmd.Stdin = strings.NewReader(code)
			out, err := cmd.CombinedOutput()
			if mode == "passed" {
				require.NoError(t, err, string(out))
			} else {
				require.Error(t, err, string(out))
			}
		})
	}
}

// Read the hook's required test map so the shell recorder can exercise gate
// ordering. This fake is control-flow evidence, not feature acceptance.
func catalogGateEvidence(t *testing.T, run string) []byte {
	t.Helper()
	marker := "const required = {\n  \"pkg/execution\""
	start := strings.Index(run, marker)
	require.GreaterOrEqual(t, start, 0)
	start += len("const required = ")
	end := strings.Index(run[start:], "\n};")
	require.GreaterOrEqual(t, end, 0)
	var required map[string][]string
	require.NoError(t, json.Unmarshal([]byte(run[start:start+end+2]), &required))
	var out bytes.Buffer
	for suffix, names := range required {
		for _, name := range names {
			for _, action := range []string{"run", "pass"} {
				require.NoError(t, json.NewEncoder(&out).Encode(map[string]string{"Package": "github.com/colony-2/c2j/" + suffix, "Test": name, "Action": action}))
			}
		}
	}
	return out.Bytes()
}

func TestVerifyHookExecutionBaseEvidenceGuard(t *testing.T) {
	node := verifyHookTarget(t, "target_runtime")
	shell := node.Inputs["run"].(string)
	marker := "node - \"$scratch/execution-bases.json\" <<'JS'\n"
	start := strings.Index(shell, marker)
	require.GreaterOrEqual(t, start, 0)
	code := shell[start+len(marker):]
	end := strings.Index(code, "\nJS\n")
	require.GreaterOrEqual(t, end, 0)
	code = code[:end]
	events := catalogGateEvidence(t, shell)
	for _, mode := range []string{"passed", "missing-process", "unfinished", "skipped", "failed", "skipped-child", "empty", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			var output bytes.Buffer
			for _, line := range bytes.Split(events, []byte("\n")) {
				if len(line) == 0 {
					continue
				}
				var e map[string]string
				require.NoError(t, json.Unmarshal(line, &e))
				if mode == "missing-process" && e["Package"] == "github.com/colony-2/c2j/cmd/c2j" {
					continue
				}
				if mode == "unfinished" && e["Action"] == "pass" {
					continue
				}
				if mode == "skipped" && e["Action"] == "pass" {
					e["Action"] = "skip"
				}
				if mode == "failed" && e["Action"] == "pass" {
					e["Action"] = "fail"
				}
				require.NoError(t, json.NewEncoder(&output).Encode(e))
			}
			if mode == "skipped-child" {
				output.WriteString(`{"Action":"skip","Package":"github.com/colony-2/c2j/pkg/execution","Test":"TestExecutionBaseCatalogSchema/required-child"}`)
			}
			if mode == "empty" {
				output.Reset()
			}
			if mode == "malformed" {
				output.WriteString("{not JSON}")
			}
			path := filepath.Join(t.TempDir(), "events.json")
			require.NoError(t, os.WriteFile(path, output.Bytes(), 0600))
			command := exec.Command("node", "-", path)
			command.Stdin = strings.NewReader(code)
			out, err := command.CombinedOutput()
			if mode == "passed" {
				require.NoError(t, err, string(out))
			} else {
				require.Error(t, err, string(out))
			}
		})
	}
}

func cloneGateEvidence(mode string) []byte {
	if mode == "empty" {
		return nil
	}
	if mode == "malformed" {
		return []byte("not JSON\n")
	}
	var evidence strings.Builder
	for _, name := range []string{"filesystem-control", "transport-control", "helper", "deleted-filesystem-source", "deleted-transport-source", "cancelled-helper", "managed-repack", "deleted-managed-source", "cancelled-managed"} {
		if mode == "missing/"+name {
			continue
		}
		test := "TestCloneDuringRepack/" + name
		pkg := "github.com/colony-2/c2j/pkg/git/gitshallow"
		fixture := mode
		if name != "cancelled-managed" {
			fixture = "passed"
		}
		if fixture == "wrong-package" {
			pkg = "example.test/other"
		}
		emit := func(action string) {
			fmt.Fprintf(&evidence, "{\"Action\":%q,\"Package\":%q,\"Test\":%q}\n", action, pkg, test)
		}
		if fixture != "unstarted" && fixture != "out-of-order" {
			emit("run")
		}
		if fixture != "unfinished" {
			action := "pass"
			switch fixture {
			case "skipped":
				action = "skip"
			case "failed":
				action = "fail"
			}
			emit(action)
		}
		if fixture == "out-of-order" {
			emit("run")
		}
	}
	return []byte(evidence.String())
}

func TestVerifyHookCloneEvidenceGuard(t *testing.T) {
	node := verifyHookTarget(t, "target_runtime")
	shell := node.Inputs["run"].(string)
	marker := "node - \"$scratch/clone-repack.json\" <<'JS'\n"
	start := strings.Index(shell, marker)
	require.NotEqual(t, -1, start)
	code := shell[start+len(marker):]
	end := strings.Index(code, "\nJS\n")
	require.NotEqual(t, -1, end)
	code = code[:end]
	for _, mode := range []string{
		"passed", "empty", "malformed", "unstarted", "unfinished", "skipped", "failed",
		"wrong-package", "out-of-order",
		"missing/filesystem-control", "missing/transport-control", "missing/helper",
		"missing/deleted-filesystem-source", "missing/deleted-transport-source", "missing/cancelled-helper",
		"missing/managed-repack", "missing/deleted-managed-source", "missing/cancelled-managed",
	} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.json")
			require.NoError(t, os.WriteFile(path, cloneGateEvidence(mode), 0600))
			cmd := exec.Command("node", "-", path)
			cmd.Stdin = strings.NewReader(code)
			out, err := cmd.CombinedOutput()
			if mode == "passed" {
				require.NoError(t, err, string(out))
			} else {
				require.Error(t, err, string(out))
			}
		})
	}
}

func TestVerifyHookResponsePersistenceEvidenceGuard(t *testing.T) {
	node := verifyHookTarget(t, "target_scenarios")
	shell := node.Inputs["run"].(string)
	marker := "node - \"$scratch/response-unexpected/summary.json\" <<'JS'\n"
	start := strings.Index(shell, marker)
	require.NotEqual(t, -1, start)
	code := shell[start+len(marker):]
	end := strings.Index(code, "\nJS\n")
	require.NotEqual(t, -1, end)
	code = code[:end]
	for _, mode := range []string{"passed", "accepted", "unattempted", "missing-error", "complete", "stored", "not-removed", "not-hit", "empty"} {
		t.Run(mode, func(t *testing.T) {
			submission := map[string]any{
				"attempted": true, "api_error": map[string]any{"kind": "storage"}, "complete": false,
				"durable": map[string]any{"status": "absent"}, "fault": map[string]any{"removed": true, "hits": 1},
			}
			status := "failed"
			switch mode {
			case "accepted":
				status = "passed"
			case "unattempted":
				submission["attempted"] = false
			case "missing-error":
				delete(submission, "api_error")
			case "complete":
				submission["complete"] = true
			case "stored":
				submission["durable"] = map[string]any{"status": "present"}
			case "not-removed":
				submission["fault"] = map[string]any{"removed": false, "hits": 1}
			case "not-hit":
				submission["fault"] = map[string]any{"removed": true, "hits": 0}
			}
			results := []any{map[string]any{"status": status, "run": map[string]any{"runtime": map[string]any{"submissions": []any{submission}}}}}
			if mode == "empty" {
				results = nil
			}
			raw, err := json.Marshal(map[string]any{"results": results})
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "summary.json")
			require.NoError(t, os.WriteFile(path, raw, 0600))
			cmd := exec.Command("node", "-", path)
			cmd.Stdin = strings.NewReader(code)
			out, err := cmd.CombinedOutput()
			if mode == "passed" {
				require.NoError(t, err, string(out))
			} else {
				require.Error(t, err, string(out))
			}
		})
	}
}
