package compiler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/colony-2/c2j/internal/workerscratch"
	"github.com/colony-2/c2j/pkg/cellref"
	"github.com/colony-2/c2j/pkg/contextual"
	"github.com/colony-2/c2j/pkg/git/common"
	"github.com/colony-2/c2j/pkg/git/gitstate"
	"github.com/colony-2/c2j/pkg/gitprofile"
	"github.com/colony-2/c2j/pkg/hookpolicy"
	"github.com/colony-2/c2j/pkg/metricsruntime"
	extops "github.com/colony-2/c2j/pkg/ops/extensions"
	"github.com/colony-2/c2j/pkg/permissions"
	"github.com/colony-2/c2j/pkg/recipe"
	coretask "github.com/colony-2/c2j/pkg/task"
	"github.com/colony-2/c2j/pkg/template"
	workerops "github.com/colony-2/c2j/pkg/worker/ops"
	"github.com/colony-2/c2j/pkg/workflow"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

const hookPolicyTaskType = "recipe_hook_policy"
const hookResolveTaskType = "recipe_hook:resolve"

// Implicit workspaces can start with a floating ref. Record the initial base
// before recipe operations can advance it, even if the first hook follows a rebase.
func initialHookBase(ctx workflow.Context, parent *template.ResolutionContext) (string, error) {
	g := parent.TaskExecutionContext().GitTask
	if ws := parent.TaskExecutionContext().Workspace; ws != nil && ws.ScopeID != "" {
		return ws.InitialHash, nil
	}
	if g.ParentHash != "" {
		return g.ParentHash, nil
	}
	if g.ResolvedBaseHash != "" {
		return g.ResolvedBaseHash, nil
	}
	if parent.Options.Mode == template.ModeValidate {
		return strings.Repeat("0", 40), nil
	}
	p := parent.Permissions
	out, err := workflow.ValueCall(ctx.JobContext, "hook-initial-base", WorkspaceResolutionTaskType, jobdb.RunPolicy{}, WorkspaceResolutionInput{
		OwnerSnapshot: true, Cell: parent.TaskExecutionContext().Workflow.CellName, Repo: g.BaseRepo, Ref: g.BaseRef, ScopeID: "hook-initial-base",
		Resolution: cellref.Context{SelfCell: parent.TaskExecutionContext().Workflow.CellName, SelfRepo: g.BaseRepo, SelfRef: g.BaseRef},
		GitProfile: parent.GitProfile, Permissions: &p,
	})
	if err != nil {
		return "", err
	}
	raw, err := out.GetData()
	if err != nil {
		return "", err
	}
	var result WorkspaceResolutionOutput
	if err := coretask.DecodeInternal(raw, &result); err != nil {
		return "", err
	}
	if !isFullGitHash(result.Workspace.InitialHash) {
		return "", jobdb.ClassifyExecutionInfrastructure(fmt.Errorf("invalid initial hook base"), jobdb.ExecutionInfrastructureDurableDecode, "c2j.hook_base", nil, nil)
	}
	return result.Workspace.InitialHash, nil
}

type hookPolicyWorker struct{}

func (hookPolicyWorker) Name() string { return hookPolicyTaskType }
func (w hookPolicyWorker) Run(tc jobworkflow.TaskContext, data jobdb.TaskData) (jobdb.TaskData, error) {
	return w.RunTask(tc.Context(), tc, data)
}
func (hookPolicyWorker) RunTask(ctx context.Context, tc jobworkflow.TaskContext, data jobdb.TaskData) (jobdb.TaskData, error) {
	var req hookPolicyRequest
	raw, err := data.GetData()
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(raw, &req); err != nil {
		return nil, jobdb.ClassifyExecutionInfrastructure(err, jobdb.ExecutionInfrastructureDurableDecode, "c2j.internal_task_input", nil, nil)
	}
	metricsruntime.Execution(ctx)
	owner, err := requireLiveHookBinding(req.Owner, tc.Job())
	if err != nil {
		return nil, err
	}
	// Legacy commands retain the original repository spelling for replay.
	if req.Repository != owner.Repository && (req.Owner != nil || !owner.owns(req.Repository)) {
		return nil, fmt.Errorf("cell hook policy repository differs from recorded lease ownership")
	}
	id, err := hookpolicy.Identity(owner.Repository)
	if err != nil {
		return nil, err
	}
	s, err := tc.GetConfiguration(ctx)
	if err != nil {
		return nil, err
	}
	policy, err := hookpolicy.Capture(s, id)
	if err != nil {
		return nil, err
	}
	return jobdb.NewTaskData(policy)
}

func hasCellHooks(r recipe.Recipe) bool {
	return recipeHasInclude(r, func(v *recipe.NodeInclude) bool { return strings.HasPrefix(v.Include.Recipe, "cell://") })
}

func recipeHasInclude(r recipe.Recipe, match func(*recipe.NodeInclude) bool) bool {
	var walk func(recipe.Node) bool
	walk = func(n recipe.Node) bool {
		switch v := n.NodeImpl.(type) {
		case *recipe.NodeParallel:
			for _, branch := range v.Parallel.Branches {
				if walk(branch) {
					return true
				}
			}
		case *recipe.NodeInclude:
			return match(v)
		case *recipe.NodeSequence:
			for _, n := range v.Sequence {
				if walk(n) {
					return true
				}
			}
		case *recipe.NodeState:
			if v.States != nil {
				for _, s := range v.States.States {
					if walk(s.Node) {
						return true
					}
				}
			}
		}
		return false
	}
	switch v := r.RecipeImpl.(type) {
	case *recipe.RecipeParallel:
		for _, branch := range v.Parallel.Branches {
			if walk(branch) {
				return true
			}
		}
	case *recipe.RecipeSequence:
		for _, n := range v.Sequence {
			if walk(n) {
				return true
			}
		}
	case *recipe.RecipeState:
		if v.States != nil {
			for _, s := range v.States.States {
				if walk(s.Node) {
					return true
				}
			}
		}
	}
	return false
}

type hookResolution struct {
	Provenance *hookProvenance `json:"provenance,omitempty"`
	// Recorded by fresh pin tasks so replay retains the behavior of older results.
	PreserveFloatingWorkspace bool                         `json:"preserve_floating_workspace,omitempty"`
	Path                      string                       `json:"path"`
	Candidate                 string                       `json:"candidate"`
	Absent                    bool                         `json:"absent"`
	SkipAbsentWorkspace       bool                         `json:"skip_absent_workspace,omitempty"`
	RecipeYAMLArtifact        string                       `json:"recipe_yaml_artifact,omitempty"`
	RecipeYAML                string                       `json:"recipe_yaml,omitempty"`
	ContentSHA256             string                       `json:"content_sha256,omitempty"`
	Source                    recipe.RecipeSourceSnapshot  `json:"source"`
	Functions                 WithinRecipeResolutionResult `json:"functions,omitempty"`
	Decision                  *hookDecision                `json:"decision,omitempty"`
}

type hookDecision struct {
	Authority permissions.State `json:"authority"`
	Revision  string            `json:"revision"`
	Scope     string            `json:"scope"`
}
type hookResolveWorker struct {
	control    workflowctl.WorkflowControl
	controller *gitstate.Controller
}

func (hookResolveWorker) Name() string { return hookResolveTaskType }
func (w hookResolveWorker) Run(tc jobworkflow.TaskContext, data jobdb.TaskData) (jobdb.TaskData, error) {
	return w.RunTask(tc.Context(), tc, data)
}
func (w hookResolveWorker) RunTask(ctx context.Context, tc jobworkflow.TaskContext, data jobdb.TaskData) (jobdb.TaskData, error) {
	if permissions.FromContext(ctx) == nil {
		return nil, fmt.Errorf("hook resolution requires a guarded task worker")
	}
	var req workerops.ActivityInvocationRequest
	raw, err := data.GetData()
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(raw, &req); err != nil {
		return nil, jobdb.ClassifyExecutionInfrastructure(err, jobdb.ExecutionInfrastructureDurableDecode, "c2j.internal_task_input", nil, nil)
	}
	saved, err := hookRequestOwner(req)
	if err != nil {
		return nil, err
	}
	job := tc.Job()
	owner, err := requireLiveHookBinding(saved, job)
	if err != nil {
		return nil, err
	}
	if !owner.owns(req.GitTaskContext.BaseRepo) {
		return nil, fmt.Errorf("cell hook source repository differs from recorded lease ownership")
	}
	if ws := req.GitTaskContext.Workspace; ws != nil && ws.Cell != job.Cell {
		return nil, fmt.Errorf("cell hook source workspace belongs to a different cell")
	}
	if req.Input["isolated_owner_snapshot"] == true && req.RestoreArtifact != nil {
		return nil, fmt.Errorf("isolated owner snapshot cannot restore a caller workspace")
	}
	phase, _ := req.Input["phase"].(string)
	pinned, _ := req.Input["source_commit"].(string)
	if phase == "pin" && pinned != "" || phase == "load" && !isFullGitHash(pinned) || phase != "pin" && phase != "load" {
		return nil, fmt.Errorf("invalid cell hook pin or load request")
	}
	proof := hookRequestProvenance(req, owner)
	req.GitTaskContext.BaseRepo = owner.Repository
	return w.resolveHook(ctx, tc, req, data, &proof)
}

func (w hookResolveWorker) resolveHook(ctx context.Context, tc jobworkflow.TaskContext, req workerops.ActivityInvocationRequest, data jobdb.TaskData, provenance *hookProvenance) (jobdb.TaskData, error) {
	id, err := hookpolicy.Identity(req.GitTaskContext.BaseRepo)
	if err != nil || id != req.Input["repository"] {
		return nil, fmt.Errorf("cell hook requires the consuming repository workspace")
	}
	hook, ok := req.Input["hook"].(string)
	if !ok {
		return nil, fmt.Errorf("missing hook path")
	}
	if _, err = hookpolicy.Path(hook); err != nil {
		return nil, err
	}
	metricsruntime.Execution(ctx)
	scratch, err := workerscratch.New("attempt")
	if err != nil {
		return nil, err
	}
	ctx = gitstate.WithBaseScope(scratch.Context(ctx), tc.JobKey)
	g := gitstate.GitTaskContext{GlobalGitTaskContext: &req.GitTaskContext, WorktreePath: filepath.Join(scratch.Path, "repo")}
	defer func() {
		cleanupErr := scratch.Close()
		if cleanupErr != nil && tc.Logger != nil {
			tc.Logger.Warn("Could not clean hook scratch", "error", cleanupErr)
		}
		g.ReleaseBase(ctx, cleanupErr == nil)
	}()
	arts, err := data.GetArtifacts()
	if err != nil {
		return nil, err
	}
	var pack jobdb.Artifact
	for _, a := range arts {
		if req.WorkspaceManaged {
			key, e := a.ArtifactKey()
			if e == nil && req.RestoreArtifact != nil && reflect.DeepEqual(key, *req.RestoreArtifact) {
				if pack != nil {
					return nil, fmt.Errorf("multiple restore artifacts")
				}
				pack = a
			}
		} else if a.Name() == gitstate.ThinPackArtifactName {
			pack = a
		}
	}
	if req.WorkspaceManaged && req.RestoreArtifact != nil && pack == nil {
		if w.control == nil {
			return nil, fmt.Errorf("workflow control required for hook workspace snapshot")
		}
		pack = w.control.GetArtifactLazy(ctx, tc.JobKey.TenantId, *req.RestoreArtifact)
	}
	if req.RestoreArtifact != nil && pack == nil {
		return nil, fmt.Errorf("hook workspace restore artifact missing")
	}
	controller := w.controller
	if controller == nil {
		controller = gitstate.NewController(nil)
	}
	if err = controller.Restore(ctx, &g, pack); err != nil {
		return nil, err
	}
	ctx = g.BaseContext(ctx)
	if err := g.PinBase(ctx, g.ResolvedBaseHash); err != nil {
		return nil, err
	}
	head, err := common.GetCommitHash(ctx, g.WorktreePath, "HEAD")
	if err != nil {
		return nil, err
	}
	result := hookResolution{Path: hook, Candidate: head, Provenance: provenance}
	source, _ := req.Input["source_commit"].(string)
	phase, _ := req.Input["phase"].(string)
	if phase == "pin" && req.Input["preserve_floating_workspace"] == true &&
		g.Workspace == nil && g.PersistHash == "" && !isFullGitHash(g.BaseRef) {
		result.PreserveFloatingWorkspace = true
	}
	if source == "" && phase == "pin" {
		mode, _ := req.Input["source_hooks"].(string)
		if err := recipe.HookSource(mode).Validate(); err != nil {
			return nil, err
		}
		switch recipe.HookSource(mode) {
		case "", recipe.HooksFromCurrent:
			source = head
		case recipe.HooksFromBase:
			source, _ = req.Input["initial_base"].(string)
			if g.Workspace != nil {
				source = g.Workspace.InitialHash
			}
		default:
			source = g.ResolvedBaseHash
		}
	}
	if !isFullGitHash(source) {
		return nil, fmt.Errorf("hook source requires a recorded base commit; use from_current for an empty-base workspace")
	}
	sourceRepo := req.GitTaskContext.BaseRepo
	if !strings.Contains(sourceRepo, "://") {
		sourceRepo = "file://" + sourceRepo
	}
	selector := fmt.Sprintf("git+%s//%s@%s", sourceRepo, hook, source)
	resolution := RecipeSourceResolution{SourceKind: RecipeSourceKindGit, SubmittedSelector: "cell://" + hook, ResolvedSelector: selector, ResolvedCommit: source, WasAlreadyPinned: true}
	result.Source = recipeSourceSnapshot(resolution)
	if provenance != nil {
		original := req
		original.GitTaskContext = provenance.Git
		if err := checkHookSource(result, provenance.Owner, original); err != nil {
			return nil, err
		}
	}
	loader := &candidateRecipeResolver{RecipeSourceResolver: NewRecipeSourceResolver(RecipeSourceResolverOptions{}), dir: g.WorktreePath, repository: sourceRepo, commit: source}
	var recipeArtifact jobdb.Artifact
	if phase == "load" {
		if req.GitTaskContext.PersistHash == "" || head != req.GitTaskContext.PersistHash {
			return nil, fmt.Errorf("hook load requires the recorded candidate")
		}
		if source != head {
			if !common.CommitExists(ctx, g.WorktreePath, source) {
				if _, err := common.ExecuteGitCommand(ctx, g.WorktreePath, "fetch", "origin", source); err != nil {
					return nil, err
				}
			}
			if _, err := common.ExecuteGitCommand(ctx, g.WorktreePath, "checkout", "--detach", source); err != nil {
				return nil, err
			}
		}
		var entry hookpolicy.Entry
		contents, err := loader.read(hook)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if errors.Is(err, os.ErrNotExist) && req.Input["execution_hook_policy"] == true {
			result.Decision = &hookDecision{Scope: "missing"}
		} else if req.Input["execution_hook_policy"] == true {
			snapshot, err := tc.GetConfiguration(ctx)
			if err != nil {
				return nil, err
			}
			policy, err := hookpolicy.Capture(snapshot, id)
			if err != nil {
				return nil, err
			}
			selected, scope := policy.Select(hook)
			entry = selected
			result.Decision = &hookDecision{Revision: policy.Revision, Scope: scope}
		}
		if errors.Is(err, os.ErrNotExist) {
			result.Absent = true
			result.SkipAbsentWorkspace, _ = req.Input["skip_absent_workspace"].(bool)
			if result.Decision != nil {
				result.Decision.Scope = "missing"
				result.Decision.Authority, err = hookAuthority(req, hookpolicy.Empty(), head)
				if err != nil {
					return nil, err
				}
			}
		} else if err != nil {
			return nil, err
		} else {
			if result.Decision == nil {
				encoded, err := json.Marshal(req.Input["policy"])
				if err != nil {
					return nil, err
				}
				if err = json.Unmarshal(encoded, &entry); err != nil {
					return nil, err
				}
			}
			authority, err := hookAuthority(req, entry, head)
			if err != nil {
				return nil, err
			}
			if result.Decision != nil {
				result.Decision.Authority = authority
			}
			ctx = gitprofile.WithSecretLimit(ctx, authority.Limit.Secrets.Resolve)
			rec, err := recipe.LoadRecipeFromString(contents)
			if err != nil {
				return nil, err
			}
			// Relative includes follow the pinned hook source, not the candidate.
			expanded, err := ResolveInlineRecipes(ctx, *rec, InlineResolutionOptions{RootSource: &resolution, Resolver: loader})
			if err != nil {
				return nil, err
			}
			if err := bindHookIncludeSources(expanded.Recipe); err != nil {
				return nil, err
			}
			// Use the ordinary CEL import resolver and record floating-ref resolutions
			// alongside this invocation's recipe definition for retries and replay.
			var selectors []string
			for _, imp := range expanded.Recipe.GetMetadata().Extensions.Functions {
				if selectorNeedsResolution(imp.Selector) {
					selectors = append(selectors, imp.Selector)
				}
			}
			result.Functions, err = resolveSelectors(ctx, selectors, extops.ResolveOptions{RepositorySource: sourceRepo, RepositoryRef: source})
			if err != nil {
				return nil, err
			}
			yaml, err := marshalRecipeYAML(expanded.Recipe)
			if err != nil {
				return nil, err
			}
			result.RecipeYAMLArtifact = ResolvedRecipeYAMLArtifactName
			recipeArtifact = jobdb.NewArtifactFromBytes(ResolvedRecipeYAMLArtifactName, yaml)
			result.ContentSHA256 = sha256Hex(contents)
		}
	} else if phase != "pin" {
		return nil, fmt.Errorf("invalid hook resolution phase")
	}
	commit := contextual.GitCommitContext{PersistHash: head, ParentHash: g.ParentHash}
	if commit.ParentHash == "" {
		commit.ParentHash = head
	}
	var outputArts []jobdb.Artifact
	if recipeArtifact != nil {
		outputArts = append(outputArts, recipeArtifact)
	}
	if pack != nil {
		outputArts = append(outputArts, pack)
	}
	scope := ""
	if g.Workspace != nil {
		scope = g.Workspace.ScopeID
	}
	env, err := coretask.NewOutputEnvelope(coretask.OutputKindActivityInvocationOutput, workerops.ActivityInvocationOutputRaw{WorkspaceScopeID: scope, GitResult: commit, Output: result})
	if err != nil {
		return nil, err
	}
	return jobdb.NewTaskData(env, outputArts...)
}

func hookAuthority(req workerops.ActivityInvocationRequest, entry hookpolicy.Entry, candidate string) (permissions.State, error) {
	parent := permissions.State{Version: permissions.Version}
	if req.Permissions != nil {
		parent = *req.Permissions
	}
	encoded, err := json.Marshal(req.Input["perms"])
	if err != nil {
		return permissions.State{}, err
	}
	var call *permissions.Spec
	if err := json.Unmarshal(encoded, &call); err != nil {
		return permissions.State{}, err
	}
	return entry.Authority(candidate, parent, call)
}

type candidateRecipeResolver struct {
	RecipeSourceResolver
	dir, repository, commit string
}

func (r *candidateRecipeResolver) read(p string) ([]byte, error) {
	if _, err := hookpolicy.Path(p); err != nil {
		return nil, err
	}
	// Reject symlinks at every level, including dangling symlinks: only truly
	// absent ordinary files qualify for optional fallback.
	cur := r.dir
	for _, part := range strings.Split(p, "/") {
		cur = filepath.Join(cur, part)
		st, err := os.Lstat(cur)
		if err != nil {
			return nil, err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("hook source may not traverse symlink %s", p)
		}
	}
	return os.ReadFile(cur)
}
func (r *candidateRecipeResolver) LoadYAML(ctx context.Context, project string, res RecipeSourceResolution) ([]byte, error) {
	p, err := parseGitRecipeSelector(res.EffectiveSelector())
	if err == nil && p.RepositoryURL == r.repository && p.Ref == r.commit {
		raw, err := r.read(p.RecipePath)
		if err != nil {
			return nil, err
		}
		return raw, nil
	}
	if loader, ok := r.RecipeSourceResolver.(RecipeSourceYAMLLoader); ok {
		raw, err := loader.LoadYAML(ctx, project, res)
		if err != nil {
			return nil, err
		}
		return raw, nil
	}
	rec, err := r.RecipeSourceResolver.Load(ctx, project, res)
	if err != nil {
		return nil, err
	}
	return marshalRecipeYAML(rec)
}

func (d DefaultRecipeExecutor) executeHook(ctx workflow.Context, parent *template.ResolutionContext, n *recipe.NodeInclude) error {
	wrapper, err := prepareHook(ctx, parent, n)
	if err != nil {
		return err
	}
	return d.self().ExecuteNode(ctx, parent, &wrapper)
}

func prepareHook(ctx workflow.Context, parent *template.ResolutionContext, n *recipe.NodeInclude) (recipe.Node, error) {
	hook, err := hookpolicy.Reference(n.Include.Recipe)
	if err != nil {
		return recipe.Node{}, err
	}
	if _, err := compileExpectedOutputs(n.ExpectOutputs); err != nil {
		return recipe.Node{}, err
	}
	if parent.Options.Mode == template.ModeValidate {
		meta := n.NodeMetadata
		meta.ExpectOutputs = nil
		outputs := hookOutputPlaceholder(n)
		if n.Include.IfMissing != nil {
			outputs = n.Include.IfMissing.Outputs
		}
		return recipe.Node{NodeImpl: &recipe.NodeSequence{NodeMetadata: meta, SequenceData: recipe.SequenceData{Outputs: outputs}}}, nil
	}
	owner, err := owningHookRepository(ctx.JobContext.Job())
	if err != nil {
		return recipe.Node{}, err
	}
	repository, err := hookpolicy.Identity(owner.Repository)
	if err != nil {
		return recipe.Node{}, err
	}
	if ctx.ExecutionHookPolicy {
		if ctx.HistoricalHookBinding || ctx.HookRepository != "" {
			if !owner.owns(ctx.HookRepository) {
				return recipe.Node{}, fmt.Errorf("recorded cell hook policy binding differs from job ownership")
			}
		}
	} else if ctx.HookPolicy == nil || ctx.HookPolicy.Repository != repository {
		return recipe.Node{}, fmt.Errorf("cell hook policy was not captured for the owning repository")
	}
	source := ownerHookWorkspace(ctx, owner, parent)
	if ctx.HistoricalHookBinding {
		for source = parent; source != nil; source = source.Parent {
			if id, err := hookpolicy.Identity(source.TaskExecutionContext().GitTask.BaseRepo); err == nil && id == repository {
				break
			}
		}
		if source == nil || !owner.owns(source.TaskExecutionContext().GitTask.BaseRepo) {
			return recipe.Node{}, fmt.Errorf("historical cell hook has no proven owner workspace; submit a fresh recipe job")
		}
	}
	invocation := parent.NextWorkspaceID("hook:" + template.ScopeID(n.NodeMetadata, "", template.ScopeSequence))
	var isolated gitstate.GlobalGitTaskContext
	if source == nil {
		isolated, err = pinOwnerHookWorkspace(ctx, parent, owner, invocation)
		if err != nil {
			return recipe.Node{}, err
		}
	}
	// Source loading needs a stable candidate but does not accept repository work.
	// Unpinned hook-body tasks select independently after the source has been loaded.
	var original contextual.GitCommitContext
	var observing bool
	if source != nil {
		original = source.GetGitCommitContext()
		observing = source.TaskExecutionContext().Workspace.FollowsRef() && original.PersistHash == ""
	}
	defer func() {
		if observing {
			source.UpdateGitState(original)
		}
	}()
	// Resolve outside the execution retry scope. The durable task result is reused
	// by retries of this invocation; a new visit advances the local invocation ID.
	p := parent.Permissions
	var entry hookpolicy.Entry
	req := workerops.ActivityInvocationRequest{Input: map[string]any{"hook": hook, "perms": n.Perms, "repository": repository}, Permissions: &p, GitProfile: parent.GitProfile}
	if !ctx.HistoricalHookBinding {
		req.Input["owner_binding"] = owner
		if source == nil {
			req.Input["isolated_owner_snapshot"] = true
		}
	}
	if ctx.ExecutionHookPolicy {
		req.Input["execution_hook_policy"] = true
	} else {
		entry, _ = ctx.HookPolicy.Select(hook)
		req.Input["policy"] = entry
		req.Input["policy_revision"] = ctx.HookPolicy.Revision
	}
	req.Input["source_hooks"] = ctx.SourceHooks
	req.Input["initial_base"] = ctx.HookBase
	var result hookResolution
	var recipeArtifact jobdb.Artifact
	// Pinning has its own durable outcome. A crash during source loading must
	// not perform another floating-ref lookup.
	for _, phase := range []string{"pin", "load"} {
		req.Input["phase"] = phase
		req.GitTaskContext = isolated
		if source != nil {
			req.GitTaskContext = *gitstate.NewGlobalGitTaskContext(source.TaskExecutionContext())
		}
		out, err := callHookResolution(ctx.JobContext, "hook:"+invocation+":"+phase, req, true)
		if err != nil {
			return recipe.Node{}, err
		}
		raw, err := out.GetData()
		if err != nil {
			return recipe.Node{}, err
		}
		decoded, err := decodeTaskOutput(raw)
		if err != nil {
			return recipe.Node{}, err
		}
		if decoded.Kind != coretask.OutputKindActivityInvocationOutput {
			return recipe.Node{}, fmt.Errorf("invalid hook resolution envelope")
		}
		encoded, err := json.Marshal(decoded.Activity.OpOutput)
		if err != nil {
			return recipe.Node{}, err
		}
		result = hookResolution{}
		if err = json.Unmarshal(encoded, &result); err != nil {
			return recipe.Node{}, err
		}
		if result.SkipAbsentWorkspace && (phase != "load" || !result.Absent) {
			return recipe.Node{}, fmt.Errorf("invalid absent hook workspace decision")
		}
		if result.Path != hook || !isFullGitHash(result.Candidate) || decoded.Activity.GitResult.PersistHash != result.Candidate {
			return recipe.Node{}, fmt.Errorf("invalid hook resolution result")
		}
		if !isFullGitHash(result.Source.ResolvedCommit) {
			return recipe.Node{}, fmt.Errorf("invalid hook source commit")
		}
		if err := checkHookSource(result, owner, req); err != nil {
			return recipe.Node{}, err
		}
		if phase == "load" && result.Source.ResolvedCommit != req.Input["source_commit"] {
			return recipe.Node{}, fmt.Errorf("hook source changed after pinning")
		}
		if phase == "pin" && result.PreserveFloatingWorkspace {
			// The implicit root has no workspace ref policy. Preserve its ref-first
			// state too, but only when the recorded pin opted into this behavior.
			if req.GitTaskContext.Workspace != nil || original.PersistHash != "" || isFullGitHash(req.GitTaskContext.BaseRef) {
				return recipe.Node{}, fmt.Errorf("invalid floating hook workspace decision")
			}
			observing = true
		}
		req.Input["source_commit"] = result.Source.ResolvedCommit
		if phase == "load" && !result.Absent {
			recipeArtifact, err = findResolvedRecipeYAMLArtifact(out, result.RecipeYAMLArtifact)
			if err != nil {
				return recipe.Node{}, err
			}
		}
		if source != nil {
			source.UpdateGitState(decoded.Activity.GitResult)
		}
	}
	var authority permissions.State
	if ctx.ExecutionHookPolicy {
		if result.Decision == nil {
			return recipe.Node{}, fmt.Errorf("hook load did not record an execution policy decision")
		}
		authority = result.Decision.Authority
		if authority.Version != permissions.Version || authority.Grant == nil || authority.Limit == nil || authority.ChildGrant == nil || authority.Inputs == nil || !authority.Inputs.Foreign || authority.HasHookLineage() {
			return recipe.Node{}, fmt.Errorf("invalid recorded hook authority")
		}
		authority.ChildHookLineage = &permissions.HookLineage{Repository: repository}
	} else {
		if result.Absent {
			entry = hookpolicy.Empty()
		}
		authority, err = entry.Authority(result.Candidate, parent.Permissions, n.Perms)
		if err != nil {
			return recipe.Node{}, err
		}
		authority.ChildPolicy, err = json.Marshal(ctx.HookPolicy)
		if err != nil {
			return recipe.Node{}, err
		}
	}
	var rec recipe.Recipe
	var recipeYAML []byte
	if result.Absent {
		if n.Include.IfMissing == nil {
			return recipe.Node{}, fmt.Errorf("hook %s: %w", hook, os.ErrNotExist)
		}
		var inputs map[string]any
		if result.SkipAbsentWorkspace {
			// The synthetic body is another input scope. Forward already-bound
			// wrapper inputs rather than evaluating include expressions twice.
			inputs = make(map[string]any, len(n.Inputs))
			for key := range n.Inputs {
				inputs[key] = fmt.Sprintf("${{ inputs[%s] }}", quoteCELString(key))
			}
		}
		rec = recipe.Recipe{RecipeImpl: &recipe.RecipeSequence{RecipeMetadata: recipe.RecipeMetadata{NodeMetadata: recipe.NodeMetadata{ID: "absent_hook", Inputs: inputs}}, SequenceData: recipe.SequenceData{Outputs: n.Include.IfMissing.Outputs}}}
	} else {
		recipeYAML, err = readResolvedRecipeYAML(ctx.JobContext.Context(), result.RecipeYAMLArtifact, result.RecipeYAML, recipeArtifact)
		if err != nil {
			return recipe.Node{}, err
		}
		loaded, err := recipe.LoadInternalRecipeFromString(recipeYAML)
		if err != nil {
			return recipe.Node{}, err
		}
		rec = *loaded
	}
	loaded := loadedInlineRecipe{Recipe: rec, Snapshot: result.Source, Raw: recipeYAML}
	wrapper, err := inlineWrapperNode(n, rec, loaded, parent.TaskExecutionContext().Invocation.NodePath+"/"+n.ID, "")
	if err != nil {
		return recipe.Node{}, err
	}
	seq := wrapper.NodeImpl.(*recipe.NodeSequence)
	if result.SkipAbsentWorkspace {
		seq.Workspace = nil
	}
	seq.Internal.HookAuthority = &authority
	if !result.Absent {
		parsed, err := parseGitRecipeSelector(result.Source.ResolvedSelector)
		if err != nil {
			return recipe.Node{}, err
		}
		seq.Internal.HookSourceRepo = parsed.RepositoryURL
		seq.Internal.HookSourceRef = parsed.Ref
	}
	if len(rec.GetMetadata().Extensions.Functions) > 0 {
		execCtx := parent.TaskExecutionContext().JobContext()
		execCtx.RecipeSource.Repo = seq.Internal.HookSourceRepo
		execCtx.RecipeSource.Ref = seq.Internal.HookSourceRef
		seq.Internal.CELProvider, err = recipeCELOptionsProvider(ctx.JobContext.Context(), rec, execCtx, parent.GetGitCommitContext(), ExecutionOptions{
			ResolvedSelectors: result.Functions.ResolvedSelectors,
			ResolvedGitRefs:   result.Functions.ResolvedGitRefs,
		}, parent.Options.CELOptionsProvider)
		if err != nil {
			return recipe.Node{}, fmt.Errorf("failed to configure recipe extension functions: %w", err)
		}
	}
	seq.Internal.Inline.ContentSHA256 = result.ContentSHA256
	if observing {
		// Bind caller inputs while the hook candidate is visible. Loading the
		// definition is an observation and must not publish its synthetic pin.
		// Carry validated values separately so literal data is not rendered again.
		bound, err := parent.ResolveCompositeInputs(seq.Inputs)
		if err != nil {
			return recipe.Node{}, err
		}
		seq.Internal.BoundInputs, err = prepareCompositeInputs(seq.NodeMetadata, bound)
		if err != nil {
			return recipe.Node{}, fmt.Errorf("sequence inputs do not match schema. %w", err)
		}
	}
	return wrapper, nil
}

// Keep the complete legacy command: JobDB compares it before reading results
// or stored waiting input. Only fresh inputs opt into the new behavior.
// A recorded result, including one produced by an older worker, selects the path.
func callHookResolution(ctx jobworkflow.ExecutionContext, site string, req workerops.ActivityInvocationRequest, optIn bool) (jobdb.TaskData, error) {
	if !optIn {
		return workflow.ValueCall(ctx, site, hookResolveTaskType, jobdb.RunPolicy{}, req)
	}
	command, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	return ctx.DoTask(jobworkflow.TaskCall{Site: site, TaskType: hookResolveTaskType, ContractVersion: 1, Command: command, Policy: jobdb.RunPolicy{}}, func(context.Context) (jobdb.TaskData, error) {
		input := req
		input.Input = make(map[string]any, len(req.Input)+1)
		for key, value := range req.Input {
			input.Input[key] = value
		}
		if req.Input["phase"] == "pin" {
			input.Input["preserve_floating_workspace"] = true
		} else {
			input.Input["skip_absent_workspace"] = true
		}
		return jobdb.NewTaskData(input)
	})
}

func compileExpectedOutputs(schema map[string]any) (*jsonschema.Schema, error) {
	if schema == nil {
		return nil, nil
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	// No network schema loading: contracts are self-contained recipe data.
	c.UseLoader(schemaLoader{})
	if err := c.AddResource("urn:c2j:hook:outputs", schema); err != nil {
		return nil, fmt.Errorf("invalid expect_outputs: %w", err)
	}
	s, err := c.Compile("urn:c2j:hook:outputs")
	if err != nil {
		return nil, fmt.Errorf("invalid expect_outputs: %w", err)
	}
	return s, nil
}
func validateExpectedOutputs(schema map[string]any, outputs map[string]any) error {
	s, err := compileExpectedOutputs(schema)
	if err != nil {
		return err
	}
	if s == nil {
		return nil
	}
	raw, err := json.Marshal(outputs)
	if err != nil {
		return err
	}
	var value any
	if err = json.Unmarshal(raw, &value); err != nil {
		return err
	}
	if err = s.Validate(value); err != nil {
		return fmt.Errorf("hook output contract: %w", err)
	}
	return nil
}

type schemaLoader struct{}

func (schemaLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("external schema reference %q is not allowed", url)
}

// bindHookIncludeSources preserves each nested include's source context at runtime.
func bindHookIncludeSources(rec recipe.Recipe) error {
	root, _, _, err := includedRecipeRootNode(rec)
	if err != nil {
		return err
	}
	var walk func(recipe.Node) error
	walk = func(node recipe.Node) error {
		switch n := node.NodeImpl.(type) {
		case *recipe.NodeSequence:
			if n.Internal != nil && n.Internal.Inline != nil {
				p, err := parseGitRecipeSelector(n.Internal.Inline.Source.ResolvedSelector)
				if err == nil {
					n.Internal.HookSourceRepo = p.RepositoryURL
					n.Internal.HookSourceRef = p.Ref
				}
			}
			for _, child := range n.Sequence {
				if err := walk(child); err != nil {
					return err
				}
			}
		case *recipe.NodeState:
			if n.States != nil {
				for _, child := range n.States.States {
					if err := walk(child.Node); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	return walk(root)
}
