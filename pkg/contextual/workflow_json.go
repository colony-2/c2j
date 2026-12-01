package contextual

import "encoding/json"

type workflowContextJSON WorkflowContext

type retainedWorkflowContext struct {
	workflowContextJSON
	GoalID string `json:"goal_id,omitempty"`
}

func (workflow *WorkflowContext) UnmarshalJSON(raw []byte) error {
	wire := retainedWorkflowContext{workflowContextJSON: workflowContextJSON(*workflow), GoalID: workflow.retainedGoalID}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	*workflow = WorkflowContext(wire.workflowContextJSON)
	workflow.retainedGoalID = wire.GoalID
	return nil
}

func (workflow WorkflowContext) MarshalJSON() ([]byte, error) {
	return json.Marshal(retainedWorkflowContext{workflowContextJSON: workflowContextJSON(workflow), GoalID: workflow.retainedGoalID})
}

func (workflow WorkflowContext) Live() WorkflowContext {
	workflow.retainedGoalID = ""
	return workflow
}
