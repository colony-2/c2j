package recipejob

import (
	"context"
	"fmt"
	"strings"

	"github.com/colony-2/jobdb/pkg/jobdb"
)

type DependencyReader interface {
	GetDependencyWait(context.Context, jobdb.DependencyWaitKey) (jobdb.DependencyWaitInfo, error)
	ListDependencyWaits(context.Context, jobdb.ListDependencyWaitsRequest) (jobdb.ListDependencyWaitsResponse, error)
}

func ListDependencyWaits(ctx context.Context, reader interface {
	ListDependencyWaits(context.Context, jobdb.ListDependencyWaitsRequest) (jobdb.ListDependencyWaitsResponse, error)
}, request jobdb.ListDependencyWaitsRequest) (jobdb.ListDependencyWaitsResponse, error) {
	if request.Target != nil && request.Target.GoalID != "" {
		return jobdb.ListDependencyWaitsResponse{}, fmt.Errorf("dependency diagnostics require an exact target job: %w", jobdb.ErrInvalidDependency)
	}
	if err := request.Validate(); err != nil {
		return jobdb.ListDependencyWaitsResponse{}, err
	}
	if request.PageSize < 0 {
		return jobdb.ListDependencyWaitsResponse{}, fmt.Errorf("page size must not be negative")
	}
	return reader.ListDependencyWaits(ctx, request)
}

func GetDependencyWait(ctx context.Context, reader interface {
	GetDependencyWait(context.Context, jobdb.DependencyWaitKey) (jobdb.DependencyWaitInfo, error)
}, key jobdb.DependencyWaitKey) (jobdb.DependencyWaitInfo, error) {
	if err := key.JobKey.Validate(); err != nil {
		return jobdb.DependencyWaitInfo{}, err
	}
	if strings.TrimSpace(key.WaitID) == "" {
		return jobdb.DependencyWaitInfo{}, fmt.Errorf("wait ID is required")
	}
	return reader.GetDependencyWait(ctx, key)
}
