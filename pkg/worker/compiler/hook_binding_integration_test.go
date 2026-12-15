package compiler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/contextual"
	"github.com/colony-2/c2j/pkg/hookpolicy"
	"github.com/colony-2/c2j/pkg/jobdbschema"
	coreops "github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/c2j/pkg/permissions"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/swfutil"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/toy"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

type pendingHookRuntime struct{ jobdb.ConsumerRuntime }

func (pendingHookRuntime) skipGitTask(name string) bool { return name == hookResolveTaskType }

func TestRequireLiveHookBinding(t *testing.T) {
	lease := jobdb.JobHandle{JobKey: jobdb.JobKey{TenantId: "tenant"}, CellID: "cell-id", CellRepo: "example.test/owner"}
	expected := hookOwner{Version: workflowctl.OwnerHookBindingVersion, Tenant: "tenant", CellID: "cell-id", Repository: "https://example.test/owner.git"}
	for _, saved := range []*hookOwner{nil, &expected} {
		owner, err := requireLiveHookBinding(saved, lease)
		require.NoError(t, err)
		require.Equal(t, expected, owner)
	}
	other := expected
	other.CellID = "other-cell"
	_, err := requireLiveHookBinding(&other, lease)
	require.ErrorContains(t, err, "differs from recorded lease ownership")

	lease.JobKey.TenantId = ""
	_, err = requireLiveHookBinding(nil, lease)
	require.ErrorContains(t, err, "requires recorded job ownership")
}

func TestHookBindingOlderSubmission(t *testing.T) {
	const body = `id: build
sequence:
  - id: before_design
    include: cell://.c2/hooks/check.yaml
outputs:
  repository: '${{ sequence.before_design.outputs.repository }}'
`
	for _, scenario := range []string{"fresh", "resume-pending-pin", "foreign-policy"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := celltest.Context(context.Background())
			rt := toy.New(toy.WithProjects(jobdbcelltest.UnrestrictedProjects{}))
			dir := filepath.Join(t.TempDir(), "owner")
			workspaceRepo(t, dir, "owner")
			pin := commitHookFile(t, dir, ".c2/hooks/check.yaml", "id: check\nsequence: []\noutputs: {repository: owner}\n")
			repo := celltest.Repo(dir)
			celltest.Create(t, rt, "hooks", "test", repo)
			start := workflowctl.StartJob{TenantId: "hooks", Cell: "test", CellRepo: repo, RecipeName: "build",
				JobContext: contextual.JobContext{
					GitBase:   contextual.GitBaseContext{BaseRepo: repo, BaseRef: pin},
					Workspace: &contextual.WorkspaceContext{Cell: "test", ScopeID: "root", InitialHash: pin},
				},
			}
			if scenario == "resume-pending-pin" {
				start.HookPolicyVersion = workflowctl.ExecutionHookPolicyVersion
			}
			if scenario == "foreign-policy" {
				start.JobContext.GitBase.BaseRepo = "example.test/other"
			}
			// Submit the old wire format directly. The current starter adds the binding marker.
			data := jobdb.NewTaskDataOrPanic(start, jobdb.NewArtifactFromBytes("build"+starter.RecipeArtifactSuffix, []byte(body)))
			require.NotContains(t, string(data.GetDataOrPanic()), "hook_binding_version")
			job := jobdb.SubmitJob{TenantId: "hooks", Cell: "test", CellRepo: repo, JobType: "recipe", Data: data}
			require.NoError(t, jobdbschema.Register(ctx, rt, "hooks"))
			require.NoError(t, jobdbschema.SetSubmitJobSchema(&job))
			handle, err := rt.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: job})
			require.NoError(t, err)
			if scenario == "resume-pending-pin" {
				first, err := runGitLifecycle(t, pendingHookRuntime{rt}, handle.JobKey)
				require.NoError(t, err)
				require.Equal(t, jobworkflow.JobRunSuspended, first.Status, "%v", first.JobError)
			}
			outcome, err := runGitLifecycle(t, rt, handle.JobKey)
			require.NoError(t, err)
			if scenario == "foreign-policy" {
				require.NotNil(t, outcome.JobError)
				require.Contains(t, outcome.JobError.Error(), "policy repository differs")
				return
			}
			require.Equal(t, "owner", gitLifecycleOutput(t, outcome)["repository"])
		})
	}
}

func TestHookBindingManagedRoot(t *testing.T) {
	for _, mode := range []string{"legacy", "execution"} {
		for _, fixture := range []string{"recorded-owner", "missing-owner", "outside-binding"} {
			t.Run(mode+"/"+fixture, func(t *testing.T) {
				t.Setenv("C2J_WRITE_EXECUTION_HOOK_POLICY", map[string]string{"legacy": "", "execution": "true"}[mode])
				root := t.TempDir()
				ownerRepo, foreignRepo := filepath.Join(root, "owner"), filepath.Join(root, "foreign")
				workspaceRepo(t, ownerRepo, "owner")
				workspaceRepo(t, foreignRepo, "foreign")
				const path = ".c2/hooks/check.yaml"
				ownerPin := commitHookFile(t, ownerRepo, path, `id: owner-hook
sequence:
  - id: probe
    op: owner_binding_probe
outputs: {repository: owner}
`)
				foreignPin := commitHookFile(t, foreignRepo, path, "id: foreign-hook\nsequence: []\noutputs: {repository: foreign}\n")
				commitHookFile(t, ownerRepo, path, "id: newer\nsequence: []\noutputs: {repository: newer}\n")
				probe := coreops.NewActivityMappedOpV2[struct{}, struct{}](coreops.OpMetadata{Type: "owner_binding_probe"}, func(_ coreops.OpDependencies, ctx context.Context, _ struct{}) (struct{}, error) {
					_, err := permissions.FromContext(ctx).Resolve(ctx, []string{"token"})
					return struct{}{}, err
				})
				ctx, engine, runtime, provider := hookTestEngine(t, workspaceTestWorker(t, probe))
				owner := celltest.Repo(ownerRepo)
				foreign := celltest.Repo(foreignRepo)
				foreignSource, err := NormalizeGitRepositorySource(foreign)
				require.NoError(t, err)
				celltest.Create(t, runtime, "hooks", "test", owner)
				celltest.Create(t, runtime, "hooks", "foreign", foreign)
				entry := hookpolicy.Entry{
					Perms: permissions.Spec{JobDB: &permissions.JobDB{Secrets: permissions.SecretPermissions{Resolve: []string{"token"}}}},
					Trust: hookpolicy.SourceTrust{Secrets: map[string]hookpolicy.Trust{"token": {Mode: "commit", Commit: ownerPin}}},
				}
				doc, err := json.Marshal(hookpolicy.Document{Version: 1, Repository: owner, Hooks: map[string]hookpolicy.Entry{path: entry}})
				require.NoError(t, err)
				_, err = runtime.SetTenantConfigurationValue(ctx, jobdb.SetTenantConfigurationValueRequest{TenantID: "hooks", Name: hookpolicy.CellKey(owner), Value: doc})
				require.NoError(t, err)
				entry.Trust.Secrets["token"] = hookpolicy.Trust{Mode: "candidate"}
				tenantDoc, err := json.Marshal(hookpolicy.Document{Version: 1, Hooks: map[string]hookpolicy.Entry{path: entry}})
				require.NoError(t, err)
				_, err = runtime.SetTenantConfigurationValue(ctx, jobdb.SetTenantConfigurationValueRequest{TenantID: "hooks", Name: hookpolicy.TenantKey, Value: tenantDoc})
				require.NoError(t, err)
				rec, err := recipe.LoadRecipeFromString([]byte(`id: managed
source_hooks: from_base
sequence:
  - id: before
    const: true
    op: workspace_probe
    inputs: {read: identity}
  - id: hook
    include:
      recipe: cell://.c2/hooks/check.yaml
      if_missing: {outputs: {repository: absent}}
  - id: after
    const: true
    op: workspace_probe
    inputs: {read: identity}
outputs:
  repository: '${{ sequence.hook.outputs.repository }}'
  before: '${{ sequence.before.outputs.head }}'
  after: '${{ sequence.after.outputs.head }}'
`))
				require.NoError(t, err)
				start := workflowctl.StartJob{TenantId: "hooks", Cell: "test", CellRepo: owner, RecipeName: "managed", GitRef: foreignPin,
					JobContext: contextual.JobContext{
						GitBase:   contextual.GitBaseContext{BaseRepo: foreignSource, BaseRef: foreignPin, ResolvedBaseHash: foreignPin},
						Workspace: &contextual.WorkspaceContext{Cell: "foreign", ScopeID: "managed-root", InitialHash: foreignPin},
					},
				}
				if fixture == "recorded-owner" {
					start.HookOwnerBase = &contextual.GitBaseContext{BaseRepo: owner, BaseRef: "main", ResolvedBaseHash: ownerPin}
				}
				if fixture == "outside-binding" {
					start.HookOwnerBase = &contextual.GitBaseContext{BaseRepo: foreign, BaseRef: "main", ResolvedBaseHash: foreignPin}
				}
				ref, err := starter.StartRecipeJob(ctx, start, engine, *rec)
				require.NoError(t, err)
				require.NoError(t, jobworkflow.WaitForJobToComplete(ctx, time.Minute, ref.Key(), engine))
				result, err := swfutil.JobResult(ctx, engine, ref.Key())
				if fixture != "recorded-owner" {
					require.ErrorContains(t, err, "no recorded owner base")
					require.Empty(t, provider.Calls())
					require.Nil(t, result)
					return
				}
				require.NoError(t, err)
				var output map[string]any
				require.NoError(t, json.Unmarshal(result.GetDataOrPanic(), &output))
				require.Equal(t, "owner", output["repository"])
				require.Equal(t, foreignPin, output["before"])
				require.Equal(t, foreignPin, output["after"])
				require.Len(t, provider.Calls(), 1)
				t.Logf("mode=%s owner=%s source=%s foreign-before=%s foreign-after=%s", mode, owner, ownerPin, output["before"], output["after"])
				require.NoError(t, os.RemoveAll(ownerRepo))
				require.NoError(t, os.RemoveAll(foreignRepo))
				replay, err := engine.ReplayJobRun(ctx, jobworkflow.ReplayRunRequest{JobKey: ref.Key(), JobWorker: NewRecipeJobWorker(RecipeJobWorkerOptions{ReadOnlyReplay: true})})
				require.NoError(t, err)
				require.JSONEq(t, string(result.GetDataOrPanic()), string(replay.GetDataOrPanic()))
				require.Len(t, provider.Calls(), 1)
			})
		}
	}
}
