package recipetest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/internal/preparedtest"
	"github.com/colony-2/c2j/pkg/cellref"
	"github.com/colony-2/c2j/pkg/childbroker"
	"github.com/colony-2/c2j/pkg/contextual"
	inputop "github.com/colony-2/c2j/pkg/input"
	coreops "github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/secrets"
	"github.com/colony-2/c2j/pkg/starter"
	workerworkflow "github.com/colony-2/c2j/pkg/worker/workflow"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
	toyruntime "github.com/colony-2/jobdb/pkg/jobdb/runtime/toy"
)

type runtimeFixture struct {
	extensionManifests  map[string]preparedtest.Manifest
	controlledResponses map[int]*controlledResponse
	nativeMu            sync.Mutex
	scenario            *scenarioState
	submissionMu        sync.Mutex
	entrySeen           map[string]bool
	rootJobID           string
	gateCounts          map[int]int
	waiting             map[string]bool
	retainedCleanups    []func()
	controlWorktrees    map[string]string
	barriers            []*barrierState
	mu                  sync.Mutex
	opts                HarnessOptions
	c                   Case
	root                string
	cells               map[string]string
	seededRepos         map[string]string
	fixtureFailure      string
	includeInvocations  map[string]int
	includeUsed         map[string]int
	selected            map[string]int
	callIndexes         map[string]int
	used                map[int]struct{}
	responses           map[int]bool
	report              RuntimeReport
	ctl                 *workerworkflow.SWFWorkflowControl
}

func runRuntimeCase(parent context.Context, opts HarnessOptions, tenant string, req caseInput, prepared preparedCase, deadlineAfterWorkerStop func(context.Context) (context.Context, context.CancelFunc)) (result CaseRunResult) {
	start := time.Now()
	result = CaseRunResult{CaseId: req.Case.ID, CaseHash: prepared.Validation.CaseHash, Status: "failed"}
	defer func() { result.DurationMs = time.Since(start).Milliseconds() }()
	fixtureCtx := celltest.Context(parent)
	ctx, cancel := context.WithTimeout(fixtureCtx, parseTimeout(req.Execution.Timeout, 60*time.Second))
	defer cancel()
	root, err := os.MkdirTemp("", "c2j-runtime-case-*")
	if err != nil {
		result.FailureReason = err.Error()
		return
	}
	caseDrained := true
	defer func() {
		if caseDrained {
			_ = os.RemoveAll(root)
		}
	}()
	f := &runtimeFixture{opts: opts, c: req.Case, root: root, cells: map[string]string{}, selected: map[string]int{}, callIndexes: map[string]int{}, used: map[int]struct{}{}, responses: map[int]bool{}}
	f.extensionManifests = prepared.ExtensionManifests
	defer func() {
		if result.Runtime == nil {
			if caseDrained {
				result.Runtime = &f.report
			} else {
				result.Runtime = f.undrainedReport(result.FailureReason)
			}
		}
	}()
	defer func() {
		if !caseDrained {
			return
		}
		for _, cleanup := range f.retainedCleanups {
			cleanup()
		}
	}()
	f.initControls()
	cell := req.Case.Runtime.Cell
	if cell == "" {
		cell = "root"
	}
	if err = f.seedCells(ctx, cell); err != nil {
		result.FailureReason = err.Error()
		return
	}
	rt, closeRuntime, err := newCaseRuntime(ctx, root, tenant, req.Case.Runtime)
	if err != nil {
		result.FailureReason = err.Error()
		return
	}
	defer func() {
		if !caseDrained {
			markFailure(&result, "worker_drain", "worker has not joined; case resources remain open")
			return
		}
		if err := closeRuntime(); err != nil {
			markFailure(&result, "runtime_close", err.Error())
		}
	}()
	// Freeze the portable identities accepted at registration, before root submission.
	f.seededRepos = map[string]string{}
	// Runtime cases explicitly register their seeded cells before execution.
	for name, repo := range f.cells {
		portable := celltest.Repo(repo)
		_, e := rt.CreateCell(ctx, jobdb.CreateCellRequest{TenantID: tenant, Name: name, Repo: portable})
		if e != nil {
			result.FailureReason = e.Error()
			return
		}
		f.seededRepos[name] = portable
	}
	for name, value := range req.Case.Runtime.Config {
		raw, e := json.Marshal(value)
		if e != nil {
			result.FailureReason = fmt.Sprintf("configuration fixture %q: %v", name, e)
			return
		}
		if _, e = rt.SetTenantConfigurationValue(ctx, jobdb.SetTenantConfigurationValueRequest{TenantID: tenant, Name: name, Value: raw}); e != nil {
			result.FailureReason = fmt.Sprintf("configuration fixture %q: %v", name, e)
			return
		}
	}
	var collector *observationCollector
	if cfg := req.Case.Runtime.Observe; cfg != nil {
		limit := req.Execution.ArtifactMaxBytes
		if limit <= 0 {
			limit = 64 * 1024
		}
		collector = newObservationCollector(*cfg, req.Case.ID, &f.report, req.Case.Runtime.Secrets, rt, int(min(limit, 256*1024)))
		defer collector.redactor.Close()
	}
	session, err := f.buildSession(rt, tenant, collector)
	if err != nil {
		result.FailureReason = err.Error()
		return
	}
	engine := session.engine
	key, err := starter.StartRecipeJob(ctx, workflowctl.StartJob{Cell: cell, CellRepo: celltest.Repo(f.cells[cell]), TenantId: tenant, RecipeName: prepared.Recipe.GetMetadata().ID, Inputs: req.Case.Inputs, GitRef: "main", JobContext: f.jobContext(cell)}, engine, *prepared.Recipe)
	if err != nil {
		result.FailureReason = err.Error()
		return
	}
	f.rootJobID = key.Key().JobId
	if len(f.c.Mocks.Includes) > 0 {
		f.includeInvocations = map[string]int{}
		f.includeUsed = map[string]int{}
	}
	f.gateCounts = map[int]int{}
	f.waiting = map[string]bool{}
	if f.scenario != nil {
		if err = f.bindScenarioJobs(ctx, rt, tenant); err != nil {
			result.FailureReason = err.Error()
			return
		}
	}
	caseDrained = false
	if err = f.startSession(ctx, session); err != nil {
		result.FailureReason = err.Error()
		return
	}
	defer func() {
		if session != nil && session.cancel != nil {
			drainCtx, stop := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
			defer stop()
			if f.stopSession(drainCtx, session) == nil {
				caseDrained = true
			}
		}
	}()
	input, err := inputop.NewRuntime(f.ctl, nil)
	if err != nil {
		result.FailureReason = err.Error()
		return
	}
	pollInterval := 10 * time.Millisecond
	if f.scenario != nil {
		pollInterval = 25 * time.Millisecond
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var output jobdb.JobData
	for {
		inspection, inspectErr := f.ctl.InspectJob(ctx, key.Key())
		if inspectErr != nil {
			result.FailureReason = inspectErr.Error()
			break
		}
		if f.c.Runtime.Controls != nil {
			if err := f.pumpControls(ctx, rt, tenant); err != nil {
				result.FailureReason = err.Error()
				break
			}
		}
		if f.scenario != nil {
			complete, e := f.pumpScenario(ctx, rt, tenant, func(a ScenarioAction) error {
				switch a.Do {
				case "stop_worker":
					e := f.stopSession(ctx, session)
					if e == nil {
						caseDrained = true
					}
					return e
				case "reopen_runtime":
					if session.cancel != nil {
						return fmt.Errorf("cannot reopen runtime with running workers")
					}
					if e := f.retainScenario(ctx, rt, tenant, false); e != nil {
						return e
					}
					if e := closeRuntime(); e != nil {
						return e
					}
					closeRuntime = func() error { return nil }
					f.scenario.report.Sessions = append(f.scenario.report.Sessions, ScenarioSession{ID: f.scenario.session, Kind: "closed"})
					var e error
					reopened, newClose, e := newCaseRuntime(ctx, root, tenant, req.Case.Runtime)
					if e != nil {
						return e
					}
					rt, closeRuntime = reopened, newClose
					f.scenario.report.Sessions = append(f.scenario.report.Sessions, ScenarioSession{ID: f.scenario.session, Kind: "opened"})
					if e := f.retainScenario(ctx, rt, tenant, false); e != nil {
						return e
					}
					fresh, e := f.buildSession(rt, tenant, collector)
					if e != nil {
						return e
					}
					session = fresh
					input, e = inputop.NewRuntime(f.ctl, nil)
					return e
				case "expire_response_lease":
					return f.expireResponseLease(ctx, a.Target)
				case "start_worker":
					if session.cancel != nil {
						return fmt.Errorf("worker already running")
					}
					var e error
					fresh, e := f.buildSession(rt, tenant, collector)
					if e != nil {
						return e
					}
					session = fresh
					input, e = inputop.NewRuntime(f.ctl, nil)
					if e != nil {
						return e
					}
					caseDrained = false
					return f.startSession(ctx, session)
				}
				return fmt.Errorf("unknown lifecycle action")
			})
			if e != nil {
				result.FailureReason = e.Error()
				break
			}
			if deadlineAfterWorkerStop != nil && session.cancel == nil && ctx.Err() == nil {
				cancel()
				var cancelGate context.CancelFunc
				ctx, cancelGate = deadlineAfterWorkerStop(fixtureCtx)
				defer cancelGate()
				deadlineAfterWorkerStop = nil
			}
			if complete {
				// The scenario pass can observe terminal settlement after the loop's
				// earlier root inspection. Return that same native terminal snapshot.
				output = f.scenario.inspections[f.rootJobID].Output
				result.Status = "passed"
				break
			}
		}
		if inspection.Terminal && f.scenario == nil {
			output = inspection.Output
			if inspection.Status == "completed" {
				result.Status = "passed"
			} else {
				result.FailureReason = inspection.FailureMessage
				if result.FailureReason == "" {
					result.FailureReason = inspection.Status
				}
			}
			break
		}
		if err = f.pumpResponseSubmissions(ctx, rt, tenant, input); err != nil {
			result.FailureReason = f.controlError(err).Error()
			break
		}
		if err = f.answerInputs(ctx, rt, tenant, input); err != nil {
			result.FailureReason = err.Error()
			break
		}
		select {
		case <-ctx.Done():
			result.Status = "timed_out"
			result.FailureReason = ctx.Err().Error()
		case <-ticker.C:
			continue
		}
		break
	}

	if ctx.Err() != nil {
		result.Status = "timed_out"
		result.FailureReason = f.unresolved(ctx.Err())
		if f.report.Controls != nil {
			f.controlError(fmt.Errorf("%s", result.FailureReason))
		}
	}

	if f.c.Runtime.Controls != nil && f.scenario == nil {
		if e := f.waitControlledExits(ctx); e != nil {
			markFailure(&result, "control_failure", e.Error())
		}
	}
	cleanupCtx, stopCleanup := context.WithTimeout(celltest.Context(context.WithoutCancel(parent)), 5*time.Second)
	defer stopCleanup()
	if session != nil && session.cancel != nil {
		if e := f.stopSession(cleanupCtx, session); e != nil {
			markFailure(&result, "worker_drain", e.Error())
			result.Runtime = f.undrainedReport(e.Error())
			return
		}
		caseDrained = true
	}
	if f.c.Runtime.Controls != nil && f.scenario != nil {
		if e := f.waitControlledExits(cleanupCtx); e != nil {
			markFailure(&result, "control_failure", e.Error())
		}
	}

	if f.report.Controls != nil {
		f.mu.Lock()
		f.report.Controls.Events = append(f.report.Controls.Events, ControlEvent{Kind: "drained"})
		f.mu.Unlock()
	}
	artifacts := map[string][]byte{}
	if output != nil {
		raw, readErr := output.GetData()
		if readErr == nil {
			readErr = json.Unmarshal(raw, &result.Outputs)
		}
		if result.Status != "passed" && result.Outputs != nil {
			if message, ok := result.Outputs["message"].(string); ok {
				result.FailureReason = message
			}
		}
		if readErr != nil {
			result.Status = "failed"
			result.FailureReason = readErr.Error()
		}
		list, readErr := output.GetArtifacts()
		if readErr == nil {
			for _, artifact := range list {
				b, e := artifact.Bytes(parent)
				if e == nil {
					artifacts[artifact.Name()] = b
				}
			}
		}
	}
	if collector != nil {
		for name, data := range collector.artifacts {
			artifacts[name] = data
		}
	}
	applyExpectedError(&result, req.Case.ExpectError)
	if expected := req.Case.Runtime.ExpectError; expected != "" {
		if result.Status == "failed" && strings.Contains(result.FailureReason, expected) {
			result.Status = "passed"
			result.FailureReason = ""
		} else {
			result.Status = "failed"
			result.FailureReason = fmt.Sprintf("expected error containing %q; got %s", expected, result.FailureReason)
		}
	}
	f.mu.Lock()
	if f.fixtureFailure != "" {
		markFailure(&result, "invalid_runtime_fixture", f.fixtureFailure)
	}
	f.mu.Unlock()
	// Successful evidence capture shares the original case deadline. The
	// shorter cleanup budget bounds worker drain and best-effort diagnostics
	// after a failed deadline; it must not truncate required native artifacts.
	evidenceCtx := ctx
	if evidenceCtx.Err() != nil {
		evidenceCtx = cleanupCtx
	}
	f.captureControlFinal(evidenceCtx, rt, key.Key())
	if f.scenario != nil {
		if e := f.finishScenario(evidenceCtx, rt, tenant); e != nil {
			f.controlError(e)
			markFailure(&result, "scenario_failure", e.Error())
		}
	}
	f.finishControls(&result)
	if err := f.captureRepositories(parent); err != nil {
		markFailure(&result, "fixture_inspection", err.Error())
	}
	executed := map[string]bool{}
	for _, call := range f.report.Calls {
		executed[call.NodePath] = true
	}
	var ordinary []Assertion
	for _, assertion := range req.Case.Assertions {
		if assertion.Type == "op_input_equals" || assertion.Type == "op_call_count" || assertion.Type == "review_document_exists" {
			check := f.assert(assertion)
			result.Assertions = append(result.Assertions, check)
			if !check.Passed {
				markFailure(&result, "assertion_failure", "runtime assertion failed")
			}
		} else {
			ordinary = append(ordinary, assertion)
		}
	}
	checks, failed := runRecipeTestAssertions(ordinary, result.Outputs, artifacts, executed, result.Status, nil, nil, &f.report)
	result.Assertions = append(result.Assertions, checks...)
	if failed {
		markFailure(&result, "assertion_failure", "one or more assertions failed")
	}
	for i := range f.c.Mocks.Ops {
		if _, ok := f.used[i]; !ok {
			markFailure(&result, "mock_unused", fmt.Sprintf("required mock %d was not used", i))
		}
	}
	f.finishIncludeMocks(&result)
	for i := range f.c.Runtime.Responses {
		if !f.responses[i] {
			markFailure(&result, "response_unused", fmt.Sprintf("required input response %d was not used", i))
		}
	}
	result.Evaluations, failed = runRecipeTestEvaluations(req.Case.Evaluations, result.Outputs, artifacts, req.Execution.EvaluationMode)
	if failed {
		markFailure(&result, "evaluation_failure", "evaluation failed")
	}
	if req.Execution.ArtifactMode == "inline" {
		result.Artifacts = inlineArtifacts(artifacts, req.Execution.ArtifactMaxBytes)
	}
	if collector != nil {
		if result.Artifacts == nil {
			result.Artifacts = map[string]InlineArtifact{}
		}
		for name, artifact := range inlineArtifacts(collector.artifacts, int64(collector.artifactLimit)) {
			result.Artifacts[name] = artifact
		}
	}
	return
}

func (f *runtimeFixture) jobContext(cell string) contextual.JobContext {
	return contextual.JobContext{Workflow: contextual.WorkflowContext{CellName: cell}, GitBase: contextual.GitBaseContext{BaseRepo: f.cells[cell], BaseRef: "main", GitAuthor: "Recipe Test <recipe-test@example.com>"}, CellResolution: &cellref.Context{SelfCell: cell, SelfRepo: celltest.Repo(f.cells[cell])}}
}

func (f *runtimeFixture) seedCells(ctx context.Context, primary string) error {
	cells := map[string]CellFixture{primary: {}}
	for name, fixture := range f.c.Runtime.Cells {
		cells[name] = fixture
	}
	for name, fixture := range cells {
		dir, err := fixturePath(filepath.Join(f.root, "cells"), name)
		if err != nil {
			return err
		}
		f.cells[name] = dir
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
		for file, content := range fixture.Files {
			if err := writeFixture(dir, file, []byte(content)); err != nil {
				return err
			}
		}
		for file, source := range fixture.FileSources {
			if err := copyFixtureSource(dir, file, filepath.Join(f.opts.FixtureRoot, source)); err != nil {
				return err
			}
		}
		for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"config", "user.name", "Recipe Test"}, {"config", "user.email", "recipe-test@example.com"}, {"config", "receive.denyCurrentBranch", "updateInstead"}, {"add", "."}, {"commit", "-q", "--allow-empty", "-m", "Test fixture"}} {
			command := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
			if out, err := command.CombinedOutput(); err != nil {
				return fmt.Errorf("seed fixture: %w: %s", err, out)
			}
		}
	}
	return nil
}

func writeFixture(root, name string, content []byte) error {
	dest, err := fixtureWriteDestination(root, name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return err
	}
	return os.WriteFile(dest, content, 0644)
}

// writeFixtureWithMode applies imported permissions even when the destination
// already exists or the creation mode was filtered by the process umask.
// Inline fixtures and mock effects intentionally retain writeFixture semantics.
func writeFixtureWithMode(root, name string, content []byte, mode fs.FileMode) error {
	dest, err := fixtureWriteDestination(root, name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(dest, content, mode); err != nil {
		return err
	}
	return os.Chmod(dest, mode)
}

func (f *runtimeFixture) invoke(deps coreops.OpDependencies, ctx context.Context, op string, real func(coreops.OpDependencies, context.Context, map[string]any) (map[string]any, error), in map[string]any) (opOutput map[string]any, invokeErr error) {
	controlledInvocation := false
	g := deps.GitContext()
	cell := g.CellName
	if g.Workspace != nil {
		cell = g.Workspace.Cell
	}
	key := deps.JobTool().GetJobKey()
	identity := key.JobId + "/" + g.InvokeHash + "/" + op
	selector, _ := in["selector"].(string)
	_, bound := preparedtest.ManifestFor(ctx, selector)
	bound = bound && op == "extension_execution"
	f.mu.Lock()
	idx, seen := f.selected[identity]
	exists := seen && idx >= 0
	if !seen {
		f.recordEntry(identity, key.JobId, cell, g.NodePath)
		eligible := append([]OpMock(nil), f.c.Mocks.Ops...)
		for i := range eligible {
			if eligible[i].Match.Cell != "" && eligible[i].Match.Cell != cell {
				eligible[i].Match.Op = "__unmatched__"
				eligible[i].Match.NodePath = "__unmatched__"
			}
		}
		used := make(map[int]struct{}, len(f.used))
		for i := range f.used {
			if !eligible[i].Repeat {
				used[i] = struct{}{}
			}
		}
		for i := range eligible {
			if sel := eligible[i].Match.Selector; sel != "" {
				if sel != selector && (bound || !strings.HasSuffix(g.NodePath, "/"+sel)) {
					used[i] = struct{}{}
				} else if eligible[i].Match.Op == "" {
					eligible[i].Match.Op = "extension_execution"
				}
			}
		}
		idx, exists = selectOpMock(eligible, g.NodePath, op, used)
		f.selected[identity] = idx
		if exists {
			f.used[idx] = struct{}{}
		}
		artifacts := map[string]string{}
		if paths, ok := deps.(coreops.OperationPathProvider); ok {
			inbox := paths.OperationPaths().Inbox
			err := filepath.WalkDir(inbox, func(path string, entry fs.DirEntry, err error) error {
				if os.IsNotExist(err) {
					return nil
				}
				if err != nil {
					return err
				}
				if entry.IsDir() {
					return nil
				}
				info, err := entry.Info()
				if err != nil {
					return err
				}
				if !info.Mode().IsRegular() || info.Size() > 65536 {
					return nil
				}
				rel, err := filepath.Rel(inbox, path)
				if err != nil {
					return err
				}
				if strings.HasPrefix(rel, "__") {
					return nil
				}
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				artifacts[filepath.ToSlash(rel)] = string(data)
				return nil
			})
			if err != nil {
				f.mu.Unlock()
				return nil, err
			}
		}
		worktree, err := observeWorktree(deps.WorktreePath(), f.c.Runtime.ObserveFiles)
		if err != nil {
			f.mu.Unlock()
			return nil, err
		}
		call := OpCall{Worktree: worktree, JobID: key.JobId, Cell: cell, NodePath: g.NodePath, Op: op, Inputs: in, Artifacts: artifacts}
		// Invocation inputs have already been materialized. Reports must not
		// retain those secret values or aliases to the live input map.
		var safeCall OpCall
		if err := snapshotRuntimeValue(ctx, call, &safeCall); err != nil {
			f.mu.Unlock()
			return nil, err
		}
		f.callIndexes[identity] = len(f.report.Calls)
		f.report.Calls = append(f.report.Calls, safeCall)
	}
	callIndex := f.callIndexes[identity]
	f.mu.Unlock()
	mockRan := exists && !bound
	defer func() {
		if mockRan {
			f.mu.Lock()
			f.event(OrderingEvent{Kind: "fixture_return", JobID: key.JobId, Cell: cell, NodePath: g.NodePath})
			f.mu.Unlock()
		}
		if invokeErr == nil {
			// Detach report values from mutable op inputs/outputs and normalize
			// typed object references for the JSON/CEL report interface.
			var out map[string]any
			if snapshotRuntimeValue(ctx, opOutput, &out) == nil {
				f.mu.Lock()
				f.report.Calls[callIndex].Outputs = out
				f.mu.Unlock()
			}
		}
		if controlledInvocation {
			f.controlledExit(deps)
		}
	}()
	if op == "squashrebasemerge" {
		// Git config is not copied when cloning a fixture repository. Set the
		// committer on this disposable worktree, never in global configuration.
		for name, value := range map[string]string{"user.name": "Recipe Test", "user.email": "recipe-test@example.com"} {
			cmd := exec.CommandContext(ctx, "git", "-C", deps.WorktreePath(), "config", name, value)
			if output, err := cmd.CombinedOutput(); err != nil {
				return nil, fmt.Errorf("configure fixture committer: %w: %s", err, output)
			}
		}
	}
	controlledCtx, controlled, controlErr := f.controlledContext(deps, ctx, op, in)
	if controlErr != nil {
		return nil, controlErr
	}
	if controlled {
		if exists {
			return nil, f.controlError(fmt.Errorf("prepared control conflicts with whole-operation mock at %s", g.NodePath))
		}
		controlledInvocation = true
		return real(deps, controlledCtx, in)
	}
	if !exists {
		// Built-in orchestration runs normally; external work requires an explicit
		// fixture or passthrough declaration so offline suites cannot call models.
		if op == "extension_execution" || op == "command_execution" {
			return nil, fmt.Errorf("no runtime fixture for %s at %s", op, g.NodePath)
		}
		return real(deps, ctx, in)
	}
	mock := f.c.Mocks.Ops[idx]
	if bound {
		switch mock.Behavior.Mode {
		case "return", "fail":
			ctx = preparedtest.WithCompletion(ctx, func(local context.Context, _ preparedtest.Invocation) ([]byte, bool, error) {
				mockRan = true
				out, err := f.applyMock(local, deps, mock, idx, cell)
				if err != nil {
					return nil, true, err
				}
				data, err := json.Marshal(map[string]any{"output": out})
				return data, true, err
			})
			return real(deps, ctx, in)
		default:
			return nil, fmt.Errorf("bound extension %q requires a scripted completion; mock mode %q is not allowed", selector, mock.Behavior.Mode)
		}
	}
	if mock.Behavior.Mode == "passthrough" {
		return real(deps, ctx, in)
	}
	return f.applyMock(ctx, deps, mock, idx, cell)
}

func (f *runtimeFixture) applyMock(ctx context.Context, deps coreops.OpDependencies, mock OpMock, idx int, cell string) (map[string]any, error) {
	g := deps.GitContext()
	key := deps.JobTool().GetJobKey()
	if mock.Behavior.Mode == "fail" {
		message := "fixture failure"
		if mock.Behavior.Error != nil {
			message = mock.Behavior.Error.Message
		}
		return nil, fmt.Errorf("%s", message)
	}
	deps.SetNextTaskType("")
	resolved, err := preflightFixture(mock.Behavior, f.seededRepos, deps.WorktreePath())
	if err != nil {
		return nil, f.fixtureError(idx, cell, g.NodePath, err)
	}
	out := resolved.outputs
	if out == nil {
		out = map[string]any{}
	}
	for name, content := range resolved.artifacts {
		if err := deps.AddOutputArtifact(jobdb.NewArtifactFromBytes(name, []byte(content))); err != nil {
			return nil, err
		}
	}
	for name, content := range mock.Behavior.Artifacts {
		if err := deps.AddOutputArtifact(jobdb.NewArtifactFromBytes(name, []byte(content))); err != nil {
			return nil, err
		}
	}
	if effects := mock.Behavior.Effects; effects != nil {
		for name, content := range resolved.worktree {
			if err := writeFixture(deps.WorktreePath(), name, []byte(content)); err != nil {
				return nil, err
			}
		}
		for name, content := range effects.Worktree {
			if err := writeFixture(deps.WorktreePath(), name, []byte(content)); err != nil {
				return nil, err
			}
		}
		for name, source := range effects.ArtifactFiles {
			b, err := os.ReadFile(filepath.Join(f.opts.FixtureRoot, source))
			if err != nil {
				return nil, err
			}
			if err := deps.AddOutputArtifact(jobdb.NewArtifactFromBytes(name, b)); err != nil {
				return nil, err
			}
		}
		for name, object := range effects.Objects {
			files := map[string]string{}
			for part, source := range object.Files {
				files[part] = filepath.Join(f.opts.FixtureRoot, source)
			}
			ref, err := deps.Objects().Publish(ctx, object.Type, object.Metadata, files)
			if err != nil {
				return nil, err
			}
			out[name] = ref
		}
		for childIndex, child := range effects.Children {
			data, err := os.ReadFile(filepath.Join(f.opts.FixtureRoot, child.Recipe))
			if err != nil {
				return nil, err
			}
			target, _, err := ExpandInlineRecipeTarget(ctx, TargetRecipe{Mode: "inline_recipe", Format: "yaml", Content: string(data)}, InlineTargetExpansionOptions{RootFile: filepath.Join(f.opts.FixtureRoot, child.Recipe), ProjectID: key.TenantId})
			if err != nil {
				return nil, err
			}
			r, err := recipe.LoadInternalRecipeFromReader(bytes.NewBufferString(target.Content))
			if err != nil {
				return nil, err
			}
			request, err := childbroker.NewSubmitRequest(ctx, workflowctl.StartJob{Cell: child.Cell, CellRepo: celltest.Repo(f.cells[child.Cell]), TenantId: key.TenantId, RecipeName: r.GetMetadata().ID, Inputs: child.Inputs, GitRef: "main", JobContext: f.jobContext(child.Cell)}, nil, *r)
			if err != nil {
				return nil, err
			}
			var submitted childReceipt
			fresh := true
			submit := func() (childReceipt, error) {
				result, err := childbroker.SubmitLocal(ctx, request)
				return childReceipt{JobID: result.JobID, TenantID: result.TenantID}, err
			}
			if child.Bind == "" {
				submitted, err = submit()
			} else {
				receiptIdentity := fmt.Sprintf("%s/%s/child/%d", key.JobId, deps.JobTool().InvocationID(), childIndex)
				if deps.JobTool().InvocationID() == "" {
					return nil, fmt.Errorf("child binding %q requires native invocation identity at %s", child.Bind, g.NodePath)
				}
				submitted, fresh, err = f.boundChild(receiptIdentity, child.Bind, cell+":"+g.NodePath, submit)
			}
			if err != nil {
				return nil, err
			}
			if fresh {
				f.mu.Lock()
				f.event(OrderingEvent{Kind: "child_submitted", JobID: submitted.JobID, ParentJobID: key.JobId, Cell: child.Cell, NodePath: g.NodePath})
				f.mu.Unlock()
			}
			if child.Await == "terminal" {
				if err := f.awaitChild(ctx, jobdb.JobKey{TenantId: submitted.TenantID, JobId: submitted.JobID}, key.JobId, g.NodePath); err != nil {
					return nil, err
				}
			}
		}
	}
	if mock.Behavior.OutputsExpr != nil {
		bindings, err := f.responseBindings()
		if err != nil {
			return nil, err
		}
		computed, err := computedResponse(*mock.Behavior.OutputsExpr, bindings)
		if err != nil {
			return nil, fmt.Errorf("outputs_expr at %s:%s (%s): %w", cell, g.NodePath, deps.JobTool().InvocationID(), err)
		}
		for name, value := range computed {
			if _, exists := out[name]; exists {
				return nil, fmt.Errorf("outputs_expr at %s:%s collides with object effect key %q", cell, g.NodePath, name)
			}
			out[name] = value
		}
	}
	return out, nil
}

func (f *runtimeFixture) answerInputs(ctx context.Context, rt caseRuntime, tenant string, input *inputop.Runtime) error {
	pending, err := input.ListPendingInputs(ctx, tenant)
	if err != nil {
		return err
	}
	for _, item := range pending {
		var nodePath, cell string
		f.mu.Lock()
		for i := len(f.report.Calls) - 1; i >= 0; i-- {
			call := f.report.Calls[i]
			if call.JobID == item.Id && call.Op == "input" {
				nodePath, cell = call.NodePath, call.Cell
				break
			}
		}
		f.mu.Unlock()
		form, err := input.GetForm(ctx, tenant, item.Id)
		if err != nil {
			continue
		}
		if f.hasResponseSubmissions() {
			// A child can become pending after the scenario's binding snapshot.
			// Resolve its native identity before deciding which responder owns it.
			if err := f.bindScenarioJobs(ctx, rt, tenant); err != nil {
				return f.controlError(err)
			}
			if f.hasUnboundResponse(item.Id, nodePath, cell) {
				// Submission may be visible before its provenance is published.
				// Observe again rather than let a broad legacy match consume it.
				continue
			}
		}
		matched := f.hasControlledResponse(item.Id)
		if matched {
			// A worker may publish this wait after the submission pump ran.
			// Capture it before allowing a matching legacy fixture to answer.
			for i, response := range f.c.Runtime.Responses {
				if s := response.Submission; s != nil && f.scenario.report.Jobs[s.Pending.Job].Ref.JobID == item.Id {
					if err := f.captureResponseSubmission(ctx, rt, tenant, i, input); err != nil {
						return f.controlError(err)
					}
				}
			}
		}
		// Reserve only that native request, including while its submission or
		// recovery gates are pending. Other occurrences can use legacy fixtures.
		if f.reservesPendingResponse(tenant, item.Id, form.RequestID) {
			continue
		}
		deferred := false
		for i, response := range f.c.Runtime.Responses {
			if response.Submission != nil || f.responses[i] || response.NodePath != nodePath {
				continue
			}
			if response.Cell != "" && response.Cell != cell {
				continue
			}
			f.mu.Lock()
			eligible := response.AfterCall == nil || f.gateCounts[i] >= response.AfterCall.Occurrence
			f.mu.Unlock()
			if !eligible {
				deferred = true
				continue
			}
			ready, err := f.gateInput(ctx, response, item.Id, form)
			if err != nil {
				return err
			}
			if !ready {
				matched = true
				break
			}
			fields := cloneStringMap(response.Fields)
			if fields == nil {
				fields = map[string]any{}
			}
			for field, source := range response.Attachments {
				b, err := os.ReadFile(filepath.Join(f.opts.FixtureRoot, source))
				if err != nil {
					return err
				}
				fields[field] = jobdb.NewArtifactFromBytes(filepath.Base(source), b)
			}
			// A native validation rejection still consumes an attempted response.
			f.responses[i] = true
			f.mu.Lock()
			index := i
			f.event(OrderingEvent{Kind: "response_release", JobID: item.Id, NodePath: nodePath, Cell: cell, ResponseIndex: &index})
			f.mu.Unlock()
			actor := inputop.Actor{ID: "recipe-test", Kind: "test"}
			if response.Actor != nil {
				actor = *response.Actor
			}
			var accepted inputop.Output
			if form.ResponseSchema != nil {
				accepted, err = input.SubmitStructuredResponse(ctx, tenant, item.Id, inputop.StructuredSubmission{RequestID: form.RequestID, SubmissionID: fmt.Sprint(i), Response: response.Response}, actor)
			} else {
				accepted, err = input.SubmitFormResponse(ctx, tenant, item.Id, inputop.FormSubmission{RequestID: form.RequestID, SubmissionID: fmt.Sprint(i), Fields: fields, Response: response.Response}, actor)
			}
			if err != nil {
				return err
			}
			var review ReviewCall
			if err := snapshotRuntimeValue(ctx, ReviewCall{NodePath: response.NodePath, Form: form, JobID: item.Id, RequestID: form.RequestID, Receipt: accepted.Receipt}, &review); err != nil {
				return err
			}
			// Keep the typed form for legacy review_document_exists assertions.
			review.Form = form
			f.mu.Lock()
			f.report.Reviews = append(f.report.Reviews, review)
			f.mu.Unlock()
			matched = true
			break
		}
		if !matched && !deferred {
			return fmt.Errorf("no input response fixture for %s", nodePath)
		}
	}
	return nil
}

func (f *runtimeFixture) assert(a Assertion) AssertionResult {
	// Reuse the ordinary output assertions for typed equality and path traversal.
	var value any
	if a.Type == "review_document_exists" {
		for _, review := range f.report.Reviews {
			if review.NodePath == a.NodePath {
				form := review.Form.(inputop.InputForm)
				_, ok := form.Documents[a.Path]
				if ok {
					value = true
				}
			}
		}
		if value == nil {
			value = false
		}
		a.Value = true
	} else {
		calls := []OpCall{}
		for _, call := range f.report.Calls {
			if call.NodePath == a.NodePath {
				calls = append(calls, call)
			}
		}
		if a.Type == "op_call_count" {
			value = len(calls)
		} else if len(calls) > 0 {
			value = calls[len(calls)-1].Inputs
		}
	}
	path := "value"
	if a.Type == "op_input_equals" && a.Path != "" {
		path += "." + a.Path
	}
	checks, _ := runRecipeTestAssertions([]Assertion{{Type: "output_equals", Path: path, Value: a.Value}}, map[string]any{"value": value}, nil, nil, "passed", nil, nil)
	checks[0].Type = a.Type
	return checks[0]
}

func copyFixtureSource(root, name, source string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("fixture source must be a regular file: %s", source)
		}
		data, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		return writeFixtureWithMode(root, name, data, 0644|(info.Mode().Perm()&0111))
	}
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		return copyFixtureSource(root, filepath.Join(name, rel), path)
	})
}

func (f *runtimeFixture) captureRepositories(ctx context.Context) error {
	f.report.Repositories = map[string]RepositoryReport{}
	for cell, repo := range f.cells {
		git := func(args ...string) (string, error) {
			b, err := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...).CombinedOutput()
			if err != nil {
				return "", fmt.Errorf("inspect fixture cell %s: %w: %s", cell, err, b)
			}
			return strings.TrimSpace(string(b)), nil
		}
		head, err := git("rev-parse", "HEAD")
		if err != nil {
			return err
		}
		base, err := git("rev-list", "--max-parents=0", "HEAD")
		if err != nil {
			return err
		}
		count, err := git("rev-list", "--count", base+"..HEAD")
		if err != nil {
			return err
		}
		commits, err := strconv.Atoi(count)
		if err != nil {
			return err
		}
		status, err := git("status", "--porcelain")
		if err != nil {
			return err
		}
		changed, err := git("diff", "--name-only", "-z", base, "HEAD")
		if err != nil {
			return err
		}
		r := RepositoryReport{Repo: f.seededRepos[cell], Head: head, NewCommits: commits, Clean: status == "", ChangedFiles: []string{}, Files: map[string]string{}}
		for _, name := range strings.Split(changed, "\x00") {
			if name == "" {
				continue
			}
			r.ChangedFiles = append(r.ChangedFiles, name)
			path, err := fixturePath(repo, name)
			if err != nil {
				return err
			}
			info, err := os.Lstat(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || info.Size() > 65536 {
				continue
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			r.Files[name] = string(b)
		}
		f.report.Repositories[cell] = r
	}
	return nil
}

// Canonicalize the root as well as each file: macOS temporary roots can contain
// symlinks even when the fixture file itself is a normal, confined file.
func observeWorktree(root string, names []string) (map[string]string, error) {
	files := map[string]string{}
	if len(names) == 0 {
		return files, nil
	}
	canonical, err := filepath.EvalSymlinks(root)
	if os.IsNotExist(err) {
		return files, nil
	}
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		path, err := fixturePath(canonical, name)
		if err != nil {
			return nil, err
		}
		resolved, err := filepath.EvalSymlinks(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(canonical, resolved)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("observed file escapes worktree: %s", name)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Size() > 65536 {
			continue
		}
		data, err := os.ReadFile(resolved)
		if err != nil {
			return nil, err
		}
		files[name] = string(data)
	}
	return files, nil
}

// The runtime harness is a tenant with an empty provider by default, rather
// than an unconfigured production runtime. Missing keys are ordinary misses.
type runtimeSecretProvider struct {
	tenant string
	values map[string]string
}

func (p runtimeSecretProvider) ResolveSecrets(ctx context.Context, req jobdb.SecretResolveRequest) (jobdb.SecretResolveResult, error) {
	if err := ctx.Err(); err != nil {
		return jobdb.SecretResolveResult{}, err
	}
	if req.TenantID != p.tenant {
		return jobdb.SecretResolveResult{}, jobdb.ErrSecretResolutionFailed
	}
	out := jobdb.SecretResolveResult{Secrets: map[string]jobdb.SecretValue{}}
	for _, name := range req.Names {
		if value, ok := p.values[name]; ok {
			out.Secrets[name] = jobdb.SecretValue{Value: value}
		}
	}
	return out, nil
}

func snapshotRuntimeValue(ctx context.Context, value, dst any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var normalized any
	if err = json.Unmarshal(raw, &normalized); err != nil {
		return err
	}
	session := secrets.FromContext(ctx)
	var mask func(any) any
	mask = func(value any) any {
		switch v := value.(type) {
		case string:
			return session.Redact(v)
		case map[string]any:
			out := make(map[string]any, len(v))
			for key, item := range v {
				out[session.Redact(key)] = mask(item)
			}
			return out
		case []any:
			for i, item := range v {
				v[i] = mask(item)
			}
			return v
		default:
			return value
		}
	}
	raw, err = json.Marshal(mask(normalized))
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

// caseRuntime includes only the native facilities used by the harness. Both
// backends implement the same contract, including schema and configuration.
type caseRuntime interface {
	jobdb.ConsumerRuntime
	jobdb.JobSchemaRegistry
	jobdb.ConfigurationAdmin
}

// newCaseRuntime owns isolated test stores and synthetic project IDs. Its
// explicit test-only admission supplies no catalog administration and is never
// used by the embedded or remote worker runtime.
func newCaseRuntime(ctx context.Context, root, tenant string, spec *RuntimeCase) (caseRuntime, func() error, error) {
	provider := runtimeSecretProvider{tenant: tenant, values: spec.Secrets}
	if spec.Backend == "sqlite" {
		if err := registerResponseFaultProbe(); err != nil {
			return nil, nil, err
		}
		rt, err := sqlite.NewFromConfig(ctx, sqlite.Config{DBPath: filepath.Join(root, "jobs.db"), SecretProvider: provider, Projects: jobdbcelltest.UnrestrictedProjects{}})
		if err != nil {
			return nil, nil, err
		}
		return rt, func() error { return rt.Close(context.WithoutCancel(ctx)) }, nil
	}
	return toyruntime.New(toyruntime.WithProjects(jobdbcelltest.UnrestrictedProjects{}), toyruntime.WithSecretProvider(provider)), func() error { return nil }, nil
}
