package recipejob_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/internal/exactjobpairing"
	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/c2j/pkg/recipejob"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

func TestPinnedJobDBHTTP(t *testing.T) {
	backends := []string{"sqlite"}
	if os.Getenv(exactjobpairing.PostgresURL) != "" {
		backends = append(backends, "postgres")
	}
	for _, backend := range backends {
		t.Run(backend, func(t *testing.T) {
			t.Run("RestartResponseLossAndAuthorizedDetail", func(t *testing.T) { checkPinnedRestart(t, backend) })
			t.Run("PopulatedChildListOmitsRestartSource", func(t *testing.T) { checkPinnedChildList(t, backend) })
			t.Run("DependencyAuthorizationAndOpaquePages", func(t *testing.T) { checkPinnedDependencyReads(t, backend) })
		})
	}
}

func checkPinnedRestart(t *testing.T, backend string) {
	ctx := t.Context()
	endpoint := exactjobpairing.Open(t, backend)
	observer := endpoint.Client(t, nil)
	tenant := endpoint.Tenant
	celltest.Create(t, observer, tenant, "app", "example.test/app")
	engine := goalEngine(t, observer)
	source, err := starter.StartRecipeJob(ctx, workflowctl.StartJob{
		TenantId: tenant, JobID: "source", Cell: "app", CellRepo: "example.test/app", RecipeName: "build",
		Inputs: map[string]any{"bytes": "source\u2028value"}, Artifacts: []jobdb.Artifact{jobdb.NewArtifactFromBytes("source.txt", []byte("original source bytes"))},
	}, engine)
	require.NoError(t, err)
	key := source.Key()
	infoBefore, err := observer.GetJob(ctx, key)
	require.NoError(t, err)
	chaptersBefore, err := observer.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: key})
	require.NoError(t, err)
	readSourceArtifact := func() []byte {
		artifact, err := observer.OpenArtifact(ctx, jobdb.ArtifactRef{JobKey: key, Ordinal: 0, Name: "source.txt"})
		require.NoError(t, err)
		reader, err := artifact.Open()
		require.NoError(t, err)
		defer reader.Close()
		data, err := io.ReadAll(reader)
		require.NoError(t, err)
		return data
	}
	artifactBefore := readSourceArtifact()
	require.Equal(t, []byte("original source bytes"), artifactBefore)
	listRequest := jobdb.ListJobsRequest{TenantIds: []string{tenant}, IncludeHidden: true, Stores: []jobdb.JobStore{jobdb.JobStoreActive, jobdb.JobStoreArchived}}
	before, err := observer.ListJobs(ctx, listRequest)
	require.NoError(t, err)
	require.Len(t, before.Jobs, 1)
	restart, err := starter.PrepareRestartJob(ctx, engine, key, starter.SubmissionRestartScopeID, nil, starter.RestartOptions{RequestID: "lost-response"})
	require.NoError(t, err)
	restart.Job.JobID = "destination"
	restart.RequestTime = time.Now().UTC()
	frozen, err := json.Marshal(restart)
	require.NoError(t, err)
	var attempts [][]byte
	var committed []byte
	submitClient := endpoint.Client(t, exactjobpairing.TransportFunc(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodPut || !strings.Contains(request.URL.Path, "restart") {
			return http.DefaultTransport.RoundTrip(request)
		}
		requestBody, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		request.Body.Close()
		request.Body = io.NopCloser(bytes.NewReader(requestBody))
		attempts = append(attempts, requestBody)
		response, err := http.DefaultTransport.RoundTrip(request)
		if err != nil || len(attempts) != 1 || response.StatusCode >= 300 {
			return response, err
		}
		committed, err = io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("injected loss after committed restart response")
	}))
	submit := goalEngine(t, submitClient)
	_, err = starter.ReplayRestartJob(ctx, submit, restart)
	require.Error(t, err)
	require.Contains(t, string(committed), "destination")
	destination := jobdb.JobKey{TenantId: tenant, JobId: restart.Job.JobID}
	stored, err := observer.GetJob(ctx, destination)
	require.NoError(t, err, "independent read before retry")
	require.Equal(t, &key, stored.RestartSource)
	again, err := starter.ReplayRestartJob(ctx, submit, restart)
	require.NoError(t, err)
	require.Equal(t, destination, again.Key())
	require.Len(t, attempts, 2)
	require.Equal(t, attempts[0], attempts[1])
	afterFrozen, err := json.Marshal(restart)
	require.NoError(t, err)
	require.Equal(t, frozen, afterFrozen)
	after, err := observer.ListJobs(ctx, listRequest)
	require.NoError(t, err)
	require.Len(t, after.Jobs, 2)
	infoAfter, err := observer.GetJob(ctx, key)
	require.NoError(t, err)
	require.Equal(t, infoBefore, infoAfter)
	chaptersAfter, err := observer.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: key})
	require.NoError(t, err)
	require.Equal(t, chaptersBefore, chaptersAfter)
	require.Equal(t, artifactBefore, readSourceArtifact())
	chain, err := starter.PrepareRestartJob(ctx, engine, destination, starter.SubmissionRestartScopeID, nil, starter.RestartOptions{RequestID: "next-restart"})
	require.NoError(t, err)
	chain.Job.JobID = "next-destination"
	next, err := starter.ReplayRestartJob(ctx, engine, chain)
	require.NoError(t, err)

	list, err := recipejob.ListRecipeJobs(ctx, observer, recipejob.ListRecipeJobsRequest{TenantID: tenant})
	require.NoError(t, err)
	require.Len(t, list.Jobs, 3)
	encoded, err := json.Marshal(list)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), `"restart_source"`)
	for _, name := range []string{"ordinary", "authorized", "withheld", "older-server"} {
		t.Run(name, func(t *testing.T) {
			id := next.JobID
			if name == "ordinary" {
				id = key.JobId
			}
			var calls, detailReads int
			client := endpoint.Client(t, exactjobpairing.TransportFunc(func(request *http.Request) (*http.Response, error) {
				calls++
				if name == "withheld" {
					request.Header.Set(exactjobpairing.DenyJobHeader, destination.JobId)
				}
				response, err := http.DefaultTransport.RoundTrip(request)
				if err != nil || !strings.HasSuffix(request.URL.Path, "/jobs/"+id) {
					return response, err
				}
				detailReads++
				body, err := io.ReadAll(response.Body)
				response.Body.Close()
				if err != nil {
					return nil, err
				}
				var object map[string]json.RawMessage
				if err := json.Unmarshal(body, &object); err != nil {
					return nil, err
				}
				if name == "withheld" || name == "ordinary" {
					require.NotContains(t, object, "restartSource", "checked the unmodified server response")
				} else {
					require.Contains(t, object, "restartSource")
				}
				if name == "older-server" {
					delete(object, "restartSource")
					body, err = json.Marshal(object)
					if err != nil {
						return nil, err
					}
				}
				response.ContentLength = int64(len(body))
				response.Header.Del("Content-Length")
				response.Body = io.NopCloser(bytes.NewReader(body))
				return response, nil
			}))
			detail, err := recipejob.GetRecipeJob(t.Context(), client, recipejob.GetRecipeJobRequest{TenantID: tenant, JobID: id})
			require.NoError(t, err)
			require.Equal(t, id, detail.JobID)
			require.Equal(t, 2, calls)
			require.Equal(t, 1, detailReads)
			raw, err := json.Marshal(detail)
			require.NoError(t, err)
			if name == "authorized" {
				require.Equal(t, &destination, detail.RestartSource)
				require.Contains(t, string(raw), `"restart_source":{"tenantId":"`+tenant+`","jobId":"destination"}`)
			} else {
				require.Nil(t, detail.RestartSource)
				require.NotContains(t, string(raw), `"restart_source"`)
			}
		})
	}
}

func checkPinnedChildList(t *testing.T, backend string) {
	ctx := t.Context()
	endpoint := exactjobpairing.Open(t, backend)
	client := endpoint.Client(t, nil)
	tenant := endpoint.Tenant
	celltest.Create(t, client, tenant, "app", "example.test/app")
	engine := goalEngine(t, client)
	parent, err := starter.StartRecipeJob(ctx, workflowctl.StartJob{
		TenantId: tenant, JobID: "parent", Cell: "app", CellRepo: "example.test/app", RecipeName: "parent",
	}, engine)
	require.NoError(t, err)
	lease, err := client.GetJobLease(ctx, jobdb.GetJobLeaseRequest{
		JobKey: parent.Key(), WorkerID: "child-list-worker",
		Routes: []jobdb.Route{{JobType: starter.RecipeJobType}}, LeaseDuration: time.Minute,
	})
	require.NoError(t, err)
	childJob, err := starter.PrepareRecipeJob(ctx, workflowctl.StartJob{
		TenantId: tenant, JobID: "child", Cell: "app", CellRepo: "example.test/app", RecipeName: "child",
		Parent: &jobcontext.Parent{TenantID: tenant, JobID: parent.JobID, JobType: starter.RecipeJobType},
	}, starter.StartRecipeJobOptions{})
	require.NoError(t, err)
	child, err := lease.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: childJob, RequestTime: time.Now().UTC()})
	require.NoError(t, err)
	childKey := child.JobKey
	restart, err := starter.PrepareRestartJob(ctx, engine, childKey, starter.SubmissionRestartScopeID, nil, starter.RestartOptions{RequestID: "restart-child"})
	require.NoError(t, err)
	restart.Job.JobID = "restarted-child"
	restart.RequestTime = time.Now().UTC()
	restarted, err := lease.SubmitRestartJob(ctx, restart)
	require.NoError(t, err)
	require.Equal(t, jobdb.JobKey{TenantId: tenant, JobId: restart.Job.JobID}, restarted.JobKey)
	detail, err := recipejob.GetRecipeJob(ctx, client, recipejob.GetRecipeJobRequest{TenantID: tenant, JobID: restarted.JobKey.JobId})
	require.NoError(t, err)
	require.Equal(t, &childKey, detail.RestartSource)

	list, err := recipejob.ListChildRecipeJobs(ctx, client, recipejob.ListChildRecipeJobsRequest{
		TenantID: tenant, ParentTenantID: tenant, ParentJobID: parent.JobID, AllParentInvocations: true,
	})
	require.NoError(t, err)
	keys := make([]jobdb.JobKey, 0, len(list.Jobs))
	for _, row := range list.Jobs {
		keys = append(keys, jobdb.JobKey{TenantId: row.TenantID, JobId: row.JobID})
		require.Nil(t, row.RestartSource)
	}
	require.Contains(t, keys, childKey)
	require.Contains(t, keys, restarted.JobKey)
	encoded, err := json.Marshal(list)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), `"restart_source"`)
}

func checkPinnedDependencyReads(t *testing.T, backend string) {
	ctx := t.Context()
	endpoint := exactjobpairing.Open(t, backend)
	admin := endpoint.Client(t, nil)
	reader := endpoint.Client(t, exactjobpairing.TransportFunc(func(request *http.Request) (*http.Response, error) {
		request.Header.Set(exactjobpairing.DenyJobHeader, "a-hidden,private-target")
		return http.DefaultTransport.RoundTrip(request)
	}))
	tenant := endpoint.Tenant
	celltest.Create(t, admin, tenant, "app", "example.test/app")
	dep := func(id string) jobdb.Dependency {
		return jobdb.Dependency{Target: jobdb.DependencyTarget{JobID: id}, Condition: jobdb.JobPrereqSuccess}
	}
	seed := func(id string, dependencies ...jobdb.Dependency) jobdb.JobKey {
		handle, err := admin.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{
			TenantId: tenant, JobID: id, Cell: "app", JobType: "work", Data: jobdb.NewTaskDataOrPanic(nil), Dependencies: dependencies,
		}})
		require.NoError(t, err)
		return handle.JobKey
	}
	shared := seed("shared-target")
	private := seed("private-target")
	hidden := seed("a-hidden", dep(shared.JobId))
	visible := seed("b-visible", dep(private.JobId), dep(shared.JobId))
	last := seed("c-last", dep(shared.JobId))
	key := func(consumer jobdb.JobKey) jobdb.DependencyWaitKey {
		return jobdb.DependencyWaitKey{JobKey: consumer, WaitID: "submission"}
	}
	_, err := recipejob.GetDependencyWait(ctx, reader, key(hidden))
	require.ErrorIs(t, err, jobdb.ErrCellForbidden)
	_, err = recipejob.ListDependencyWaits(ctx, reader, jobdb.ListDependencyWaitsRequest{TenantId: tenant, ConsumerJobID: hidden.JobId})
	require.ErrorIs(t, err, jobdb.ErrCellForbidden)
	_, err = recipejob.ListDependencyWaits(ctx, reader, jobdb.ListDependencyWaitsRequest{TenantId: tenant, Target: &jobdb.DependencyTarget{JobID: private.JobId}})
	require.ErrorIs(t, err, jobdb.ErrCellForbidden)
	full, err := recipejob.GetDependencyWait(ctx, admin, key(visible))
	require.NoError(t, err)
	require.Len(t, full.Dependencies, 2)
	partial, err := recipejob.GetDependencyWait(ctx, reader, key(visible))
	require.NoError(t, err)
	require.Len(t, partial.Dependencies, 1)
	require.Equal(t, shared.JobId, partial.Dependencies[0].Target.JobID)
	query := jobdb.ListDependencyWaitsRequest{TenantId: tenant, Target: &jobdb.DependencyTarget{JobID: shared.JobId}, PageSize: 1}
	backendPage, err := reader.ListDependencyWaits(ctx, query)
	require.NoError(t, err)
	page, err := recipejob.ListDependencyWaits(ctx, reader, query)
	require.NoError(t, err)
	require.Equal(t, backendPage, page)
	require.Equal(t, []jobdb.DependencyWaitInfo{partial}, page.Waits)
	require.NotEmpty(t, page.NextPageToken)
	query.PageToken = page.NextPageToken
	page, err = recipejob.ListDependencyWaits(ctx, reader, query)
	require.NoError(t, err)
	require.Len(t, page.Waits, 1)
	require.Equal(t, last, page.Waits[0].JobKey)
	require.Empty(t, page.NextPageToken)

	lease, err := admin.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: private, WorkerID: "failure-worker", Routes: []jobdb.Route{{JobType: "work"}}, LeaseDuration: time.Minute})
	require.NoError(t, err)
	final := jobdb.Chapter{Ordinal: 1, TaskType: "work", CreatedAt: time.Now().UTC(), Body: jobdb.JobAttemptOutcomeChapter{Outcome: jobdb.ApplicationOutputOutcome{Output: jobdb.ApplicationOutputBytes{Data: []byte(`null`)}}}}
	require.NoError(t, lease.Complete(ctx, jobdb.CompleteExecutionRequest{Status: "failed_app", Detail: "private target failed", Chapter: &final}))
	failed, err := recipejob.GetDependencyWait(ctx, admin, key(visible))
	require.NoError(t, err)
	var failure *jobdb.DependencyFailedError
	require.ErrorAs(t, failed.Err(), &failure)
	require.Equal(t, private.JobId, failure.Failure.JobID)
	redacted, err := recipejob.GetDependencyWait(ctx, reader, key(visible))
	require.NoError(t, err)
	require.Nil(t, redacted.FailedDependencyIndex)
	require.Nil(t, redacted.Failure)
}
