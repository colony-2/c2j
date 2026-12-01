package recipejob_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/colony-2/c2j/internal/celltest"

	"github.com/colony-2/c2j/pkg/jobdbschema"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/toy"
	workflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

func goalEngine(t *testing.T, rt jobdb.ConsumerRuntime) jobdbschema.WorkflowEngine {
	t.Helper()
	sdk, err := workflow.NewEngineBuilder().WithRuntime(rt).BuildEngine()
	require.NoError(t, err)
	registry, _ := rt.(jobdb.JobSchemaRegistry)
	return jobdbschema.WorkflowEngine{Engine: sdk, Registry: registry}
}
func TestExactJobFreshGoalSelectionUnsupported(t *testing.T) {
	rt := toy.New(toy.WithProjects(jobdbcelltest.UnrestrictedProjects{}))
	engine := goalEngine(t, rt)
	ctx := celltest.Context(context.Background())
	celltest.Create(t, rt, "tenant", "work", "example.test/work")
	start := workflowctl.StartJob{TenantId: "tenant", JobID: "fresh", Cell: "work", CellRepo: "example.test/work", RecipeName: "build"}
	require.NoError(t, json.Unmarshal([]byte(`{"goal_id":"retired"}`), &start))
	_, err := starter.StartRecipeJob(ctx, start, engine)
	require.ErrorContains(t, err, "goal selection is unsupported")
	_, err = rt.GetJob(ctx, jobdb.JobKey{TenantId: "tenant", JobId: "fresh"})
	require.ErrorIs(t, err, jobdb.ErrJobNotFound)
}
