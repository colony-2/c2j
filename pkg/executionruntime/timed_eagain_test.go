package executionruntime

import (
	"context"
	"testing"

	wf "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

type unrelatedTimedAdvertiser struct {
	wf.TaskWorker
}

func (unrelatedTimedAdvertiser) Name() string              { return "command_execution:command_execution" }
func (unrelatedTimedAdvertiser) SupportsTimedEAGAIN() bool { return false }

func TestExtensionEAGAINTimedAdmissionIgnoresOtherTaskTypes(t *testing.T) {
	worker := guardedTask{TaskWorker: unrelatedTimedAdvertiser{}}
	task := wf.TaskContext{InvocationID: "command", AttemptNumber: 1}
	attempt, record, parked, err := worker.timedAdmission(context.Background(), task, nil)
	require.NoError(t, err)
	require.Nil(t, attempt)
	require.Nil(t, record)
	require.False(t, parked)
}
