package childbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/c2j/pkg/jobdbschema"
	"github.com/colony-2/c2j/pkg/jobref"
	"github.com/colony-2/c2j/pkg/ops/process"
	"github.com/colony-2/c2j/pkg/permissions"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/toy"
	"github.com/colony-2/jobdb/pkg/jobdb/runtimetest"
	workflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

func TestSelectedBrokerErrorCodec(t *testing.T) {
	for _, known := range selectionErrors {
		w := httptest.NewRecorder()
		writeSelectionError(w, known)
		require.ErrorIs(t, decodeSelectionError(w.Body.String()), known)
	}
}

var _ jobref.Submitter = jobdbschema.WorkflowEngine{}

type restrictedSelectedSubmitter struct{ access *permissions.Access }

func (s restrictedSelectedSubmitter) SubmitJobRef(ctx context.Context, j jobdb.SubmitJob) (jobref.Ref, error) {
	return s.access.Submit(ctx, j)
}
func TestSelectedBrokerRejectsSubmitOnlyScope(t *testing.T) {
	ctx := runtimetest.PrimaryGoalContext(context.Background())
	calls := 0
	access := permissions.NewAccess(ctx, permissions.JobDB{Jobs: permissions.JobPermissions{Submit: true}}, nil, func(context.Context, jobdb.SubmitJob) (jobref.Ref, error) { calls++; return jobref.Ref{}, nil })
	server, err := Start(ctx, Options{Current: jobcontext.Current{TenantID: "t", JobID: "parent"}, Submitter: restrictedSelectedSubmitter{access}})
	require.NoError(t, err)
	defer server.Close()
	var request SubmitRequest
	require.NoError(t, json.Unmarshal([]byte(`{"start":{"tenantId":"t","job_id":"dest","goal_id":"goal","cell":"work","cell_repo":"example.test/work","recipe":"build"}}`), &request))
	_, err = Submit(ctx, jobcontext.ChildJobBroker{Endpoint: server.localEndpoint, Token: server.token, SessionID: server.sessionID}, request)
	require.ErrorIs(t, err, jobdb.ErrPrimaryGoalSelectionUnsupported)
	require.Zero(t, calls)
}

func TestSelectedBrokerCLIProcess(t *testing.T) {
	ctx, cancel := context.WithTimeout(runtimetest.PrimaryGoalContext(context.Background()), time.Minute)
	defer cancel()
	binary := filepath.Join(t.TempDir(), "c2j")
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, "./cmd/c2j")
	build.Dir = testRepoRoot(t)
	out, err := build.CombinedOutput()
	require.NoError(t, err, string(out))
	rt := toy.New(toy.WithProjects(jobdbcelltest.UnrestrictedProjects{}))
	celltest.Create(t, rt, "0", "app", "example.test/app")
	source, err := rt.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{TenantId: "0", JobID: "source", Cell: "app", CellRepo: "example.test/app", JobType: "work", Data: jobdb.NewTaskDataOrPanic(nil)}})
	require.NoError(t, err)
	// This operator-authorized fixture publishes a sequential successor.
	require.NoError(t, rt.CancelJob(ctx, jobdb.CancelJobRequest{JobKey: source.JobKey}))
	sdk, err := workflow.NewEngineBuilder().WithRuntime(rt).BuildEngine()
	require.NoError(t, err)
	engine := jobdbschema.WorkflowEngine{Engine: sdk, Registry: rt}
	ctx = jobref.WithScope(ctx, jobref.Scope{ResolveCell: func(context.Context, string) (jobdb.ResolvedCell, error) {
		return jobdb.ResolvedCell{Cell: "app", CellID: source.CellID, CellRepo: source.CellRepo}, nil
	}})
	current := jobcontext.Current{TenantID: "0", JobID: "source", InvocationHash: "process-invocation"}
	broker, err := Start(ctx, Options{Current: current, Submitter: engine})
	require.NoError(t, err)
	defer broker.Close()
	env := jobcontext.EnvForCurrent(current)
	for k, v := range broker.Env() {
		env[k] = v
	}
	workspace := t.TempDir()
	writeWorkerBrokerWorkspace(t, workspace)
	requestFile := filepath.Join(workspace, "request.json")
	stdout, stderr, err := process.ExecuteProcess(ctx, process.RunRequest{WorkspaceRoot: workspace, WorkingDir: workspace, Command: []string{binary, "submit", "New instructions", "--embed", "--cell", "app", "--cell-repo", "example.test/app", "--advanced-recipe-file", "child.yaml", "--job-id", "cli-selected", "--request-file", requestFile, "--json"}, Env: env})
	require.NoError(t, err, string(stderr))
	var accepted SubmitResponse
	require.NoError(t, json.Unmarshal(stdout, &accepted))
	require.Equal(t, source.CellID, accepted.CellID)
	require.Equal(t, "cli-selected", accepted.JobID)
	require.NoError(t, os.Remove(filepath.Join(workspace, "child.yaml")))
	stdout, stderr, err = process.ExecuteProcess(ctx, process.RunRequest{WorkspaceRoot: workspace, WorkingDir: workspace, Command: []string{binary, "submit", "--embed", "--replay", requestFile, "--json"}, Env: env})
	require.NoError(t, err, string(stderr))
	var replay SubmitResponse
	require.NoError(t, json.Unmarshal(stdout, &replay))
	require.Equal(t, accepted, replay)
}

func TestSelectedBrokerLegacyOrdinaryStillUsable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != submitPath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"tenant_id":"t","job_id":"ordinary","goal_id":"new-goal","cell":"work","cell_id":"immutable","cell_repo":"example.test/work"}`))
	}))
	defer server.Close()
	ref, err := Submit(context.Background(), jobcontext.ChildJobBroker{Endpoint: server.URL + submitPath}, SubmitRequest{Start: workflowctl.StartJob{TenantId: "t", JobID: "ordinary", Cell: "work", RecipeName: "build"}})
	require.NoError(t, err)
	require.Equal(t, "immutable", ref.CellID)
}
