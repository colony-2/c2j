package compiler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/executionruntime"
	"github.com/colony-2/c2j/pkg/jobdbschema"
	coreops "github.com/colony-2/c2j/pkg/ops"
	workerops "github.com/colony-2/c2j/pkg/worker/ops"
	workerworkflow "github.com/colony-2/c2j/pkg/worker/workflow"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

const orderedReplacementRecipe = `id: ordered
version: "1"
sequence:
- id: wait
  op: recipes.run_and_wait
  inputs:
    wait: {on: job, condition: success}
    recipes:
    - {name: child, wait: {condition: complete}}
    - {name: child, wait: {condition: complete}}
    - {name: child, wait: {condition: complete}}
outputs:
  ordered: ${{ sequence.wait.outputs.items }}
  launches: ${{ sequence.wait.outputs.job_ids }}
`

type suspendedReplacementFixture struct {
	Key  jobdb.JobKey
	Repo string
	Wait *jobdb.DependencyWaitInfo
}

func replacementSource(t *testing.T, dir string) string {
	t.Helper()
	workspaceRepo(t, dir, "replacement-test")
	recipes := filepath.Join(dir, ".c2", "recipes")
	require.NoError(t, os.MkdirAll(recipes, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(recipes, "child.yaml"), []byte(`id: child
version: "1"
outputs: {release: original}
`), 0644))
	require.NoError(t, runGit(dir, "git", "add", "."))
	require.NoError(t, runGit(dir, "git", "commit", "-m", "add child recipe"))
	return celltest.Repo(dir)
}

func openReplacementDB(t *testing.T, path string) *sqlite.Runtime {
	t.Helper()
	db, err := sqlite.NewFromConfig(celltest.Context(context.Background()), sqlite.Config{DBPath: path, MaxInlineArtifactBytes: 10 << 20, Projects: jobdbcelltest.UnrestrictedProjects{}})
	require.NoError(t, err)
	return db
}

func replacementWorker(t *testing.T, runtime jobdb.ConsumerRuntime, registry jobdb.JobSchemaRegistry) (*jobworkflow.WorkSet, *executionruntime.Runtime, jobworkflow.Engine) {
	t.Helper()
	guard := executionruntime.New(runtime, execution.Allocation{SchemaVersion: 1})
	engine, err := jobworkflow.NewEngineBuilder().WithRuntime(guard).WithWorkerTenantId("git-tests").BuildEngine()
	require.NoError(t, err)
	engine = jobdbschema.WorkflowEngine{Engine: engine, Registry: registry}
	deps := coreops.NewServiceDepsBuilder().WithWorkflowControl(&workerworkflow.SWFWorkflowControl{Engine: engine}).Build()
	ops, err := workerops.NewActivityRegistry()
	require.NoError(t, err)
	workers, err := NewRecipeWorkerWithOptions(deps, ops, RecipeJobWorkerOptions{StageExecution: guard.Stage, WrapTaskWorker: guard.WrapTaskWorker, RootSourceResolver: NewRecipeSourceResolver(RecipeSourceResolverOptions{})})
	require.NoError(t, err)
	return workers, guard, engine
}

func runReplacementWorker(t *testing.T, ctx context.Context, runtime jobdb.ConsumerRuntime, registry jobdb.JobSchemaRegistry, key jobdb.JobKey) (jobworkflow.JobRunOutcome, error) {
	t.Helper()
	workers, guard, _ := replacementWorker(t, runtime, registry)
	if fault, ok := runtime.(*gitOutcomeInterruption); ok {
		ctx, fault.cancel = context.WithCancel(ctx)
		defer fault.cancel()
	}
	var tasks []jobworkflow.TaskWorker
	for _, task := range workers.TaskWorkers {
		tasks = append(tasks, task)
	}
	run, err := jobworkflow.GetJobForRun(ctx, guard, jobworkflow.GetJobForRunRequest{JobKey: key, JobWorker: workers.JobWorker, TaskWorkers: tasks, WorkerID: "replacement-test", LeaseDuration: time.Minute})
	if err != nil {
		return jobworkflow.JobRunOutcome{}, err
	}
	return run.Run(nil)
}

func TestGeneratePreSupersessionWaitFixture(t *testing.T) {
	dir := os.Getenv("C2J_GENERATE_PRE_SUPERSESSION_WAIT_FIXTURE")
	if dir == "" {
		t.Skip("run this generator with the pre-upgrade worker at 16a70af")
	}
	ctx := celltest.Context(context.Background())
	workspaceTestWorker(t)
	repoDir := t.TempDir()
	repo := replacementSource(t, repoDir)
	path := filepath.Join(t.TempDir(), "jobs.db")
	db := openReplacementDB(t, path)
	require.NoError(t, jobdbschema.Register(ctx, db, "git-tests"))
	key := submitGitLifecycle(t, db, repo, orderedReplacementRecipe)
	name, bundle := "suspended", "source.bundle"
	if os.Getenv("C2J_PRE_SUPERSESSION_FIXTURE_FRONTIER") == "launched" {
		fault := &gitOutcomeInterruption{ConsumerRuntime: db, match: `recipes.run_and_wait:start"`, includeBase: true}
		_, err := runReplacementWorker(t, ctx, fault, db, key)
		require.Error(t, err)
		require.True(t, fault.fired)
		name, bundle = "launched", "launched-source.bundle"
	} else {
		out, err := runReplacementWorker(t, ctx, db, db, key)
		require.NoError(t, err)
		require.Equal(t, jobworkflow.JobRunSuspended, out.Status, "%v", out.JobError)
	}
	info, err := db.GetJob(ctx, key)
	require.NoError(t, err)
	if name == "suspended" {
		require.NotNil(t, info.BlockingWait)
		require.Len(t, info.BlockingWait.Dependencies, 1)
	} else {
		require.Nil(t, info.BlockingWait)
	}
	require.NoError(t, db.Close(ctx))
	gzipLegacyDatabase(t, path, filepath.Join(dir, name+".db.gz"))
	require.NoError(t, runGit(repoDir, "git", "bundle", "create", filepath.Join(dir, bundle), "--all"))
	raw, err := json.MarshalIndent(suspendedReplacementFixture{Key: key, Repo: repo, Wait: info.BlockingWait}, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, name+".json"), append(raw, '\n'), 0644))
}
