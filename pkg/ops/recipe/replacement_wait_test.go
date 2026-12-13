package recipe

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

type replacementTestControl struct {
	fakeWorkflowControl
	links map[string]string
	reads []string
	err   error
}

func (ctl *replacementTestControl) GetJob(_ context.Context, key jobdb.JobKey) (jobdb.JobInfo, error) {
	ctl.reads = append(ctl.reads, key.JobId)
	if replacement, exists := ctl.links[key.JobId]; exists {
		return jobdb.JobInfo{Status: jobdb.JobStatusCancelled, Superseded: replacement}, ctl.err
	}
	return jobdb.JobInfo{Status: jobdb.JobStatusCompleted}, ctl.err
}

type replacementTestWaiter struct {
	fakeJobTool
	calls [][]string
}

func (tool *replacementTestWaiter) AwaitDependencies(dependencies ...jobdb.Dependency) ([]jobdb.DependencyResolution, error) {
	var ids []string
	for _, dep := range dependencies {
		ids = append(ids, dep.Target.JobID)
	}
	tool.calls = append(tool.calls, ids)
	return tool.fakeJobTool.AwaitDependencies(dependencies...)
}

func TestSupersessionLimitAndRepeatedIDs(t *testing.T) {
	for _, scenario := range []string{"ten", "eleven", "repeat"} {
		t.Run(scenario, func(t *testing.T) {
			ctl := &replacementTestControl{links: map[string]string{}}
			ctl.jobResultFunc = func(_ context.Context, key jobdb.JobKey) (jobdb.JobData, error) {
				return jobdb.NewTaskData(map[string]any{"id": key.JobId})
			}
			var path []string
			for index := 0; index <= maxSupersessionHops; index++ {
				id := fmt.Sprintf("A%d", index)
				if scenario == "repeat" {
					id = fmt.Sprintf("A%d", index%2)
				}
				if index > 0 {
					ctl.links[path[index-1]] = id
				}
				path = append(path, id)
			}
			if scenario == "eleven" {
				ctl.links[path[len(path)-1]] = "A11"
			}
			tool := &fakeJobTool{key: jobdb.JobKey{TenantId: "tenant"}}
			deps := ops.NewOpDependenciesBuilder().WithJobTool(tool).WithWorkflowControl(ctl).Build()
			var wait ops.TaskStep
			for _, operation := range GetOps() {
				if operation.GetName() == "recipe.await_result" {
					wait = operation.TaskChain()[0]
				}
			}
			input := map[string]any{"target": map[string]any{"job": "A0"}}
			from := "recipe.await_result:wait_and_get"
			const route = "recipe.await_result:" + replacementStep
			for hop := 0; hop < maxSupersessionHops; hop++ {
				output, err := wait.Invoke(deps, t.Context(), input)
				require.NoError(t, err)
				counted, err := ValidateReplacementRoute("recipe.await_result", from, route, input, output)
				require.NoError(t, err)
				require.True(t, counted)
				checkpoint, err := decodeReplacementWait(output)
				require.NoError(t, err)
				require.Equal(t, path[:hop+2], checkpoint.Slots[0].Path)
				input, from = output, route
				if hop == 0 {
					wait = *wait.FollowUp
				}
			}
			output, err := wait.Invoke(deps, t.Context(), input)
			if scenario == "ten" {
				require.NoError(t, err)
				require.Equal(t, map[string]any{"id": "A10"}, output["outputs"])
				require.NotContains(t, output, "replacement_wait")
			} else {
				require.ErrorContains(t, err, "supersession limit of 10 reached; job IDs walked: "+strings.Join(path, " → "))
				require.Zero(t, ctl.jobResultCalls)
			}
			require.Equal(t, path, tool.awaitArgs)
		})
	}
}

func TestSupersessionCompleteSharedAndSettledTargets(t *testing.T) {
	for _, alreadySettled := range []bool{false, true} {
		t.Run(fmt.Sprintf("settled=%v", alreadySettled), func(t *testing.T) {
			ctl := &replacementTestControl{links: map[string]string{"A": "R", "B": "R"}}
			tool := &replacementTestWaiter{}
			deps := ops.NewOpDependenciesBuilder().WithJobTool(tool).WithWorkflowControl(ctl).Build()
			input := StartedJobs{Items: []StartedJob{{JobID: "A"}, {JobID: "B"}}}
			if alreadySettled {
				input.Items = append(input.Items, StartedJob{JobID: "R"})
			}
			_, err := waitAndNoResult(deps, t.Context(), input)
			var handoff *replacementHandoff
			require.ErrorAs(t, err, &handoff)
			state := handoff.state
			require.Equal(t, []string{"A", "R"}, state.Slots[0].Path)
			require.Equal(t, []string{"B", "R"}, state.Slots[1].Path)
			require.NoError(t, state.run(deps, t.Context(), false))
			require.Equal(t, [][]string{{"A"}, {"B"}, {"R"}}, tool.calls)
			require.Equal(t, []string{"A", "B", "R"}, ctl.reads)
			for _, item := range state.finishedJobs().Items {
				require.Equal(t, "R", item.Result.Job)
			}
		})
	}
}

type fixedBindingWaiter struct {
	fakeJobTool
	binding jobdb.DependencyResolution
	err     error
}

func (tool *fixedBindingWaiter) AwaitDependencies(...jobdb.Dependency) ([]jobdb.DependencyResolution, error) {
	return []jobdb.DependencyResolution{tool.binding}, tool.err
}

func TestExactJobSupersessionRejectsMismatchedBinding(t *testing.T) {
	tool := &fixedBindingWaiter{binding: jobdb.DependencyResolution{
		Target: jobdb.ExactDependencyTarget{JobID: "B"}, State: jobdb.DependencySatisfied, SatisfiedByJobID: "other",
	}}
	control := &replacementTestControl{}
	deps := ops.NewOpDependenciesBuilder().WithJobTool(tool).WithWorkflowControl(control).Build()
	wait := replacementWait{Batch: true, Slots: []replacementSlot{{Condition: jobdb.JobPrereqComplete, Path: []string{"A", "B"}}}}
	require.ErrorContains(t, wait.run(deps, t.Context(), false), "invalid replacement dependency binding")
	_, err := awaitChild(deps, t.Context(), StartedJob{JobID: "B"}, true)
	require.ErrorContains(t, err, "missing dependency binding")
	require.Empty(t, wait.Slots[0].Result)
	require.Empty(t, control.reads)
	require.Zero(t, control.jobResultCalls)
}

func TestExactJobSupersessionResultFailure(t *testing.T) {
	failure := jobdb.DependencyFailure{Code: "job_dependency_failed", JobID: "B", Message: "B did not succeed"}
	failed := (jobdb.DependencyWaitInfo{State: jobdb.DependencyFailed, Failure: &failure}).Err()
	tool := &fixedBindingWaiter{binding: jobdb.DependencyResolution{
		Target: jobdb.ExactDependencyTarget{JobID: "B"}, State: jobdb.DependencyFailed, Failure: &failure,
	}, err: failed}
	control := &replacementTestControl{}
	control.jobResultFunc = func(_ context.Context, key jobdb.JobKey) (jobdb.JobData, error) {
		require.Equal(t, "B", key.JobId)
		return nil, fmt.Errorf("%w: B's task failed", jobdb.ErrJobFailed)
	}
	deps := ops.NewOpDependenciesBuilder().WithJobTool(tool).WithWorkflowControl(control).Build()
	wait := replacementWait{Slots: []replacementSlot{{Condition: jobdb.JobPrereqSuccess, Path: []string{"A", "B"}}}}
	err := wait.run(deps, t.Context(), false)
	var typed interface{ NonRetryable() bool }
	require.ErrorAs(t, err, &typed)
	require.True(t, typed.NonRetryable())
	var app *jobdb.AppError
	require.ErrorAs(t, err, &app)
	decoded, ok := jobdb.DependencyFailureFromAppError(app.Payload)
	require.True(t, ok)
	var decodedFailure *jobdb.DependencyFailedError
	require.ErrorAs(t, decoded, &decodedFailure)
	got := decodedFailure.Failure
	require.Equal(t, "B", got.JobID)
	require.Contains(t, got.Message, "B's task failed")
	require.Equal(t, "B did not succeed", failure.Message)
	require.Equal(t, 1, control.jobResultCalls)

	tool.binding.Target = jobdb.ExactDependencyTarget{JobID: "other"}
	err = wait.run(deps, t.Context(), false)
	require.ErrorIs(t, err, failed)
	require.Equal(t, []string{"B"}, control.reads)
	require.Equal(t, 1, control.jobResultCalls)
}

func TestSupersessionRejectsNonAdvancingContinuation(t *testing.T) {
	const route = "recipe.await_result:" + replacementStep
	state := replacementWait{Slots: []replacementSlot{{Condition: jobdb.JobPrereqSuccess, Path: []string{"A", "B"}}}}
	input := map[string]any{"replacement_wait": state}
	_, err := ValidateReplacementRoute("recipe.await_result", route, route, input, input)
	require.ErrorContains(t, err, "no supersession progress")
	state.Slots = []replacementSlot{{Condition: jobdb.JobPrereqSuccess, Path: []string{"X", "B", "C"}}}
	_, err = ValidateReplacementRoute("recipe.await_result", route, route, input, map[string]any{"replacement_wait": state})
	require.ErrorContains(t, err, "invalid replacement wait checkpoint")
}

func TestSupersessionReadFailureAndSoftStatus(t *testing.T) {
	tool := &fakeJobTool{key: jobdb.JobKey{TenantId: "tenant"}}
	ctl := &replacementTestControl{links: map[string]string{"A": "B", "B": ""}}
	ctl.inspectFunc = func(_ context.Context, key jobdb.JobKey) (workflowctl.JobInspection, error) {
		return workflowctl.JobInspection{JobKey: key, Status: "cancelled", Terminal: true, FailureMessage: "ordinary cancellation"}, nil
	}
	deps := ops.NewOpDependenciesBuilder().WithJobTool(tool).WithWorkflowControl(ctl).Build()
	input := AwaitResultSoftInput{Target: WaitTarget{Job: "A"}}
	_, err := awaitResultSoft(deps, t.Context(), input)
	var handoff *replacementHandoff
	require.ErrorAs(t, err, &handoff)
	result, err := continueReplacementWait(deps, t.Context(), "recipe.await_result_soft", map[string]any{"replacement_wait": handoff.state})
	require.NoError(t, err)
	require.Equal(t, "B", result["job_id"])
	require.Equal(t, "B", result["result"].(map[string]any)["job"])
	require.Equal(t, "ordinary cancellation", result["failure_message"])

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = awaitResultSoft(deps, ctx, input)
	require.ErrorIs(t, err, context.Canceled)
	ctl.err = errors.New("scoped job read refused")
	_, err = awaitResultSoft(deps, t.Context(), input)
	require.ErrorIs(t, err, ctl.err)
	require.Equal(t, []string{"A", "B", "A"}, tool.awaitArgs)
	input.ReturnWhen = returnWhenCurrentStatus
	status, err := awaitResultSoft(deps, t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, "A", status.JobID)
	require.Equal(t, []string{"A", "B", "A"}, ctl.reads)
}

func TestSupersessionOrdinaryOrderedWaits(t *testing.T) {
	tool := &fakeJobTool{key: jobdb.JobKey{TenantId: "tenant"}}
	deps := ops.NewOpDependenciesBuilder().WithJobTool(tool).Build()
	group := ChildGroupStepState{}
	var order []string
	for index := range 80 {
		id := fmt.Sprintf("child-%d", index)
		order = append(order, id)
		group.Children = append(group.Children, ChildGroupChildRecord{Key: id, Status: "started", JobID: id, Wait: WaitPolicy{Condition: "success"}})
	}
	awaited, err := awaitChildGroup(deps, t.Context(), group)
	require.NoError(t, err)
	require.Equal(t, order, tool.awaitArgs)
	for index, child := range awaited.Children {
		require.Equal(t, order[index], child.Result.Job)
	}
	tool.awaitArgs = nil
	tool.awaitErr = &jobdb.JobFailedError{Cause: jobdb.AppError{Payload: jobdb.AppErrorPayload{Message: "ordinary first-slot failure"}}}
	jobs := StartedJobs{Items: []StartedJob{{JobID: "success-first", Wait: WaitPolicy{Condition: "success"}}, {JobID: "complete-second"}}}
	_, err = waitAndNoResult(deps, t.Context(), jobs)
	require.ErrorIs(t, err, tool.awaitErr)
	require.Equal(t, []string{"success-first"}, tool.awaitArgs)
}
