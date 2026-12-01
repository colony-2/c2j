package recipejob

import (
	"testing"

	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

func TestExactJobDependencyProjection(t *testing.T) {
	goalFailure := &jobdb.GoalFailure{Code: "goal_failed", GoalID: "retired", Message: "other candidates"}
	jobFailure := &jobdb.GoalFailure{Code: "job_failed", JobID: "exact", Message: "exact job failed"}
	exactIndex := 1
	retained := jobdb.DependencyWaitInfo{WaitID: "mixed", State: jobdb.DependencyFailed, FailedDependencyIndex: &exactIndex, Failure: jobFailure, Dependencies: []jobdb.DependencyResolution{
		{Target: jobdb.DependencyTarget{GoalID: "retired"}, Failure: goalFailure, SatisfiedByJobID: "other"},
		{Target: jobdb.DependencyTarget{JobID: "exact"}, Failure: jobFailure},
	}}
	projected := exactDependencyWait(retained)
	require.Equal(t, retained.Dependencies[1:], projected.Dependencies)
	require.Equal(t, jobFailure, projected.Failure)
	require.Equal(t, 0, *projected.FailedDependencyIndex)
	require.Len(t, retained.Dependencies, 2)
	require.Equal(t, 1, *retained.FailedDependencyIndex)
	projected = exactDependencyWait(jobdb.DependencyWaitInfo{Failure: goalFailure})
	require.Nil(t, projected.Failure, "retained goal errors must not leak without dependency details")
}
