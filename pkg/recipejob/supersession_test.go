package recipejob

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

type supersessionReader struct {
	list, detail string
	lists, reads int
}

func (reader *supersessionReader) ListJobs(context.Context, jobdb.ListJobsRequest) (jobdb.ListJobsResponse, error) {
	reader.lists++
	return jobdb.ListJobsResponse{Jobs: []jobdb.JobSummary{{JobKey: jobdb.JobKey{TenantId: "tenant", JobId: "original"}, Status: jobdb.JobStatusCancelled, Superseded: reader.list}}}, nil
}

func (reader *supersessionReader) GetJob(context.Context, jobdb.JobKey) (jobdb.JobInfo, error) {
	reader.reads++
	return jobdb.JobInfo{Status: jobdb.JobStatusCancelled, Superseded: reader.detail}, nil
}

func TestSupersededProjectionAndExactPrecedence(t *testing.T) {
	for _, scenario := range []struct{ name, list, detail string }{
		{"visible", "immediate", "immediate"},
		{"detail_wins", "summary", "exact"},
		{"redacted_detail", "summary", ""},
		{"unlinked_or_old_server", "", ""},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			reader := &supersessionReader{list: scenario.list, detail: scenario.detail}
			ctx := t.Context()
			page, err := ListRecipeJobs(ctx, reader, ListRecipeJobsRequest{TenantID: "tenant"})
			require.NoError(t, err)
			require.Len(t, page.Jobs, 1)
			require.Equal(t, scenario.list, page.Jobs[0].Superseded)
			require.Zero(t, reader.reads)
			job, err := GetRecipeJob(ctx, reader, GetRecipeJobRequest{TenantID: "tenant", JobID: "original"})
			require.NoError(t, err)
			require.Equal(t, scenario.detail, job.Superseded)
			require.Equal(t, "original", job.JobID)
			require.Equal(t, jobdb.JobStatusCancelled, job.Status)
			require.Equal(t, 2, reader.lists)
			require.Equal(t, 1, reader.reads)
			for _, value := range []any{page, job} {
				raw, err := json.Marshal(value)
				require.NoError(t, err)
				require.NotContains(t, string(raw), `"superseded"`)
			}
		})
	}
}
