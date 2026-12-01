package executionruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/artifacts"
	"github.com/colony-2/c2j/pkg/contextual"
	"github.com/colony-2/c2j/pkg/jobdbschema"
	coreops "github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/worker/commandop"
	"github.com/colony-2/c2j/pkg/worker/compiler"
	workerops "github.com/colony-2/c2j/pkg/worker/ops"
	workerworkflow "github.com/colony-2/c2j/pkg/worker/workflow"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

func TestVerifyHookHandoffsOnSuppliedLeases(t *testing.T) {
	data, err := os.ReadFile("../../testdata/recipes/verify-hook/verify.test.json")
	require.NoError(t, err)
	var cases []verifyCase
	require.NoError(t, json.Unmarshal(data, &cases))
	for _, fixture := range cases {
		t.Run(fixture.Name, func(t *testing.T) { testVerifyHookRounds(t, fixture) })
	}
}

type verifyCase struct {
	Name    string `json:"name"`
	Failure string `json:"failure"`
	Log     string `json:"log"`
	Branch  string `json:"branch"`
	Reason  string `json:"reason"`
}

func testVerifyHookRounds(t *testing.T, fixture verifyCase) {
	t.Helper()
	const hook = ".c2/recipes/hooks/build/verify.yaml"
	body, err := os.ReadFile(filepath.Join("../..", hook))
	require.NoError(t, err)
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	git("init", "-b", "main")
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(repo, hook)), 0755))
	commitHook := func(content string) string {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(repo, hook), []byte(content), 0644))
		git("add", hook)
		git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "verify hook")
		return git("rev-parse", "HEAD")
	}
	for _, filename := range []string{"verify-summary.cjs"} {
		path := filepath.Join(filepath.Dir(hook), filename)
		data, err := os.ReadFile(filepath.Join("../..", path))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(repo, path), data, 0644))
		git("add", path)
	}
	head := commitHook(string(body))
	parent, err := recipe.LoadRecipeFromString([]byte(fmt.Sprintf(`id: include-verify
sequence:
  - id: save
    op: command_execution
    inputs:
      working_directory: '${{ context.environment.op.worktree_path }}'
      run: printf saved > verify-saved-marker
  - id: verify
    const: true
    include: cell://%s
    inputs: {api_version: c2.build-hook/v1, request: test, target_directory: '.', candidate: '${{ context.git.hash }}', base: '%s', documents: {}}
outputs:
  candidate: '${{ context.git.hash }}'
  status: '${{ sequence.verify.outputs.status }}'
  summary: '${{ sequence.verify.outputs.summary }}'
  artifact_refs: '${{ sequence.verify.outputs.artifact_refs }}'
`, hook, head)))
	require.NoError(t, err)
	coreops.Register(commandop.GetOp())
	registry, err := workerops.NewActivityRegistry()
	require.NoError(t, err)
	ctx := celltest.Context(context.Background())
	backend, err := sqlite.NewFromConfig(ctx, sqlite.Config{DBPath: filepath.Join(t.TempDir(), "jobs.db"), Projects: jobdbcelltest.UnrestrictedProjects{}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backend.Close(ctx)) })
	celltest.Create(t, backend, "tenant", "verify", celltest.Repo(repo))
	engine, err := jobworkflow.NewEngineBuilder().WithRuntime(backend).BuildEngine()
	require.NoError(t, err)
	job := contextual.JobContext{GitBase: contextual.GitBaseContext{BaseRepo: repo, BaseRef: head}}
	ref, err := starter.StartRecipeJob(ctx, workflowctl.StartJob{TenantId: "tenant", RecipeName: "include-verify", JobContext: job, GitRef: head, Cell: "verify", CellRepo: celltest.Repo(repo)}, jobdbschema.WorkflowEngine{Engine: engine, Registry: backend}, *parent)
	require.NoError(t, err)
	key := ref.Key()
	control := &workerworkflow.SWFWorkflowControl{Engine: engine}
	deps := coreops.NewServiceDepsBuilder().WithWorkflowControl(control).Build()

	var result struct {
		Candidate string                   `json:"candidate"`
		Status    string                   `json:"status"`
		Summary   string                   `json:"summary"`
		Refs      map[string]artifacts.Ref `json:"artifact_refs"`
	}
	const arm64 = "ubuntu-26.04-arm64"
	run := func(job jobdb.JobKey, base string) jobworkflow.JobRunOutcome {
		t.Helper()
		lease, err := backend.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: job, Routes: []jobdb.Route{{JobType: "recipe"}}, WorkerID: base, LeaseDuration: time.Minute})
		require.NoError(t, err)
		require.NotNil(t, lease, job.JobId)
		runtime := New(noClaimsRuntime{backend, t}, baseAllocation(base))
		workers, err := compiler.NewRecipeWorkerWithOptions(deps, registry, compiler.RecipeJobWorkerOptions{
			Allocation: runtime.Allocation, StageExecution: runtime.Stage, WrapTaskWorker: func(worker jobworkflow.TaskWorker) jobworkflow.TaskWorker {
				if worker.Name() == "command_execution:command_execution" {
					worker = verifyProbeCommand{worker, base, fixture}
				} else if worker.Name() == "parallel-launch" && fixture.Branch != "" {
					worker = verifyLaunchFault{worker, fixture}
				}
				return runtime.WrapTaskWorker(worker)
			},
		})
		require.NoError(t, err)
		outcome, err := runtime.RunWithLease(ctx, lease, jobworkflow.GetJobForRunRequest{JobKey: job, JobWorker: workers.JobWorker, TaskWorkers: slices.Collect(maps.Values(workers.TaskWorkers)), ConsumerVersions: workers.Options.ConsumerVersions}, nil)
		require.NoError(t, err)
		return outcome
	}
	children := func(parent jobdb.JobKey, count int) map[string]jobdb.JobKey {
		t.Helper()
		jobs, err := backend.ListJobs(ctx, jobdb.ListJobsRequest{TenantIds: []string{key.TenantId}, ParentJobIDs: []string{parent.JobId}, Stores: []jobdb.JobStore{jobdb.JobStoreActive, jobdb.JobStoreArchived}})
		require.NoError(t, err)
		require.Len(t, jobs.Jobs, count)
		byTitle := make(map[string]jobdb.JobKey, count)
		for _, job := range jobs.Jobs {
			var metadata struct {
				Title string `json:"title"`
			}
			require.NoError(t, json.Unmarshal(job.Metadata, &metadata))
			title := strings.TrimPrefix(metadata.Title, "Parallel branch: ")
			byTitle[title] = job.JobKey
		}
		return byTitle
	}
	complete := func(job jobdb.JobKey, base string) {
		t.Helper()
		outcome := run(job, base)
		require.Equal(t, jobworkflow.JobRunCompleted, outcome.Status, "%v", outcome.JobError)
	}
	wait := func(job jobdb.JobKey) {
		t.Helper()
		outcome := run(job, arm64)
		require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status, "%v", outcome.JobError)
	}
	if fixture.Failure == "launch-error" && fixture.Branch == "ubuntu_amd64_compiler" {
		outcome := run(key, arm64)
		require.Equal(t, jobworkflow.JobRunCompleted, outcome.Status, "%v", outcome.JobError)
		raw, err := outcome.Output.GetData()
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &result))
		require.Equal(t, "failed", result.Status)
		child := children(key, 1)["ubuntu_arm64"]
		complete(child, arm64)
		return
	}
	wait(key)
	outerCount := 7
	if fixture.Branch == "ubuntu_amd64_compiler" {
		outerCount--
	}
	outer := children(key, outerCount)
	targeted := outer["targeted"]
	var inner map[string]jobdb.JobKey
	if fixture.Log == "environment.log" {
		complete(targeted, arm64)
		children(targeted, 0)
	} else if fixture.Failure == "launch-error" && fixture.Branch == "target_scenarios" {
		complete(targeted, arm64)
		complete(children(targeted, 1)["target_runtime"], arm64)
	} else {
		wait(targeted)
		innerCount := 2
		if fixture.Branch == "target_scenarios" {
			innerCount--
		}
		inner = children(targeted, innerCount)
		complete(inner["target_runtime"], arm64)
	}
	complete(outer["ubuntu_arm64"], arm64)
	if child, ok := outer["ubuntu_amd64_compiler"]; ok {
		complete(child, "ubuntu-26.04-amd64")
	}
	complete(outer["ubuntu_amd64_packages"], "ubuntu-26.04-amd64")
	complete(outer["macos_arm64_heavy"], "macos-26-arm64")
	complete(outer["macos_arm64_packages"], "macos-26-arm64")
	// Neither parent can finish while its remaining child is queued for a lease.
	waiting := []jobdb.JobKey{key}
	if len(inner) == 2 {
		waiting = append(waiting, targeted)
	}
	for _, parent := range waiting {
		lease, err := backend.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: parent, Routes: []jobdb.Route{{JobType: "recipe"}}, WorkerID: "probe", LeaseDuration: time.Minute})
		require.NoError(t, err)
		require.Nil(t, lease)
	}
	if inner != nil {
		if child, ok := inner["target_scenarios"]; ok {
			complete(child, arm64)
		}
		complete(targeted, arm64)
	}
	complete(outer["macos_arm64_complement"], "macos-26-arm64")
	outcome := run(key, arm64)
	require.Equal(t, jobworkflow.JobRunCompleted, outcome.Status, "%v", outcome.JobError)
	raw, err := outcome.Output.GetData()
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &result))
	require.NotEmpty(t, result.Candidate)
	require.NotEqual(t, head, result.Candidate, "verify must run on a saved workspace")
	for _, name := range []string{"__git_state_thin_pack__", "diff_from_parent.diff", "diff_from_base.diff"} {
		require.NotContains(t, result.Refs, name)
	}
	readLog := func(name string) string {
		artifactKey, ok := result.Refs[name].StoredKey()
		require.True(t, ok, "expected stored artifact for %s: %s", name, result.Summary)
		data, err := control.GetArtifactLazy(ctx, key.TenantId, artifactKey).Bytes(ctx)
		require.NoError(t, err)
		return string(data)
	}
	if fixture.Failure != "" {
		require.Equal(t, "failed", result.Status, result.Summary)
		if fixture.Failure == "reporter" {
			require.Contains(t, result.Summary, "reporting output unavailable")
			require.ElementsMatch(t, []string{"environment.log", "modules.log", "skills.log", "target_runtime.log", "target_scenarios.log",
				"ubuntu_arm64.log", "ubuntu_amd64_compiler.log", "ubuntu_amd64_packages.log", "macos_arm64_heavy.log", "macos_arm64_complement.log", "macos_arm64_packages.log"}, slices.Collect(maps.Keys(result.Refs)))
			require.Contains(t, readLog("target_scenarios.log"), "Candidate HEAD: "+result.Candidate)
			return
		}
		require.Contains(t, readLog("summary.md"), fixture.Reason)
		require.Contains(t, readLog("macos-arm64.log"), "macos_arm64_packages")
		if fixture.Log == "environment.log" {
			require.NotContains(t, result.Refs, "modules.log")
			require.NotContains(t, result.Refs, "tests.log")
			require.NotContains(t, result.Refs, "skills.log")
		} else if fixture.Branch == "target_scenarios" {
			if fixture.Failure == "reject" {
				require.Contains(t, readLog("tests.log"), "target_runtime")
			} else {
				require.NotContains(t, result.Refs, "tests.log")
			}
			require.Contains(t, readLog("skills.log"), "Candidate HEAD: "+result.Candidate)
		} else {
			require.Contains(t, readLog("tests.log"), "target_scenarios")
			require.Contains(t, readLog("skills.log"), "Candidate HEAD: "+result.Candidate)
		}
		return
	}
	require.Equal(t, "passed", result.Status, "%s\n%s", result.Summary, readLog("summary.md"))
	require.ElementsMatch(t, []string{"ubuntu-arm64.log", "ubuntu-amd64.log", "macos-arm64.log", "environment.log", "modules.log", "tests.log", "skills.log", "summary.md"}, slices.Collect(maps.Keys(result.Refs)))
	for log, allocation := range map[string]string{"environment.log": arm64, "ubuntu-arm64.log": arm64, "ubuntu-amd64.log": "ubuntu-26.04-amd64", "macos-arm64.log": "macos-26-arm64", "tests.log": arm64} {
		log := readLog(log)
		require.Contains(t, log, "Fixture allocation: "+allocation)
		require.Contains(t, log, "Candidate HEAD: "+result.Candidate)
	}
	require.Equal(t, outer, children(key, 7))
	require.Equal(t, inner, children(targeted, 2))
}

type verifyProbeCommand struct {
	jobworkflow.TaskWorker
	base    string
	fixture verifyCase
}

func (w verifyProbeCommand) Run(tc jobworkflow.TaskContext, in jobdb.TaskData) (jobdb.TaskData, error) {
	return w.RunTask(tc.Context(), tc, in)
}

func (w verifyProbeCommand) RunTask(ctx context.Context, tc jobworkflow.TaskContext, in jobdb.TaskData) (jobdb.TaskData, error) {
	var req workerops.ActivityInvocationRequest
	raw, err := in.GetData()
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	node := filepath.Base(req.GitTaskContext.NodePath)
	if node == "summarize" && w.fixture.Failure == "reporter" {
		req.Input["run"] = "exit 1"
	}
	if node != "summarize" && node != "save" {
		logs := map[string]string{"check_environment": "environment.log", "check_modules": "modules.log", "check_skills": "skills.log"}
		env, _ := req.Input["env"].(map[string]any)
		log, _ := env["TEST_LOG"].(string)
		if log == "" {
			log = logs[filepath.Base(req.GitTaskContext.NodePath)]
		}
		if log == "" {
			return nil, fmt.Errorf("unrecognized verify command at %s", req.GitTaskContext.NodePath)
		}
		if req.Preparation.Execution.Base == nil {
			return nil, fmt.Errorf("missing verify execution base for %s", log)
		}
		status := 0
		if expected, ok := env["TEST_PLATFORM"].(string); ok {
			actual := map[string]string{"ubuntu-26.04-arm64": "Linux aarch64", "ubuntu-26.04-amd64": "Linux x86_64", "macos-26-arm64": "Darwin arm64"}[w.base]
			if expected != actual {
				status = 1
			}
		}
		inventory := `{"inventory":["compiler","other"],"packages":["compiler","other"]}`
		switch log {
		case "macos_arm64_heavy.log":
			inventory = `{"inventory":["compiler","other"],"packages":["compiler"],"registered":["TestA","TestB"],"tests":["TestA"]}`
		case "macos_arm64_complement.log":
			inventory = `{"inventory":["compiler","other"],"packages":["compiler"],"registered":["TestA","TestB"],"tests":["TestB"]}`
		case "macos_arm64_packages.log", "ubuntu_amd64_packages.log":
			inventory = `{"inventory":["compiler","other"],"packages":["other"]}`
		case "ubuntu_amd64_compiler.log":
			inventory = `{"inventory":["compiler","other"],"packages":["compiler"]}`
		}
		footer := "Verify evidence complete"
		if log == w.fixture.Log {
			switch w.fixture.Failure {
			case "nonzero":
				status = 1
			case "truncated":
				footer = "Log truncated"
			case "timeout":
				req.Input["timeout"] = "20ms"
				status = 1
			}
		}
		req.Input["run"] = fmt.Sprintf(`set -eu
test "$(cat verify-saved-marker)" = saved
exec > "$OUTBOX/"%q
printf 'Fixture allocation: %%s\nEffective base: %%s\nCandidate HEAD: ' %q %q
git rev-parse HEAD
printf 'Verify inventory: %%s\n%%s\n' %q %q
exit %d`, log, w.base, *req.Preparation.Execution.Base, inventory, footer, status)
		if log == w.fixture.Log {
			switch w.fixture.Failure {
			case "missing":
				req.Input["run"] = "true"
			case "timeout":
				req.Input["run"] = "sleep 2"
			}
		}
	}
	req.Preparation.Scopes = nil
	req.Preparation.Execution.Packages = nil
	artifacts, err := in.GetArtifacts()
	if err != nil {
		return nil, err
	}
	in, err = jobdb.NewTaskData(req, artifacts...)
	if err != nil {
		return nil, err
	}
	return w.TaskWorker.(interface {
		RunTask(context.Context, jobworkflow.TaskContext, jobdb.TaskData) (jobdb.TaskData, error)
	}).RunTask(ctx, tc, in)
}

type verifyLaunchFault struct {
	jobworkflow.TaskWorker
	fixture verifyCase
}

func (w verifyLaunchFault) Run(tc jobworkflow.TaskContext, in jobdb.TaskData) (jobdb.TaskData, error) {
	return w.RunTask(tc.Context(), tc, in)
}

func (w verifyLaunchFault) RunTask(ctx context.Context, tc jobworkflow.TaskContext, in jobdb.TaskData) (jobdb.TaskData, error) {
	var launch map[string]json.RawMessage
	raw, err := in.GetData()
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &launch); err != nil {
		return nil, err
	}
	var branch string
	if err := json.Unmarshal(launch["branch_id"], &branch); err != nil {
		return nil, err
	}
	if branch == w.fixture.Branch {
		if w.fixture.Failure == "launch-error" {
			return nil, jobdb.NewSystemError(jobdb.SystemErrorPayload{Code: "verify_fixture_launch", Message: "fixture terminal launch error", Retryable: false})
		}
		launch["recipe_yaml"] = json.RawMessage(`"invalid: ["`)
		in, err = jobdb.NewTaskData(launch)
		if err != nil {
			return nil, err
		}
	}
	return w.TaskWorker.Run(tc, in)
}
