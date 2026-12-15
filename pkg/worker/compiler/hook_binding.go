package compiler

import (
	"encoding/json"
	"fmt"

	"github.com/colony-2/c2j/pkg/cellref"
	"github.com/colony-2/c2j/pkg/git/gitstate"
	"github.com/colony-2/c2j/pkg/hookpolicy"
	"github.com/colony-2/c2j/pkg/recipe"
	coretask "github.com/colony-2/c2j/pkg/task"
	"github.com/colony-2/c2j/pkg/template"
	workerops "github.com/colony-2/c2j/pkg/worker/ops"
	"github.com/colony-2/c2j/pkg/workflow"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
)

type hookOwner struct {
	Version    int    `json:"version"`
	Tenant     string `json:"tenant"`
	CellID     string `json:"cell_id"`
	Repository string `json:"repository"`
}

func owningHookRepository(job jobdb.JobHandle) (hookOwner, error) {
	if job.JobKey.TenantId == "" || job.CellID == "" || job.CellRepo == "" {
		return hookOwner{}, fmt.Errorf("cell hook requires recorded job ownership")
	}
	repository, err := NormalizeGitRepositorySource(job.CellRepo)
	if err != nil {
		return hookOwner{}, err
	}
	return hookOwner{Version: workflowctl.OwnerHookBindingVersion, Tenant: job.JobKey.TenantId, CellID: job.CellID, Repository: repository}, nil
}

func (owner hookOwner) owns(repository string) bool {
	normalized, err := NormalizeGitRepositorySource(repository)
	return err == nil && normalized == owner.Repository
}

type hookPolicyRequest struct {
	Repository string     `json:"repository"`
	Owner      *hookOwner `json:"owner_binding,omitempty"`
}

func captureHookPolicy(ctx workflow.Context, historicalRepo string) (*hookpolicy.Snapshot, error) {
	req := hookPolicyRequest{Repository: historicalRepo}
	if !ctx.HistoricalHookBinding {
		owner, err := owningHookRepository(ctx.JobContext.Job())
		if err != nil {
			return nil, err
		}
		req.Repository, req.Owner = owner.Repository, &owner
	}
	out, err := workflow.ValueCall(ctx.JobContext, "hook-policy", hookPolicyTaskType, jobdb.RunPolicy{}, req)
	if err != nil {
		return nil, err
	}
	raw, err := out.GetData()
	if err != nil {
		return nil, err
	}
	var policy hookpolicy.Snapshot
	if err := coretask.DecodeInternal(raw, &policy); err != nil {
		return nil, err
	}
	return &policy, nil
}

func ownerHookWorkspace(ctx workflow.Context, owner hookOwner, parent *template.ResolutionContext) *template.ResolutionContext {
	cell := ctx.RecordedHookOwnerCell
	if cell == "" {
		cell = ctx.JobContext.Job().Cell
	}
	for scope := parent; scope != nil; scope = scope.Parent {
		exec := scope.TaskExecutionContext()
		workspace := exec.Workspace
		if owner.owns(exec.GitTask.BaseRepo) && (workspace == nil || workspace.Cell == cell) {
			return scope
		}
	}
	return nil
}

func pinOwnerHookWorkspace(ctx workflow.Context, parent *template.ResolutionContext, owner hookOwner, invocation string) (gitstate.GlobalGitTaskContext, error) {
	base := ctx.HookOwnerBase
	if base == nil || !owner.owns(base.BaseRepo) || base.BaseRef == "" && base.ResolvedBaseHash == "" {
		return gitstate.GlobalGitTaskContext{}, fmt.Errorf("cell hook owner workspace is unavailable: submission has no recorded owner base")
	}
	ref := base.BaseRef
	if base.ResolvedBaseHash != "" {
		if !isFullGitHash(base.ResolvedBaseHash) {
			return gitstate.GlobalGitTaskContext{}, fmt.Errorf("invalid recorded owner base commit")
		}
		ref = base.ResolvedBaseHash
	}
	site := "hook-owner-snapshot:" + invocation
	cell := parent.TaskExecutionContext().Workflow.CellName
	permissions := parent.Permissions
	out, err := workflow.ValueCall(ctx.JobContext, site, WorkspaceResolutionTaskType, jobdb.RunPolicy{}, WorkspaceResolutionInput{
		OwnerSnapshot: true, Cell: cell, Repo: owner.Repository, Ref: ref, ScopeID: site,
		Resolution: cellref.Context{SelfCell: cell, SelfRepo: owner.Repository, SelfRef: ref}, GitProfile: parent.GitProfile, Permissions: &permissions,
	})
	if err != nil {
		return gitstate.GlobalGitTaskContext{}, err
	}
	raw, err := out.GetData()
	if err != nil {
		return gitstate.GlobalGitTaskContext{}, err
	}
	var result WorkspaceResolutionOutput
	if err := coretask.DecodeInternal(raw, &result); err != nil {
		return gitstate.GlobalGitTaskContext{}, err
	}
	hash := result.Workspace.InitialHash
	if result.Workspace.ScopeID != site || !owner.owns(result.Git.BaseRepo) || result.Git.BaseRef != ref || !isFullGitHash(hash) || result.Git.ResolvedBaseHash != hash || (isFullGitHash(ref) && ref != hash) {
		return gitstate.GlobalGitTaskContext{}, fmt.Errorf("invalid recorded cell hook owner snapshot")
	}
	workspace := result.Workspace
	workspace.RefPolicy = ""
	return gitstate.GlobalGitTaskContext{BaseRepo: owner.Repository, BaseRef: hash, ResolvedBaseHash: hash, ParentHash: hash, PersistHash: hash, Workspace: &workspace}, nil
}

type hookProvenance struct {
	Owner      hookOwner                     `json:"owner"`
	Phase      string                        `json:"phase"`
	SourceMode recipe.HookSource             `json:"source_mode"`
	Base       string                        `json:"base,omitempty"`
	Git        gitstate.GlobalGitTaskContext `json:"git"`
	Restore    *jobdb.ArtifactKey            `json:"restore,omitempty"`
}

func hookRequestOwner(req workerops.ActivityInvocationRequest) (*hookOwner, error) {
	raw, ok := req.Input["owner_binding"]
	if !ok {
		return nil, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var owner hookOwner
	if err = json.Unmarshal(encoded, &owner); err != nil {
		return nil, err
	}
	return &owner, nil
}

func hookRequestProvenance(req workerops.ActivityInvocationRequest, owner hookOwner) hookProvenance {
	phase, _ := req.Input["phase"].(string)
	mode, _ := req.Input["source_hooks"].(string)
	base, _ := req.Input["initial_base"].(string)
	return hookProvenance{Owner: owner, Phase: phase, SourceMode: recipe.HookSource(mode), Base: base, Git: req.GitTaskContext, Restore: req.RestoreArtifact}
}

func checkHookSource(result hookResolution, owner hookOwner, req workerops.ActivityInvocationRequest) error {
	path, _ := req.Input["hook"].(string)
	parsed, err := parseGitRecipeSelector(result.Source.ResolvedSelector)
	if err != nil || parsed.RepositoryURL != owner.Repository || parsed.RecipePath != path || parsed.Ref != result.Source.ResolvedCommit ||
		result.Source.SourceKind != string(RecipeSourceKindGit) || result.Source.SubmittedSelector != "cell://"+path || !result.Source.WasAlreadyPinned {
		return fmt.Errorf("recorded cell hook source does not prove the owning repository and path")
	}
	git := req.GitTaskContext
	if git.PersistHash != "" && result.Candidate != git.PersistHash {
		return fmt.Errorf("recorded cell hook candidate differs from its workspace snapshot")
	}
	if git.PersistHash == "" && isFullGitHash(git.BaseRef) && result.Candidate != git.BaseRef {
		return fmt.Errorf("recorded cell hook candidate differs from its pinned ref")
	}
	mode, _ := req.Input["source_hooks"].(recipe.HookSource)
	if text, ok := req.Input["source_hooks"].(string); ok {
		mode = recipe.HookSource(text)
	}
	if req.Input["phase"] == "pin" || result.Provenance != nil || req.Input["owner_binding"] != nil {
		var expected string
		switch mode {
		case "", recipe.HooksFromCurrent:
			expected = result.Candidate
		case recipe.HooksFromBase:
			expected, _ = req.Input["initial_base"].(string)
			if git.Workspace != nil {
				expected = git.Workspace.InitialHash
			}
		case recipe.HooksFromBaseWithRebase:
			expected = git.ParentHash
			if expected == "" {
				expected = git.ResolvedBaseHash
			}
			if expected == "" || git.PersistHash == "" && (git.Workspace == nil || git.Workspace.FollowsRef()) {
				expected = result.Candidate
			}
		}
		if expected != result.Source.ResolvedCommit {
			return fmt.Errorf("recorded cell hook source does not match source_hooks")
		}
	}
	return nil
}

func requireLiveHookBinding(saved *hookOwner, lease jobdb.JobHandle) (hookOwner, error) {
	owner, err := owningHookRepository(lease)
	if err != nil {
		return hookOwner{}, err
	}
	// Older task inputs omit the binding. The lease records ownership for both formats.
	if saved != nil && *saved != owner {
		return hookOwner{}, fmt.Errorf("cell hook binding differs from recorded lease ownership")
	}
	return owner, nil
}
