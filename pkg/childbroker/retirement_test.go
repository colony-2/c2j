package childbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/c2j/pkg/jobref"
	"github.com/colony-2/c2j/pkg/jobrestart"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
	"github.com/stretchr/testify/require"
)

type countedRetirementWriter struct {
	submit   func(context.Context, jobdb.SubmitJobRequest) (jobdb.JobHandle, error)
	restart  func(context.Context, jobdb.SubmitRestartJobRequest) (jobdb.JobHandle, error)
	submits  atomic.Int32
	restarts atomic.Int32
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
	handle, err := writer.restart(ctx, jobdb.SubmitRestartJobRequest{RequestID: req.RequestID, Job: jobdb.SubmitRestartJob{PriorJobKey: jobdb.JobKey{TenantId: "tenant", JobId: req.JobID}, Cell: "app", LastStepToKeep: 0}})
	if err != nil {
		return nil, err
	}
	ref, err := jobref.FromHandle(handle)
	return &jobrestart.Response{Ref: &ref}, err
}

func TestExactJobObsoleteBrokerRequestsDoNotReachWrites(t *testing.T) {
	for _, leaseScoped := range []bool{false, true} {
		name := "ordinary"
		if leaseScoped {
			name = "lease"
		}
		t.Run(name, func(t *testing.T) {
			ctx := celltest.Context(context.Background())
			runtime, err := sqlite.NewFromConfig(ctx, sqlite.Config{DBPath: filepath.Join(t.TempDir(), "jobs.db"), Projects: jobdbcelltest.UnrestrictedProjects{}})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, runtime.Close(ctx)) })
			celltest.Create(t, runtime, "tenant", "app", "example.test/app")
			submission := func(id string) jobdb.SubmitJobRequest {
				return jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{TenantId: "tenant", JobID: id, JobType: "work", Cell: "app", Data: jobdb.NewTaskDataOrPanic(nil)}}
			}
			parent, err := runtime.SubmitJob(ctx, submission("parent"))
			require.NoError(t, err)
			source, err := runtime.SubmitJob(ctx, submission("source"))
			require.NoError(t, err)
			writer := &countedRetirementWriter{submit: runtime.SubmitJob, restart: runtime.SubmitRestartJob}
			if leaseScoped {
				lease, err := runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: parent.JobKey, WorkerID: "parent-worker", Routes: []jobdb.Route{{JobType: "work"}}, LeaseDuration: time.Minute})
				require.NoError(t, err)
				writer.submit, writer.restart = lease.SubmitJob, lease.SubmitRestartJob
			}
			current := jobcontext.Current{TenantID: "tenant", JobID: "parent", InvocationHash: "invocation"}
			server, err := Start(jobrestart.WithAPI(ctx, writer), Options{Current: current, Submitter: writer})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			broker := jobcontext.ChildJobBroker{Endpoint: server.localEndpoint, Token: server.token, SessionID: server.sessionID}
			client := JobClient{Broker: broker}
			restart := jobrestart.Request{Operation: "submit", JobID: "source", Selector: jobrestart.Selector{Scope: starter.SubmissionRestartScopeID}, RequestID: "already-committed"}
			committed, err := client.Restart(ctx, restart)
			require.NoError(t, err)
			require.NotNil(t, committed.Ref)
			retry, err := client.Restart(ctx, restart)
			require.NoError(t, err)
			require.Equal(t, committed, retry)
			writer.restarts.Store(0)
			list := jobdb.ListJobsRequest{TenantIds: []string{"tenant"}, IncludeHidden: true}
			before, err := runtime.ListJobs(ctx, list)
			require.NoError(t, err)
			sourceBefore, err := runtime.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: source.JobKey})
			require.NoError(t, err)
			start := workflowctl.StartJob{TenantId: "tenant", JobID: "forbidden", Cell: "app", CellRepo: "example.test/app", RecipeName: "child"}
			job, err := starter.PrepareRecipeJob(ctx, start, starter.StartRecipeJobOptions{})
			require.NoError(t, err)
			descriptor, err := starter.NewDescriptor(ctx, job)
			require.NoError(t, err)
			descriptor.Version, descriptor.Job.GoalID = 1, source.GoalID
			encodedDescriptor, err := json.Marshal(SubmitRequest{Start: start, Descriptor: &descriptor})
			require.NoError(t, err)
			for _, request := range []struct {
				path, body, diagnostic string
				status                 int
			}{
				{"", `{"start":{"goal_id":"obsolete"}}`, "goal selection is unsupported", 400},
				{"/prepare", `{"start":{"context":{"workflow":{"goal_id":"obsolete"}}}}`, "goal selection is unsupported", 400},
				{submitterDependencyPath, `{"submitter_dependency":true,"start":{"dependencies":[{"target":{"goalId":"obsolete"},"condition":"success"}]}}`, "goal dependencies are unsupported", 400},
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
			after, err := runtime.ListJobs(ctx, list)
			require.NoError(t, err)
			require.Equal(t, before, after)
			sourceAfter, err := runtime.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: source.JobKey})
			require.NoError(t, err)
			require.Equal(t, sourceBefore, sourceAfter)
		})
	}
}
