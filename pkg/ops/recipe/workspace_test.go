package recipe

import (
	"context"
	"strings"
	"testing"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/contextual"
	"github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

func TestChildInheritsScopedSnapshotAndKeepsIndependentLineage(t *testing.T) {
	key := jobdb.ArtifactKey{JobId: "parent", TaskOrdinal: 3, Name: "snapshot", SizeBytes: 123}
	git := ops.GitExecutionContext{BaseRepo: "https://example.com/B.git", BaseRef: "main", ResolvedBaseHash: "base", PersistHash: "synthetic", ParentHash: "base", RestoreArtifact: &key, Workspace: &contextual.WorkspaceContext{Cell: "B", ScopeID: "parent-scope", InitialHash: "base"}}
	start := workflowctl.StartJob{JobID: "child", GitRef: "synthetic", JobContext: contextual.JobContext{Workflow: contextual.WorkflowContext{CellName: "B"}, GitBase: contextual.GitBaseContext{BaseRepo: git.BaseRepo, BaseRef: "main", ResolvedBaseHash: "base"}}, Cell: "test", CellRepo: celltest.Repo(git.BaseRepo)}
	got, err := inheritWorkspace(start, git)
	require.NoError(t, err)
	require.Equal(t, "synthetic", got.JobContext.InitialCommit.PersistHash)
	require.Equal(t, &key, got.JobContext.RestoreArtifact)
	require.Equal(t, "child:child", got.JobContext.Workspace.ScopeID)
	require.Equal(t, "parent-scope", git.Workspace.ScopeID)
	start.JobContext.Workflow.CellName = "A"
	_, err = inheritWorkspace(start, git)
	require.ErrorContains(t, err, "disagrees")
	start.JobContext.Workflow.CellName = "B"
	git.RestoreArtifact = nil
	_, err = inheritWorkspace(start, git)
	require.ErrorContains(t, err, "snapshot artifact")
}

func TestChildLaunchRejectsMissingInheritedSnapshot(t *testing.T) {
	base := strings.Repeat("a", 40)
	unpublished := strings.Repeat("b", 40)
	const repo = "https://example.com/test.git"
	for _, scenario := range []struct{ name, root string }{
		{"unpublished head", base},
		{"unpublished head recorded as parent", unpublished},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			control := &fakeWorkflowControl{}
			deps := ops.NewOpDependenciesBuilder().
				WithWorkflowControl(control).
				WithJobTool(&fakeJobTool{key: jobdb.JobKey{TenantId: "tenant", JobId: "parent"}}).
				WithGitContext(ops.GitExecutionContext{
					BaseRepo:         repo,
					BaseRef:          "refs/heads/main",
					ResolvedBaseHash: base,
					PersistHash:      unpublished,
					ParentHash:       scenario.root,
					Workspace:        &contextual.WorkspaceContext{Cell: "test", ScopeID: "parent", InitialHash: base},
				}).Build()
			result, err := startMultipleJobs(deps, celltest.Context(context.Background()), MultipleRecipes{
				GitRef: unpublished,
				Recipes: []SingleRecipe{{
					Name:     "child",
					CellName: "test",
					Git:      SingleRecipeGit{BaseRepo: repo, BaseRef: "refs/heads/main", BaseHash: base},
				}},
			})
			require.ErrorContains(t, err, "inherited workspace commit requires its snapshot artifact")
			require.Empty(t, result.JobIDs)
			require.Empty(t, control.startRequests)
		})
	}
}
