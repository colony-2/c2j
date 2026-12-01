package recipejob

import (
	"context"
	"slices"

	"github.com/colony-2/jobdb/pkg/jobdb"
)

// JobIDsInCells resolves ownership using JobDB's first-class selector before administrative filtering.
func JobIDsInCells(ctx context.Context, rt Lister, tenant string, cells, requested []string) ([]string, error) {
	jobs := jobdb.ListJobsRequest{TenantIds: []string{tenant}, CellNames: cells, Stores: []jobdb.JobStore{jobdb.JobStoreActive, jobdb.JobStoreArchived}, IncludeHidden: true, PageSize: jobdb.MaxListJobsPageSize}
	var ids []string
	for {
		page, err := rt.ListJobs(ctx, jobs)
		if err != nil {
			return nil, err
		}
		for _, job := range page.Jobs {
			if len(requested) == 0 || slices.Contains(requested, job.JobKey.JobId) {
				ids = append(ids, job.JobKey.JobId)
			}
		}
		if page.NextPageToken == "" {
			break
		}
		jobs.PageToken = page.NextPageToken
	}
	return ids, nil
}
