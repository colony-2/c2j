package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colony-2/c2j/cmd/c2j/internal/defaults"
	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/c2j/pkg/jobdbschema"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
	"github.com/stretchr/testify/require"
)

const (
	submitTenant     = "Team_1.dev"
	submitOld        = "Old_ID-1"
	submitNew        = "New.ID~2"
	submitToken      = "superseding-operator"
	submitRepo       = "example.test/test"
	submitJobsPath   = "/v1/tenants/" + submitTenant + "/jobs/"
	submitCapability = "GET /v1/capabilities/job-supersession"
	submitOldRead    = "GET " + submitJobsPath + submitOld
	submitNewRead    = "GET " + submitJobsPath + submitNew
	submitPut        = "PUT " + submitJobsPath + submitNew
	submitCancel     = "POST " + submitJobsPath + submitOld + "/cancel"
	submitReady      = `{"clientPayloadRevision":"0","status":"READY"}`
)

func executeSupersedingSubmit(args ...string) (string, error) {
	command := newSubmitCmd()
	command.SilenceErrors, command.SilenceUsage = true, true
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(io.Discard)
	command.SetArgs(args)
	err := command.Execute()
	return output.String(), err
}

func submitSupersedeArgs(testRun *testing.T, target string) []string {
	testRun.Helper()
	path := filepath.Join(testRun.TempDir(), "replacement.yaml")
	require.NoError(testRun, os.WriteFile(path, []byte("id: replacement\nversion: '1'\nsequence: []\n"), 0o600))
	return []string{"replacement prompt", "--jobdb", target, "--cell", "test", "--cell-repo", submitRepo,
		"--advanced-recipe-file", path, "--job-id", submitNew, "--supersede", submitOld}
}

func TestSubmitSupersedeRejectsBeforeNetwork(testRun *testing.T) {
	clearJobCancelTaskEnvironment(testRun)
	testRun.Setenv("JOBDB_BEARER_TOKEN", submitToken)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		http.NotFound(response, request)
	}))
	defer server.Close()
	for _, test := range []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{name: "empty OLD", args: []string{"--supersede="}, want: "exact OLD"},
		{name: "ambiguous OLD", args: []string{"--supersede=old%20exact"}, want: "exact OLD"},
		{name: "blank NEW", args: []string{"--job-id=", "--supersede=old"}, want: "exact NEW"},
		{name: "ambiguous NEW", args: []string{"--job-id=../new", "--supersede=old"}, want: "exact NEW"},
		{name: "same job", args: []string{"--job-id=old", "--supersede=old"}, want: "different jobs"},
		{name: "embed", args: []string{"--embed", "--supersede=old"}, want: "--embed is not supported"},
		{name: "run", args: []string{"-r", "--supersede=old"}, want: "--run"},
		{name: "request file", args: []string{"--request-file=", "--supersede=old"}, want: "--request-file"},
		{name: "replay", args: []string{"--replay=", "--supersede=old"}, want: "--replay"},
		{name: "no token", args: []string{"--supersede=old"}, env: map[string]string{"JOBDB_BEARER_TOKEN": " "}, want: "JOBDB_BEARER_TOKEN"},
		{name: "task", args: []string{"--supersede=old"}, env: map[string]string{jobcontext.CurrentTenantIDEnv: submitTenant, jobcontext.CurrentJobIDEnv: "task"}, want: "task or child job broker"},
		{name: "broker", args: []string{"--supersede=old"}, env: map[string]string{jobcontext.ChildJobEndpointEnv: "https://broker.example", jobcontext.ChildJobTokenEnv: "child", jobcontext.ChildJobSessionIDEnv: "session", jobcontext.ChildJobLabelTokenEnv: "label"}, want: "task or child job broker"},
	} {
		testRun.Run(test.name, func(testRun *testing.T) {
			for key, value := range test.env {
				testRun.Setenv(key, value)
			}
			output, err := executeSupersedingSubmit(append([]string{"prompt", "--jobdb", server.URL + "/" + submitTenant}, test.args...)...)
			require.ErrorContains(testRun, err, test.want)
			require.Empty(testRun, output)
		})
	}
	require.Zero(testRun, requests.Load())
}

func TestSubmitSupersedeRejectsLossyTenantPinnedServer(testRun *testing.T) {
	tenants := []string{submitTenant, submitTenant + " "}
	application, read := newPinnedCancelFixture(testRun, tenants, submitOld, submitNew)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		application.ServeHTTP(response, request)
	}))
	defer server.Close()
	for _, source := range []string{"flag", "environment", "project scalar", "project command"} {
		testRun.Run(source, func(testRun *testing.T) {
			testRun.Chdir(testRun.TempDir())
			testRun.Setenv(defaults.JobDBEnv, "")
			require.NoError(testRun, os.Mkdir(".c2", 0o755))
			valid := server.URL + "/" + submitTenant
			invalid := valid + "%20"
			config := fmt.Sprintf("jobdb: %q\n", valid)
			args := []string{"prompt", "--supersede", submitOld, "--job-id", submitNew}
			switch source {
			case "flag":
				testRun.Setenv(defaults.JobDBEnv, valid)
				args = append(args, "--jobdb", invalid)
			case "environment":
				testRun.Setenv(defaults.JobDBEnv, invalid)
			case "project scalar":
				config = fmt.Sprintf("jobdb: %q\n", invalid)
			case "project command":
				config = fmt.Sprintf("jobdb:\n  command: |\n    echo once >> calls\n    printf '%%s\\n' '%s'\n", invalid)
			}
			require.NoError(testRun, os.WriteFile(".c2/config.yaml", []byte(config), 0o600))
			output, err := executeSupersedingSubmit(args...)
			require.ErrorContains(testRun, err, "exact tenant ID")
			require.Empty(testRun, output)
			if source == "project command" {
				calls, err := os.ReadFile("calls")
				require.NoError(testRun, err)
				require.Equal(testRun, "once\n", string(calls))
			}
		})
	}
	require.Zero(testRun, requests.Load())
	for _, tenant := range tenants {
		for _, id := range []string{submitOld, submitNew} {
			info := read(testRun, tenant, id)
			require.Equal(testRun, jobdb.JobStatusReady, info.Status)
			require.Empty(testRun, info.Superseded)
		}
	}
}

type submitSupersedeOutput struct {
	TenantID     string `json:"tenant_id"`
	JobID        string `json:"job_id"`
	Supersession struct {
		OldJobID string `json:"old_job_id"`
		Status   string `json:"status"`
		Reason   string `json:"reason"`
	} `json:"supersession"`
}

func TestSubmitSupersedePinnedServer(testRun *testing.T) {
	for _, test := range []struct {
		name, status, reason, diagnostic string
		stopAt                           string
		terminal, committed, plain       bool
	}{
		{name: "confirmed", status: "confirmed", committed: true},
		{name: "generated NEW", status: "confirmed", committed: true},
		{name: "already completed", status: "skipped", reason: "old_already_finished", terminal: true, stopAt: submitPut},
		{name: "already cancelled and linked", status: "skipped", reason: "old_already_finished", terminal: true, stopAt: submitPut},
		{name: "completion race", status: "skipped", reason: "old_completed_first"},
		{name: "missing OLD", diagnostic: "resolve exact OLD", stopAt: submitOldRead},
		{name: "denied OLD", diagnostic: "resolve exact OLD", stopAt: submitOldRead},
		{name: "unknown OLD status", diagnostic: "unknown status", stopAt: submitOldRead},
		{name: "conflicting NEW", diagnostic: "no cancellation was attempted", stopAt: submitPut},
		{name: "wrong receipt ID", diagnostic: "identity mismatch", stopAt: submitPut},
		{name: "wrong receipt tenant", diagnostic: "identity mismatch", stopAt: submitPut},
		{name: "damaged submit response", diagnostic: "no cancellation was attempted", stopAt: submitPut},
		{name: "unreadable NEW", status: "failed", reason: "successor_read_failed", diagnostic: "cannot read exact successor", stopAt: submitNewRead},
		{name: "capability denied JSON", status: "failed", reason: "capability_denied", diagnostic: "capability check denied: HTTP 403", stopAt: submitCapability},
		{name: "capability denied text", status: "failed", reason: "capability_denied", diagnostic: "capability check denied: HTTP 403", stopAt: submitCapability, plain: true},
		{name: "damaged capability denial", status: "failed", reason: "capability_denied", diagnostic: "capability check denied: HTTP 403", stopAt: submitCapability},
		{name: "explicit non-support", status: "failed", reason: "unsupported", diagnostic: "explicitly reports", stopAt: submitCapability},
		{name: "missing capability field", status: "failed", reason: "capability_unverified", diagnostic: "could not establish support", stopAt: submitCapability},
		{name: "missing capability route", status: "failed", reason: "capability_unverified", diagnostic: "could not establish support", stopAt: submitCapability},
		{name: "damaged capability response", status: "failed", reason: "capability_unverified", diagnostic: "could not establish support", stopAt: submitCapability},
		{name: "cancel denied", status: "failed", reason: "cancel_denied", diagnostic: "denied (HTTP 403)", stopAt: submitCancel},
		{name: "cancel route rejected", status: "failed", reason: "cancel_rejected", diagnostic: "rejected", stopAt: submitCancel},
		{name: "damaged cancel after commit", status: "confirmed", committed: true},
		{name: "missing readback link", status: "unconfirmed", reason: "successor_not_confirmed", diagnostic: "unconfirmed", committed: true},
		{name: "mismatched readback link", status: "unconfirmed", reason: "successor_not_confirmed", diagnostic: "unconfirmed", committed: true},
		{name: "failed readback", status: "unconfirmed", reason: "readback_failed", diagnostic: "exact readback failed", committed: true},
	} {
		testRun.Run(test.name, func(testRun *testing.T) {
			clearJobCancelTaskEnvironment(testRun)
			testRun.Chdir(testRun.TempDir())
			testRun.Setenv("JOBDB_BEARER_TOKEN", submitToken)
			ctx := celltest.Context(testRun.Context())
			ctx = jobdb.WithJobReadAuthorizer(ctx, func(context.Context, jobdb.JobKey) error { return nil })
			ctx = jobdb.WithJobCancellationAuthorizer(ctx, func(_ context.Context, key jobdb.JobKey) error {
				if key.TenantId == submitTenant && key.JobId == submitOld {
					return nil
				}
				return jobdb.ErrCellForbidden
			})
			backend, err := sqlite.NewFromConfig(ctx, sqlite.Config{DBPath: filepath.Join(testRun.TempDir(), "jobs.db"), Projects: celltest.UnrestrictedProjects{}})
			require.NoError(testRun, err)
			testRun.Cleanup(func() { require.NoError(testRun, backend.Close(context.Background())) })
			seed := func(tenant, id string) {
				_, err := backend.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{
					TenantId: tenant, JobID: id, JobType: "fixture", Cell: "test", Data: jobdb.NewTaskDataOrPanic(nil),
				}})
				require.NoError(testRun, err)
			}
			for _, tenant := range []string{submitTenant, "other-tenant"} {
				_, err := backend.CreateCell(ctx, jobdb.CreateCellRequest{TenantID: tenant, Name: "test", Repo: submitRepo})
				require.NoError(testRun, err)
			}
			require.NoError(testRun, jobdbschema.Register(ctx, backend, submitTenant))
			seed("other-tenant", submitOld)
			seed("other-tenant", submitNew)
			if test.name != "missing OLD" {
				seed(submitTenant, submitOld)
			}
			oldKey := jobdb.JobKey{TenantId: submitTenant, JobId: submitOld}
			if test.name == "conflicting NEW" {
				seed(submitTenant, submitNew)
			}
			if test.name == "already cancelled and linked" {
				seed(submitTenant, "earlier-replacement")
				require.NoError(testRun, backend.CancelJob(ctx, jobdb.CancelJobRequest{JobKey: oldKey, Superseded: "earlier-replacement", Reason: "earlier reason"}))
			}
			finishOld := func() error {
				lease, err := backend.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: oldKey, WorkerID: "fixture-worker", Routes: []jobdb.Route{{JobType: "fixture"}}})
				if err != nil {
					return err
				}
				if lease == nil {
					return fmt.Errorf("fixture could not lease OLD")
				}
				return lease.Complete(ctx, jobdb.CompleteExecutionRequest{Status: "success", Chapter: &jobdb.Chapter{
					Ordinal: 1, TaskType: "fixture", CreatedAt: time.Now(), Body: jobdb.JobAttemptOutcomeChapter{
						Outcome: jobdb.ApplicationOutputOutcome{Output: jobdb.ApplicationOutputBytes{Data: []byte(`1`)}},
					},
				}})
			}
			if test.name == "already completed" {
				require.NoError(testRun, finishOld())
			}
			var requests []string
			var mutex sync.Mutex
			newID := submitNew
			application := remote.NewConsumerServer(backend)
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				mutex.Lock()
				defer mutex.Unlock()
				route := request.Method + " " + request.URL.Path
				if request.Header.Get("Authorization") != "Bearer "+submitToken {
					testRun.Errorf("unexpected credential for %s", route)
					response.WriteHeader(http.StatusUnauthorized)
					return
				}
				if test.name == "generated NEW" && request.Method == "PUT" {
					newID = strings.TrimPrefix(request.URL.Path, submitJobsPath)
				}
				route = strings.ReplaceAll(route, submitJobsPath+newID, submitJobsPath+submitNew)
				if request.URL.Path != "/v1/tenants/"+submitTenant+"/cells" {
					requests = append(requests, route)
				}
				serve := func(writer http.ResponseWriter) { application.ServeHTTP(writer, request.WithContext(ctx)) }
				writeJSON := func(body string) {
					response.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(response, body)
				}
				switch route {
				case submitPut:
					body := inspectSupersedeRequest(testRun, request)
					job, _ := body["job"].(map[string]any)
					if len(job) == 0 || job["supersede"] != nil {
						testRun.Error("submission used native handoff or omitted job")
					}
					switch test.name {
					case "wrong receipt ID", "wrong receipt tenant":
						recorder := httptest.NewRecorder()
						serve(recorder)
						if recorder.Code != http.StatusOK {
							testRun.Errorf("cannot capture receipt: %d %s", recorder.Code, recorder.Body)
							response.WriteHeader(recorder.Code)
							return
						}
						receipt := recorder.Body.String()
						if test.name == "wrong receipt ID" {
							receipt = strings.Replace(receipt, submitNew, "another-job", 1)
						} else {
							receipt = strings.Replace(receipt, submitTenant, "other-tenant", 1)
						}
						writeJSON(receipt)
						return
					case "damaged submit response":
						serve(httptest.NewRecorder())
						writeDamagedCancelResponse(testRun, response, http.StatusOK)
						return
					}
				case submitNewRead:
					if test.name == "unreadable NEW" {
						response.WriteHeader(http.StatusForbidden)
						return
					}
				case submitCapability:
					switch test.name {
					case "capability denied JSON", "capability denied text":
						response.WriteHeader(http.StatusForbidden)
						return
					case "damaged capability denial":
						writeDamagedCancelResponse(testRun, response, http.StatusForbidden)
						return
					case "explicit non-support":
						writeJSON(`{"supported":false}`)
						return
					case "missing capability field":
						writeJSON(`{}`)
						return
					case "missing capability route":
						response.WriteHeader(http.StatusNotFound)
						return
					case "damaged capability response":
						writeDamagedCancelResponse(testRun, response, http.StatusOK)
						return
					}
				case submitCancel:
					body := inspectSupersedeRequest(testRun, request)
					if body["superseded"] != newID || body["reason"] != fmt.Sprintf("Superseded by job %q.", newID) {
						testRun.Errorf("wrong cancellation body: %v", body)
					}
					switch test.name {
					case "cancel denied":
						response.WriteHeader(http.StatusForbidden)
						return
					case "cancel route rejected":
						response.WriteHeader(http.StatusMethodNotAllowed)
						return
					case "completion race":
						if err := finishOld(); err != nil {
							testRun.Errorf("complete OLD before POST: %v", err)
						}
					case "damaged cancel after commit":
						recorder := httptest.NewRecorder()
						serve(recorder)
						if recorder.Code != http.StatusNoContent {
							testRun.Errorf("cancel backend status: %d %s", recorder.Code, recorder.Body)
						}
						writeDamagedCancelResponse(testRun, response, http.StatusOK)
						return
					}
				case submitOldRead:
					if len(requests) == 1 {
						switch test.name {
						case "denied OLD":
							response.WriteHeader(http.StatusForbidden)
							return
						case "unknown OLD status":
							writeJSON(`{"clientPayloadRevision":"0","status":"UNKNOWN"}`)
							return
						}
					} else {
						switch test.name {
						case "failed readback":
							response.WriteHeader(http.StatusForbidden)
							return
						case "missing readback link":
							writeJSON(`{"clientPayloadRevision":"0","status":"CANCELLED"}`)
							return
						case "mismatched readback link":
							writeJSON(`{"clientPayloadRevision":"0","status":"CANCELLED","superseded":"other"}`)
							return
						}
					}
				}
				serve(response)
			}))
			defer server.Close()
			args := submitSupersedeArgs(testRun, server.URL+"/"+submitTenant)
			if test.name == "generated NEW" {
				args = append(args[:9], args[11:]...)
			}
			if !test.plain {
				args = append(args, "--json")
			}
			output, err := executeSupersedingSubmit(args...)
			if test.diagnostic == "" {
				require.NoError(testRun, err)
			} else {
				require.ErrorContains(testRun, err, test.diagnostic)
			}
			mutex.Lock()
			defer mutex.Unlock()
			steps := []string{submitOldRead, submitPut, submitNewRead, submitCapability, submitCancel, submitOldRead}
			for index, step := range steps {
				if step == test.stopAt {
					steps = steps[:index+1]
					break
				}
			}
			require.Equal(testRun, steps, requests)
			if test.status == "" {
				require.Empty(testRun, output)
			} else if test.plain {
				require.Contains(testRun, output, "submitted job tenant="+submitTenant+" job_id="+newID)
			} else {
				var parsed submitSupersedeOutput
				require.NoError(testRun, json.Unmarshal([]byte(output), &parsed))
				require.Equal(testRun, submitTenant, parsed.TenantID)
				require.Equal(testRun, newID, parsed.JobID)
				require.Equal(testRun, submitOld, parsed.Supersession.OldJobID)
				require.Equal(testRun, test.status, parsed.Supersession.Status)
				require.Equal(testRun, test.reason, parsed.Supersession.Reason)
			}
			if test.status != "" {
				info, err := backend.GetJob(ctx, jobdb.JobKey{TenantId: submitTenant, JobId: newID})
				require.NoError(testRun, err)
				require.Equal(testRun, jobdb.JobStatusReady, info.Status)
			}
			if test.name != "missing OLD" {
				info, err := backend.GetJob(ctx, oldKey)
				require.NoError(testRun, err)
				switch {
				case test.committed:
					require.Equal(testRun, jobdb.JobStatusCancelled, info.Status)
					require.Equal(testRun, newID, info.Superseded)
					require.Equal(testRun, fmt.Sprintf("Superseded by job %q.", newID), info.CompletionDetail)
				case test.name == "already cancelled and linked":
					require.Equal(testRun, "earlier-replacement", info.Superseded)
					require.Equal(testRun, "earlier reason", info.CompletionDetail)
				case test.name == "completion race" || test.terminal:
					require.Equal(testRun, jobdb.JobStatusCompleted, info.Status)
					require.Empty(testRun, info.Superseded)
					require.Empty(testRun, info.CompletionDetail)
				default:
					require.Equal(testRun, jobdb.JobStatusReady, info.Status)
					require.Empty(testRun, info.Superseded)
				}
			}
			for _, id := range []string{submitOld, submitNew} {
				info, err := backend.GetJob(ctx, jobdb.JobKey{TenantId: "other-tenant", JobId: id})
				require.NoError(testRun, err)
				require.Equal(testRun, jobdb.JobStatusReady, info.Status)
				require.Empty(testRun, info.Superseded)
			}
		})
	}
}

func inspectSupersedeRequest(testRun *testing.T, request *http.Request) map[string]any {
	testRun.Helper()
	data, err := io.ReadAll(request.Body)
	if err != nil {
		testRun.Errorf("read body: %v", err)
		return nil
	}
	request.Body = io.NopCloser(bytes.NewReader(data))
	var body map[string]any
	if err := json.Unmarshal(data, &body); err != nil {
		testRun.Errorf("decode body: %v", err)
	}
	return body
}

func TestSubmitSupersedeDoesNotReplayHTTP2(testRun *testing.T) {
	for _, test := range []struct {
		name, status, readback, reason string
	}{
		{name: "match", status: "200", readback: `{"clientPayloadRevision":"0","status":"CANCELLED","superseded":"` + submitNew + `"}`},
		{name: "omitted", status: "200", readback: submitReady, reason: "successor_not_confirmed"},
		{name: "mismatch", status: "200", readback: `{"clientPayloadRevision":"0","status":"CANCELLED","superseded":"other"}`, reason: "successor_not_confirmed"},
		{name: "failed read", status: "403", reason: "readback_failed"},
	} {
		testRun.Run(test.name, func(testRun *testing.T) {
			clearJobCancelTaskEnvironment(testRun)
			testRun.Setenv("JOBDB_BEARER_TOKEN", submitToken)
			testRun.Chdir(testRun.TempDir())
			steps := []cancelHTTP2Step{
				{route: submitOldRead, status: "200", response: submitReady},
				{route: "GET /v1/tenants/" + submitTenant + "/cells?name=test&pageSize=1&state=ALL", status: "200", response: `{"cells":[{"tenantId":"` + submitTenant + `","id":"test-id","name":"test","repo":"` + submitRepo + `","state":"ACTIVE"}]}`},
				{route: submitPut, status: "200", response: `{"cell":"test","cellId":"test-id","cellRepo":"` + submitRepo + `","jobKey":{"tenantId":"` + submitTenant + `","jobId":"` + submitNew + `"}}`, checkBody: func(body string) error {
					var submission struct {
						Job map[string]json.RawMessage `json:"job"`
					}
					if err := json.Unmarshal([]byte(body), &submission); err != nil {
						return err
					}
					if len(submission.Job) == 0 || submission.Job["supersede"] != nil {
						return fmt.Errorf("expected an ordinary NEW submission")
					}
					return nil
				}},
				{route: submitNewRead, status: "200", response: submitReady},
				{route: submitCapability, status: "200", response: `{"supported":true}`},
				{route: submitCancel, body: `{"reason":"Superseded by job \"` + submitNew + `\".","superseded":"` + submitNew + `"}`, refuse: true},
				{route: submitOldRead, status: test.status, response: test.readback},
			}
			output, err := runLinkedCancelHTTP2Fixture(testRun, submitToken, steps, func(serverURL string) (string, error) {
				return executeSupersedingSubmit(append(submitSupersedeArgs(testRun, serverURL+"/"+submitTenant), "--json")...)
			})
			var result submitSupersedeOutput
			require.NoError(testRun, json.Unmarshal([]byte(output), &result))
			require.Equal(testRun, submitNew, result.JobID)
			require.Equal(testRun, submitTenant, result.TenantID)
			require.Equal(testRun, submitOld, result.Supersession.OldJobID)
			if test.reason == "" {
				require.NoError(testRun, err)
				require.Equal(testRun, "confirmed", result.Supersession.Status)
			} else {
				require.ErrorContains(testRun, err, "unconfirmed")
				require.Equal(testRun, "unconfirmed", result.Supersession.Status)
				require.Equal(testRun, test.reason, result.Supersession.Reason)
			}
		})
	}
}
