package compiler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/cellref"
	"github.com/colony-2/c2j/pkg/contextual"
	"github.com/colony-2/c2j/pkg/git/common"
	"github.com/colony-2/c2j/pkg/git/gitstate"
	"github.com/colony-2/c2j/pkg/hookpolicy"
	coreops "github.com/colony-2/c2j/pkg/ops"
	recipeops "github.com/colony-2/c2j/pkg/ops/recipe"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/swfutil"
	workerops "github.com/colony-2/c2j/pkg/worker/ops"
	workerworkflow "github.com/colony-2/c2j/pkg/worker/workflow"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

type workspaceProbeInput struct {
	Write   string `json:"write,omitempty"`
	Read    string `json:"read,omitempty"`
	Absent  string `json:"absent,omitempty"`
	Cell    string `json:"cell" default:"{{ context.workspace.cell }}"`
	Owner   string `json:"owner" default:"{{ context.workflow.cell }}"`
	Advance string `json:"advance,omitempty"`
	Fail    bool   `json:"fail,omitempty"`
}
type workspaceProbeOutput struct {
	Cell  string `json:"cell"`
	Owner string `json:"owner"`
	Scope string `json:"scope"`
	Text  string `json:"text"`
	Dir   string `json:"dir"`
	Head  string `json:"head"`
}

func workspaceRepo(t *testing.T, dir, cell string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0755))
	for _, args := range [][]string{{"init", "-b", "main"}, {"config", "user.email", "test@example.com"}, {"config", "user.name", "Test"}} {
		require.NoError(t, runGit(dir, "git", args...))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "identity"), []byte(cell), 0644))
	require.NoError(t, runGit(dir, "git", "add", "."))
	require.NoError(t, runGit(dir, "git", "commit", "-m", "initial"))
	hash, err := common.GetCommitHash(celltest.Context(context.Background()), dir, "HEAD")
	require.NoError(t, err)
	return hash
}
func workspaceTestWorker(t *testing.T, extraOps ...coreops.RegisterableOp) *jobworkflow.WorkSet {
	t.Helper()
	op := coreops.NewActivityMappedOpV2[workspaceProbeInput, workspaceProbeOutput](coreops.OpMetadata{Type: "workspace_probe"}, func(deps coreops.OpDependencies, ctx context.Context, in workspaceProbeInput) (workspaceProbeOutput, error) {
		out := workspaceProbeOutput{Cell: in.Cell, Owner: in.Owner, Dir: deps.WorktreePath()}
		g := deps.GitContext()
		if g.Workspace != nil {
			out.Scope = g.Workspace.ScopeID
		}
		if in.Owner != g.CellName {
			return out, fmt.Errorf("owner changed: %s vs %s", in.Owner, g.CellName)
		}
		if g.Workspace != nil && in.Cell != g.Workspace.Cell {
			return out, fmt.Errorf("workspace cell mismatch: %s vs %s", in.Cell, g.Workspace.Cell)
		}
		if in.Absent != "" {
			if _, err := os.Stat(filepath.Join(out.Dir, in.Absent)); !os.IsNotExist(err) {
				return out, fmt.Errorf("unexpected file %s", in.Absent)
			}
		}
		if in.Write != "" {
			if err := os.WriteFile(filepath.Join(out.Dir, in.Write), []byte(in.Cell+" data"), 0644); err != nil {
				return out, err
			}
		}
		if in.Read != "" {
			b, err := os.ReadFile(filepath.Join(out.Dir, in.Read))
			if err != nil {
				return out, err
			}
			out.Text = string(b)
		}
		out.Head, _ = common.GetCommitHash(ctx, out.Dir, "HEAD")
		if in.Advance != "" {
			if err := os.WriteFile(filepath.Join(in.Advance, "moved"), []byte("new tip"), 0644); err != nil {
				return out, err
			}
			if err := runGit(in.Advance, "git", "add", "."); err != nil {
				return out, err
			}
			if err := runGit(in.Advance, "git", "commit", "-m", "advance"); err != nil {
				return out, err
			}
		}
		if in.Fail {
			return out, fmt.Errorf("intentional probe failure")
		}
		return out, nil
	})
	withRegisteredOps(t, append(append([]coreops.RegisterableOp{op}, recipeops.GetOps()...), extraOps...)...)
	registry, err := workerops.NewActivityRegistry()
	require.NoError(t, err)
	t.Cleanup(registry.Close)
	ws, err := NewRecipeWorker(coreops.NewServiceDepsBuilder().Build(), registry)
	require.NoError(t, err)
	return ws
}
func runWorkspaceRecipe(t *testing.T, ws *jobworkflow.WorkSet, yaml string, job contextual.JobContext) (map[string]any, []jobdb.Artifact) {
	t.Helper()
	rec, err := recipe.LoadRecipeFromString([]byte(yaml))
	require.NoError(t, err)
	eng := newToyEngineWithWorkSet(t, "workspace-tests", ws, nil, workspaceFixtureCells(t, job))
	celltest.Create(t, eng, "workspace-tests", job.Workflow.CellName, celltest.Repo(job.GitBase.BaseRepo))
	keyRef, err := starter.StartRecipeJob(celltest.Context(context.Background()), workflowctl.StartJob{TenantId: "workspace-tests", RecipeName: "workspace-test", JobContext: job, GitRef: job.GitBase.BaseRef, Cell: job.Workflow.CellName, CellRepo: celltest.Repo(job.GitBase.BaseRepo)}, eng, *rec)
	key := keyRef.Key()
	require.NoError(t, err)
	// These correctness tests restore and publish workspaces through many Git
	// subprocesses. Use a generous safety deadline to allow for slow CI hosts.
	require.NoError(t, jobworkflow.WaitForJobToComplete(celltest.Context(context.Background()), time.Minute, key, eng))
	result, err := swfutil.JobResult(celltest.Context(context.Background()), eng, key)
	require.NoError(t, err)
	raw, err := result.GetData()
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	arts, err := result.GetArtifacts()
	require.NoError(t, err)
	return out, arts
}
func TestWorkspaceSnapshotsAndNestedScopes(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "A")
	b := filepath.Join(root, "B")
	c := filepath.Join(root, "C")
	hashes := map[string]string{a: workspaceRepo(t, a, "A"), b: workspaceRepo(t, b, "B"), c: workspaceRepo(t, c, "C")}
	ws := workspaceTestWorker(t)
	job := contextual.JobContext{Workflow: contextual.WorkflowContext{CellName: "A"}, GitBase: contextual.GitBaseContext{BaseRepo: a, BaseRef: "main"}, CellResolution: &cellref.Context{SelfCell: "A", SelfRepo: celltest.Repo(a), SelfRef: "main"}}
	out, arts := runWorkspaceRecipe(t, ws, `id: workspace-test
version: "1"
sequence:
 - id: a
   op: workspace_probe
   inputs: {write: a.txt}
 - id: b
   workspace: {cell: B}
   vars: {selected: "{{ context.workspace.cell }}"}
   sequence:
    - id: write
      op: workspace_probe
      inputs: {write: b.txt, absent: a.txt}
    - id: c
      workspace: {cell: C}
      op: workspace_probe
      inputs: {write: c.txt, absent: b.txt}
    - id: read
      op: workspace_probe
      inputs: {read: b.txt, absent: c.txt}
   outputs:
     text: "{{ sequence.read.outputs.text }}"
     scope: "{{ sequence.read.outputs.scope }}"
     initial_scope: "{{ sequence.write.outputs.scope }}"
     selected: "{{ vars.selected }}"
 - id: resume
   op: workspace_probe
   inputs: {read: a.txt, absent: b.txt}
 - id: fresh
   workspace: {cell: "{{ sequence.b.outputs.selected }}"}
   op: workspace_probe
   inputs: {absent: b.txt, write: fresh.txt}
outputs:
 a: "{{ sequence.resume.outputs.text }}"
 a_head: "{{ sequence.resume.outputs.head }}"
 b: "{{ sequence.b.outputs.text }}"
 b_scope: "{{ sequence.b.outputs.scope }}"
 initial_scope: "{{ sequence.b.outputs.initial_scope }}"
 fresh_scope: "{{ sequence.fresh.outputs.scope }}"
 owner: "{{ sequence.fresh.outputs.owner }}"
`, job)
	require.Equal(t, "A data", out["a"])
	require.Equal(t, "B data", out["b"])
	require.Equal(t, "A", out["owner"])
	require.Equal(t, out["initial_scope"], out["b_scope"])
	require.NotEqual(t, out["b_scope"], out["fresh_scope"])
	for repo, hash := range hashes {
		head, err := common.GetCommitHash(celltest.Context(context.Background()), repo, "HEAD")
		require.NoError(t, err)
		require.Equal(t, hash, head)
	}
	pack := findThinPack(arts)
	require.NotNil(t, pack)
	// The last op was B. The implicit job pack must still restore A's a.txt.
	restore := &gitstate.GitTaskContext{GlobalGitTaskContext: &gitstate.GlobalGitTaskContext{BaseRepo: a, BaseRef: "main", PersistHash: out["a_head"].(string), ParentHash: hashes[a]}, WorktreePath: filepath.Join(t.TempDir(), "a")}
	require.NoError(t, gitstate.NewController(nil).Restore(celltest.Context(context.Background()), restore, pack))
	content, err := os.ReadFile(filepath.Join(restore.WorktreePath, "a.txt"))
	require.NoError(t, err)
	require.Equal(t, "A data", string(content))
	_, err = os.Stat(filepath.Join(restore.WorktreePath, "fresh.txt"))
	require.True(t, os.IsNotExist(err))
}
func TestWorkspaceConstFollowsBranchAndPreservesRootVars(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "A")
	b := filepath.Join(root, "B")
	workspaceRepo(t, a, "A")
	initial := workspaceRepo(t, b, "B")
	ws := workspaceTestWorker(t)
	job := contextual.JobContext{Workflow: contextual.WorkflowContext{CellName: "A"}, GitBase: contextual.GitBaseContext{BaseRepo: a, BaseRef: "main"}}
	yaml := fmt.Sprintf(`id: workspace-test
version: "1"
workspace: {cell: B, repo: %q}
vars: {selected: "{{ context.workspace.cell }}"}
sequence:
 - id: first
   const: true
   op: workspace_probe
   inputs: {advance: %q, write: discard.txt}
 - id: next
   op: workspace_probe
   inputs: {absent: discard.txt, read: identity}
outputs:
 first: "{{ sequence.first.outputs.head }}"
 next: "{{ sequence.next.outputs.head }}"
 selected: "{{ vars.selected }}"
`, celltest.Repo(b), b)
	out, arts := runWorkspaceRecipe(t, ws, yaml, job)
	require.Equal(t, initial, out["first"])
	advanced, err := common.GetCommitHash(celltest.Context(context.Background()), b, "HEAD")
	require.NoError(t, err)
	require.NotEqual(t, initial, advanced)
	require.Equal(t, advanced, out["next"])
	require.Equal(t, "B", out["selected"])
	require.Nil(t, findThinPack(arts))
}
func TestWorkspaceStateReentryAndCatch(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "A")
	b := filepath.Join(root, "B")
	workspaceRepo(t, a, "A")
	workspaceRepo(t, b, "B")
	ws := workspaceTestWorker(t)
	job := contextual.JobContext{Workflow: contextual.WorkflowContext{CellName: "A"}, GitBase: contextual.GitBaseContext{BaseRepo: a, BaseRef: "main"}, CellResolution: &cellref.Context{SelfCell: "A", SelfRepo: celltest.Repo(a)}}
	out, _ := runWorkspaceRecipe(t, ws, `id: workspace-test
version: "1"
state:
 initial: work
 states:
  work:
   workspace: {cell: B}
   op: workspace_probe
   vars: {selected: "{{ context.workspace.cell }}"}
   inputs: {absent: b.txt, write: b.txt}
   transitions:
    - to: again
  again:
   op: workspace_probe
   inputs: {absent: b.txt, write: a.txt}
   transitions:
    - to: work
      when: "!has(states.work.runs) || size(states.work.runs) < 1"
    - to: failure
  failure:
   workspace: {cell: B}
   op: workspace_probe
   inputs: {fail: true, write: failed.txt}
   catch:
    - when: true
      to: done
  done:
   op: workspace_probe
   inputs: {read: a.txt, absent: failed.txt}
outputs:
 cell: "{{ states.done.outputs.cell }}"
 text: "{{ states.done.outputs.text }}"
`, job)
	require.Equal(t, "A", out["cell"])
	require.Equal(t, "A data", out["text"])
}

func TestWorkspaceExactRevisionHookLaunchesChildrenWithoutSnapshot(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	workspaceRepo(t, repo, "test")
	const childPath = ".c2/recipes/build.yaml"
	const hookPath = ".c2/recipes/hooks/build/publish.yaml"
	commitHookFile(t, repo, childPath, `id: build
sequence:
 - id: read
   op: workspace_probe
   inputs: {absent: upstream-advanced}
 - id: again
   op: workspace_probe
outputs:
 head: '${{ sequence.read.outputs.head }}'
 later_head: '${{ sequence.again.outputs.head }}'
`)
	base := commitHookFile(t, repo, hookPath, fmt.Sprintf(`id: publish
perms: {jobdb: {jobs: {submit: true}}}
sequence:
 - id: check_source
   op: workspace_probe
   const: true
 - id: launch
   op: recipes.run
   inputs:
     git_ref: '${{ sequence.check_source.outputs.head }}'
     recipes:
      - name: &child '${{ "git+https://%s//%s@" + sequence.check_source.outputs.head }}'
        git: &source {base_ref: refs/heads/main, base_hash: '${{ sequence.check_source.outputs.head }}'}
      - name: *child
        git: *source
outputs:
 source: '${{ sequence.check_source.outputs.head }}'
 jobs: '${{ sequence.launch.outputs.job_ids }}'
`, celltest.Repo(repo), childPath))

	workspaceTestWorker(t)
	control := &workerworkflow.SWFWorkflowControl{}
	registry, err := workerops.NewActivityRegistry()
	require.NoError(t, err)
	workers, err := NewRecipeWorkerWithOptions(coreops.NewServiceDepsBuilder().WithWorkflowControl(control).Build(), registry, RecipeJobWorkerOptions{RootSourceResolver: NewRecipeSourceResolver(RecipeSourceResolverOptions{})})
	require.NoError(t, err)
	for index, worker := range workers.TaskWorkers {
		if worker.Name() == hookResolveTaskType {
			workers.TaskWorkers[index] = advanceAfterHookLoad{worker, t, repo}
		}
	}
	ctx, engine, runtime, _ := hookTestEngine(t, workers)
	control.Engine = engine
	const tenant = "hooks"
	policy := fmt.Sprintf(`{"version":1,"hooks":{%q:{
  "perms":{"jobdb":{"jobs":{"submit":true}}},
  "source_trust":{"jobdb.jobs.submit":{"mode":"candidate"}}}}}
`, hookPath)
	_, err = runtime.SetTenantConfigurationValue(ctx, jobdb.SetTenantConfigurationValueRequest{TenantID: tenant, Name: hookpolicy.TenantKey, Value: []byte(policy)})
	require.NoError(t, err)
	receiver := startHookTest(t, ctx, engine, repo, fmt.Sprintf(`id: receiver
workspace: {cell: test, ref: %q}
sequence:
 - id: publish
   include: cell://%s
outputs:
 source: '${{ sequence.publish.outputs.source }}'
 jobs: '${{ sequence.publish.outputs.jobs }}'
`, base, hookPath))
	result, err := swfutil.JobResult(ctx, engine, receiver)
	require.NoError(t, err)
	var out struct {
		Source string
		Jobs   []string
	}
	require.NoError(t, json.Unmarshal(result.GetDataOrPanic(), &out))
	require.Equal(t, base, out.Source)
	tip, err := common.GetCommitHash(ctx, repo, "refs/heads/main")
	require.NoError(t, err)
	require.NotEqual(t, base, tip)
	history, err := engine.GetJobRun(ctx, jobdb.GetJobRunRequest{JobKey: receiver, IncludeInputs: true})
	require.NoError(t, err)
	var launches int
	for _, task := range executionTaskRuns(history) {
		if task.TaskType != "recipes.run:start" {
			continue
		}
		launches++
		require.Len(t, task.Attempts, 1)
		var input workerops.ActivityInvocationRequest
		require.NotNil(t, task.Attempts[0].Input)
		require.NoError(t, json.Unmarshal(task.Attempts[0].Input.Data, &input))
		require.Equal(t, base, input.GitTaskContext.PersistHash)
		require.Equal(t, base, input.GitTaskContext.ResolvedBaseHash)
		require.Equal(t, base, input.GitTaskContext.ParentHash)
		require.Nil(t, input.RestoreArtifact)
	}
	require.Equal(t, 1, launches)
	require.Len(t, out.Jobs, 2)
	require.NotEqual(t, out.Jobs[0], out.Jobs[1])
	for _, id := range out.Jobs {
		child := jobdb.JobKey{TenantId: tenant, JobId: id}
		require.NoError(t, jobworkflow.WaitForJobToComplete(ctx, time.Minute, child, engine))
		result, err := swfutil.JobResult(ctx, engine, child)
		require.NoError(t, err)
		var build struct {
			Head      string `json:"head"`
			LaterHead string `json:"later_head"`
		}
		require.NoError(t, json.Unmarshal(result.GetDataOrPanic(), &build))
		require.Equal(t, base, build.Head)
		require.Equal(t, base, build.LaterHead)
	}
}

func TestWorkspaceExplicitChildrenRestoreSnapshotWithoutAdoptingChildChanges(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty=%t", empty), func(t *testing.T) {
			root := t.TempDir()
			a := filepath.Join(root, "A")
			b := filepath.Join(root, "B")
			workspaceRepo(t, a, "A")
			if !empty {
				workspaceRepo(t, b, "B")
			}
			workspaceTestWorker(t)
			child := `id: child
version: "1"
sequence:
 - id: read
   op: workspace_probe
   inputs: {read: b.txt, write: child.txt}
outputs:
 text: "{{ sequence.read.outputs.text }}"
 cell: "{{ sequence.read.outputs.cell }}"
`
			require.NoError(t, os.MkdirAll(filepath.Join(a, ".c2", "recipes"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(a, ".c2", "recipes", "child.yaml"), []byte(child), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(a, ".c2", "recipes", "inspect.yaml"), []byte("id: inspect\nop: workspace_probe\n"), 0644))
			require.NoError(t, runGit(a, "git", "add", "."))
			require.NoError(t, runGit(a, "git", "commit", "-m", "child recipe"))
			eng := newToyEngine(t, "workspace-tests", nil, map[string]string{"A": a, "B": b})
			ctl := &workerworkflow.SWFWorkflowControl{Engine: eng}
			deps := coreops.NewServiceDepsBuilder().WithWorkflowControl(ctl).Build()
			registry, err := workerops.NewActivityRegistry()
			require.NoError(t, err)
			ws, err := NewRecipeWorkerWithOptions(deps, registry, RecipeJobWorkerOptions{RootSourceResolver: NewRecipeSourceResolver(RecipeSourceResolverOptions{})})
			require.NoError(t, err)
			require.NoError(t, eng.RegisterWorkers(ws))
			initial := ""
			if empty {
				initial = ", initial: empty"
			}
			parent, err := recipe.LoadRecipeFromString([]byte(fmt.Sprintf(`id: parent
version: "1"
workspace: {cell: B, repo: %q%s}
sequence:
 - id: inspect_child
   op: recipe.run_and_get_result
   inputs: {name: inspect}
 - id: write
   op: workspace_probe
   inputs: {write: b.txt}
 - id: child
   op: recipe.run_and_get_result
   inputs: {name: child}
 - id: children
   child_group:
    mode: run_and_get_result
    children:
     - key: nested
       recipe: child
 - id: after
   op: workspace_probe
   inputs: {read: b.txt, absent: child.txt}
outputs:
 text: "{{ sequence.after.outputs.text }}"
 child: "{{ sequence.child.outputs.outputs.text }}"
 child_cell: "{{ sequence.child.outputs.outputs.cell }}"
 ok: "${{ sequence.children.outputs.ok }}"
 initial_head: "{{ sequence.inspect_child.outputs.outputs.head }}"
`, celltest.Repo(b), initial)))
			require.NoError(t, err)
			job := contextual.JobContext{Workflow: contextual.WorkflowContext{CellName: "A"}, GitBase: contextual.GitBaseContext{BaseRepo: a, BaseRef: "main"}, CellResolution: &cellref.Context{SelfCell: "A", SelfRepo: celltest.Repo(a)}}
			celltest.Create(t, eng, "workspace-tests", job.Workflow.CellName, celltest.Repo(job.GitBase.BaseRepo))
			keyRef, err := starter.StartRecipeJob(celltest.Context(context.Background()), workflowctl.StartJob{TenantId: "workspace-tests", RecipeName: "parent", JobContext: job, GitRef: "main", Cell: job.Workflow.CellName, CellRepo: celltest.Repo(job.GitBase.BaseRepo)}, eng, *parent)
			key := keyRef.Key()
			require.NoError(t, err)
			require.NoError(t, jobworkflow.WaitForJobToComplete(celltest.Context(context.Background()), 15*time.Second, key, eng))
			result, err := swfutil.JobResult(celltest.Context(context.Background()), eng, key)
			require.NoError(t, err)
			raw, err := result.GetData()
			require.NoError(t, err)
			var out map[string]any
			require.NoError(t, json.Unmarshal(raw, &out))
			require.Equal(t, "B data", out["text"])
			require.Equal(t, "B data", out["child"])
			require.Equal(t, "B", out["child_cell"])
			require.Equal(t, true, out["ok"])

			if empty {
				require.Empty(t, out["initial_head"])
				_, err := os.Stat(b)
				require.True(t, os.IsNotExist(err))
			}
		})
	}
}

func workspaceFixtureCells(t *testing.T, job contextual.JobContext) map[string]string {
	t.Helper()
	cells := map[string]string{job.Workflow.CellName: job.GitBase.BaseRepo}
	entries, err := os.ReadDir(filepath.Dir(job.GitBase.BaseRepo))
	require.NoError(t, err)
	for _, entry := range entries {
		if entry.IsDir() {
			path := filepath.Join(filepath.Dir(job.GitBase.BaseRepo), entry.Name())
			if _, err := os.Stat(filepath.Join(path, ".git")); err == nil && path != job.GitBase.BaseRepo {
				if _, exists := cells[entry.Name()]; !exists {
					cells[entry.Name()] = path
				}
			}
		}
	}
	return cells
}
