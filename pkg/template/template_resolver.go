package template

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/colony-2/c2j/pkg/jobsemantics"

	recipeartifacts "github.com/colony-2/c2j/pkg/artifacts"
	"github.com/colony-2/c2j/pkg/contextual"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/gitprofile"
	"github.com/colony-2/c2j/pkg/grouping"
	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/c2j/pkg/metrics"
	"github.com/colony-2/c2j/pkg/permissions"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/template/funcregistry"
	"github.com/colony-2/c2j/pkg/toolenv"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/ext"
	exprpb "google.golang.org/genproto/googleapis/api/expr/v1alpha1"
)

// ScopeType defines resolver scope kinds.
type ScopeType string

const (
	ScopeRecipe       ScopeType = "recipe"
	ScopeSequence     ScopeType = "sequence"
	ScopeStateMachine ScopeType = "state_machine"
	ScopeState        ScopeType = "state"
	ScopeOp           ScopeType = "op"
)

// templateData is the root context for both Go templates and CEL
type templateData struct {
	ContainerInputs map[string]interface{}          `json:"container_inputs"` // ContainerInputs map if this is a sequence or state machine.
	Sequence        map[string]StepOutput           `json:"sequence"`         // Sibling nodes in sequence
	Parallel        map[string]StepOutput           `json:"parallel,omitempty"`
	States          map[string]StepOutput           `json:"states"`            // Completed states in state machine
	Vars            map[string]interface{}          `json:"vars"`              // Scoped computed values
	Outputs         map[string]interface{}          `json:"outputs"`           // Current source outputs for transition evaluation/payloads.
	Transition      TransitionData                  `json:"transition"`        // Transition metadata visible to a target state invocation.
	Failure         *recipe.RuntimeFailure          `json:"failure,omitempty"` // Runtime failure visible while catch clauses render.
	Scope           ScopeMetadata                   `json:"scope"`             // Execution metadata
	Context         contextual.TaskExecutionContext `json:"context"`           // Execution context (typed)
	Locals          map[string]interface{}          `json:"locals,omitempty"`  // Per-render locals such as child_group item/index.
}

type StepOutput = contextual.StepOutput

// RunOutput represents a single execution run
type RunOutput = contextual.RunOutput

// ScopeMetadata contains execution context metadata
type ScopeMetadata struct {
	Metrics     metrics.Snapshot `json:"metrics"`
	ExecutionID string           `json:"execution_id"`
	Timestamp   time.Time        `json:"timestamp"`
	// Note: No attempts/runs counter - ambiguous which level
}

// ResolutionContext represents template resolution context
type ResolutionContext struct {
	Permissions  permissions.State
	GitProfile   gitprofile.Selection
	allowSecrets bool
	ToolScopes   []toolenv.Scope
	// ExecutionNeeds is lexical same-job state, never a persistent job override.
	ExecutionNeeds    execution.Requirements
	commitContext     *contextual.GitCommitContext
	workspaceBase     *contextual.GitBaseContext
	workspaceCounters map[string]int64
	workspaceCaller   *ResolutionContext

	// Scope type: "root", "sequence", "state_machine", "state"
	ScopeType ScopeType
	Options   ResolutionOptions
	// EffectiveConst is inherited down the node tree and prevents git state advancement.
	EffectiveConst bool

	scopeId string

	// Parent context (nil for root)
	Parent *ResolutionContext

	// Template data for current scope
	TemplateData templateData

	// CEL environment for when expressions
	CELEnv *cel.Env

	CurrentRunID string // Track current run for this scope

	completion  *completionPosition
	metricScope *metrics.View

	tracker *invocationTracker

	lastExecution    map[string]interface{}
	lastArtifacts    []jobdb.Artifact
	lastArtifactRefs []recipeartifacts.Ref
	lastJobs         jobcontext.StartedJobsContext
	artifactCache    map[string]jobdb.Artifact

	// evaluationContext is lexical runtime state, never recipe or task data.
	evaluationContext context.Context
}

func (rc *ResolutionContext) UpdateGitState(commit contextual.GitCommitContext) {
	rc.commitContext.ParentRef = commit.ParentRef
	rc.commitContext.ParentHash = commit.ParentHash
	rc.commitContext.PersistHash = commit.PersistHash
}

func (rc *ResolutionContext) GetGitCommitContext() contextual.GitCommitContext {
	return *rc.commitContext
}

// NewRecipeResolutionContext creates a new resolution context for a recipe
func NewRecipeResolutionContext(commitContext *contextual.GitCommitContext, recipeInputs map[string]interface{}, execCtx contextual.JobContext, opts ...ResolutionOptions) (*ResolutionContext, error) {
	tracker := newInvocationTracker()
	if execCtx.Workspace == nil {
		execCtx.Workspace = &contextual.WorkspaceContext{Cell: execCtx.Workflow.CellName}
	}

	options := DefaultResolutionOptions()
	if len(opts) > 0 {
		options = opts[0]
	}
	// Default builtin set if caller did not supply CEL options.
	if options.CELOptionsProvider == nil {
		builder := funcregistry.NewBuilder().WithDefaults()
		options.CELOptionsProvider = builder
	}

	return newResolutionContext(commitContext, tracker, ScopeRecipe, "", recipeInputs, execCtx, options, nil)
}

func newResolutionContext(commitContext *contextual.GitCommitContext, tracker *invocationTracker, scopeType ScopeType, scopeId string, containerInputs map[string]interface{}, execCtx contextual.JobContext, options ResolutionOptions, evaluationContext context.Context) (*ResolutionContext, error) {
	rc := &ResolutionContext{
		evaluationContext: evaluationContext,
		completion:        &completionPosition{},
		GitProfile:        execCtx.GitProfile,
		commitContext:     commitContext,
		ScopeType:         scopeType,
		Options:           options,
		tracker:           tracker,
		scopeId:           scopeId,
		metricScope:       options.MetricsScope,
		TemplateData: templateData{

			ContainerInputs: containerInputs,
			Sequence:        make(map[string]StepOutput),
			States:          make(map[string]StepOutput),
			Vars:            make(map[string]interface{}),
			Outputs:         make(map[string]interface{}),
			Transition:      EmptyTransitionData(),
			Scope: ScopeMetadata{
				ExecutionID: generateExecutionID(),
				Timestamp:   time.Now(),
			},
			Context: contextual.NewTaskExecutionContext(execCtx, contextual.TaskContext{
				Invocation: tracker.nextInvocation(),
				GitCommit:  commitContext,
			}),
			Locals: make(map[string]interface{}),
		},
		artifactCache:     make(map[string]jobdb.Artifact),
		workspaceCounters: make(map[string]int64),
	}

	if execCtx.Workspace != nil && execCtx.Workspace.ScopeID != "" {
		base := execCtx.GitBase
		rc.workspaceBase = &base
	}

	return rc.initializeCEL()
}

func (rc *ResolutionContext) initializeCEL() (*ResolutionContext, error) {
	options := rc.Options
	// Initialize CEL environment
	// Note: We use a custom type adapter to properly handle Go struct embedding
	// CEL doesn't natively understand Go's anonymous struct fields, so we need to
	// provide a flattened view that matches JSON serialization behavior
	baseOpts := []cel.EnvOption{
		cel.OptionalTypes(),
		cel.Variable("inputs", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("sequence", cel.MapType(cel.StringType, cel.MapType(cel.StringType, cel.DynType))),
		cel.Variable("parallel", cel.MapType(cel.StringType, cel.MapType(cel.StringType, cel.DynType))),
		cel.Variable("states", cel.MapType(cel.StringType, cel.MapType(cel.StringType, cel.DynType))),
		cel.Variable("vars", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("outputs", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("transition", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("failure", cel.ObjectType("recipe.RuntimeFailure")),
		cel.Variable("scope", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("context", cel.ObjectType("contextual.TaskExecutionContext")),
		cel.Variable("item", cel.DynType),
		cel.Variable("index", cel.DynType),
		ext.NativeTypes(
			reflect.TypeOf(StepOutput{}),
			reflect.TypeOf(RunOutput{}),
			reflect.TypeOf(contextual.TaskExecutionContext{}),
			reflect.TypeOf(contextual.JobContext{}),
			reflect.TypeOf(grouping.Context{}),
			reflect.TypeOf(grouping.Contribution{}),
			reflect.TypeOf(contextual.TaskContext{}),
			reflect.TypeOf(contextual.EnvironmentContext{}),
			reflect.TypeOf(contextual.WorkflowContext{}),
			reflect.TypeOf(contextual.GitBaseContext{}),
			reflect.TypeOf(contextual.WorkspaceContext{}),
			reflect.TypeOf(contextual.GitCommitContext{}),
			reflect.TypeOf(contextual.Invocation{}),
			reflect.TypeOf(recipe.RuntimeFailure{}),
			reflect.TypeOf(recipe.FailureNode{}),
			reflect.TypeOf(recipe.FailureTiming{}),
			reflect.TypeOf(recipe.FailureTask{}),
			reflect.TypeOf(recipeartifacts.Ref{}),
			reflect.TypeOf(recipeartifacts.StoredRef{}),
			reflect.TypeOf(recipeartifacts.ExternalRef{}),
			reflect.TypeOf(jobdb.ArtifactKey{}),
			ext.ParseStructTag("json"),
		),
	}

	// Allow provider to contribute type options before env creation.
	if options.CELOptionsProvider != nil {
		if typeOpts := options.CELOptionsProvider.TypeOptions(); len(typeOpts) > 0 {
			baseOpts = append(baseOpts, typeOpts...)
		}
	}

	env, err := cel.NewEnv(baseOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create CEL environment: %w", err)
	}
	adapter := newResolutionTypeAdapter(env.CELTypeAdapter(), options)
	env, err = cel.CustomTypeProvider(metricTypeProvider{failureTypeProvider{env.CELTypeProvider()}})(env)
	if err != nil {
		return nil, fmt.Errorf("failed to configure failure attributes: %w", err)
	}
	env, err = cel.CustomTypeAdapter(adapter)(env)
	if err != nil {
		return nil, fmt.Errorf("failed to configure CEL adapter: %w", err)
	}

	// Inject registry-provided options (default or caller supplied)
	var extraOpts []cel.EnvOption
	if options.CELOptionsProvider != nil {
		type contextualProvider interface {
			FunctionOptionsWithContext(types.Adapter, funcregistry.ContextProvider) ([]cel.EnvOption, error)
		}
		ctxProvider := func() contextual.TaskExecutionContext {
			return rc.templateExecutionContext()
		}
		if cp, ok := options.CELOptionsProvider.(interface {
			FunctionOptionsWithRuntimeContext(types.Adapter, funcregistry.ContextProvider, context.Context) ([]cel.EnvOption, error)
		}); ok && rc.evaluationContext != nil {
			extraOpts, err = cp.FunctionOptionsWithRuntimeContext(adapter, ctxProvider, rc.evaluationContext)
		} else if cp, ok := options.CELOptionsProvider.(contextualProvider); ok {
			extraOpts, err = cp.FunctionOptionsWithContext(adapter, ctxProvider)
		} else {
			extraOpts, err = options.CELOptionsProvider.FunctionOptions(adapter)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to get CEL options: %w", err)
		}
	}
	extraOpts = append(extraOpts, rc.stateLookupEnvOptions(adapter)...)
	if len(extraOpts) > 0 {
		env, err = env.Extend(extraOpts...)
		if err != nil {
			return nil, fmt.Errorf("failed to extend CEL env: %w", err)
		}
	}
	rc.CELEnv = env
	rc.ensureContextBackfill()

	return rc, nil
}

func (rc *ResolutionContext) TaskExecutionContext() contextual.TaskExecutionContext {
	rc.syncWorkspace()
	rc.TemplateData.Context.GitTask.Execution = contextual.GitExecutionReferences{BaseHash: contextual.GitExecutionBaseSentinel, HeadHash: contextual.GitExecutionHeadSentinel}
	rc.TemplateData.Context.Metrics = rc.Options.MetricsJob.Snapshot()
	return rc.TemplateData.Context
}

func (rc *ResolutionContext) templateExecutionContext() contextual.TaskExecutionContext {
	current := rc.TaskExecutionContext()
	current.Workflow = current.Workflow.Live()
	return current
}

func jsonParseEnvOption(adapter types.Adapter) cel.EnvOption {
	return cel.Function(
		"json_parse",
		cel.Overload(
			"json_parse_dyn",
			[]*cel.Type{cel.DynType},
			cel.DynType,
			cel.UnaryBinding(jsonParseBinding(adapter)),
		),
	)
}

func jsonParseBinding(adapter types.Adapter) func(ref.Val) ref.Val {
	return func(value ref.Val) ref.Val {
		if value == nil {
			return types.NewErr("json_parse: expected string")
		}

		raw, ok := value.(types.String)
		if !ok {
			strValue, ok := value.Value().(string)
			if !ok {
				return types.NewErr("json_parse: expected string")
			}
			raw = types.String(strValue)
		}

		input := string(raw)
		if strings.TrimSpace(input) == "" {
			return types.NewErr("json_parse: expected string")
		}

		var decoded interface{}
		if err := json.Unmarshal([]byte(input), &decoded); err != nil {
			return types.NewErr("json_parse: invalid JSON: %v", err)
		}

		return adapter.NativeToValue(decoded)
	}
}

func scopeId(meta recipe.NodeMetadata, fallback string, scopeType ScopeType) string {
	if meta.ID != "" {
		return meta.ID
	} else if fallback != "" {
		return fallback
	} else {
		switch scopeType {
		case ScopeOp:
			return "op"
		case ScopeState:
			return "state"
		case ScopeRecipe:
			return "recipe"
		case ScopeStateMachine:
			return "state_machine"
		case ScopeSequence:
			return "sequence"
		default:
			panic(fmt.Sprintf("invalid scope type: %s", scopeType))
		}
	}
}

// ScopeID exposes the internal scope id logic for validation pre-seeding.
func ScopeID(meta recipe.NodeMetadata, fallback string, scopeType ScopeType) string {
	return scopeId(meta, fallback, scopeType)
}

// NewChildContext creates a child resolution context
func (rc *ResolutionContext) NewChildContext(scopeType ScopeType, metadata recipe.NodeMetadata, fallback string, inputs map[string]interface{}) (*ResolutionContext, error) {
	switch scopeType {
	case ScopeRecipe, ScopeSequence, ScopeStateMachine:
		if inputs == nil {
			return nil, fmt.Errorf("inputs cannot be nil for root or sequence scope")
		}
	default:
		if inputs != nil {
			return nil, fmt.Errorf("inputs cannot be set for state or op scope")
		}
	}

	scopeId := scopeId(metadata, fallback, scopeType)
	options := rc.Options
	if scopeType != ScopeState && metadata.Internal != nil && metadata.Internal.CELProvider != nil {
		options.CELOptionsProvider = metadata.Internal.CELProvider
	}
	child, err := newResolutionContext(rc.commitContext, rc.tracker.child(scopeId), scopeType, scopeId, inputs, rc.TaskExecutionContext().JobContext(), options, rc.evaluationContext)
	if err != nil {
		return nil, err
	}
	child.EffectiveConst = rc.EffectiveConst || metadata.Const
	child.GitProfile = rc.GitProfile
	child.Permissions = rc.Permissions
	if scopeType != ScopeState && metadata.Internal != nil && metadata.Internal.Inline != nil {
		inline := metadata.Internal.Inline
		if metadata.Internal.HookSourceRepo != "" {
			child.TemplateData.Context.RecipeSource.Repo = metadata.Internal.HookSourceRepo
			child.TemplateData.Context.RecipeSource.Ref = metadata.Internal.HookSourceRef
		}
		if metadata.Internal.HookAuthority != nil {
			child.Permissions = *metadata.Internal.HookAuthority
		} else {
			child.Permissions, err = rc.Permissions.EnterInclude(metadata.Perms, inline.PermissionBoundary, inline.TrustedSource)
		}
		if err != nil {
			return nil, err
		}
	}
	child.ExecutionNeeds = execution.Overlay(rc.ExecutionNeeds, execution.Requirements{})
	child.ToolScopes = append([]toolenv.Scope(nil), rc.ToolScopes...)
	if metadata.Internal != nil && metadata.Internal.Inline != nil && metadata.Internal.Inline.Execution != nil {
		if declaration := metadata.Internal.Inline.Execution; len(declaration.Packages) > 0 || declaration.Python != nil {
			child.ToolScopes = append(child.ToolScopes, toolenv.Scope{ID: "include:" + metadata.Internal.Inline.CallsitePath, Packages: declaration.Packages, Python: execution.ChoosePython(nil, declaration.Python), Literal: metadata.Internal.Inline.LiteralPackages})
		}
	}
	child.TemplateData.Vars = rc.TemplateData.Vars
	child.TemplateData.Transition = rc.TemplateData.Transition
	child.TemplateData.Failure = rc.TemplateData.Failure
	child.TemplateData.Locals = rc.TemplateData.Locals
	child.TemplateData.Context.InlineStack = cloneInlineStack(rc.TemplateData.Context.InlineStack)
	if metadata.Internal != nil && metadata.Internal.Inline != nil {
		child.TemplateData.Context.InlineStack = append(child.TemplateData.Context.InlineStack, inlineBoundaryFrame(metadata.Internal.Inline, child.TemplateData.Context.Invocation.NodePath))
	}

	// copy items from parents based on scope.
	switch scopeType {
	case ScopeRecipe, ScopeStateMachine:
		// new scope, copy nothing down.

	case ScopeSequence:
		// new scope, copy nothing down.

	case ScopeState:
		// child state can see the whole state machine's state and the state machine inputs.
		// containers are not cloned because we want to be able to add to them and have parent context see where appropriate.
		child.TemplateData.ContainerInputs = rc.TemplateData.ContainerInputs
		child.TemplateData.States = rc.TemplateData.States
	case ScopeOp:
		// op can see their container's inputs as well as states and sequences of their container.
		// containers are not cloned because we want to be able to add to them and have parent context see where appropriate.
		child.TemplateData.ContainerInputs = rc.TemplateData.ContainerInputs
		child.TemplateData.States = rc.TemplateData.States
		child.TemplateData.Sequence = rc.TemplateData.Sequence
	}

	child.Parent = rc
	child.workspaceBase = rc.workspaceBase
	child.workspaceCounters = rc.workspaceCounters
	rc.ensureContextBackfill()
	return child, nil
}

func inlineBoundaryFrame(inline *recipe.InlineInclusionMetadata, boundaryNodePath string) contextual.InlineBoundaryFrame {
	if inline == nil {
		return contextual.InlineBoundaryFrame{}
	}
	return contextual.InlineBoundaryFrame{
		CallsitePath:      inline.CallsitePath,
		BoundaryNodePath:  boundaryNodePath,
		RecipeID:          inline.RecipeID,
		RecipeVersion:     inline.RecipeVersion,
		SourceKind:        inline.Source.SourceKind,
		SubmittedSelector: inline.Source.SubmittedSelector,
		ResolvedSelector:  inline.Source.ResolvedSelector,
		ResolvedCommit:    inline.Source.ResolvedCommit,
		ContentSHA256:     inline.ContentSHA256,
	}
}

func cloneInlineStack(in []contextual.InlineBoundaryFrame) []contextual.InlineBoundaryFrame {
	if len(in) == 0 {
		return nil
	}
	out := make([]contextual.InlineBoundaryFrame, len(in))
	copy(out, in)
	return out
}

func (rc *ResolutionContext) WithFailure(f *recipe.RuntimeFailure) *ResolutionContext {
	if rc == nil {
		return nil
	}
	out := *rc
	out.TemplateData = rc.TemplateData
	out.TemplateData.Failure = f
	return &out
}

func (rc *ResolutionContext) WithLocals(locals map[string]interface{}) *ResolutionContext {
	if rc == nil {
		return nil
	}
	out := *rc
	out.TemplateData = rc.TemplateData
	out.TemplateData.Locals = make(map[string]interface{}, len(rc.TemplateData.Locals)+len(locals))
	for key, value := range rc.TemplateData.Locals {
		out.TemplateData.Locals[key] = value
	}
	for key, value := range locals {
		out.TemplateData.Locals[key] = value
	}
	return &out
}

// ensureContextBackfill keeps the template data context initialized even when callers omit it.
func (rc *ResolutionContext) ensureContextBackfill() {
	if rc.TemplateData.Sequence == nil {
		rc.TemplateData.Sequence = make(map[string]StepOutput)
	}
	if rc.TemplateData.States == nil {
		rc.TemplateData.States = make(map[string]StepOutput)
	}
	if rc.TemplateData.ContainerInputs == nil {
		rc.TemplateData.ContainerInputs = make(map[string]interface{})
	}
	if rc.TemplateData.Vars == nil {
		rc.TemplateData.Vars = make(map[string]interface{})
	}
	if rc.TemplateData.Outputs == nil {
		rc.TemplateData.Outputs = make(map[string]interface{})
	}
	if rc.TemplateData.Transition.Payload == nil {
		rc.TemplateData.Transition.Payload = make(map[string]interface{})
	}
	if rc.TemplateData.Locals == nil {
		rc.TemplateData.Locals = make(map[string]interface{})
	}
}

func (rc *ResolutionContext) ResolveMap(input map[string]interface{}) (map[string]interface{}, error) {
	resolved := make(map[string]interface{})
	for key, value := range input {
		resolvedValue, err := rc.resolveValue(value)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve input '%s': %w", key, err)
		}
		resolved[key] = resolvedValue
	}
	return resolved, nil
}

// resolveTemplate handles expression evaluation using CEL with interpolation support
func (rc *ResolutionContext) resolveTemplate(expr string) (interface{}, error) {
	// Use the new interpolation mode by default for backward compatibility
	return rc.interpolateString(expr, ModeInterpolation)
}

// EvaluateCEL handles pure CEL evaluation for when conditions
func (rc *ResolutionContext) EvaluateCEL(expr string) (bool, error) {
	if expr == "" || strings.ToLower(expr) == "true" {
		return true, nil
	}

	out, err := rc.evaluateCELExpression(expr)
	if err != nil {
		return false, err
	}
	boolOut, ok := out.(bool)
	if !ok {
		return false, fmt.Errorf("CEL expression did not return bool")
	}
	return boolOut, nil
}

func (rc *ResolutionContext) evaluateCELExpression(expr string) (any, error) {
	value, err := rc.evaluateCELValue(expr)
	if err != nil {
		return nil, err
	}
	return nativeTemplateResult(value), nil
}

// evaluateCELValue retains the CEL value until the caller has inspected its type.
func (rc *ResolutionContext) evaluateCELValue(expr string) (any, error) {
	if err := jobsemantics.CheckExpression(expr); err != nil {
		return nil, fmt.Errorf("failed to compile CEL expression: %w", err)
	}
	// Handle empty expressions
	if expr == "" {
		return "", nil
	}
	if rc.Options.ClampSliceIndex {
		expr = clampNumericIndexes(expr)
	}

	ast, issues := rc.CELEnv.Compile(expr)
	if issues != nil && issues.Err() != nil {
		return nil, fmt.Errorf("failed to compile CEL expression: %w", issues.Err())
	}

	if err := rc.rejectSecretCEL(ast.Expr()); err != nil {
		return nil, err
	}

	// In validate mode avoid executing user functions; if any are present, return a placeholder.
	if rc.Options.Mode == ModeValidate && hasForbiddenCalls(ast.Expr()) {
		if ast.OutputType().TypeName() == types.OptionalType.TypeName() {
			return types.OptionalNone, nil
		}
		return placeholderFromCELType(ast.OutputType()), nil
	}

	var programOptions []cel.ProgramOption
	if rc.evaluationContext != nil {
		if err := rc.evaluationContext.Err(); err != nil {
			return nil, err
		}
		programOptions = append(programOptions, cel.InterruptCheckFrequency(100))
	}
	program, err := rc.CELEnv.Program(ast, programOptions...)
	if err != nil {
		return nil, fmt.Errorf("failed to create CEL program: %w", err)
	}

	// Pass templateData fields as CEL variables with native types
	activation := map[string]interface{}{
		"inputs":     rc.TemplateData.ContainerInputs,
		"sequence":   rc.celSequenceValue(),
		"parallel":   rc.celParallelValue(),
		"states":     rc.celStatesValue(),
		"vars":       rc.TemplateData.Vars,
		"outputs":    rc.TemplateData.Outputs,
		"transition": rc.TemplateData.Transition.AsMap(),
		"failure":    rc.TemplateData.Failure,
		"scope":      rc.scopeMetadata(),
		"context":    rc.templateExecutionContext(),
		"item":       rc.localValue("item"),
		"index":      rc.localValue("index"),
	}
	var result ref.Val
	if rc.evaluationContext != nil {
		result, _, err = program.ContextEval(rc.evaluationContext, activation)
	} else {
		result, _, err = program.Eval(activation)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate CEL expression: %w", err)
	}

	return result, nil
}

// resolveValue recursively resolves templates in a value (uses interpolation mode by default)
func (rc *ResolutionContext) resolveValue(value interface{}) (interface{}, error) {
	return rc.ResolveValueWithMode(value, ModeInterpolation)
}

func (rc *ResolutionContext) localValue(key string) interface{} {
	if rc == nil || rc.TemplateData.Locals == nil {
		return nil
	}
	return rc.TemplateData.Locals[key]
}

func (rc *ResolutionContext) AddExecution(output map[string]interface{}) error {
	return rc.AddExecutionWithArtifacts(output, nil)
}

func (rc *ResolutionContext) AddExecutionWithArtifactData(output map[string]interface{}, artifactRefs map[string]recipeartifacts.Ref, artifacts []jobdb.Artifact) error {
	return rc.AddExecutionWithContextData(output, artifactRefs, artifacts, jobcontext.StartedJobsContext{})
}

func (rc *ResolutionContext) AddExecutionWithContextData(output map[string]interface{}, artifactRefs map[string]recipeartifacts.Ref, artifacts []jobdb.Artifact, jobs jobcontext.StartedJobsContext) error {
	return rc.PublishExecution(ExecutionOutput{Outputs: output, ArtifactRefs: artifactRefs, Artifacts: artifacts, Jobs: jobs})
}

func (rc *ResolutionContext) appendExecution(output map[string]interface{}, artifactRefs map[string]recipeartifacts.Ref, artifacts []jobdb.Artifact, jobs jobcontext.StartedJobsContext) {
	rc.lastExecution = output
	if artifactRefs == nil {
		artifactRefs = map[string]recipeartifacts.Ref{}
	}
	if len(artifacts) > 0 {
		rc.RememberArtifacts(artifacts)
	}

	refList := make([]recipeartifacts.Ref, 0, len(artifactRefs))
	capHint := len(artifactRefs)
	if len(artifacts) > capHint {
		capHint = len(artifacts)
	}
	artList := make([]jobdb.Artifact, 0, capHint)
	for _, artifactRef := range artifactRefs {
		refList = append(refList, artifactRef)
	}
	if len(artifacts) > 0 {
		artList = append(artList, artifacts...)
	} else {
		for _, artifactRef := range artifactRefs {
			if key, ok := artifactRef.StoredKey(); ok {
				if artifact, found := rc.artifactCache[recipeartifacts.NewStoredRef(key).Identity()]; found {
					artList = append(artList, artifact)
				}
			}
		}
	}
	rc.lastArtifactRefs = refList
	rc.lastArtifacts = artList
	rc.lastJobs = jobs

	var container map[string]StepOutput
	key := rc.scopeId

	switch rc.ScopeType {
	case ScopeSequence, ScopeStateMachine:
		if rc.Parent == nil {
			switch rc.ScopeType {
			case ScopeSequence:
				container = rc.TemplateData.Sequence
			case ScopeStateMachine:
				container = rc.TemplateData.States
			}
			break
		}
		rc.Parent.lastExecution = output
		rc.Parent.lastArtifactRefs = refList
		rc.Parent.lastArtifacts = artList
		rc.Parent.lastJobs = jobs
		switch rc.Parent.ScopeType {
		case ScopeRecipe:
			return
		case ScopeSequence:
			container = rc.Parent.TemplateData.Sequence
			key = rc.scopeId
		case ScopeStateMachine:
			container = rc.Parent.TemplateData.States
			key = rc.scopeId
		case ScopeState:
			container = rc.Parent.TemplateData.States
			key = rc.Parent.scopeId
		default:
			panic(fmt.Sprintf("invalid parent scope type: %s", rc.Parent.ScopeType))
		}
	case ScopeState:
		container = rc.TemplateData.States
	case ScopeRecipe:
		return
	case ScopeOp:
		switch rc.Parent.ScopeType {
		case ScopeSequence:
			container = rc.TemplateData.Sequence
			rc.Parent.lastExecution = output
			rc.Parent.lastArtifactRefs = refList
			rc.Parent.lastArtifacts = artList
			rc.Parent.lastJobs = jobs
		case ScopeStateMachine, ScopeState:
			container = rc.TemplateData.States
			rc.Parent.lastExecution = output
			rc.Parent.lastArtifactRefs = refList
			rc.Parent.lastArtifacts = artList
			rc.Parent.lastJobs = jobs
			if rc.Parent.ScopeType == ScopeState {
				key = rc.Parent.scopeId
			}
		case ScopeRecipe:
			rc.Parent.lastExecution = output
			rc.Parent.lastArtifactRefs = refList
			rc.Parent.lastArtifacts = artList
			rc.Parent.lastJobs = jobs
			return
		default:
			panic(fmt.Sprintf("invalid parent scope type: %s", rc.Parent.ScopeType))
		}
	default:
		panic(fmt.Sprintf("invalid parent scope type: %s", rc.Parent.ScopeType))
	}

	if existing, ok := container[key]; ok {
		existing.Runs = append(existing.Runs, RunOutput{
			Metrics:   existing.Metrics,
			Outputs:   existing.Outputs,
			Artifacts: existing.Artifacts,
			Jobs:      existing.Jobs,
			RunID:     generateRunID(),
			Timestamp: time.Now(),
		})
		existing.Metrics = rc.metricScope.Snapshot()
		existing.Outputs = output
		existing.Artifacts = artifactRefs
		existing.Jobs = jobs
		container[key] = existing
	} else {
		container[key] = StepOutput{
			Metrics:   rc.metricScope.Snapshot(),
			Outputs:   output,
			Artifacts: artifactRefs,
			Jobs:      jobs,
			Runs:      []RunOutput{},
		}
	}
}

func (rc *ResolutionContext) RememberArtifacts(artifacts []jobdb.Artifact) {
	for _, artifact := range artifacts {
		if artifact == nil {
			continue
		}
		key, err := artifact.ArtifactKey()
		if err != nil {
			continue
		}
		rc.artifactCache[recipeartifacts.NewStoredRef(key).Identity()] = artifact
	}
}

func (rc *ResolutionContext) AddExecutionWithArtifacts(output map[string]interface{}, artifactRefs map[string]recipeartifacts.Ref) error {
	return rc.AddExecutionWithArtifactData(output, artifactRefs, nil)
}

func (rc *ResolutionContext) GetLastExecution() map[string]interface{} {
	return rc.lastExecution
}

func (rc *ResolutionContext) GetLastArtifacts() []jobdb.Artifact {
	return rc.lastArtifacts
}

func (rc *ResolutionContext) GetLastArtifactRefs() []recipeartifacts.Ref {
	return rc.lastArtifactRefs
}

func (rc *ResolutionContext) GetLastJobs() jobcontext.StartedJobsContext {
	return rc.lastJobs
}

// validateTemplateReferences validates all template references before execution
func (rc *ResolutionContext) validateTemplateReferences(expr string) error {
	// Check if it's a template expression
	trimmed := strings.TrimSpace(expr)
	if !strings.HasPrefix(trimmed, "${{") || !strings.HasSuffix(trimmed, "}}") {
		return nil // Not a template
	}

	// Extract and validate the CEL expression
	innerExpr := strings.TrimSpace(trimmed[3 : len(trimmed)-2])
	return rc.validateCELExpression(innerExpr)
}

// validateCELExpression validates a CEL expression
func (rc *ResolutionContext) validateCELExpression(expr string) error {
	if expr == "" || strings.ToLower(expr) == "true" {
		return nil
	}

	_, issues := rc.CELEnv.Compile(expr)
	if issues != nil && issues.Err() != nil {
		return fmt.Errorf("invalid CEL expression: %w", issues.Err())
	}

	return nil
}

// embeddedStructAdapter is a custom CEL type adapter that handles Go struct embedding
// by flattening anonymous embedded fields to match JSON serialization behavior
type embeddedStructAdapter struct {
	types.Adapter
}

func newEmbeddedStructAdapter() *embeddedStructAdapter {
	return &embeddedStructAdapter{
		Adapter: types.DefaultTypeAdapter,
	}
}

func (a *embeddedStructAdapter) NativeToValue(value interface{}) ref.Val {
	// Check if this is a TaskExecutionContext that needs flattening
	if ctx, ok := value.(contextual.TaskExecutionContext); ok {
		// Convert to JSON and back to get the flattened structure
		data, err := json.Marshal(ctx)
		if err != nil {
			return types.NewErr("failed to marshal context: %v", err)
		}
		var flattened map[string]interface{}
		if err := json.Unmarshal(data, &flattened); err != nil {
			return types.NewErr("failed to unmarshal context: %v", err)
		}
		return a.Adapter.NativeToValue(flattened)
	}

	// For all other types, use the default adapter
	return a.Adapter.NativeToValue(value)
}

// Helper functions for ID generation
func generateExecutionID() string {
	return fmt.Sprintf("exec-%d", time.Now().UnixNano())
}

func generateRunID() string {
	return fmt.Sprintf("run-%d", time.Now().UnixNano())
}

// placeholderFromCELType returns a benign placeholder value for the given CEL type.
// It is used during validation to avoid executing CEL functions on synthetic data.
func placeholderFromCELType(t *types.Type) interface{} {
	if t == nil {
		return nil
	}

	switch t.Kind() {
	case types.NullTypeKind, types.DynKind:
		return nil
	case types.BoolKind:
		return false
	case types.IntKind, types.UintKind, types.DoubleKind:
		return 0
	case types.StringKind, types.BytesKind:
		return ""
	case types.ListKind:
		return []interface{}{}
	case types.MapKind:
		return map[string]interface{}{}
	case types.TypeKind, types.StructKind, types.AnyKind:
		return map[string]interface{}{}
	default:
		return nil
	}
}

var validationSafeCalls = map[string]struct{}{
	"state_exists":             {},
	"state_output":             {},
	"state_field":              {},
	"nonempty":                 {},
	"first_nonempty":           {},
	"failure_is":               {},
	"failure_message_contains": {},
	"failure_message_matches":  {},
	"failure_has_code":         {},
	"failure_originates_from":  {},
	"failure_root_cause":       {},
	"optional.of":              {},
	"optional.ofNonZeroValue":  {},
	"optional.none":            {},
	"orValue":                  {},
	"hasValue":                 {},
	"value":                    {},
}

// hasForbiddenCalls detects whether the expression contains function calls that should not
// be executed during validation (non-operator function calls).
func hasForbiddenCalls(expr *exprpb.Expr) bool {
	if expr == nil {
		return false
	}

	switch e := expr.ExprKind.(type) {
	case *exprpb.Expr_CallExpr:
		fn := e.CallExpr.Function
		// Operators are represented with names like _&&_, _?_:_, etc. Allow those.
		if !strings.HasPrefix(fn, "_") {
			if _, ok := validationSafeCalls[fn]; ok {
				if hasForbiddenCalls(e.CallExpr.Target) {
					return true
				}
				for _, arg := range e.CallExpr.Args {
					if hasForbiddenCalls(arg) {
						return true
					}
				}
				return false
			}
			return true
		}
		if hasForbiddenCalls(e.CallExpr.Target) {
			return true
		}
		for _, arg := range e.CallExpr.Args {
			if hasForbiddenCalls(arg) {
				return true
			}
		}
	case *exprpb.Expr_SelectExpr:
		return hasForbiddenCalls(e.SelectExpr.Operand)
	case *exprpb.Expr_ListExpr:
		for _, el := range e.ListExpr.Elements {
			if hasForbiddenCalls(el) {
				return true
			}
		}
	case *exprpb.Expr_StructExpr:
		for _, entry := range e.StructExpr.Entries {
			if hasForbiddenCalls(entry.GetValue()) {
				return true
			}
			switch k := entry.KeyKind.(type) {
			case *exprpb.Expr_CreateStruct_Entry_FieldKey:
				// field keys are plain strings; nothing to check
				_ = k
			case *exprpb.Expr_CreateStruct_Entry_MapKey:
				if hasForbiddenCalls(k.MapKey) {
					return true
				}
			}
		}
	case *exprpb.Expr_ComprehensionExpr:
		// Comprehensions may execute user functions; conservatively forbid.
		return true
	}
	return false
}
