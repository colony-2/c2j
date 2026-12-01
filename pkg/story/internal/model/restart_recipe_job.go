package model

import (
	"encoding/json"
	"fmt"

	"github.com/colony-2/c2j/internal/jsonexact"
	coretask "github.com/colony-2/c2j/pkg/task"
)

// RestartRecipeJobRequest restarts a recipe job at submission or a recorded execution scope.
//
// ScopeID is a boundary ID returned in JobRunStory.RestartScopes.
// Patch is optional and supported at recipe scopes, but not at submission.
type RestartRecipeJobRequest struct {
	RequestID string
	ProjectID string
	JobID     string
	ScopeID   string
	// ChapterOrdinal selects a recorded restartable scope, or 0 for submission. Mutually
	// exclusive with ScopeID, which remains supported for existing clients.
	ChapterOrdinal *int64
	Patch          *coretask.ContextPatch
}

func (request *RestartRecipeJobRequest) UnmarshalJSON(raw []byte) error {
	var retired struct {
		Goal json.RawMessage `json:"goal"`
	}
	if err := json.Unmarshal(raw, &retired); err != nil {
		return err
	}
	if retired.Goal != nil {
		return fmt.Errorf("goal options are unsupported; restart creates an independent job")
	}
	type wire RestartRecipeJobRequest
	return jsonexact.Unmarshal(raw, (*wire)(request))
}

type RestartRecipeJobResponse struct {
	TenantID string `json:"tenant_id"`
	JobID    string `json:"job_id"`
}
