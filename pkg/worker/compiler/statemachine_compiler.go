package compiler

import (
	"errors"
	"fmt"

	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/template"
	"github.com/colony-2/c2j/pkg/workflow"
)

// ExecuteStateMachine runs the state machine with the new StateMap format
func (d DefaultRecipeExecutor) ExecuteStateMachine(ctx workflow.Context, parentContext *template.ResolutionContext, metadata recipe.NodeMetadata, outputTemplate map[string]interface{}, stateMap *recipe.StateMap, opts ...ExecutionOptions) error {
	return executeNodeScope(ctx, parentContext, metadata, template.ScopeStateMachine, "", func(inner workflow.Context, state *template.ResolutionContext, meta recipe.NodeMetadata) error {
		return d.executeStateMachineBody(inner, state, meta, outputTemplate, stateMap, opts...)
	})
}
func (d DefaultRecipeExecutor) executeStateMachineBody(ctx workflow.Context, parentContext *template.ResolutionContext, metadata recipe.NodeMetadata, outputTemplate map[string]interface{}, stateMap *recipe.StateMap, opts ...ExecutionOptions) error {
	if metadata.Workspace != nil {
		return withNodeWorkspace(ctx, parentContext, metadata, func(inner workflow.Context, scoped *template.ResolutionContext, meta recipe.NodeMetadata) error {
			return d.executeStateMachineBody(inner, scoped, meta, outputTemplate, stateMap, opts...)
		})
	}

	// Create resolution context for the state machine
	resolvedInputs, err := parentContext.ResolveCompositeInputs(metadata.Inputs)
	if err != nil {
		return fmt.Errorf("failed to resolve state machine inputs: %w", err)
	}
	resolvedInputs, err = prepareCompositeInputs(metadata, resolvedInputs)
	if err != nil {
		return fmt.Errorf("state machine inputs do not match schema. %w", err)
	}

	resCtx, err := parentContext.NewChildContext(template.ScopeStateMachine, metadata, "", resolvedInputs)
	if err != nil {
		return fmt.Errorf("failed to create resolution context: %w", err)
	}
	if ctx.ScopeState != nil {
		ctx.ScopeState(resCtx)
	}
	if err := resCtx.ResolveVars(metadata.Vars); err != nil {
		return fmt.Errorf("failed to resolve state machine vars: %w", err)
	}
	if err := resCtx.ResolveExecutionNeeds(metadata.ExecutionNeeds); err != nil {
		return err
	}
	if len(metadata.Catch) > 0 {
		resCtx.Options.CatchBeforeRetry = true
	}
	if err := seedStateMachinePlaceholders(resCtx, stateMap); err != nil {
		return err
	}

	var observer StateObserver

	if len(opts) > 1 {
		return fmt.Errorf("too many execution options specified")
	}
	if len(opts) == 1 && opts[0].StateObserver != nil {
		observer = opts[0].StateObserver
	} else {
		observer = NoOpStateObserver{}
	}

	// Resolve initial state using the same transition evaluator used by per-state transitions.
	initialDecision, err := evaluateInitialState(observer, stateMap.Initial, resCtx)
	if err != nil {
		return err
	}
	currentState := initialDecision.To
	currentTransition := initialDecision.Transition
	if _, ok := stateMap.States[currentState]; !ok {
		return fmt.Errorf("state '%s' not found", currentState)
	}

	if resCtx.Options.Mode == template.ModeValidate && resCtx.Options.ValidationMode == string(ValidateAll) {
		stateNames := sortedStateNames(stateMap.States)
		lastStateName := ""
		lastStateDef := recipe.State{}
		incoming := buildValidationIncomingEdges(metadata.Catch, stateMap, resCtx)
		for _, stateName := range stateNames {
			stateDef := stateMap.States[stateName]
			for _, incomingTransition := range validationTransitionsForState(stateName, incoming) {
				observer.StateEntered(stateName)
				if _, err := d.runState(ctx, resCtx, stateName, stateDef, incomingTransition); err != nil {
					return fmt.Errorf("state '%s' execution failed: %w", stateName, err)
				}
				observer.StateExited(stateName)
			}
			lastStateName = stateName
			lastStateDef = stateDef
			if _, err := evaluateTransitionsWithContext(observer, stateDef.Transitions, resCtx, stateName); err != nil {
				return fmt.Errorf("failed to evaluate state transitions: %w", err)
			}
		}

		resolvedOutputs, err := resCtx.ResolveMap(outputTemplate)
		if err != nil {
			return fmt.Errorf("failed to resolve state machine outputs: %w", err)
		}

		return completeNodeScope(ctx, resCtx, template.ExecutionOutput{Outputs: resolvedOutputs, ArtifactRefs: stateArtifacts(resCtx, lastStateName, lastStateDef), Artifacts: resCtx.GetLastArtifacts()})
	}

	// Execute state machine. Always run the current state at least once, even if it is terminal.
	for {
		// Get current state definition
		stateDef, exists := stateMap.States[currentState]
		if !exists {
			return fmt.Errorf("state '%s' not found", currentState)
		}

		// Pin a direct hook before the state's retry scope. Retries execute the
		// recorded definition; a later state visit prepares a new invocation.
		if hook, ok := stateDef.NodeImpl.(*recipe.NodeInclude); ok && hook.Include.Bind != "late" {
			call := *hook
			call.ID = currentState
			prepared, err := prepareHook(ctx, resCtx, &call)
			if err != nil {
				return err
			}
			stateDef.Node = prepared
		}
		observer.StateEntered(currentState)
		stateContext := ctx.WithPackageAdviceStep(workflow.PackageAdviceStep{State: currentState})
		var stateResult stateRunResult
		var err error
		if call, ok := stateDef.NodeImpl.(*recipe.NodeInclude); ok && call.Include.Bind == "late" {
			stateResult, err = d.runLateStateWithMachineCatch(stateContext, resCtx, currentState, stateDef, currentTransition, metadata.Catch)
		} else {
			stateResult, err = d.runStateWithMachineCatch(stateContext, resCtx, currentState, stateDef, currentTransition, metadata.Catch)
		}
		var handled *machineCatchHandledError
		if errors.As(err, &handled) {
			return nil
		}
		observer.StateExited(currentState)
		if err != nil {
			return err
		}
		if stateResult.Route != nil {
			if _, ok := stateMap.States[stateResult.Route.To]; !ok {
				return fmt.Errorf("catch target state %q not found", stateResult.Route.To)
			}
			ctx.Observe(workflow.Observation{Kind: "route_selected", Scope: resCtx, Transition: *stateResult.Route})
			currentState = stateResult.Route.To
			currentTransition = *stateResult.Route
			continue
		}
		// Terminal states end the machine after they run.
		if isTerminalState(currentState, stateMap.States) {
			break
		}

		// Evaluate transitions using resolution context
		decision, err := evaluateTransitionsWithContext(observer, stateDef.Transitions, resCtx, currentState)
		if err != nil {
			return fmt.Errorf("failed to evaluate state transitions: %w", err)
		}
		if decision.To == "" {
			// No transition matched, state machine completes
			break
		}

		ctx.Observe(workflow.Observation{Kind: "transition_selected", Scope: resCtx, Transition: decision.Transition})
		currentState = decision.To
		currentTransition = decision.Transition
	}

	// Return final outputs
	finalState, ok := stateMap.States[currentState]
	if currentState != "" && !ok {
		return fmt.Errorf("state '%s' not found", currentState)
	}

	resolvedOutputs, err := resCtx.ResolveMap(outputTemplate)
	if err != nil {
		return fmt.Errorf("failed to resolve state machine outputs: %w", err)
	}

	return completeNodeScope(ctx, resCtx, template.ExecutionOutput{Outputs: resolvedOutputs, ArtifactRefs: stateArtifacts(resCtx, currentState, finalState), Artifacts: resCtx.GetLastArtifacts()})
}

type validationIncomingEdges struct {
	normal bool
	catch  []template.TransitionData
}

func buildValidationIncomingEdges(containerCatch []recipe.CatchClause, stateMap *recipe.StateMap, resCtx *template.ResolutionContext) map[string]validationIncomingEdges {
	incoming := make(map[string]validationIncomingEdges, len(stateMap.States))
	for _, transition := range stateMap.Initial.Transitions() {
		entry := incoming[transition.To]
		entry.normal = true
		incoming[transition.To] = entry
	}
	for source, state := range stateMap.States {
		for _, transition := range state.Transitions {
			entry := incoming[transition.To]
			entry.normal = true
			incoming[transition.To] = entry
		}
		for _, catchTransition := range validationCatchTransitions(state.GetMetadata().Catch, resCtx, source) {
			entry := incoming[catchTransition.To]
			entry.catch = append(entry.catch, catchTransition)
			incoming[catchTransition.To] = entry
		}
	}
	for _, catchTransition := range validationCatchTransitions(containerCatch, resCtx, "") {
		entry := incoming[catchTransition.To]
		entry.catch = append(entry.catch, catchTransition)
		incoming[catchTransition.To] = entry
	}
	return incoming
}

func validationTransitionsForState(stateName string, incoming map[string]validationIncomingEdges) []template.TransitionData {
	entry, ok := incoming[stateName]
	out := []template.TransitionData{}
	if !ok || entry.normal {
		out = append(out, template.NewTransitionData("", stateName, nil))
	}
	out = append(out, entry.catch...)
	return out
}

func validationCatchTransitions(clauses []recipe.CatchClause, resCtx *template.ResolutionContext, sourceState string) []template.TransitionData {
	if len(clauses) == 0 {
		return nil
	}
	out := []template.TransitionData{}
	failureCtx := resCtx.WithFailure(validationFailure)
	for _, clause := range clauses {
		if clause.To == "" {
			continue
		}
		payload, err := failureCtx.ResolveMap(clause.Payload)
		if err != nil {
			payload = map[string]interface{}{}
		}
		out = append(out, template.NewFailureTransitionData(sourceState, clause.To, payload, validationFailure))
	}
	return out
}

type transitionDecision struct {
	To         string
	Transition template.TransitionData
}

func evaluateInitialState(obs StateObserver, initial recipe.InitialTransitions, resCtx *template.ResolutionContext) (transitionDecision, error) {
	if len(initial) == 0 {
		return transitionDecision{}, fmt.Errorf("state machine initial state is required")
	}
	decision, err := evaluateTransitionsWithContext(obs, initial.Transitions(), resCtx, "")
	if err != nil {
		return transitionDecision{}, fmt.Errorf("failed to evaluate initial transitions: %w", err)
	}
	if decision.To == "" {
		return transitionDecision{}, fmt.Errorf("state machine initial transitions did not match any state")
	}
	return decision, nil
}

// isTerminalState checks if a state is terminal using the new State type
func isTerminalState(stateName string, states map[string]recipe.State) bool {
	state, exists := states[stateName]
	if !exists {
		return true // Non-existent state is terminal
	}
	return len(state.Transitions) == 0
}

// evaluateTransitionsWithContext evaluates transitions using resolution context
func evaluateTransitionsWithContext(obs StateObserver, transitions []recipe.Transition, resCtx *template.ResolutionContext, stateName string) (transitionDecision, error) {
	for idx, transition := range transitions {
		evalCtx := transitionSourceContext(resCtx, stateName, transition.To)
		expr := transition.When.String()
		shouldTransition, err := evalCtx.EvaluateCEL(expr)
		obs.TransitionEvalauted(transition.When.String(), shouldTransition, transition.To)
		if err != nil {
			return transitionDecision{}, fmt.Errorf("transition evaluation failed at transition %d from %q to %q: failed to evaluate condition: %w", idx, stateName, transition.To, err)
		}

		if shouldTransition {
			payload, err := renderTransitionPayload(resCtx, transition, stateName)
			if err != nil {
				return transitionDecision{}, fmt.Errorf("transition evaluation failed at transition %d from %q to %q: %w", idx, stateName, transition.To, err)
			}
			notifyTransitionSelected(obs, stateName, transition.To, payload)
			return transitionDecision{
				To:         transition.To,
				Transition: template.NewTransitionData(stateName, transition.To, payload),
			}, nil
		}
	}
	return transitionDecision{}, nil
}

func notifyTransitionSelected(obs StateObserver, from string, to string, payload map[string]interface{}) {
	if selected, ok := obs.(TransitionSelectionObserver); ok {
		selected.TransitionSelected(from, to, payload)
	}
}

func renderTransitionPayload(resCtx *template.ResolutionContext, transition recipe.Transition, stateName string) (map[string]interface{}, error) {
	if len(transition.Payload) == 0 {
		return map[string]interface{}{}, nil
	}
	payloadCtx := transitionSourceContext(resCtx, stateName, transition.To)
	payload, err := payloadCtx.ResolveMap(transition.Payload)
	if err != nil {
		return nil, fmt.Errorf("failed to render payload for transition to %q: %w", transition.To, err)
	}
	return payload, nil
}

func transitionSourceContext(resCtx *template.ResolutionContext, stateName string, to string) *template.ResolutionContext {
	evalCtx := &template.ResolutionContext{
		ScopeType:    resCtx.ScopeType,
		Options:      resCtx.Options,
		TemplateData: resCtx.TemplateData,
		CELEnv:       resCtx.CELEnv,
	}
	evalCtx.TemplateData.Context = resCtx.TaskExecutionContext()
	evalCtx.TemplateData.Outputs = sourceStateOutputs(resCtx, stateName)
	evalCtx.TemplateData.Transition = template.NewTransitionData(stateName, to, nil)
	return evalCtx
}

func sourceStateOutputs(resCtx *template.ResolutionContext, stateName string) map[string]interface{} {
	if stateName == "" {
		return map[string]interface{}{}
	}
	state, ok := resCtx.TemplateData.States[stateName]
	if !ok || state.Outputs == nil {
		return map[string]interface{}{}
	}
	return state.Outputs
}

type stateRunResult struct {
	Route *template.TransitionData
}

// Machine handlers run after state handlers and before the state's next body
// attempt. Late states call this only after their durable preparation boundary.
func (d DefaultRecipeExecutor) runStateWithMachineCatch(ctx workflow.Context, parent *template.ResolutionContext, name string, node recipe.State, transition template.TransitionData, clauses []recipe.CatchClause) (stateRunResult, error) {
	if len(clauses) == 0 {
		return d.runState(ctx, parent, name, node, transition)
	}
	outer := ctx
	outer.CatchStateName = name
	policy := node.GetMetadata()
	policy.ID = "state-policy:" + name
	policy.Catch = clauses
	policy.Timeout = 0
	state := node
	state.Node = nodeWithoutRetry(state.Node)
	err := executeNodeScope(outer, parent, policy, template.ScopeStateMachine, name, func(inner workflow.Context, entry *template.ResolutionContext, _ recipe.NodeMetadata) error {
		result, err := d.runState(inner, entry, name, state, transition)
		if result.Route != nil {
			return &catchRouteError{Transition: *result.Route}
		}
		return err
	})
	var route *catchRouteError
	if errors.As(err, &route) {
		return stateRunResult{Route: &route.Transition}, nil
	}
	return stateRunResult{}, err
}

func (d DefaultRecipeExecutor) runState(ctx workflow.Context, resCtx *template.ResolutionContext, stateName string, node recipe.State, transition template.TransitionData) (stateRunResult, error) {
	if call, ok := node.NodeImpl.(*recipe.NodeInclude); ok && call.Include.Bind == "late" {
		return d.runLateState(ctx, resCtx, stateName, node, transition)
	}
	meta := node.GetMetadata()
	if meta.ID == "" {
		meta.ID = stateName
	}
	err := executeNodeScope(ctx, resCtx, meta, template.ScopeState, stateName, func(inner workflow.Context, state *template.ResolutionContext, clean recipe.NodeMetadata) error {
		copy := node
		copy.Node = nodeWithoutPolicy(node.Node)
		result, err := d.runStateAttempt(inner, state, stateName, copy, transition)
		if result.Route != nil {
			return &catchRouteError{Transition: *result.Route}
		}
		return err
	})
	var route *catchRouteError
	if errors.As(err, &route) {
		return stateRunResult{Route: &route.Transition}, nil
	}
	return stateRunResult{}, err
}
func (d DefaultRecipeExecutor) runStateAttempt(ctx workflow.Context, resCtx *template.ResolutionContext, stateName string, node recipe.State, transition template.TransitionData) (stateRunResult, error) {
	stateResCtx, err := resCtx.NewChildContext(template.ScopeState, node.GetMetadata(), stateName, nil)
	if err != nil {
		return stateRunResult{}, fmt.Errorf("failed to create state context: %w", err)
	}
	if ctx.ScopeState != nil {
		ctx.ScopeState(stateResCtx)
	}
	stateResCtx.TemplateData.Transition = transition
	ctx.Observe(workflow.Observation{Kind: "state_entered", Scope: stateResCtx, Transition: stateResCtx.TemplateData.Transition})
	if node.GetMetadata().Workspace != nil {
		var result stateRunResult
		err := withNodeWorkspace(ctx, stateResCtx, node.GetMetadata(), func(inner workflow.Context, scoped *template.ResolutionContext, _ recipe.NodeMetadata) error {
			var e error
			result, e = d.runStateBody(inner, scoped, stateName, node)
			return e
		})
		var route *catchRouteError
		if errors.As(err, &route) {
			transition := route.Transition
			return stateRunResult{Route: &transition}, nil
		}
		return result, err
	}
	return d.runStateBody(ctx, stateResCtx, stateName, node)
}
func (d DefaultRecipeExecutor) runStateBody(ctx workflow.Context, stateResCtx *template.ResolutionContext, stateName string, node recipe.State) (stateRunResult, error) {
	if err := stateResCtx.ResolveVars(node.GetMetadata().Vars); err != nil {
		return stateRunResult{}, fmt.Errorf("failed to resolve state vars: %w", err)
	}

	stateNode := nodeWithoutVars(node.Node)
	err := d.self().ExecuteNode(ctx, stateResCtx, &stateNode)
	if isExecutionControlError(err) {
		return stateRunResult{}, err
	}
	if err == nil {
		return stateRunResult{}, nil
	}

	var routeErr *catchRouteError
	if errors.As(err, &routeErr) {
		route := routeErr.Transition
		return stateRunResult{Route: &route}, nil
	}

	return stateRunResult{}, err
}

func nodeWithoutVars(node recipe.Node) recipe.Node {
	switch n := node.NodeImpl.(type) {
	case *recipe.NodeParallel:
		copy := *n
		copy.Workspace = nil
		copy.Vars = nil
		copy.Catch = nil
		return recipe.Node{NodeImpl: &copy}
	case *recipe.NodeOp:
		clone := *n
		clone.NodeMetadata.Workspace = nil
		clone.NodeMetadata.Vars = nil
		clone.NodeMetadata.Catch = nil
		return recipe.Node{NodeImpl: &clone}
	case *recipe.NodeInclude:
		clone := *n
		clone.NodeMetadata.Workspace = nil
		clone.NodeMetadata.Vars = nil
		clone.NodeMetadata.Catch = nil
		return recipe.Node{NodeImpl: &clone}
	case *recipe.NodeSequence:
		clone := *n
		clone.NodeMetadata.Workspace = nil
		clone.NodeMetadata.Vars = nil
		clone.NodeMetadata.Catch = nil
		return recipe.Node{NodeImpl: &clone}
	case *recipe.NodeState:
		clone := *n
		clone.NodeMetadata.Workspace = nil
		clone.NodeMetadata.Vars = nil
		clone.NodeMetadata.Catch = nil
		return recipe.Node{NodeImpl: &clone}
	case *recipe.NodeChildGroup:
		clone := *n
		clone.NodeMetadata.Workspace = nil
		clone.NodeMetadata.Vars = nil
		clone.NodeMetadata.Catch = nil
		return recipe.Node{NodeImpl: &clone}
	default:
		return node
	}
}

func nodeWithoutPolicy(node recipe.Node) recipe.Node {
	switch n := node.NodeImpl.(type) {
	case *recipe.NodeParallel:
		copy := *n
		copy.Retry = nil
		copy.Timeout = 0
		copy.Catch = nil
		node.NodeImpl = &copy
	case *recipe.NodeOp:
		v := *n
		v.Retry = nil
		v.Timeout = 0
		v.Catch = nil
		node.NodeImpl = &v
	case *recipe.NodeInclude:
		v := *n
		v.Retry = nil
		v.Timeout = 0
		v.Catch = nil
		node.NodeImpl = &v
	case *recipe.NodeSequence:
		v := *n
		v.Retry = nil
		v.Timeout = 0
		v.Catch = nil
		node.NodeImpl = &v
	case *recipe.NodeState:
		v := *n
		v.Retry = nil
		v.Timeout = 0
		v.Catch = nil
		node.NodeImpl = &v
	case *recipe.NodeChildGroup:
		v := *n
		v.Retry = nil
		v.Timeout = 0
		v.Catch = nil
		node.NodeImpl = &v
	}
	return node
}

func nodeWithoutRetry(node recipe.Node) recipe.Node {
	switch n := node.NodeImpl.(type) {
	case *recipe.NodeParallel:
		copy := *n
		copy.Retry = nil
		node.NodeImpl = &copy
	case *recipe.NodeOp:
		v := *n
		v.Retry = nil
		node.NodeImpl = &v
	case *recipe.NodeInclude:
		v := *n
		v.Retry = nil
		node.NodeImpl = &v
	case *recipe.NodeSequence:
		v := *n
		v.Retry = nil
		node.NodeImpl = &v
	case *recipe.NodeState:
		v := *n
		v.Retry = nil
		node.NodeImpl = &v
	case *recipe.NodeChildGroup:
		v := *n
		v.Retry = nil
		node.NodeImpl = &v
	}
	return node
}
