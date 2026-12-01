package localruntime

import (
	"context"
	"testing"

	"github.com/colony-2/jobdb/pkg/jobdb"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/toy"
	"github.com/stretchr/testify/require"
)

func TestExactJobLocalAdministratorCannotSubmitGoal(t *testing.T) {
	rt := New(toy.New(toy.WithProjects(jobdbcelltest.UnrestrictedProjects{})))
	ctx := context.Background()
	_, err := rt.CreateCell(ctx, jobdb.CreateCellRequest{TenantID: "t", Name: "work", Repo: "example.test/work"})
	require.NoError(t, err)
	req := jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{TenantId: "t", JobID: "source", Cell: "work", CellRepo: "example.test/work", JobType: "work", Data: jobdb.NewTaskDataOrPanic(nil)}}
	source, err := rt.SubmitJob(ctx, req)
	require.NoError(t, err)
	req.Job.JobID = "selected"
	req.Job.GoalID = source.GoalID
	_, err = rt.SubmitJob(ctx, req)
	require.ErrorIs(t, err, jobdb.ErrPrimaryGoalSelectionUnsupported)
	require.NoError(t, rt.CancelJob(ctx, jobdb.CancelJobRequest{JobKey: source.JobKey}))
	_, err = rt.SubmitJob(ctx, req)
	require.ErrorIs(t, err, jobdb.ErrPrimaryGoalSelectionUnsupported)
}
