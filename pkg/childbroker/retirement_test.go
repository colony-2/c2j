package childbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/internal/exactjobpairing"
	"github.com/colony-2/c2j/pkg/git/gitstate"
	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/c2j/pkg/jobdbschema"
	"github.com/colony-2/c2j/pkg/jobref"
	"github.com/colony-2/c2j/pkg/jobrestart"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/c2j/pkg/workspacesubmit"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

type countedRetirementWriter struct {
	tenant   string
	submit   func(context.Context, jobdb.SubmitJobRequest) (jobdb.JobHandle, error)
	restart  func(context.Context, jobdb.SubmitRestartJobRequest) (jobdb.JobHandle, error)
	submits  atomic.Int32
	restarts atomic.Int32
}

type preparationProbe struct {
	jobdb.Artifact
	reads atomic.Int32
}

func (probe *preparationProbe) Bytes(ctx context.Context) ([]byte, error) {
	probe.reads.Add(1)
	return probe.Artifact.Bytes(ctx)
}

func (writer *countedRetirementWriter) SubmitJobRef(ctx context.Context, req jobdb.SubmitJob) (jobref.Ref, error) {
	writer.submits.Add(1)
	handle, err := writer.submit(ctx, jobdb.SubmitJobRequest{Job: req})
	if err != nil {
		return jobref.Ref{}, err
	}
	return jobref.FromHandle(handle)
}

func (writer *countedRetirementWriter) Restart(ctx context.Context, req jobrestart.Request) (*jobrestart.Response, error) {
	writer.restarts.Add(1)
	handle, err := writer.restart(ctx, jobdb.SubmitRestartJobRequest{RequestID: req.RequestID, Job: jobdb.SubmitRestartJob{PriorJobKey: jobdb.JobKey{TenantId: writer.tenant, JobId: req.JobID}, Cell: "app", LastStepToKeep: 0}})
	if err != nil {
		return nil, err
	}
	ref, err := jobref.FromHandle(handle)
	return &jobrestart.Response{Ref: &ref}, err
}

func TestExactJobObsoleteBrokerRequestsDoNotReachWrites(t *testing.T) {
	backends := []string{"sqlite"}
	if os.Getenv(exactjobpairing.PostgresURL) != "" {
		backends = append(backends, "postgres")
	}
	for _, backend := range backends {
		t.Run(backend, func(t *testing.T) { checkObsoleteBrokerRequests(t, backend) })
	}
}

func checkObsoleteBrokerRequests(t *testing.T, backend string) {
	for _, leaseScoped := range []bool{false, true} {
		name := "ordinary"
		if leaseScoped {
			name = "lease"
		}
		t.Run(name, func(t *testing.T) {
			ctx := celltest.Context(context.Background())
			endpoint := exactjobpairing.Open(t, backend)
			tenant := endpoint.Tenant
			observer := endpoint.Client(t, nil)
			var providerWrites, leaseWrites, providerCalls atomic.Int32
			runtime := endpoint.Client(t, exactjobpairing.TransportFunc(func(request *http.Request) (*http.Response, error) {
				providerCalls.Add(1)
				if request.Method != http.MethodGet {
					providerWrites.Add(1)
					if strings.Contains(request.URL.Path, "/lease") {
						leaseWrites.Add(1)
					}
				}
				return http.DefaultTransport.RoundTrip(request)
			}))
			celltest.Create(t, runtime, tenant, "app", "example.test/app")
			require.NoError(t, jobdbschema.Register(ctx, runtime, tenant))
			submission := func(id string) jobdb.SubmitJobRequest {
				return jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{TenantId: tenant, JobID: id, JobType: "work", Cell: "app", Data: jobdb.NewTaskDataOrPanic(nil)}}
			}
			parent, err := runtime.SubmitJob(ctx, submission("parent"))
			require.NoError(t, err)
			source, err := runtime.SubmitJob(ctx, submission("source"))
			require.NoError(t, err)
			writer := &countedRetirementWriter{tenant: tenant, submit: runtime.SubmitJob, restart: runtime.SubmitRestartJob}
			if leaseScoped {
				lease, err := runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: parent.JobKey, WorkerID: "parent-worker", Routes: []jobdb.Route{{JobType: "work"}}, LeaseDuration: time.Minute})
				require.NoError(t, err)
				writer.submit, writer.restart = lease.SubmitJob, lease.SubmitRestartJob
			}
			current := jobcontext.Current{TenantID: tenant, JobID: "parent", InvocationHash: "invocation"}
			probe := &preparationProbe{Artifact: jobdb.NewArtifactFromBytes("workspace", []byte("fixture snapshot"))}
			server, err := Start(jobrestart.WithAPI(ctx, writer), Options{Current: current, Submitter: writer, Workspace: &workspacesubmit.Source{
				Git: gitstate.GlobalGitTaskContext{BaseRepo: "example.test/app", BaseRef: "main", CellName: "app", ResolvedBaseHash: strings.Repeat("a", 40), PersistHash: strings.Repeat("b", 40)}, Artifact: probe,
			}})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			broker := jobcontext.ChildJobBroker{Endpoint: server.localEndpoint, Token: server.token, SessionID: server.sessionID}
			client := JobClient{Broker: broker}
			start := workflowctl.StartJob{TenantId: tenant, JobID: "committed-child", Cell: "app", CellRepo: "example.test/app", RecipeName: "child"}
			prepare := SubmitRequest{Start: start, WorkspaceMode: workspacesubmit.Start}
			providerWrites.Store(0)
			leaseWrites.Store(0)
			descriptor, err := Prepare(ctx, broker, prepare)
			require.NoError(t, err)
			require.EqualValues(t, 1, probe.reads.Load())
			require.Zero(t, providerWrites.Load())
			accepted, err := SubmitPrepared(ctx, broker, descriptor)
			require.NoError(t, err)
			acceptedAgain, err := SubmitPrepared(ctx, broker, descriptor)
			require.NoError(t, err)
			require.Equal(t, accepted, acceptedAgain)
			require.Equal(t, start.JobID, accepted.JobID)
			stored, err := observer.ListJobs(ctx, jobdb.ListJobsRequest{TenantIds: []string{tenant}, JobKeys: []jobdb.JobKey{{TenantId: tenant, JobId: start.JobID}}})
			require.NoError(t, err)
			require.Len(t, stored.Jobs, 1)
			require.Positive(t, providerWrites.Load())
			if leaseScoped {
				require.Equal(t, parent.JobKey.JobId, stored.Jobs[0].ParentJobID)
				require.Positive(t, leaseWrites.Load())
			} else {
				require.Zero(t, leaseWrites.Load())
			}
			restart := jobrestart.Request{Operation: "submit", JobID: "source", Selector: jobrestart.Selector{Scope: starter.SubmissionRestartScopeID}, RequestID: "already-committed"}
			committed, err := client.Restart(ctx, restart)
			require.NoError(t, err)
			require.NotNil(t, committed.Ref)
			retry, err := client.Restart(ctx, restart)
			require.NoError(t, err)
			require.Equal(t, committed, retry)
			list := jobdb.ListJobsRequest{TenantIds: []string{tenant}, IncludeHidden: true}
			before, err := observer.ListJobs(ctx, list)
			require.NoError(t, err)
			sourceBefore, err := observer.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: source.JobKey})
			require.NoError(t, err)
			writer.submits.Store(0)
			writer.restarts.Store(0)
			probe.reads.Store(0)
			providerCalls.Store(0)
			providerWrites.Store(0)
			descriptor.Version, descriptor.Job.GoalID = 1, "retired"
			encodedDescriptor, err := json.Marshal(SubmitRequest{Start: start, Descriptor: &descriptor})
			require.NoError(t, err)
			for _, request := range []struct {
				path, body, diagnostic string
				status                 int
			}{
				{"", `{"workspace_mode":"start","start":{"job_id":"committed-child","goal_id":"obsolete"}}`, "goal selection is unsupported", 400},
				{"/prepare", `{"workspace_mode":"start","start":{"job_id":"committed-child","context":{"workflow":{"goal_id":"obsolete"}}}}`, "goal selection is unsupported", 400},
				{submitterDependencyPath, `{"workspace_mode":"start","submitter_dependency":true,"start":{"job_id":"committed-child","dependencies":[{"target":{"goalId":"obsolete"},"condition":"success"}]}}`, "goal dependencies are unsupported", 400},
				{"", `{"workspace_mode":"start","start":{"job_id":"fresh-child","goal_id":"obsolete"}}`, "goal selection is unsupported", 400},
				{"", string(encodedDescriptor), "goal selection is unsupported", 400},
				{"/primary-goal", string(encodedDescriptor), "404", 404},
				{"/primary-goal/prepare", `{}`, "404", 404},
				{"/restart", `{"operation":"submit","job_id":"source","selector":{"scope":"submission"},"request_id":"already-committed","goal":"new"}`, `unknown field "goal"`, 400},
				{"/restart", `{"operation":"submit","job_id":"source","selector":{"scope":"submission"},"request_id":"already-committed","share_goal":true}`, `unknown field "share_goal"`, 400},
			} {
				message, err := http.NewRequestWithContext(ctx, http.MethodPost, broker.Endpoint+request.path, bytes.NewBufferString(request.body))
				require.NoError(t, err)
				message.Header.Set("Authorization", "Bearer "+broker.Token)
				message.Header.Set(sessionHeader, broker.SessionID)
				response, err := http.DefaultClient.Do(message)
				require.NoError(t, err)
				body, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				require.Equal(t, request.status, response.StatusCode, "%s: %s", request.path, body)
				require.Contains(t, string(body), request.diagnostic)
			}
			require.Zero(t, writer.submits.Load())
			require.Zero(t, writer.restarts.Load())
			require.Zero(t, probe.reads.Load(), "obsolete requests must not prepare the workspace")
			require.Zero(t, providerCalls.Load(), "no receipt inquiry, preparation or submit reached JobDB")
			require.Zero(t, providerWrites.Load())
			after, err := observer.ListJobs(ctx, list)
			require.NoError(t, err)
			require.Equal(t, before, after)
			sourceAfter, err := observer.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: source.JobKey})
			require.NoError(t, err)
			require.Equal(t, sourceBefore, sourceAfter)
		})
	}
}
