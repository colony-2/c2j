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
	"github.com/colony-2/c2j/pkg/execution"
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
	testVerifyHookRounds(t, false)
}

func TestVerifyHookRetainsLegacyBaseAcrossCandidateRounds(t *testing.T) {
	testVerifyHookRounds(t, true)
}

func testVerifyHookRounds(t *testing.T, priorRound bool) {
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
	var earlier string
	if priorRound {
		legacy := strings.Replace(string(body), "\nexecution_needs:\n", "\nexecution:\n", 1)
		require.NotEqual(t, string(body), legacy)
		revision := commitHook(legacy)
		earlier = fmt.Sprintf(`  - id: prior_candidate
    workspace: {cell: verify, ref: '%s'}
    sequence:
      - id: verify
        const: true
        include: cell://%s
        inputs: {api_version: c2.build-hook/v1, request: test, target_directory: '.', candidate: '%s', base: '%s', documents: {}}
`, revision, hook, revision, revision)
	}
	head := commitHook(string(body))
	parent, err := recipe.LoadRecipeFromString([]byte(fmt.Sprintf(`id: include-verify
sequence:
%s  - id: verify
    const: true
    include: cell://%s
    inputs: {api_version: c2.build-hook/v1, request: test, target_directory: '.', candidate: '%s', base: '%s', documents: {}}
outputs:
  status: '${{ sequence.verify.outputs.status }}'
  summary: '${{ sequence.verify.outputs.summary }}'
  artifact_refs: '${{ sequence.verify.outputs.artifact_refs }}'
`, earlier, hook, head, head)))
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

	route := jobdb.Route{JobType: "recipe"}
	type leaseStep struct{ base, currentDemand, nextDemand string }
	steps := []leaseStep{
		{"ubuntu-26.04-arm64", "", "ubuntu*amd64"},
		{"ubuntu-26.04-amd64", "ubuntu*amd64", "macos*arm64"},
		{"macos-26-arm64", "macos*arm64", "ubuntu*arm64"},
		{"ubuntu-26.04-arm64", "ubuntu*arm64", ""},
	}
	wantStatus := "passed"
	if priorRound {
		steps = []leaseStep{{"ubuntu-26.04-arm64", "", ""}}
		wantStatus = "failed"
	}
	for _, step := range steps {
		lease, err := backend.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: key, Routes: []jobdb.Route{route}, WorkerID: step.base, LeaseDuration: time.Minute})
		require.NoError(t, err)
		require.NotNil(t, lease)
		if step.currentDemand != "" {
			demand, err := execution.PayloadDemand(lease.ClientPayload())
			require.NoError(t, err)
			require.NotNil(t, demand)
			require.Equal(t, str(step.currentDemand), demand.Effective.Base)
		}
		runtime := New(noClaimsRuntime{backend, t}, baseAllocation(step.base))
		workers, err := compiler.NewRecipeWorkerWithOptions(deps, registry, compiler.RecipeJobWorkerOptions{
			Allocation: runtime.Allocation, StageExecution: runtime.Stage, WrapTaskWorker: func(worker jobworkflow.TaskWorker) jobworkflow.TaskWorker {
				if worker.Name() == "command_execution:command_execution" {
					worker = verifyProbeCommand{worker, step.base}
				}
				return runtime.WrapTaskWorker(worker)
			},
		})
		require.NoError(t, err)
		outcome, err := runtime.RunWithLease(ctx, lease, jobworkflow.GetJobForRunRequest{JobKey: key, JobWorker: workers.JobWorker, TaskWorkers: slices.Collect(maps.Values(workers.TaskWorkers)), ConsumerVersions: workers.Options.ConsumerVersions}, nil)
		require.NoError(t, err)
		event, err := compiler.ExecutionHandoffFromOutcome(outcome)
		require.NoError(t, err)
		if step.nextDemand != "" {
			require.Equal(t, jobworkflow.JobRunSuspended, outcome.Status, "expected %s to hand off to %s (job error: %v)", step.base, step.nextDemand, outcome.JobError)
			require.NotNil(t, event)
			require.Equal(t, str(step.nextDemand), event.Demand.Effective.Base)
			require.Nil(t, event.Demand.Overrides.Base)
			require.True(t, event.Published)
			require.NotNil(t, outcome.NextRoute)
			route = *outcome.NextRoute
			continue
		}
		require.Equal(t, jobworkflow.JobRunCompleted, outcome.Status, "%v", outcome.JobError)
		require.Nil(t, event)
		var result struct {
			Status  string                   `json:"status"`
			Summary string                   `json:"summary"`
			Refs    map[string]artifacts.Ref `json:"artifact_refs"`
		}
		raw, err := outcome.Output.GetData()
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &result))
		readLog := func(name string) string {
			artifactKey, ok := result.Refs[name].StoredKey()
			require.True(t, ok, "expected stored artifact for %s: %s", name, result.Summary)
			data, err := control.GetArtifactLazy(ctx, key.TenantId, artifactKey).Bytes(ctx)
			require.NoError(t, err)
			return string(data)
		}
		report := readLog("summary.md")
		require.Equal(t, wantStatus, result.Status, "%s\n%s", result.Summary, report)
		require.ElementsMatch(t, []string{"ubuntu-arm64.log", "ubuntu-amd64.log", "macos-arm64.log", "environment.log", "modules.log", "tests.log", "skills.log", "summary.md"}, slices.Collect(maps.Keys(result.Refs)))
		for log, want := range map[string]struct{ allocation, demand string }{
			"environment.log":  {"ubuntu-26.04-arm64", "ubuntu*arm64"},
			"ubuntu-arm64.log": {"ubuntu-26.04-arm64", "ubuntu*arm64"},
			"ubuntu-amd64.log": {"ubuntu-26.04-amd64", "ubuntu*amd64"},
			"macos-arm64.log":  {"macos-26-arm64", "macos*arm64"},
		} {
			if priorRound {
				want.allocation, want.demand = "ubuntu-26.04-arm64", "ubuntu*arm64"
			}
			require.Equal(t, fmt.Sprintf("Fixture allocation: %s\nEffective base: %s\nHEAD: %s\n", want.allocation, want.demand, head), readLog(log))
			require.Contains(t, report, "Evidence: "+log)
		}
		if priorRound {
			require.Contains(t, report, "## test_ubuntu_amd64: failed")
			require.Contains(t, report, "## test_macos_arm64: failed")
			info, err := backend.GetJob(ctx, key)
			require.NoError(t, err)
			require.Zero(t, info.ClientPayloadRevision, "the wrong base was accepted without publishing any handoff demand")
		}
	}
}

type verifyProbeCommand struct {
	jobworkflow.TaskWorker
	base string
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
	if len(req.Artifacts) == 0 {
		logs := map[string]string{"check_environment": "environment.log", "check_modules": "modules.log", "test_integration": "tests.log", "check_skills": "skills.log"}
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
		req.Input["run"] = fmt.Sprintf(`set -eu
exec > "$OUTBOX/"%q
printf 'Fixture allocation: %%s\nEffective base: %%s\nHEAD: ' %q %q
git rev-parse HEAD
exit %d`, log, w.base, *req.Preparation.Execution.Base, status)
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
	}
	return w.TaskWorker.(interface {
		RunTask(context.Context, jobworkflow.TaskContext, jobdb.TaskData) (jobdb.TaskData, error)
	}).RunTask(ctx, tc, in)
}
