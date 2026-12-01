package recipejob

import (
	"context"
	"testing"

	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

func TestExactJobRetiredQueriesNeverDispatch(t *testing.T) {
	ctx := context.Background()
	_, e := ListDependencyWaits(ctx, nil, jobdb.ListDependencyWaitsRequest{TenantId: "t", Target: &jobdb.DependencyTarget{GoalID: "G"}})
	require.ErrorIs(t, e, jobdb.ErrInvalidDependency)
	_, e = BuildListJobsRequest(ListRecipeJobsRequest{TenantID: "t", GoalIDs: []string{"G"}})
	require.ErrorContains(t, e, "unsupported")
}
