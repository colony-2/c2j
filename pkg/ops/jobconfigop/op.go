package jobconfigop

import (
	"context"
	"encoding/json"

	"github.com/colony-2/c2j/internal/jobconfigscope"
	"github.com/colony-2/c2j/pkg/jobconfig"
	"github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/jobdb/pkg/jobdb"
)

type Input struct {
	Set    map[string]any `json:"set,omitempty"`
	Remove []string       `json:"remove,omitempty"`
}

func GetOp() ops.RegisterableOp {
	return ops.NewActivityMappedOpV2[Input, jobconfig.Change](ops.OpMetadata{
		Type: jobconfig.OpType, Description: "Set or remove ordinary configuration values for subsequent tasks of this job", Version: "1.0.0",
	}, execute)
}

func execute(_ ops.OpDependencies, ctx context.Context, input Input) (jobconfig.Change, error) {
	if !jobconfigscope.CanWrite(ctx) {
		return jobconfig.Change{}, jobdb.ErrLeasePermissionDenied
	}
	change := jobconfig.Change{Remove: input.Remove}
	if len(input.Set) > 0 {
		change.Set = make(jobconfig.Values, len(input.Set))
		for key, value := range input.Set {
			raw, err := json.Marshal(value)
			if err != nil {
				return jobconfig.Change{}, err
			}
			change.Set[key] = raw
		}
	}
	return change, change.Validate()
}
