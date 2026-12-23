package compiler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/colony-2/c2j/internal/jsonexact"
	recipeartifacts "github.com/colony-2/c2j/pkg/artifacts"
	"github.com/colony-2/c2j/pkg/configuration"
	"github.com/colony-2/c2j/pkg/contextual"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/git/gitstate"
	"github.com/colony-2/c2j/pkg/input/formdefaults"
	"github.com/colony-2/c2j/pkg/jobconfig"
	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/c2j/pkg/jobsemantics"
	"github.com/colony-2/c2j/pkg/objects"
	"github.com/colony-2/c2j/pkg/ops"
	extops "github.com/colony-2/c2j/pkg/ops/extensions"
	recipeops "github.com/colony-2/c2j/pkg/ops/recipe"
	"github.com/colony-2/c2j/pkg/permissions"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/secrets"
	coretask "github.com/colony-2/c2j/pkg/task"
	"github.com/colony-2/c2j/pkg/template"
	"github.com/colony-2/c2j/pkg/toolenv"
	workerops "github.com/colony-2/c2j/pkg/worker/ops"
	"github.com/colony-2/c2j/pkg/workflow"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
)

// RecipeExecutor defines the surface area for executing recipes, states, and ops.
// This enables decorator implementations (e.g., analysis) without changing call sites.
type RecipeExecutor interface {
	ExecuteRecipe(ctx workflow.Context, r recipe.Recipe, rawRecipeInputs map[string]interface{}, execCtx contextual.JobContext, commitContext contextual.GitCommitContext, opts ...ExecutionOptions) (map[string]interface{}, []jobdb.Artifact, error)
	ExecuteNode(ctx workflow.Context, parentResCtx *template.ResolutionContext, n *recipe.Node) error
	ExecuteStateMachine(ctx workflow.Context, parentContext *template.ResolutionContext, metadata recipe.NodeMetadata, outputTemplate map[string]interface{}, stateMap *recipe.StateMap, opts ...ExecutionOptions) error
	ExecuteOp(ctx workflow.Context, parentResolutionContext *template.ResolutionContext, metadata recipe.NodeMetadata, op string) error
	ExecuteChildGroup(ctx workflow.Context, parent *template.ResolutionContext, metadata recipe.NodeMetadata, group recipe.ChildGroupData) error
	ExecuteSequence(ctx workflow.Context, rCtx *template.ResolutionContext, metadata recipe.NodeMetadata, outputTemplate map[string]interface{}, sequence []recipe.Node) error
}

type StateObserver interface {
	StateEntered(stateName string)
	StateExited(stateName string)
	TransitionEvalauted(expression string, result bool, nextStateIfExpressionTrue string)
}

type TransitionSelectionObserver interface {
	TransitionSelected(fromState string, toState string, payload map[string]interface{})
}

type NoOpStateObserver struct{}

func (NoOpStateObserver) StateEntered(stateName string) {}
func (NoOpStateObserver) StateExited(stateName string)  {}
func (NoOpStateObserver) TransitionEvalauted(expression string, result bool, nextStateIfExpressionTrue string) {
}

// DefaultRecipeExecutor preserves the existing execution behavior, with optional CEL provider injection.
type DefaultRecipeExecutor struct {
	celProvider template.CELOptionsProvider
	delegate    RecipeExecutor
}

// NewDefaultRecipeExecutor builds an executor with a default CEL provider.
func NewDefaultRecipeExecutor(provider template.CELOptionsProvider) DefaultRecipeExecutor {
	return DefaultRecipeExecutor{celProvider: provider}
}

// WithDelegate returns a copy of the executor that will dispatch recursive executor calls
// (ExecuteNode/ExecuteSequence/ExecuteStateMachine/ExecuteOp) to the provided delegate.
// This allows decorators to wrap the default executor without reimplementing execution logic.
func (d DefaultRecipeExecutor) WithDelegate(delegate RecipeExecutor) DefaultRecipeExecutor {
	d.delegate = delegate
	return d
}

func (d DefaultRecipeExecutor) self() RecipeExecutor {
	if d.delegate != nil {
		return d.delegate
	}
	return d
}

// ExecuteRecipe keeps the existing public entry point, delegating to the default executor.
func ExecuteRecipe(ctx workflow.Context, r recipe.Recipe, rawRecipeInputs map[string]interface{}, execCtx contextual.JobContext, commitContext contextual.GitCommitContext, opts ...ExecutionOptions) (map[string]interface{}, []jobdb.Artifact, error) {
	return DefaultRecipeExecutor{}.ExecuteRecipe(ctx, r, rawRecipeInputs, execCtx, commitContext, opts...)
}

// ExecuteRecipeWithExecutor allows callers to run with a custom executor (e.g., decorator).
func ExecuteRecipeWithExecutor(exec RecipeExecutor, ctx workflow.Context, r recipe.Recipe, rawRecipeInputs map[string]interface{}, execCtx contextual.JobContext, commitContext contextual.GitCommitContext, opts ...ExecutionOptions) (map[string]interface{}, []jobdb.Artifact, error) {
	if exec == nil {
		exec = DefaultRecipeExecutor{}
	}
	return exec.ExecuteRecipe(ctx, r, rawRecipeInputs, execCtx, commitContext, opts...)
}

func (d DefaultRecipeExecutor) ExecuteRecipe(ctx workflow.Context, r recipe.Recipe, rawRecipeInputs map[string]interface{}, execCtx contextual.JobContext, commitContext contextual.GitCommitContext, opts ...ExecutionOptions) (map[string]interface{}, []jobdb.Artifact, error) {
	if ctx.JobConfig == nil {
		ctx.JobConfig = new(jobconfig.State)
	}
	if err := jobsemantics.Validate(execCtx.JobSemanticsVersion); err != nil {
		return nil, nil, err
	}
	if execCtx.JobSemanticsVersion == jobsemantics.Current {
		if err := recipe.ValidateJobSemantics(r, execCtx.JobSemanticsVersion); err != nil {
			return nil, nil, err
		}
	} else if err := recipe.ValidateJobConditions(r); err != nil {
		// Legacy waits keep their frozen interpretation, but retired raw CEL
		// must still be rejected before any earlier recipe effects.
		return nil, nil, err
	}
	ctx.SourceHooks = r.GetMetadata().SourceHooks
	ctx.ParallelDefinition = r.GetMetadata()
	if err := ctx.SourceHooks.Validate(); err != nil {
		return nil, nil, err
	}

	jobKey := ctx.GetJobKey()
	execCtx.Workflow.JobID = jobKey.JobId
	execCtx.Workflow.ProjectId = jobKey.TenantId
	normalizeEnvironmentPathContext(&execCtx.Environment)

	// we forward thin packs from one task to the next to maintain state.
	forwarder := newThinPackForwardingJobContext(ctx.JobContext)
	// Dynamically loaded definitions can introduce workspaces absent from the caller.
	rootHasHooks := hasCellHooks(r)
	forwarder.scopedMode = recipe.HasWorkspaces(r) || rootHasHooks || recipeHasInclude(r, func(n *recipe.NodeInclude) bool { return n.Include.Bind == "late" }) || execCtx.Workspace != nil
	if execCtx.InitialCommit != nil {
		commitContext = *execCtx.InitialCommit
	}
	if execCtx.Workspace != nil {
		forwarder.rootScopeID = execCtx.Workspace.ScopeID
	}
	if execCtx.RestoreArtifact != nil {
		forwarder.initialRestore = map[string]*jobdb.ArtifactKey{forwarder.rootScopeID: execCtx.RestoreArtifact}
	}

	ctx.JobContext = forwarder
	ctx.WorkspaceSnapshots = true

	execOpts := normalizeExecutionOptions(opts)
	ctx.ConstBranch = execOpts.parallelBranch != nil
	var err error
	ctx.RecipeDigest, err = recipe.ExecutionDigest(r)
	if err != nil {
		return nil, nil, err
	}
	if execOpts.CELOptionsProvider == nil && d.celProvider != nil {
		execOpts.CELOptionsProvider = d.celProvider
	}
	if ctx.ExecutionHookPolicy {
		if inherited := execCtx.InheritedPermissions; inherited != nil && inherited.ChildHookLineage != nil {
			ctx.HookRepository = inherited.ChildHookLineage.Repository
		} else if ctx.HistoricalHookBinding && rootHasHooks {
			ctx.HookRepository = execCtx.GitBase.BaseRepo
		}
	} else if !ctx.ExecutionHookPolicy && execCtx.InheritedPermissions != nil && len(execCtx.InheritedPermissions.ChildPolicy) > 0 {
		if err := json.Unmarshal(execCtx.InheritedPermissions.ChildPolicy, &ctx.HookPolicy); err != nil {
			return nil, nil, err
		}
	}
	if !ctx.ExecutionHookPolicy && ctx.HookPolicy == nil && rootHasHooks && execOpts.Mode != ExecutionModeValidate {
		ctx.HookPolicy, err = captureHookPolicy(ctx, execCtx.GitBase.BaseRepo)
		if err != nil {
			return nil, nil, err
		}
	}
	// CEL imports are fetched before the body. Resolve the root's profile in
	// the same caller-input context used by normal node entry.
	profileInputs, err := prepareRecipeInputs(r.GetMetdata(), rawRecipeInputs, execOpts)
	if err != nil {
		return nil, nil, err
	}
	resolutionOptions := resolutionOptionsFromExecution(execOpts)
	if m := taskMetrics(ctx.JobContext.Context()); m != nil {
		resolutionOptions.MetricsJob = m.Job()
		resolutionOptions.MetricsScope = m.Job()
	}
	profileContext, err := template.NewRecipeResolutionContext(&commitContext, profileInputs, execCtx, resolutionOptions)
	if err != nil {
		return nil, nil, err
	}
	if err := profileContext.SelectGitProfile(r.GetMetadata().GitProfile, ""); err != nil {
		return nil, nil, err
	}
	execCtx.GitProfile = profileContext.GitProfile
	withinResolution, err := resolveWithinRecipeSelectors(ctx, r, execCtx, commitContext, execOpts)
	if err != nil {
		return nil, nil, err
	}
	execOpts.ResolvedSelectors = cloneResolvedSelectors(withinResolution.ResolvedSelectors)
	execOpts.ResolvedGitRefs = cloneResolvedGitRefs(withinResolution.ResolvedGitRefs)
	execOpts.CELOptionsProvider, err = recipeCELOptionsProvider(ctx.JobContext.Context(), r, execCtx, commitContext, execOpts, execOpts.CELOptionsProvider)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to configure recipe extension functions: %w", err)
	}
	recipeInputs, err := prepareRecipeInputs(r.GetMetdata(), rawRecipeInputs, execOpts)
	if err != nil {
		return nil, nil, fmt.Errorf("recipe inputs do not match schema. %w", err)
	}

	resolutionOptions = resolutionOptionsFromExecution(execOpts)
	if m := taskMetrics(ctx.JobContext.Context()); m != nil {
		resolutionOptions.MetricsJob = m.Job()
		resolutionOptions.MetricsScope = m.Job()
	}
	rCtx, err := template.NewRecipeResolutionContext(&commitContext, recipeInputs, execCtx, resolutionOptions)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create resolution context: %w", err)
	}
	if execOpts.Mode == ExecutionModeValidate {
		if rCtx.Options.ResolvedGitRefs == nil {
			rCtx.Options.ResolvedGitRefs = map[string]string{}
		}
		if rCtx.Options.ResolvedSelectors == nil {
			rCtx.Options.ResolvedSelectors = map[string]string{}
		}
		ctx = wrapValidationContext(ctx, commitContext, rCtx.Options.ResolvedSelectors, rCtx.Options.ResolvedGitRefs)
	}

	if base := r.GetMetdata().Execution; base != nil && (len(base.Packages) > 0 || base.Python != nil) {
		rCtx.ToolScopes = append(rCtx.ToolScopes, toolenv.Scope{ID: "recipe", Packages: base.Packages, Python: execution.ChoosePython(nil, base.Python), Literal: r.LiteralPackages()})
	}
	if ctx.JobPackages != nil {
		// Keep the job scope's precedence while refreshing its packages for each
		// live step from directives reconstructed during replay.
		rCtx.ToolScopes = append(rCtx.ToolScopes, toolenv.Scope{ID: "job"})
	}

	metadata := r.GetMetadata().NodeMetadata
	if execCtx.InheritedPermissions != nil {
		rCtx.Permissions = *execCtx.InheritedPermissions
	}
	if branch := execOpts.parallelBranch; branch != nil {
		rCtx.EffectiveConst = true
		if branch.Inputs != nil {
			rCtx.TemplateData.ContainerInputs = branch.Inputs
		}
		rCtx.TemplateData.Vars = branch.Vars
		if branch.Transition != nil {
			rCtx.TemplateData.Transition = *branch.Transition
		}
		rCtx.ExecutionNeeds = branch.ExecutionNeeds
		rCtx.ToolScopes = append(rCtx.ToolScopes, branch.ToolScopes...)
	}
	rCtx.Permissions.Version = permissions.Version
	rootRepository := execCtx.RecipeSource.Repo
	if metadata.Internal != nil && metadata.Internal.RootRepository != nil {
		rootRepository = *metadata.Internal.RootRepository
	}
	if execCtx.InheritedPermissions == nil {
		rCtx.Permissions.Inputs = &permissions.InputPolicy{RootRepository: rootRepository}
	}
	if err := rCtx.SelectGitProfile(metadata.GitProfile, ""); err != nil {
		return nil, nil, err
	}
	if ctx.SourceHooks == recipe.HooksFromBase {
		baseScope := rCtx
		captureBase := rootHasHooks
		if !ctx.HistoricalHookBinding && execOpts.Mode != ExecutionModeValidate && (rootHasHooks || recipeHasInclude(r, func(n *recipe.NodeInclude) bool { return n.Include.Bind == "late" })) {
			owner, err := owningHookRepository(ctx.JobContext.Job())
			if err != nil {
				return nil, nil, err
			}
			baseScope = ownerHookWorkspace(ctx, owner, rCtx)
			captureBase = baseScope != nil
		}
		if captureBase {
			ctx.HookBase, err = initialHookBase(ctx, baseScope)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	body := func(inner workflow.Context, scoped *template.ResolutionContext, meta recipe.NodeMetadata) error {
		if err := scoped.ResolveVars(meta.Vars); err != nil {
			return fmt.Errorf("failed to resolve recipe vars: %w", err)
		}
		if execOpts.Mode == ExecutionModeValidate {
			if err := validateCatchSemantics(r, scoped); err != nil {
				return err
			}
		}
		meta.Vars = nil
		if ctx.ConstBranch {
			branch, ok := r.RecipeImpl.(*recipe.RecipeSequence)
			if !ok || len(branch.Sequence) != 1 || meta.Workspace != nil {
				return fmt.Errorf("invalid parallel branch recipe")
			}
			inner.SkipNodeWhen = true
			return d.self().ExecuteNode(inner, scoped, &branch.Sequence[0])
		}
		switch t := r.RecipeImpl.(type) {
		case *recipe.RecipeParallel:
			return d.executeParallel(inner, scoped, meta, t.ParallelData)
		case *recipe.RecipeState:
			return d.self().ExecuteStateMachine(inner, scoped, meta, t.Outputs, t.StateMachineData.States, execOpts)
		case *recipe.RecipeOp:
			return d.self().ExecuteOp(inner, scoped, meta, t.OpData.Op)
		case *recipe.RecipeSequence:
			return d.self().ExecuteSequence(inner, scoped, meta, t.Outputs, t.SequenceData.Sequence)
		case *recipe.RecipeChildGroup:
			return d.self().ExecuteChildGroup(inner, scoped, meta, t.ChildGroup)
		default:
			return fmt.Errorf("unsupported recipe type: %T", t)
		}
	}
	if metadata.Workspace != nil {
		err = withNodeWorkspace(ctx, rCtx, metadata, body)
	} else {
		err = body(ctx, rCtx, metadata)
	}
	if err != nil {
		return nil, nil, err
	}
	if ctx.ConstBranch {
		refs := make(map[string]recipeartifacts.Ref)
		for _, ref := range rCtx.GetLastArtifactRefs() {
			refs[ref.NameValue()] = ref
		}
		return map[string]any{"output": rCtx.GetLastExecution(), "artifact_refs": refs}, nil, nil
	}
	return rCtx.GetLastExecution(), forwarder.resultArtifacts(rCtx.GetLastArtifacts()), nil
}

func normalizeEnvironmentPathContext(env *contextual.EnvironmentContext) {
	if env == nil {
		return
	}

	normalizeHostPathAlias(&env.WorktreePath, &env.Host.WorktreePath, contextual.WorktreePathSentinel)
	normalizeHostPathAlias(&env.WorkdirPath, &env.Host.Workdir, contextual.WorkdirPathSentinel)
	normalizeHostPathAlias(&env.ArtifactInbox, &env.Host.Inbox, contextual.ArtifactInboxSentinel)
	normalizeHostPathAlias(&env.ArtifactOutbox, &env.Host.Outbox, contextual.ArtifactOutboxSentinel)

	normalizeOpPathAlias(&env.Op.WorktreePath, env.Host.WorktreePath, contextual.WorktreePathSentinel, contextual.OpWorktreePathSentinel)
	normalizeOpPathAlias(&env.Op.Workdir, env.Host.Workdir, contextual.WorkdirPathSentinel, contextual.OpWorkdirPathSentinel)
	normalizeOpPathAlias(&env.Op.Inbox, env.Host.Inbox, contextual.ArtifactInboxSentinel, contextual.OpArtifactInboxSentinel)
	normalizeOpPathAlias(&env.Op.Outbox, env.Host.Outbox, contextual.ArtifactOutboxSentinel, contextual.OpArtifactOutboxSentinel)
}

func normalizeHostPathAlias(flat *string, host *string, sentinel string) {
	flatValue := strings.TrimSpace(*flat)
	hostValue := strings.TrimSpace(*host)
	if flatValue == "" && hostValue != "" {
		*flat = hostValue
		flatValue = hostValue
	}
	if flatValue == "" {
		*flat = sentinel
		flatValue = sentinel
	}
	if hostValue == "" {
		*host = flatValue
	}
}

func normalizeOpPathAlias(op *string, host string, hostSentinel string, opSentinel string) {
	if strings.TrimSpace(*op) != "" {
		return
	}
	host = strings.TrimSpace(host)
	if host == "" || host == hostSentinel {
		*op = opSentinel
		return
	}
	*op = host
}

// ExecuteWorkflow implements the WorkflowExecutor interface for unified recipes
func (d DefaultRecipeExecutor) ExecuteNode(ctx workflow.Context, parentResCtx *template.ResolutionContext, n *recipe.Node) error {
	metadata := n.GetMetadata()
	// Conditions use the enclosing scope, before resolving the node's inputs or
	// entering its workspace. Validation of all paths still visits false nodes.
	if !ctx.SkipNodeWhen {
		shouldRun, err := parentResCtx.EvaluateCEL(metadata.When.String())
		if err != nil {
			return fmt.Errorf("failed to evaluate when for node %q: %w", metadata.ID, err)
		}
		validateAll := parentResCtx.Options.Mode == template.ModeValidate && parentResCtx.Options.ValidationMode == string(ValidateAll)
		if !shouldRun && !validateAll {
			return nil
		}
	}
	ctx.SkipNodeWhen = false
	if ctx.ConstBranch && metadata.Workspace != nil {
		return fmt.Errorf("parallel branches cannot switch workspaces")
	}
	if metadata.Internal != nil && metadata.Internal.Inline != nil && metadata.Internal.Inline.Execution != nil && !metadata.Internal.Inline.Execution.Empty() && ctx.UpdateExecution != nil {
		patch := *metadata.Internal.Inline.Execution
		patch.Packages = nil
		patch.Python = nil
		if !patch.Empty() {
			if err := ctx.UpdateExecution(patch); err != nil {
				return err
			}
		}
	}
	switch t := n.NodeImpl.(type) {
	case *recipe.NodeParallel:
		return d.executeParallel(ctx, parentResCtx, metadata, t.ParallelData)
	case *recipe.NodeState:
		return d.self().ExecuteStateMachine(ctx, parentResCtx, metadata, t.Outputs, t.StateMachineData.States)
	case *recipe.NodeOp:
		return d.self().ExecuteOp(ctx, parentResCtx, metadata, t.OpData.Op)
	case *recipe.NodeSequence:
		return d.self().ExecuteSequence(ctx, parentResCtx, metadata, t.Outputs, t.SequenceData.Sequence)
	case *recipe.NodeChildGroup:
		return d.self().ExecuteChildGroup(ctx, parentResCtx, metadata, t.ChildGroup)
	case *recipe.NodeInclude:
		if t.Include.Bind == "late" {
			return d.executeLateInclude(ctx, parentResCtx, t)
		}
		if strings.HasPrefix(t.Include.Recipe, "cell://") {
			return d.executeHook(ctx, parentResCtx, t)
		}
		return fmt.Errorf("include node %q reached execution; resolve inline recipes before execution", template.ScopeID(metadata, "", template.ScopeSequence))
	default:
		return fmt.Errorf("unsupported recipe type: %T", t)
	}
}

// StepResult stores the result of a workflow step
type StepResult struct {
	Outputs map[string]interface{}
}

func (d DefaultRecipeExecutor) ExecuteOp(ctx workflow.Context, parentResolutionContext *template.ResolutionContext, metadata recipe.NodeMetadata, op string) error {
	if registered, ok := ops.Get(op); ok && metadata.Timeout == 0 {
		metadata.Timeout = recipe.Duration(effectiveOpTimeout(metadata, registered))
	}
	return executeNodeScope(ctx, parentResolutionContext, metadata, template.ScopeOp, op, func(inner workflow.Context, state *template.ResolutionContext, meta recipe.NodeMetadata) error {
		return d.executeOpBody(inner, state, meta, op)
	})
}
func (d DefaultRecipeExecutor) executeOpBody(ctx workflow.Context, parentResolutionContext *template.ResolutionContext, metadata recipe.NodeMetadata, op string) error {
	if metadata.Workspace != nil {
		return withNodeWorkspace(ctx, parentResolutionContext, metadata, func(inner workflow.Context, scoped *template.ResolutionContext, meta recipe.NodeMetadata) error {
			return d.executeOpBody(inner, scoped, meta, op)
		})
	}
	// Evaluation also runs during replay; only task workers can report execution.
	return d.executeOpAttempt(ctx, parentResolutionContext, metadata, op)
}

// executeOperation executes a single operation node attempt.
func (d DefaultRecipeExecutor) executeOpAttempt(ctx workflow.Context, parentResolutionContext *template.ResolutionContext, metadata recipe.NodeMetadata, op string) error {
	configWrite := op == jobconfig.OpType && metadata.Perms != nil && metadata.Perms.JobConfigSet
	if op == jobconfig.OpType && !configWrite {
		return fmt.Errorf("%s requires perms.job_config_set on this node: %w", op, jobdb.ErrLeasePermissionDenied)
	}
	if ctx.ConstBranch && parallelDisallowedOp(op) {
		return fmt.Errorf("operation %q requires Git writes outside a parallel branch workspace", op)
	}
	if metadata.Inputs == nil {
		metadata.Inputs = map[string]interface{}{}
	}
	if err := recipe.CheckOptionalOpInputs(op, metadata); err != nil {
		return err
	}
	artifactsDefined := metadata.Artifacts != nil
	if metadata.Artifacts == nil {
		metadata.Artifacts = map[string]interface{}{}
	}

	resCtx, err := parentResolutionContext.NewChildContext(template.ScopeOp, metadata, op, nil)
	if err != nil {
		return fmt.Errorf("failed to create resolution context: %w", err)
	}
	if ctx.ScopeState != nil {
		ctx.ScopeState(resCtx)
	}
	if err := resCtx.ResolveVars(metadata.Vars); err != nil {
		return fmt.Errorf("failed to resolve op vars: %w", err)
	}
	if err := resCtx.ResolveExecutionNeeds(metadata.ExecutionNeeds); err != nil {
		return err
	}

	var extensionRequest *workerops.ExtensionResolutionRequest
	var (
		registeredOp ops.RegisterableOp
		chain        []ops.TaskStep
		taskPrefix   string
		selectorOp   *extops.ResolvedOp
	)
	if isSelectorOp(op) {
		pinnedSelector := resolvedSelector(op, resCtx.Options.ResolvedSelectors)
		resolveOpts := selectorLoadResolveOptions(resCtx.TaskExecutionContext().JobContext(), resCtx.GetGitCommitContext())
		resolveOpts.ResolvedRefs = cloneResolvedGitRefs(resCtx.Options.ResolvedGitRefs)
		snapshot, err := resCtx.InputSnapshot()
		if err != nil {
			return err
		}
		extensionRequest = &workerops.ExtensionResolutionRequest{Selector: pinnedSelector, Options: resolveOpts, TemplateContext: snapshot, RawInputs: metadata.Inputs}
		var exists bool
		registeredOp, exists = ops.Get(extops.ExecutionOpType)
		if !exists {
			return fmt.Errorf("extension execution op not registered")
		}
		chain = registeredOp.TaskChain()
		taskPrefix = registeredOp.GetMetadata().Type
		if resCtx.Options.Mode == template.ModeValidate {
			resolved, _, err := loadSelectorOp(pinnedSelector, resolveOpts)
			if err != nil {
				return err
			}
			selectorOp = resolved
			if len(metadata.OptionalInputs) == 0 {
				if _, err := selectorOp.ApplyInvocationDefaults(metadata.Inputs); err != nil {
					return err
				}
			}
		}
	} else {
		var exists bool
		registeredOp, exists = ops.Get(op)
		if !exists {
			return fmt.Errorf("operation %s not found", op)
		}
		if artifactsDefined && !registeredOp.GetMetadata().AcceptsArtifacts {
			return fmt.Errorf("operation %s does not accept artifacts", op)
		}
		chain = registeredOp.TaskChain()
		taskPrefix = registeredOp.GetMetadata().Type

	}

	resolveNormalizedInputs := func(resCtx *template.ResolutionContext, inputs, optional map[string]any) (NormalizedOpInput, error) {
		resolvedNodeInputs, err := resCtx.ResolveInputs(inputs)
		if err != nil {
			return NormalizedOpInput{}, fmt.Errorf("failed to resolve templates op inputs: %w", err)
		}

		maps.Copy(resolvedNodeInputs, optional)
		if err := jobsemantics.CheckOperation(resCtx.TaskExecutionContext().JobSemanticsVersion, op, resolvedNodeInputs, true); err != nil {
			return NormalizedOpInput{}, fmt.Errorf("node %s: %w", metadata.ID, err)
		}

		if extensionRequest != nil {
			if selectorOp != nil && !configuration.Contains(resolvedNodeInputs) {
				if err := selectorOp.ValidateInvocationInputs(resolvedNodeInputs); err != nil {
					return NormalizedOpInput{}, fmt.Errorf("failed to validate selector inputs: %w", err)
				}
			}
			invocationRepoSource, invocationRepoRef := selectorInvocationRepository(resCtx.TaskExecutionContext())
			normalizedInput, err := NormalizeOpInput(chain[0].InputType, selectorInvocationInput(
				resolvedSelector(op, resCtx.Options.ResolvedSelectors),
				resolvedNodeInputs,
				invocationRepoSource,
				invocationRepoRef,
			))
			if err != nil {
				return NormalizedOpInput{}, fmt.Errorf("failed to normalize selector op inputs: %w", err)
			}
			allowNulls := resCtx.Options.Mode == template.ModeValidate
			if err := validateOpInputType(chain[0].InputType, normalizedInput.Data, allowNulls); err != nil {
				return NormalizedOpInput{}, fmt.Errorf("op input validation failed: %w", err)
			}
			return normalizedInput, nil
		}

		normalizedInput, err := NormalizeOpInput(chain[0].InputType, resolvedNodeInputs)
		if err != nil {
			return NormalizedOpInput{}, fmt.Errorf("failed to normalize op inputs: %w", err)
		}

		allowNulls := resCtx.Options.Mode == template.ModeValidate
		if err := validateOpInputType(chain[0].InputType, normalizedInput.Data, allowNulls); err != nil {
			return NormalizedOpInput{}, fmt.Errorf("op input validation failed: %w", err)
		}
		return normalizedInput, nil
	}

	var stepInput, initialStepInput map[string]interface{}
	// Execute the operation
	retry := jobdb.RetryPolicy{MaximumAttempts: 1}
	if metadata.Retry != nil {
		retry = *metadata.Retry
	}

	runPolicy := jobdb.RunPolicy{
		Retry: retry,
	}
	taskType := fmt.Sprintf("%s:%s", taskPrefix, chain[0].Name)
	var taskAlternate *jobworkflow.TaskAlternateAfter

	var stepArtifacts map[string]recipeartifacts.Ref
	var stepOutputArtifacts []jobdb.Artifact
	var stepJobs jobcontext.StartedJobsContext
	var continuation *workerops.ActivityInvocationRequest
	var continuationCount uint64
	executionSteps := ops.ExecutionSteps(chain)
	ordinarySteps := 0
	for i := 0; ; i++ {
		done := false
		{

			commandInput := map[string]any{"recipe": ctx.RecipeDigest, "node": resCtx.TaskExecutionContext().Invocation.NodePath, "op": op, "inputs": metadata.Inputs, "step": taskType, "artifacts": metadata.Artifacts}
			if len(metadata.OptionalInputs) > 0 {
				commandInput["optional_inputs"] = metadata.OptionalInputs
			}
			if i > 0 {
				commandInput["prior"] = frozenChildWaitCommandPrior(taskType, stepInput)
			}
			if continuation != nil {
				commandInput["eagain_count"] = continuationCount
			}
			command, err := json.Marshal(commandInput)
			if err != nil {
				return err
			}
			if ctx.StageResolvedExecution != nil {
				ctx.StageResolvedExecution(resCtx, ctx.PackageAdvicePath)
			} else if ctx.StageNodeExecution != nil {
				ctx.StageNodeExecution(resCtx.ExecutionNeeds)
			}
			// AGENT INSTRUCTION: Keep this operation task contract at version 1.
			// Changing it breaks replay of persisted tasks. Before changing this
			// version, obtain explicit human feedback specifically requesting or
			// approving the contract-version change; approval of other changes
			// (including timeout policies or execution setup) is not sufficient.
			out, err := ctx.DoTask(jobworkflow.TaskCall{Site: taskType, TaskType: taskType, ContractVersion: 1, Command: command, Policy: runPolicy, Alternate: taskAlternate}, func(buildContext context.Context) (jobdb.TaskData, error) {
				if continuation != nil {
					if err := buildContext.Err(); err != nil {
						return nil, err
					}
					return workerops.NewInvocationTaskData(*continuation)
				}
				// Input builders are serial orchestration; the worker receives
				// only the serialized TaskData produced below.
				buildResolver := resCtx
				preparedExtension := extensionRequest
				var normalized NormalizedOpInput
				input := stepInput
				if i == 0 {
					raw, e := json.Marshal(metadata.Inputs)
					if e != nil {
						return nil, e
					}
					var declared map[string]interface{}
					decode := json.Unmarshal
					if extensionRequest != nil {
						decode = jsonexact.Unmarshal
					}
					if e = decode(raw, &declared); e != nil {
						return nil, e
					}
					if extensionRequest == nil && len(chain) > 0 {
						if e = workerops.InjectDefaults(chain[0].InputType, declared); e != nil {
							return nil, e
						}
					}
					var optional map[string]any
					if len(metadata.OptionalInputs) > 0 {
						optional, preparedExtension, e = resolveOptionalSelectorInputs(buildResolver, metadata.OptionalInputs, declared, extensionRequest, selectorOp)
						if e != nil {
							return nil, e
						}
					}
					normalized, e = resolveNormalizedInputs(buildResolver, declared, optional)
					if e != nil {
						return nil, e
					}
				} else {
					for _, step := range executionSteps {
						if taskType == taskPrefix+":"+step.Name {
							var err error
							normalized, err = NormalizeOpInput(step.InputType, input)
							if err != nil {
								return nil, err
							}
							break
						}
					}
				}
				if normalized.Data != nil {
					input = normalized.Data
				}
				artifactKeys, valueBindings := normalized.StoredArtifactKeys, normalized.ValueArtifacts
				bindings := make(map[string]any, len(metadata.Artifacts)+len(valueBindings))
				for name, value := range metadata.Artifacts {
					bindings[name] = value
				}
				for name, value := range valueBindings {
					if _, exists := bindings[name]; exists {
						return nil, fmt.Errorf("duplicate artifact binding %q", name)
					}
					bindings[name] = value
				}
				resolvedArtifacts, e := resolveArtifactBindings(buildResolver, bindings)
				if e != nil {
					return nil, e
				}
				artifactKeys = appendArtifactKeys(artifactKeys, resolvedArtifacts)
				// Later steps can introduce references that were not in the original op
				// inputs (for example, a child-result checkpoint in an await chain).
				invocationKeys := artifactKeys
				refs, err := objects.Collect(input)
				if err != nil {
					return nil, fmt.Errorf("object input: %w", err)
				}
				if len(refs) > 0 {
					acc := newArtifactKeyAccumulator()
					for _, key := range artifactKeys {
						if err := acc.Add(key); err != nil {
							return nil, err
						}
					}
					for _, ref := range refs {
						if err := acc.Add(ref.Artifact); err != nil {
							return nil, err
						}
					}
					invocationKeys = acc.Keys()
				}
				preparation := workerops.PreparationRequest{Extension: preparedExtension, Execution: resCtx.ExecutionNeeds}
				if ctx.CurrentExecution != nil {
					preparation.Execution = ctx.CurrentExecution()
				}
				preparation.CapabilitiesDeclared = preparation.Execution.CapabilitiesDeclared
				for _, scope := range resCtx.ToolScopes {
					scope.Literal = nil
					if scope.ID == "job" && ctx.JobPackages != nil {
						scope.Packages = append([]string(nil), ctx.JobPackages()...)
						if ctx.JobPython != nil {
							scope.Python = ctx.JobPython()
						}
						if len(scope.Packages) == 0 && scope.Python == nil {
							continue
						}
					}
					preparation.Scopes = append(preparation.Scopes, scope)
				}
				invocation := workerops.ActivityInvocationRequest{
					JobConfigWrite:      configWrite,
					JobSemanticsVersion: resCtx.TaskExecutionContext().JobSemanticsVersion,
					GitProfile:          resCtx.GitProfile,
					Preparation:         preparation,
					Input:               input,
					Const:               resCtx.EffectiveConst,
					GitTaskContext:      *gitstate.NewGlobalGitTaskContext(resCtx.TaskExecutionContext()),
					ArtifactKeys:        invocationKeys,
					Artifacts:           resolvedArtifacts,
				}
				if extensionRequest != nil || configuration.Contains(input) {
					invocation.JobConfig = ctx.JobConfig.Snapshot()
				}
				p := resCtx.Permissions
				invocation.Permissions = &p
				invocation.InputSecrets, err = secrets.Names(input)
				if err != nil {
					return nil, err
				}

				newTaskData := workerops.NewInvocationTaskData
				if resCtx.Options.Mode == template.ModeValidate {
					newTaskData = func(in workerops.ActivityInvocationRequest) (jobdb.TaskData, error) { return jobdb.NewTaskData(in) }
				}
				taskData, err := newTaskData(invocation)
				if err != nil {
					return nil, err
				}

				if err := buildContext.Err(); err != nil {
					return nil, err
				}
				return taskData, nil
			})

			if err != nil {
				if jobdb.IsExecutionInfrastructureError(err) {
					return err
				}
				failure := normalizeRuntimeFailure(err, resCtx, metadata, recipe.FailureNodeOp, op)
				attachTaskFailureAttributes(failure, out)
				if _, restored := failureFromError(err); !restored {
					applyExecutionPresentation(failure)
				}
				return newRecipeFailureError(failure, err)
			}

			outputData, err := out.GetData()
			if err != nil {
				return err
			}

			decoded, err := decodeTaskOutput(outputData)
			if err != nil {
				return err
			}

			switch decoded.Kind {
			case coretask.OutputKindActivityInvocationOutput:
				if ws := resCtx.TaskExecutionContext().Workspace; ws != nil && ws.ScopeID != "" && resCtx.Options.Mode != template.ModeValidate && decoded.Activity.WorkspaceScopeID != ws.ScopeID {
					return fmt.Errorf("activity result belongs to workspace %q, expected %q", decoded.Activity.WorkspaceScopeID, ws.ScopeID)
				}
				if configWrite && resCtx.Options.Mode != template.ModeValidate {
					if decoded.Activity.Continuation != nil || decoded.Activity.NextTask != "" || len(decoded.Activity.FailureAttrs) > 0 {
						return fmt.Errorf("invalid job_config_set terminal outcome")
					}
					change, err := configChangeFromOutcome(outputData)
					if err != nil {
						return err
					}
					ctx.JobConfig.Apply(change)
				}
				if marker := decoded.Activity.Continuation; marker != nil {
					if extensionRequest == nil || decoded.Activity.NextTask != "" || len(decoded.Activity.OpOutput) != 0 || len(decoded.Activity.ArtifactRefs) != 0 || continuationCount == ^uint64(0) {
						return continuationInfrastructure(fmt.Errorf("invalid extension EAGAIN task result"))
					}
					continuationCount++
					invocation, err := workerops.ReadContinuation(ctx.JobContext.Context(), out, *marker, ctx.GetJobKey(), continuationCount, *gitstate.NewGlobalGitTaskContext(resCtx.TaskExecutionContext()), resCtx.EffectiveConst)
					if err != nil {
						return continuationInfrastructure(err)
					}
					if ctx.ContinuationRoute != nil {
						if err := ctx.ContinuationRoute(ctx.JobContext, invocation.Continuation.Inbox.TaskOrdinal); err != nil {
							return err
						}
					}
					if _, err := workflow.ValueCall(ctx.JobContext, extensionEagainWaitType, extensionEagainWaitType, jobdb.RunPolicy{}, struct{ Count uint64 }{continuationCount}); err != nil {
						return err
					}
					if err := ctx.JobContext.Context().Err(); err != nil {
						return err
					}
					continuation = &invocation
					i--
					continue
				}
				continuation = nil
				resCtx.UpdateGitState(decoded.Activity.GitResult)
				if decoded.Activity.Execution != nil && ctx.UpdateExecution != nil {
					if err := ctx.UpdateExecution(*decoded.Activity.Execution); err != nil {
						return err
					}
				}
				handoff, err := recipeops.ValidateReplacementRoute(op, taskType, decoded.Activity.NextTask, stepInput, decoded.Activity.OpOutput)
				if err != nil {
					return err
				}
				stepInput = decoded.Activity.OpOutput
				if !handoff {
					ordinarySteps++
					for _, step := range executionSteps {
						if taskType == taskPrefix+":"+step.Name {
							stepInput = normalizeOpOutput(step.OutputType, stepInput)
							break
						}
					}
				}
				if taskPrefix == "input" && i == 0 && decoded.Activity.NextTask != "" {
					initialStepInput = map[string]interface{}{"form": decoded.Activity.OpOutput, "if_unanswered": decoded.Activity.OpOutput["fallback"]}
				}
				var mergeErr error
				stepJobs, mergeErr = workerops.MergeStartedJobs(stepJobs, decoded.Activity.Jobs)
				if mergeErr != nil {
					return mergeErr
				}
				if decoded.Activity.NextTask == "" {
					outputArtifacts, err := out.GetArtifacts()
					if err != nil {
						return err
					}
					resCtx.RememberArtifacts(outputArtifacts)
					stepOutputArtifacts = append([]jobdb.Artifact(nil), outputArtifacts...)
					stepArtifacts = mergeArtifactRefs(artifactsToMap(outputArtifacts), decoded.Activity.ArtifactRefs)
					done = true
				} else {
					taskType = decoded.Activity.NextTask
					taskAlternate = decoded.Activity.NextTaskAlternate
				}
				break

			default:
				return fmt.Errorf("unsupported task output kind: %q", decoded.Kind)
			}
		}
		if done {
			break
		}
		if ordinarySteps >= 64 {
			return fmt.Errorf("op %s exceeded the 64-step limit", op)
		}
	}
	if taskPrefix == "input" {
		normalizedOutput, err := formdefaults.NormalizeOutputMap(initialStepInput, stepInput)
		if err != nil {
			return err
		}
		stepInput = normalizedOutput
	}
	return completeNodeScope(ctx, resCtx, template.ExecutionOutput{Outputs: stepInput, ArtifactRefs: stepArtifacts, Artifacts: stepOutputArtifacts, Jobs: stepJobs})
}

func frozenChildWaitCommandPrior(taskType string, input map[string]any) map[string]any {
	switch taskType {
	case "recipes.run_and_wait:await":
		if _, exists := input["goal_ids"]; exists {
			return input
		}
		prior := maps.Clone(input)
		prior["goal_ids"] = []any{}
		return prior
	case "recipe.run_and_get_result:finish":
		prior := maps.Clone(input)
		if _, exists := prior["goal_id"]; !exists {
			prior["goal_id"] = ""
		}
		return prior
	default:
		return input
	}
}

func (d DefaultRecipeExecutor) innerSequence(ctx workflow.Context, parentCtx *template.ResolutionContext, metadata recipe.NodeMetadata, outputTemplate map[string]interface{}, sequence []recipe.Node, inheritRootStatus bool) error {
	// Create resolution context for this sequence
	var resolvedInputs map[string]interface{}
	var err error
	if metadata.Internal != nil && metadata.Internal.BoundInputs != nil {
		resolvedInputs = metadata.Internal.BoundInputs
	} else {
		resolvedInputs, err = parentCtx.ResolveCompositeInputs(metadata.Inputs)
		if err != nil {
			return fmt.Errorf("failed to resolve sequence inputs: %w", err)
		}
		resolvedInputs, err = prepareCompositeInputs(metadata, resolvedInputs)
		if err != nil {
			return fmt.Errorf("sequence inputs do not match schema. %w", err)
		}
	}

	resCtx, err := parentCtx.NewChildContext(template.ScopeSequence, metadata, "", resolvedInputs)
	if err != nil {
		return fmt.Errorf("failed to create resolution context: %w", err)
	}
	if ctx.ScopeState != nil {
		ctx.ScopeState(resCtx)
	}
	if err := resCtx.ResolveVars(metadata.Vars); err != nil {
		return fmt.Errorf("failed to resolve sequence vars: %w", err)
	}
	if err := resCtx.ResolveExecutionNeeds(metadata.ExecutionNeeds); err != nil {
		return err
	}
	if handled, err := runIncludeMock(ctx, parentCtx, resCtx, metadata, resolvedInputs); handled {
		return err
	}
	if err := seedSequencePlaceholders(resCtx, sequence); err != nil {
		return err
	}

	childContext := ctx
	if ctx.RecordStatus != nil && isIncludeWrapper(metadata, sequence) {
		childContext.InlineRootStatus = func(status workflow.CompletionStatus) {
			if inheritRootStatus && ctx.ScopeStatus != nil {
				ctx.ScopeStatus(status)
			}
		}
	}
	for index, node := range sequence {
		// Execute the node
		err := d.self().ExecuteNode(childContext.WithPackageAdviceStep(workflow.PackageAdviceStep{SequenceIndex: index}), resCtx, &node)
		if isExecutionControlError(err) {
			return err
		}
		if err != nil {
			var routeErr *catchRouteError
			if errors.As(err, &routeErr) {
				return routeErr
			}
			failure, ok := failureFromError(err)
			if !ok {
				failure = normalizeRuntimeFailure(err, resCtx, metadata, recipe.FailureNodeSequence, "")
			}
			return newRecipeFailureError(failure, err)
		}
	}

	outputs, err := resCtx.ResolveMap(outputTemplate)
	if err != nil {
		return fmt.Errorf("failed to resolve sequence outputs: %w", err)
	}
	if err := validateExpectedOutputs(metadata.ExpectOutputs, outputs); err != nil {
		return err
	}

	// add resolved output to parent context.
	return completeNodeScope(ctx, resCtx, template.ExecutionOutput{Outputs: outputs, ArtifactRefs: lastSequenceArtifacts(resCtx, sequence), Artifacts: resCtx.GetLastArtifacts()})
}

func (d DefaultRecipeExecutor) ExecuteSequence(ctx workflow.Context, rCtx *template.ResolutionContext, metadata recipe.NodeMetadata, outputTemplate map[string]interface{}, sequence []recipe.Node) error {
	inheritRootStatus := isIncludeWrapper(metadata, sequence) && metadata.Status == nil
	if inheritRootStatus {
		metadata.Status = sequence[0].GetMetadata().Status
	}
	return executeNodeScope(ctx, rCtx, metadata, template.ScopeSequence, "", func(inner workflow.Context, state *template.ResolutionContext, meta recipe.NodeMetadata) error {
		if meta.Workspace != nil {
			return withNodeWorkspace(inner, state, meta, func(inner workflow.Context, state *template.ResolutionContext, meta recipe.NodeMetadata) error {
				return d.innerSequence(inner, state, meta, outputTemplate, sequence, inheritRootStatus)
			})
		}
		return d.innerSequence(inner, state, meta, outputTemplate, sequence, inheritRootStatus)
	})
}

func isIncludeWrapper(meta recipe.NodeMetadata, sequence []recipe.Node) bool {
	return meta.Internal != nil && meta.Internal.Inline != nil && len(sequence) == 1
}

func effectiveOpTimeout(metadata recipe.NodeMetadata, registeredOp ops.RegisterableOp) time.Duration {
	if metadata.Timeout > 0 {
		return time.Duration(metadata.Timeout)
	}
	if registeredOp == nil {
		return 0
	}
	return registeredOp.GetMetadata().DefaultTimeout
}
