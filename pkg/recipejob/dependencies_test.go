package recipejob

import (
	"context"
	"testing"

	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

type dependencyReaderFixture struct {
	wait    jobdb.DependencyWaitInfo
	page    jobdb.ListDependencyWaitsResponse
	request jobdb.ListDependencyWaitsRequest
}

func (fixture *dependencyReaderFixture) GetDependencyWait(context.Context, jobdb.DependencyWaitKey) (jobdb.DependencyWaitInfo, error) {
	return fixture.wait, nil
}

func (fixture *dependencyReaderFixture) ListDependencyWaits(_ context.Context, request jobdb.ListDependencyWaitsRequest) (jobdb.ListDependencyWaitsResponse, error) {
	fixture.request = request
	return fixture.page, nil
}

func TestExactDependencyDiagnosticsPreserveReaderProjection(t *testing.T) {
	key := jobdb.DependencyWaitKey{JobKey: jobdb.JobKey{TenantId: "tenant", JobId: "consumer"}, WaitID: "wait"}
	failedIndex := 0
	failure := &jobdb.DependencyFailure{Code: "job_dependency_failed", JobID: "exact", Message: "exact job failed"}
	wait := jobdb.DependencyWaitInfo{WaitID: key.WaitID, JobKey: key.JobKey, State: jobdb.DependencyFailed, FailedDependencyIndex: &failedIndex, Failure: failure, Dependencies: []jobdb.DependencyResolution{{
		Target: jobdb.ExactDependencyTarget{JobID: "exact"}, Failure: failure,
	}}}
	fixture := &dependencyReaderFixture{wait: wait, page: jobdb.ListDependencyWaitsResponse{Waits: []jobdb.DependencyWaitInfo{wait}, NextPageToken: "opaque+next/=="}}
	request := jobdb.ListDependencyWaitsRequest{TenantId: key.JobKey.TenantId, ConsumerJobID: key.JobKey.JobId, PageToken: "opaque+previous/==", PageSize: 1}
	page, err := ListDependencyWaits(context.Background(), fixture, request)
	require.NoError(t, err)
	require.Equal(t, fixture.page, page)
	require.Equal(t, request, fixture.request)
	detail, err := GetDependencyWait(context.Background(), fixture, key)
	require.NoError(t, err)
	require.Equal(t, wait, detail)
}
