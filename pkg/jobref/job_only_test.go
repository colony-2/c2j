package jobref

import (
	"encoding/json"
	"testing"

	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

func TestExactJobHandles(t *testing.T) {
	fixtures := map[string]string{
		"current":    `{"jobKey":{"tenantId":"tenant","jobId":"job"},"cell":"app","cellId":"cell-id","cellRepo":"github.com/acme/app"}`,
		"historical": `{"jobKey":{"tenantId":"tenant","jobId":"job"},"cell":"app","cellId":"cell-id","cellRepo":"github.com/acme/app","goalId":"historical-goal"}`,
	}
	for name, fixture := range fixtures {
		t.Run(name, func(t *testing.T) {
			var handle jobdb.JobHandle
			require.NoError(t, json.Unmarshal([]byte(fixture), &handle))
			ref, err := FromHandle(handle)
			require.NoError(t, err)
			raw, err := json.Marshal(ref)
			require.NoError(t, err)
			require.NotContains(t, string(raw), "goal_id")
			job := jobdb.SubmitJob{TenantId: "tenant", JobID: "job", Cell: "app", CellRepo: "https://github.com/acme/app.git"}
			require.NoError(t, ref.ValidateSubmission(job))
			for _, mutate := range []func(*Ref){func(r *Ref) { r.TenantID = "other" }, func(r *Ref) { r.JobID = "other" }, func(r *Ref) { r.Cell = "other" }, func(r *Ref) { r.CellID = "" }, func(r *Ref) { r.CellRepo = "github.com/acme/other" }} {
				bad := ref
				mutate(&bad)
				require.Error(t, bad.ValidateSubmission(job))
			}
		})
	}
}
