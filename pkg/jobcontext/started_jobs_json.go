package jobcontext

import (
	"bytes"
	"encoding/json"
)

func (jobs *StartedJobsContext) UnmarshalJSON(raw []byte) error {
	type current StartedJobsContext
	wire := struct {
		current
		RetiredGoalIDs []string `json:"goal_ids"`
	}{}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	*jobs = StartedJobsContext(wire.current)
	return nil
}

func (job *StartedJobContext) UnmarshalJSON(raw []byte) error {
	type current StartedJobContext
	wire := struct {
		current
		RetiredGoalID string `json:"goal_id"`
	}{}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	*job = StartedJobContext(wire.current)
	return nil
}
