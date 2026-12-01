package recipejob_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/workflowctl"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/toy"
	"github.com/colony-2/jobdb/pkg/jobdb/runtimetest"
	"github.com/stretchr/testify/require"
)

func TestSelectedGoalLegacyHTTPPreservesOrdinary(t *testing.T) {
	ctx := runtimetest.PrimaryGoalContext(context.Background())
	raw := toy.New(toy.WithProjects(jobdbcelltest.UnrestrictedProjects{}))
	celltest.Create(t, raw, "tenant", "work", "example.test/work")
	handler := remote.NewConsumerServer(raw)
	var selectedCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/capabilities/primary-goal-selection" || strings.HasSuffix(r.URL.Path, "/primary-goal") {
			selectedCalls.Add(1)
			http.NotFound(w, r)
			return
		}
		handler.ServeHTTP(w, r.WithContext(celltest.Context(r.Context())))
	}))
	defer server.Close()
	client, err := remote.New(server.URL, server.Client())
	require.NoError(t, err)
	engine := goalEngine(t, client)
	ref, err := starter.StartRecipeJob(ctx, workflowctl.StartJob{TenantId: "tenant", JobID: "ordinary", Cell: "work", CellRepo: "example.test/work", RecipeName: "build"}, engine)
	require.NoError(t, err)
	require.Equal(t, "ordinary", ref.JobID)
	require.Zero(t, selectedCalls.Load())
}
