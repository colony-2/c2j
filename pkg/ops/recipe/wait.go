package recipe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/jobdb/pkg/jobdb"
)

type WaitTarget struct {
	Job     string `json:"job,omitempty"`
	retired bool
}

func (target *WaitTarget) UnmarshalJSON(raw []byte) error {
	var input struct {
		Job  string          `json:"job"`
		Goal json.RawMessage `json:"goal"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return err
	}
	*target = WaitTarget{Job: input.Job, retired: input.Goal != nil}
	return nil
}

type WaitPolicy struct {
	On        string `json:"on,omitempty"`
	Condition string `json:"condition,omitempty"`
}

func (p WaitPolicy) normalized(result bool) (WaitPolicy, error) {
	if p.On == "" {
		p.On = "job"
	}
	if p.Condition == "" {
		p.Condition = "success"
		if p.On == "job" && !result {
			p.Condition = "complete"
		}
	}
	if p.On != "job" {
		return p, fmt.Errorf("goal waits are unsupported; use wait.on: job and target.job")
	}
	if p.Condition != "success" && p.Condition != "complete" {
		return p, fmt.Errorf("wait.condition must be success or complete")
	}
	if result && p.Condition != "success" {
		return p, fmt.Errorf("result waits require success")
	}
	return p, nil
}

type ResultSource struct {
	Job string `json:"job"`
}
type dependencyAwaiter interface {
	AwaitDependencies(...jobdb.Dependency) ([]jobdb.DependencyResolution, error)
}

func awaitChild(deps ops.OpDependencies, ctx context.Context, in StartedJob, result bool) (jobdb.DependencyResolution, error) {
	dependency, err := childDependency(deps, in, result)
	if err != nil {
		return jobdb.DependencyResolution{}, err
	}
	binding, err := awaitOne(deps, dependency)
	return binding, resultWaitError(deps, ctx, dependency.Target.JobID, result, binding, err)
}

func childDependency(deps ops.OpDependencies, in StartedJob, result bool) (jobdb.Dependency, error) {
	var zero jobdb.Dependency
	if deps == nil || deps.JobTool() == nil {
		return zero, fmt.Errorf("wait requires job tool")
	}
	if in.TenantID != "" && in.TenantID != deps.JobTool().GetJobKey().TenantId {
		return zero, fmt.Errorf("cross-tenant waits are not supported")
	}
	policy, err := in.Wait.normalized(result)
	if err != nil {
		return zero, err
	}
	if in.Target.retired {
		return zero, fmt.Errorf("goal targets are unsupported; use target.job")
	}
	if in.Target.Job != "" {
		in.JobID = in.Target.Job
	}
	target := jobdb.DependencyTarget{JobID: in.JobID}
	dependency := jobdb.Dependency{Target: target, Condition: jobdb.JobPrereqCondition(policy.Condition)}
	if err := jobdb.ValidateDependencies([]jobdb.Dependency{dependency}); err != nil {
		return zero, err
	}
	return dependency, nil
}

func awaitOne(deps ops.OpDependencies, dependency jobdb.Dependency) (jobdb.DependencyResolution, error) {
	var zero jobdb.DependencyResolution
	waiter, ok := deps.JobTool().(dependencyAwaiter)
	if !ok {
		return zero, fmt.Errorf("structured dependency waits unavailable")
	}
	bindings, err := waiter.AwaitDependencies(dependency)
	if err != nil {
		if len(bindings) == 1 && matchesExactDependency(dependency, bindings[0]) {
			return bindings[0], err
		}
		return zero, err
	}
	if len(bindings) != 1 || !exactJobBinding(dependency, bindings[0]) {
		return zero, fmt.Errorf("missing dependency binding")
	}
	return bindings[0], nil
}

func exactJobBinding(dependency jobdb.Dependency, binding jobdb.DependencyResolution) bool {
	return matchesExactDependency(dependency, binding) && binding.SatisfiedByJobID == dependency.Target.JobID
}

func matchesExactDependency(dependency jobdb.Dependency, binding jobdb.DependencyResolution) bool {
	return dependency.Target.GoalID == "" && dependency.Target.JobID != "" && binding.Target.JobID == dependency.Target.JobID
}

func resultWaitError(deps ops.OpDependencies, ctx context.Context, id string, result bool, binding jobdb.DependencyResolution, err error) error {
	if err != nil && result && binding.State == jobdb.DependencyFailed && id != "" && binding.Target.JobID == id &&
		binding.Failure != nil && binding.Failure.Code == "job_dependency_failed" && binding.Failure.JobID == id && deps.WorkflowControl() != nil {
		_, resultErr := deps.WorkflowControl().JobResult(ctx, jobdb.JobKey{TenantId: deps.JobTool().GetJobKey().TenantId, JobId: id})
		if errors.Is(resultErr, jobdb.ErrJobFailed) || errors.Is(resultErr, jobdb.ErrJobCancelled) {
			failure := *binding.Failure
			failure.Message = fmt.Sprintf("%s: %s", failure.Message, resultErr)
			return (jobdb.DependencyWaitInfo{State: jobdb.DependencyFailed, Failure: &failure}).Err()
		}
	}
	return err
}

func (p WaitPolicy) forSubmission(grouped, result bool) (WaitPolicy, error) {
	if grouped && p.On == "" {
		p.On = "job"
	}
	return p.normalized(result)
}
