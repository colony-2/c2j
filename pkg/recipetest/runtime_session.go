package recipetest

import (
	"context"
	"fmt"
	"sync"

	"github.com/colony-2/c2j/internal/dispatchtest"
	"github.com/colony-2/c2j/internal/includetest"
	"github.com/colony-2/c2j/internal/preparedtest"
	"github.com/colony-2/c2j/internal/scenariotest"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/executionruntime"
	"github.com/colony-2/c2j/pkg/input/historybridge"
	"github.com/colony-2/c2j/pkg/jobdbschema"
	coreops "github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/c2j/pkg/worker/compiler"
	workerops "github.com/colony-2/c2j/pkg/worker/ops"
	workerworkflow "github.com/colony-2/c2j/pkg/worker/workflow"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
)

type workerSession struct {
	engine   jobworkflow.Engine
	registry *workerops.ActivityRegistry
	cancel   context.CancelFunc
	done     chan struct{}
	tasks    taskDrain
}

// taskDrain joins task callbacks that JobDB may detach when a lease is canceled.
// Once sealed, a late callback cannot start touching the session's fixtures.
type taskDrain struct {
	mu     sync.Mutex
	active int
	done   chan struct{}
}

func (drain *taskDrain) seal() <-chan struct{} {
	drain.mu.Lock()
	defer drain.mu.Unlock()
	if drain.done == nil {
		drain.done = make(chan struct{})
		if drain.active == 0 {
			close(drain.done)
		}
	}
	return drain.done
}

type sessionTaskWorker struct {
	jobworkflow.TaskWorker
	drain *taskDrain
}

func (worker sessionTaskWorker) Run(tc jobworkflow.TaskContext, input jobdb.TaskData) (jobdb.TaskData, error) {
	drain := worker.drain
	drain.mu.Lock()
	if drain.done != nil {
		drain.mu.Unlock()
		return nil, context.Canceled
	}
	drain.active++
	drain.mu.Unlock()
	defer func() {
		drain.mu.Lock()
		defer drain.mu.Unlock()
		drain.active--
		if drain.done != nil && drain.active == 0 {
			close(drain.done)
		}
	}()
	return worker.TaskWorker.Run(tc, input)
}

func (f *runtimeFixture) buildSession(rt caseRuntime, tenant string, collector *observationCollector) (*workerSession, error) {
	var workerRuntime jobdb.ConsumerRuntime = rt
	if f.c.Runtime.Controls != nil {
		workerRuntime = controlledRuntime{rt}
		if f.scenario != nil {
			workerRuntime = scenarioRuntime{rt, f}
			if _, ok := rt.(jobdb.LeaseDelegator); ok {
				workerRuntime = delegatedScenarioRuntime{scenarioRuntime{rt, f}}
			}
		}
	}
	allocation := execution.Allocation{SchemaVersion: 1}
	if f.c.Runtime.Allocation != nil {
		var err error
		allocation, err = f.c.Runtime.Allocation.Normalize()
		if err != nil {
			return nil, err
		}
		f.report.FixtureAllocation = &allocation
	}
	scopedRuntime := executionruntime.New(workerRuntime, allocation)
	builder := jobworkflow.NewEngineBuilder().WithRuntime(scopedRuntime).WithWorkerTenantId(tenant)
	if f.scenario != nil {
		builder.WithMaxActive(32)
	}
	engine, err := builder.BuildEngine()
	if err != nil {
		return nil, err
	}
	engine = jobdbschema.WorkflowEngine{Engine: engine, Registry: rt}
	f.ctl = &workerworkflow.SWFWorkflowControl{Engine: engine}
	scopedRuntime.InputHistory = historybridge.Factory(workerRuntime, f.ctl)
	deps := coreops.NewServiceDepsBuilder().WithWorkflowControl(f.ctl).Build()
	registry, err := workerops.NewActivityRegistry()
	if err != nil {
		return nil, err
	}
	for name, registration := range registry.GetAll() {
		reg := registration
		invoke := reg.Step.Invoke
		reg.Step.Invoke = func(deps coreops.OpDependencies, ctx context.Context, in map[string]any) (map[string]any, error) {
			return f.invoke(deps, ctx, reg.Metadata.Type, invoke, in)
		}
		registry.UpdateRegistration(name, reg)
	}
	var executor compiler.RecipeExecutor
	if collector != nil {
		collector.opener = rt
		executor = observationExecutor{collector: collector}
	}
	session := &workerSession{engine: engine, registry: registry}
	workers, err := compiler.NewRecipeWorkerWithOptions(deps, registry, compiler.RecipeJobWorkerOptions{
		Executor:           executor,
		RootSourceResolver: compiler.NewRecipeSourceResolver(compiler.RecipeSourceResolverOptions{}),
		Allocation:         scopedRuntime.Allocation, WrapTaskWorker: func(worker jobworkflow.TaskWorker) jobworkflow.TaskWorker {
			guarded := scopedRuntime.WrapTaskWorker(worker)
			if f.c.Runtime.Controls != nil {
				return dispatchTaskWorker{guarded, f}
			}
			return guarded
		}, StageExecution: scopedRuntime.Stage, StagePackageAdvice: scopedRuntime.StagePackageAdvice, ContinuationRoute: scopedRuntime.ContinuationRoute,
	})
	if err == nil {
		if f.hasResponseSubmissions() {
			workers.JobWorker = responseJobWorker{workers.JobWorker, f, rt}
		}
		if len(f.c.Mocks.Includes) > 0 {
			workers.TaskWorkers[includetest.TaskType] = scopedRuntime.WrapTaskWorker(includeMockWorker{fixture: f})
		}
		for name, worker := range workers.TaskWorkers {
			workers.TaskWorkers[name] = sessionTaskWorker{worker, &session.tasks}
		}
		err = engine.RegisterWorkers(workers)
	}
	if err != nil {
		registry.Close()
		return nil, err
	}
	return session, nil
}
func (f *runtimeFixture) startSession(ctx context.Context, s *workerSession) error {
	if s.done != nil {
		return fmt.Errorf("worker session already started")
	}
	local, cancel := context.WithCancel(ctx)
	if len(f.extensionManifests) > 0 {
		local = preparedtest.WithManifests(local, f.extensionManifests)
	}
	if len(f.c.Mocks.Includes) > 0 {
		local = includetest.WithControl(local, includetest.Control{Matches: f.matchesIncludeMock, Reject: f.rejectIncludeMock})
	}
	s.cancel = cancel
	s.done = make(chan struct{})
	if f.c.Runtime.Controls != nil {
		local = dispatchtest.WithObserver(local, f.beginDispatch)
		if f.scenario != nil {
			local = scenariotest.WithObserver(local, scenariotest.Observer{Submission: f.beginSubmission, Workspace: f.associateWorkspace})
		}
		if f.c.Runtime.Controls.Snapshot != nil {
			local = dispatchtest.WithCleanupRetainer(local, func(cleanup func()) {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.retainedCleanups = append(f.retainedCleanups, cleanup)
			})
		}
	}
	if f.scenario != nil {
		f.mu.Lock()
		f.scenario.stopped = false
		f.scenario.session++
		f.scenario.report.Sessions = append(f.scenario.report.Sessions, ScenarioSession{ID: f.scenario.session, Kind: "started"})
		f.mu.Unlock()
	}
	go func() { defer close(s.done); s.engine.Run(local) }()
	return nil
}
func (f *runtimeFixture) stopSession(ctx context.Context, s *workerSession) error {
	if s == nil || s.cancel == nil {
		return fmt.Errorf("no running worker session")
	}
	if f.scenario != nil {
		f.nativeMu.Lock()
		f.mu.Lock()
		f.scenario.stopped = true
		f.mu.Unlock()
		f.nativeMu.Unlock()
	}
	s.cancel()
	select {
	case <-s.done:
	case <-ctx.Done():
		return fmt.Errorf("worker drain waiting for lease runners: %w", ctx.Err())
	}
	select {
	case <-s.tasks.seal():
	case <-ctx.Done():
		return fmt.Errorf("worker drain waiting for task callbacks: %w", ctx.Err())
	}
	s.registry.Close()
	s.cancel = nil
	if f.scenario != nil {
		f.mu.Lock()
		f.scenario.report.Sessions = append(f.scenario.report.Sessions, ScenarioSession{ID: f.scenario.session, Kind: "joined"})
		f.mu.Unlock()
	}
	return nil
}
