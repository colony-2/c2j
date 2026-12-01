package workflowctl

import (
	"encoding/json"
	"fmt"

	"github.com/colony-2/c2j/internal/jsonexact"
	"github.com/colony-2/jobdb/pkg/jobdb"
)

func (start *StartJob) UnmarshalJSON(raw []byte) error {
	type startJob StartJob
	var old struct {
		GoalID json.RawMessage `json:"goal_id"`
		Parent struct {
			GoalID json.RawMessage `json:"goal_id"`
		} `json:"parent"`
		Context struct {
			Workflow struct {
				GoalID json.RawMessage `json:"goal_id"`
			} `json:"workflow"`
		} `json:"context"`
	}
	if err := json.Unmarshal(raw, &old); err != nil {
		return err
	}
	if err := jsonexact.Unmarshal(raw, (*startJob)(start)); err != nil {
		return err
	}
	start.retiredGoal = old.GoalID != nil || old.Parent.GoalID != nil || old.Context.Workflow.GoalID != nil
	return nil
}

// ValidateIndependentSubmission is a write-side guard; cached replay decodes
// the same historical input without submitting it or changing its recipe.
func (start StartJob) ValidateIndependentSubmission() error {
	if start.retiredGoal || start.JobContext.Workflow != start.JobContext.Workflow.Live() {
		return jobdb.ErrPrimaryGoalSelectionUnsupported
	}
	for _, dependency := range start.Dependencies {
		if dependency.Target.GoalID != "" {
			return fmt.Errorf("goal dependencies are unsupported; select an exact job: %w", jobdb.ErrInvalidDependency)
		}
	}
	return nil
}
