package workflow

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/colony-2/c2j/pkg/contextual"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/hookpolicy"
	"github.com/colony-2/c2j/pkg/jobconfig"
	"github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/template"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
)

type Context struct {
	JobConfig          *jobconfig.State
	ParallelDefinition recipe.RecipeMetadata
	ConstBranch        bool
	SkipNodeWhen       bool
	// OnObservation is optional synchronous, observation-only instrumentation.
	OnObservation         ObservationCallback
	SourceHooks           recipe.HookSource
	HookBase              string
	HookPolicy            *hookpolicy.Snapshot
	ExecutionHookPolicy   bool
	HookRepository        string
	RecordedHookOwnerCell string
	HistoricalHookBinding bool
	HookOwnerBase         *contextual.GitBaseContext
	// Logger carries request-scoped metadata through nested recipe evaluation.
	Logger         *slog.Logger
	RecipeDigest   string
	CatchStateName string
	ScopeState     func(*template.ResolutionContext)
	// ScopeOutput returns a prepared result to the owning scope executor.
	// The callback does not publish to the enclosing template context.
	ScopeOutput      func(*template.ResolutionContext, template.ExecutionOutput) error
	ScopeStatus      func(CompletionStatus)
	InlineRootStatus func(CompletionStatus)
	RecordStatus     func(jobworkflow.ExecutionContext, string, CompletionStatus) error
	// DeferScopeOutput lets a transparent preparation scope publish the accepted
	// body result only after its own outcome is accepted.
	DeferScopeOutput bool
	// BeforeScope observes the resolver that a restart patch will modify.
	// Returning an error stops before entering the durable scope.
	BeforeScope            func(context.Context, string, *template.ResolutionContext) error
	CurrentExecution       func() execution.Requirements
	JobPackages            func() []string
	JobPython              func() *execution.Python
	WorkspaceSnapshots     bool
	UpdateExecution        func(execution.Requirements) error
	StageNodeExecution     func(execution.Requirements)
	StageResolvedExecution func(*template.ResolutionContext, []PackageAdviceStep)
	PackageAdvicePath      []PackageAdviceStep
	ContinuationRoute      func(jobworkflow.ExecutionContext, int64) error
	JobContext             jobworkflow.ExecutionContext
	ops.ServiceDependencies2
}

type PackageAdviceStep struct {
	SequenceIndex int
	State         string
}

func (c Context) WithPackageAdviceStep(step PackageAdviceStep) Context {
	if c.StageResolvedExecution != nil {
		path := c.PackageAdvicePath
		c.PackageAdvicePath = append(path[:len(path):len(path)], step)
	}
	return c
}

type CompletionStatus struct {
	Declaration *recipe.StatusTemplate
	Resolver    *template.ResolutionContext
}

func (c Context) GetJobId() string {
	return c.JobContext.GetJobKey().JobId
}

func (c Context) GetLogger() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	if c.JobContext != nil {
		if logger := c.JobContext.Logger(); logger != nil {
			return logger
		}
	}
	return slog.Default()
}

// DoTask delegates a logical call without constructing inputs on replay.
func (c Context) DoTask(call jobworkflow.TaskCall, build func(context.Context) (jobdb.TaskData, error)) (jobdb.TaskData, error) {
	return c.JobContext.DoTask(call, build)
}
func (c Context) GetJobKey() jobdb.JobKey { return c.JobContext.GetJobKey() }

// ValueCall is for control tasks whose declared request is already their stable command.
func ValueCall(ctx jobworkflow.ExecutionContext, site, typ string, policy jobdb.RunPolicy, command any) (jobdb.TaskData, error) {
	raw, err := json.Marshal(command)
	if err != nil {
		return nil, err
	}
	return ctx.DoTask(jobworkflow.TaskCall{Site: site, TaskType: typ, ContractVersion: 1, Command: raw, Policy: policy}, func(context.Context) (jobdb.TaskData, error) { return jobdb.NewTaskData(command) })
}
