package recipe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/fatih/structs"
)

const replacementStep = "await_replacement"
const maxSupersessionHops = 10

type replacementWait struct {
	Jobs  *StartedJobs         `json:"jobs,omitempty"`
	Group *ChildGroupStepState `json:"group,omitempty"`
	Soft  bool                 `json:"soft,omitempty"`
	Batch bool                 `json:"batch,omitempty"`
	Slots []replacementSlot    `json:"slots"`
}

type replacementSlot struct {
	Index     int                      `json:"index"`
	Condition jobdb.JobPrereqCondition `json:"condition"`
	Path      []string                 `json:"path"`
	Result    string                   `json:"result,omitempty"`
	Failure   string                   `json:"failure,omitempty"`
}

func (slot replacementSlot) dependency() jobdb.Dependency {
	return jobdb.Dependency{Target: jobdb.DependencyTarget{JobID: slot.Path[len(slot.Path)-1]}, Condition: slot.Condition}
}

type replacementHandoff struct{ state replacementWait }

func (*replacementHandoff) Error() string { return "recipe wait redirected to replacement" }

func (wait *replacementWait) addSlot(deps ops.OpDependencies, index int, job StartedJob, result bool) error {
	dep, err := childDependency(deps, job, result)
	if err != nil {
		return err
	}
	wait.Slots = append(wait.Slots, replacementSlot{Index: index, Condition: dep.Condition, Path: []string{dep.Target.JobID}})
	return nil
}

type jobReader interface {
	GetJob(context.Context, jobdb.JobKey) (jobdb.JobInfo, error)
}

func readReplacement(deps ops.OpDependencies, ctx context.Context, id string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	reader, ok := deps.WorkflowControl().(jobReader)
	if !ok {
		return "", nil
	}
	key := jobdb.JobKey{TenantId: deps.JobTool().GetJobKey().TenantId, JobId: id}
	info, err := reader.GetJob(ctx, key)
	if err != nil {
		return "", fmt.Errorf("inspect resolved job %s for supersession: %w", id, err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if info.Status != jobdb.JobStatusCancelled || info.Superseded == "" {
		return "", nil
	}
	if !validReplacementID(info.Superseded) {
		return "", fmt.Errorf("invalid replacement ID on cancelled job %s", id)
	}
	return info.Superseded, nil
}

func validReplacementID(id string) bool {
	return id != "" && strings.TrimSpace(id) == id
}

func (slot *replacementSlot) follow(id string) error {
	if len(slot.Path) > maxSupersessionHops {
		return fmt.Errorf("supersession limit of %d reached; job IDs walked: %s", maxSupersessionHops, strings.Join(slot.Path, " → "))
	}
	slot.Path = append(slot.Path, id)
	return nil
}

func (wait *replacementWait) run(deps ops.OpDependencies, ctx context.Context, initial bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if wait.Batch {
		return wait.runCompleteBatch(deps, ctx, initial)
	}
	settled := map[jobdb.Dependency]replacementSlot{}
	for index := range wait.Slots {
		slot := &wait.Slots[index]
		dep := slot.dependency()
		if slot.Result != "" {
			settled[dep] = *slot
			continue
		}
		if previous, ok := settled[dep]; ok && len(slot.Path) > 1 {
			slot.Result, slot.Failure = previous.Result, previous.Failure
			continue
		}
		id := dep.Target.JobID
		binding, waitErr := awaitOne(deps, dep)
		terminalErr := isSoftChildTerminalError(waitErr)
		if waitErr != nil && !(binding.State == jobdb.DependencyFailed && binding.Target == dep.Target) && !((wait.Soft || wait.Group != nil) && terminalErr) {
			return waitErr
		}
		if errors.Is(waitErr, context.Canceled) || errors.Is(waitErr, context.DeadlineExceeded) {
			return waitErr
		}
		replacement, err := readReplacement(deps, ctx, id)
		if err != nil {
			return err
		}
		if replacement != "" {
			if err := slot.follow(replacement); err != nil {
				return err
			}
			return &replacementHandoff{state: *wait}
		}
		if waitErr != nil {
			switch {
			case wait.Group != nil:
				slot.Result, slot.Failure = id, waitErr.Error()
			case wait.Soft && terminalErr:
				slot.Result = id
			default:
				return resultWaitError(deps, ctx, id, wait.Jobs == nil && !wait.Soft, binding, waitErr)
			}
		} else {
			slot.Result = binding.SatisfiedByJobID
		}
		settled[dep] = *slot
	}
	return nil
}

func (wait *replacementWait) runCompleteBatch(deps ops.OpDependencies, ctx context.Context, initial bool) error {
	settled := map[string]string{}
	for _, slot := range wait.Slots {
		if slot.Result != "" {
			settled[slot.dependency().Target.JobID] = slot.Result
		}
	}
	bindings := map[string]string{}
	var targets []jobdb.Dependency
	for _, slot := range wait.Slots {
		dep := slot.dependency()
		id := dep.Target.JobID
		if slot.Result != "" {
			continue
		}
		if initial {
			binding, err := awaitOne(deps, dep)
			if err != nil {
				return err
			}
			bindings[id] = binding.SatisfiedByJobID
		} else if _, present := bindings[id]; !present {
			bindings[id] = settled[id]
			if settled[id] == "" {
				targets = append(targets, dep)
			}
		}
	}
	if len(targets) > 0 {
		waiter, ok := deps.JobTool().(dependencyAwaiter)
		if !ok {
			return fmt.Errorf("structured dependency waits unavailable")
		}
		resolved, err := waiter.AwaitDependencies(targets...)
		if err != nil {
			return err
		}
		if len(resolved) != len(targets) {
			return fmt.Errorf("missing replacement dependency bindings")
		}
		for index, binding := range resolved {
			if binding.Target != targets[index].Target || binding.SatisfiedByJobID == "" {
				return fmt.Errorf("invalid replacement dependency binding")
			}
			bindings[binding.Target.JobID] = binding.SatisfiedByJobID
		}
	}
	links := map[string]string{}
	followed := false
	for index := range wait.Slots {
		slot := &wait.Slots[index]
		if slot.Result != "" {
			continue
		}
		id := slot.dependency().Target.JobID
		link, known := links[id]
		if !known && settled[id] == "" {
			var err error
			link, err = readReplacement(deps, ctx, id)
			if err != nil {
				return err
			}
			links[id] = link
		}
		if link == "" {
			slot.Result = bindings[id]
		} else {
			if err := slot.follow(link); err != nil {
				return err
			}
			followed = true
		}
	}
	if followed {
		return &replacementHandoff{state: *wait}
	}
	return nil
}

func (wait replacementWait) finishedJobs() StartedJobs {
	out := *wait.Jobs
	for _, slot := range wait.Slots {
		out.Items[slot.Index].Result = &ResultSource{Job: slot.Result}
	}
	return out
}

func (wait replacementWait) finishedGroup() ChildGroupStepState {
	out := *wait.Group
	for _, slot := range wait.Slots {
		child := &out.Children[slot.Index]
		child.Result = ResultSource{Job: slot.Result}
		if slot.Failure != "" {
			child.Status = "failed"
			child.Error = slot.Failure
		}
	}
	return out
}

var replacementOrigins = map[string]string{
	"recipe.await_result":           "wait_and_get",
	"recipe.await_result_soft":      "inspect",
	"recipe.run_and_get_result":     "finish",
	"recipes.run_and_wait":          "await",
	ChildGroupRunAndGetResultOpType: "await",
}

type opWithReplacement struct {
	ops.RegisterableOp
	chain []ops.TaskStep
}

func (op opWithReplacement) TaskChain() []ops.TaskStep { return op.chain }

func withReplacementSteps(list []ops.RegisterableOp) []ops.RegisterableOp {
	for index, op := range list {
		name := op.GetMetadata().Type
		origin := replacementOrigins[name]
		if origin == "" {
			continue
		}
		chain := slices.Clone(op.TaskChain())
		for stepIndex := range chain {
			step := &chain[stepIndex]
			if step.Name != origin {
				continue
			}
			route := name + ":" + replacementStep
			step.Invoke = routeReplacement(step.Invoke, route)
			followUp := ops.TaskStep{
				Name: replacementStep, InputType: reflect.TypeFor[map[string]any](),
				OutputType: step.OutputType, NextStepTask: step.NextStepTask, RoutedInput: true,
				Invoke: routeReplacement(func(deps ops.OpDependencies, ctx context.Context, input map[string]any) (map[string]any, error) {
					return continueReplacementWait(deps, ctx, name, input)
				}, route),
			}
			step.FollowUp = &followUp
			list[index] = opWithReplacement{RegisterableOp: op, chain: chain}
		}
	}
	return list
}

type waitInvoke = func(ops.OpDependencies, context.Context, map[string]any) (map[string]any, error)

func routeReplacement(invoke waitInvoke, route string) waitInvoke {
	return func(deps ops.OpDependencies, ctx context.Context, input map[string]any) (map[string]any, error) {
		output, err := invoke(deps, ctx, input)
		handoff, ok := err.(*replacementHandoff)
		if !ok {
			return output, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		deps.SetNextTaskType(route)
		return map[string]any{"replacement_wait": handoff.state}, nil
	}
}

func decodeReplacementWait(input map[string]any) (replacementWait, error) {
	var state replacementWait
	if len(input) != 1 || input["replacement_wait"] == nil {
		return state, fmt.Errorf("missing replacement wait checkpoint")
	}
	raw, err := json.Marshal(input["replacement_wait"])
	if err == nil {
		err = json.Unmarshal(raw, &state)
	}
	return state, err
}

func continueReplacementWait(deps ops.OpDependencies, ctx context.Context, op string, input map[string]any) (map[string]any, error) {
	state, err := decodeReplacementWait(input)
	if err != nil {
		return nil, err
	}
	if err := state.validateSlots(op); err != nil {
		return nil, err
	}
	if err := state.run(deps, ctx, false); err != nil {
		return nil, err
	}
	var output any
	switch {
	case state.Jobs != nil:
		output = state.finishedJobs()
	case state.Group != nil:
		output = state.finishedGroup()
	case state.Soft:
		output, err = inspectExactResult(deps, ctx, state.Slots[0].Result, returnWhenTerminal)
	default:
		output, err = collectWaitedResult(deps, ctx, state.Slots[0].Result)
	}
	fields := structs.New(output)
	fields.TagName = "json"
	return fields.Map(), err
}

func ValidateReplacementRoute(op, from, to string, input, output map[string]any) (bool, error) {
	origin := replacementOrigins[op]
	if origin == "" || to != op+":"+replacementStep {
		return false, nil
	}
	invalid := fmt.Errorf("invalid replacement wait checkpoint for %s", op)
	state, err := decodeReplacementWait(output)
	if err != nil {
		return false, fmt.Errorf("%w: %v", invalid, err)
	}
	var prior replacementWait
	first := from == op+":"+origin
	if !first {
		if from != to {
			return false, invalid
		}
		prior, err = decodeReplacementWait(input)
		if err != nil || len(prior.Slots) != len(state.Slots) || prior.Soft != state.Soft || prior.Batch != state.Batch ||
			!reflect.DeepEqual(prior.Jobs, state.Jobs) || !reflect.DeepEqual(prior.Group, state.Group) {
			return false, invalid
		}
	} else {
		switch {
		case state.Jobs != nil:
			var original StartedJobs
			if err := ops.DecodeWithJsonTags(input, &original); err != nil || !slices.Equal(state.Jobs.JobIDs, original.JobIDs) || !slices.EqualFunc(state.Jobs.Items, original.Items, func(a, b StartedJob) bool {
				return a.JobID == b.JobID && a.TenantID == b.TenantID && a.Target == b.Target && a.Wait == b.Wait
			}) {
				return false, invalid
			}
		case state.Group != nil:
			var original ChildGroupStepState
			if err := ops.DecodeWithJsonTags(input, &original); err != nil || !slices.EqualFunc(state.Group.Children, original.Children, func(a, b ChildGroupChildRecord) bool {
				return a.Key == b.Key && a.JobID == b.JobID && a.Required == b.Required && a.Status == b.Status && a.Wait == b.Wait
			}) {
				return false, invalid
			}
		case op == "recipe.run_and_get_result":
			var original StartedJob
			if err := ops.DecodeWithJsonTags(input, &original); err != nil || len(state.Slots) != 1 || len(state.Slots[0].Path) < 1 || state.Slots[0].Path[0] != original.JobID {
				return false, invalid
			}
		}
	}
	if err := state.validateSlots(op); err != nil {
		return false, fmt.Errorf("%w: %v", invalid, err)
	}
	progress := 0
	pending := false
	for index, slot := range state.Slots {
		previous := slot
		if first {
			previous.Path, previous.Result, previous.Failure = slot.Path[:1], "", ""
		} else {
			previous = prior.Slots[index]
		}
		if previous.Index != slot.Index || previous.Condition != slot.Condition || len(slot.Path) < len(previous.Path) || !slices.Equal(slot.Path[:len(previous.Path)], previous.Path) {
			return false, invalid
		}
		if previous.Result != "" && !reflect.DeepEqual(previous, slot) {
			return false, invalid
		}
		added := len(slot.Path) - len(previous.Path)
		if added > 1 || (added == 1 && (slot.Result != "" || pending && !state.Batch)) {
			return false, invalid
		}
		if pending && !state.Batch && slot.Result != "" {
			return false, invalid
		}
		if state.Batch && slot.Result == "" && added != 1 {
			return false, invalid
		}
		pending = pending || slot.Result == ""
		progress += added
	}
	if progress == 0 {
		return false, fmt.Errorf("%w: no supersession progress", invalid)
	}
	return true, nil
}

func (wait replacementWait) validateSlots(op string) error {
	var expected []StartedJob
	var positions []int
	valid := !(wait.Jobs != nil && wait.Group != nil)
	switch op {
	case "recipes.run_and_wait":
		valid = valid && wait.Jobs != nil && !wait.Soft
		if valid {
			for index, job := range wait.Jobs.Items {
				expected = append(expected, job)
				positions = append(positions, index)
			}
		}
	case ChildGroupRunAndGetResultOpType:
		valid = valid && wait.Group != nil && !wait.Soft && !wait.Batch
		if valid {
			for index, child := range wait.Group.Children {
				if child.Status == "started" {
					expected = append(expected, StartedJob{JobID: child.JobID, Wait: child.Wait})
					positions = append(positions, index)
				}
			}
		}
	default:
		valid = wait.Jobs == nil && wait.Group == nil && !wait.Batch && wait.Soft == (op == "recipe.await_result_soft") && len(wait.Slots) == 1
	}
	if !valid || len(wait.Slots) == 0 || ((wait.Jobs != nil || wait.Group != nil) && len(positions) != len(wait.Slots)) {
		return fmt.Errorf("slot count or wait mode changed")
	}
	allComplete := true
	for index, slot := range wait.Slots {
		if len(slot.Path) == 0 || len(slot.Path) > maxSupersessionHops+1 || (slot.Failure != "" && (wait.Group == nil || slot.Result == "")) {
			return fmt.Errorf("invalid slot %d", index)
		}
		for _, id := range slot.Path {
			if !validReplacementID(id) {
				return fmt.Errorf("invalid job ID in slot %d", index)
			}
		}
		position, condition := 0, jobdb.JobPrereqSuccess
		if wait.Soft {
			condition = jobdb.JobPrereqComplete
		}
		if expected != nil {
			job := expected[index]
			id := job.JobID
			if job.Target.Job != "" {
				id = job.Target.Job
			}
			policy, err := job.Wait.normalized(false)
			if err != nil || id != slot.Path[0] {
				return fmt.Errorf("original job or policy changed in slot %d", index)
			}
			position, condition = positions[index], jobdb.JobPrereqCondition(policy.Condition)
		}
		if position != slot.Index || condition != slot.Condition {
			return fmt.Errorf("position or condition changed in slot %d", index)
		}
		allComplete = allComplete && condition == jobdb.JobPrereqComplete
	}
	if wait.Jobs != nil && wait.Batch != allComplete {
		return fmt.Errorf("batch does not match effective policies")
	}
	return nil
}
