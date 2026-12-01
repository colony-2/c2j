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
	page, err := reader.ListDependencyWaits(ctx, request)
	if err != nil {
		return jobdb.ListDependencyWaitsResponse{}, err
	}
	if page.Waits != nil {
		waits := make([]jobdb.DependencyWaitInfo, len(page.Waits))
		for index, wait := range page.Waits {
			waits[index] = exactDependencyWait(wait)
		}
		page.Waits = waits
	}
	return page, nil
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
	wait, err := reader.GetDependencyWait(ctx, key)
	if err != nil {
		return jobdb.DependencyWaitInfo{}, err
	}
	return exactDependencyWait(wait), nil
}

func exactDependencyWait(wait jobdb.DependencyWaitInfo) jobdb.DependencyWaitInfo {
	var dependencies []jobdb.DependencyResolution
	if wait.Dependencies != nil {
		dependencies = make([]jobdb.DependencyResolution, 0, len(wait.Dependencies))
	}
	var failedIndex *int
	for index, dependency := range wait.Dependencies {
		if dependency.Target.GoalID != "" {
			continue
		}
		if wait.FailedDependencyIndex != nil && *wait.FailedDependencyIndex == index {
			position := len(dependencies)
			failedIndex = &position
		}
		if dependency.Failure != nil && (dependency.Failure.GoalID != "" || dependency.Failure.Code == "goal_failed") {
			dependency.Failure = nil
		}
		dependencies = append(dependencies, dependency)
	}
	if wait.Failure != nil && (wait.Failure.GoalID != "" || wait.Failure.Code == "goal_failed" || (wait.FailedDependencyIndex != nil && failedIndex == nil)) {
		wait.Failure = nil
	}
	wait.FailedDependencyIndex = failedIndex
	wait.Dependencies = dependencies
	return wait
}
