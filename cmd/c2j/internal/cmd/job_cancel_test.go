package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/colony-2/c2j/cmd/c2j/internal/defaults"
	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
	"github.com/stretchr/testify/require"
)

func clearJobCancelTaskEnvironment(testRun *testing.T) {
	testRun.Helper()
	for _, variable := range os.Environ() {
		name, _, _ := strings.Cut(variable, "=")
		if strings.HasPrefix(name, "C2J_CURRENT_") || strings.HasPrefix(name, "C2J_CHILD_JOB_") {
			testRun.Setenv(name, "")
		}
	}
}

func executeJobCancel(args ...string) (string, error) {
	command := newJobCmd()
	command.SilenceErrors = true
	command.SilenceUsage = true
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(io.Discard)
	command.SetArgs(append([]string{"cancel"}, args...))
	err := command.Execute()
	return out.String(), err
}

func TestJobCancelRejectsInvalidInputBeforeNetwork(testRun *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		testRun.Errorf("unexpected request: %s %s", request.Method, request.URL.Path)
		http.NotFound(response, request)
	}))
	defer server.Close()
	for _, test := range []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{name: "no old", args: []string{"--superseded-by", "new"}, want: "accepts 1 arg"},
		{name: "old blank", args: []string{" \t", "--superseded-by", "new"}, want: "nonblank exact job IDs"},
		{name: "no successor", args: []string{"old"}, want: "nonblank exact job IDs"},
		{name: "successor empty", args: []string{"old", "--superseded-by="}, want: "nonblank exact job IDs"},
		{name: "successor blank", args: []string{"old", "--superseded-by", " \t\n"}, want: "nonblank exact job IDs"},
		{name: "qualified successor", args: []string{"old", "--superseded-by", "other-tenant/new"}, want: "nonblank exact job IDs"},
		{name: "lossy successor encoding", args: []string{"old", "--superseded-by", "new\xff"}, want: "nonblank exact job IDs"},
		{name: "path dot old", args: []string{"..", "--superseded-by", "new"}, want: "nonblank exact job IDs"},
		{name: "same job", args: []string{"old", "--superseded-by", "old"}, want: "different jobs"},
		{name: "embedded flag", args: []string{"old", "--superseded-by", "new", "--embed"}, want: "--embed is not supported"},
		{name: "embedded URI", args: []string{"old", "--superseded-by", "new", "--jobdb", "embed:///"}, want: "requires a remote JobDB URI"},
		{name: "missing tenant", args: []string{"old", "--superseded-by", "new", "--jobdb", server.URL}, want: "requires tenant path"},
		{name: "no token", args: []string{"old", "--superseded-by", "new"}, env: map[string]string{"JOBDB_BEARER_TOKEN": " \t"}, want: "requires JOBDB_BEARER_TOKEN"},
		{name: "task context", args: []string{"old", "--superseded-by", "new"}, env: map[string]string{
			jobcontext.CurrentTenantIDEnv: "tenant", jobcontext.CurrentJobIDEnv: "task-job",
		}, want: "unavailable in task context"},
		{name: "broker context", args: []string{"old", "--superseded-by", "new"}, env: map[string]string{
			jobcontext.ChildJobEndpointEnv: server.URL, jobcontext.ChildJobTokenEnv: "broker-token", jobcontext.ChildJobSessionIDEnv: "session",
		}, want: "unavailable in task context"},
	} {
		testRun.Run(test.name, func(testRun *testing.T) {
			clearJobCancelTaskEnvironment(testRun)
			testRun.Setenv(defaults.JobDBEnv, server.URL+"/test-tenant")
			testRun.Setenv("JOBDB_BEARER_TOKEN", "operator-token")
			for name, value := range test.env {
				testRun.Setenv(name, value)
			}
			out, err := executeJobCancel(test.args...)
			require.ErrorContains(testRun, err, test.want)
			require.Empty(testRun, out)
			require.Zero(testRun, requests.Load())
		})
	}
}

func TestJobCancelAuthenticatedRemote(testRun *testing.T) {
	const oldRead = "GET /v1/tenants/test-tenant/jobs/Old_ID-1"
	const newRead = "GET /v1/tenants/test-tenant/jobs/New.ID~2"
	const capability = "GET /v1/capabilities/job-supersession"
	const cancel = "POST /v1/tenants/test-tenant/jobs/Old_ID-1/cancel"
	const ready = `{"clientPayloadRevision":"0","status":"READY"}`
	const linked = `{"clientPayloadRevision":"0","status":"CANCELLED","superseded":"New.ID~2"}`
	const missing = `{"clientPayloadRevision":"0","status":"CANCELLED"}`
	const completed = `{"clientPayloadRevision":"0","status":"COMPLETED","completionStatus":"failed"}`
	for _, test := range []struct {
		name         string
		denyAt       string
		responseCode int
		readback     string
		dropResponse bool
		damagedBody  int
		jsonOutput   bool
		wantError    string
	}{
		{name: "confirmed", readback: linked},
		{name: "confirmed JSON", readback: linked, jsonOutput: true},
		{name: "missing OLD", denyAt: oldRead, responseCode: http.StatusNotFound, wantError: `resolve exact job "Old_ID-1"`},
		{name: "missing NEW", denyAt: newRead, responseCode: http.StatusNotFound, wantError: `resolve exact job "New.ID~2"`},
		{name: "read denied before write", denyAt: newRead, responseCode: http.StatusForbidden, wantError: "permission denied"},
		{name: "unsupported peer", denyAt: capability, responseCode: http.StatusNotFound, wantError: "supersession is unsupported"},
		{name: "unsupported capability", denyAt: capability, responseCode: http.StatusOK, wantError: "supersession is unsupported"},
		{name: "cancel denied", denyAt: cancel, responseCode: http.StatusForbidden, wantError: "permission denied"},
		{name: "redirect not followed", denyAt: cancel, responseCode: http.StatusTemporaryRedirect, wantError: "http 307"},
		{name: "completion race", readback: completed, wantError: "completed before it could be cancelled; no successor link was made"},
		{name: "ack missing link", readback: missing, wantError: "outcome unconfirmed"},
		{name: "ack mismatched link", readback: `{"clientPayloadRevision":"0","status":"CANCELLED","superseded":"new"}`, wantError: "outcome unconfirmed"},
		{name: "readback denied", responseCode: http.StatusForbidden, wantError: "outcome unconfirmed"},
		{name: "readback missing job", responseCode: http.StatusNotFound, wantError: "outcome unconfirmed"},
		{name: "readback invalid", readback: `{"superseded":"New.ID~2"}`, wantError: "exact readback failed"},
		{name: "lost cancel response confirmed by read", dropResponse: true, readback: linked},
		{name: "lost cancel response unconfirmed by read", dropResponse: true, readback: ready, wantError: "outcome unconfirmed"},
		{name: "damaged response with failed exact read", damagedBody: http.StatusOK, responseCode: http.StatusForbidden, wantError: "outcome unconfirmed"},
		{name: "damaged response with mismatched exact read", damagedBody: http.StatusOK, readback: `{"clientPayloadRevision":"0","status":"CANCELLED","superseded":"new"}`, wantError: "outcome unconfirmed"},
		{name: "damaged denial is definitive", damagedBody: http.StatusForbidden, denyAt: cancel, wantError: "HTTP 403 Forbidden"},
		{name: "damaged unsupported cancel route is definitive", damagedBody: http.StatusNotImplemented, denyAt: cancel, wantError: "HTTP 501 Not Implemented"},
	} {
		testRun.Run(test.name, func(testRun *testing.T) {
			clearJobCancelTaskEnvironment(testRun)
			testRun.Setenv("JOBDB_BEARER_TOKEN", "operator-token")
			steps := []string{oldRead, newRead, capability, cancel, oldRead}
			var count atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				step := int(count.Add(1)) - 1
				route := request.Method + " " + request.URL.EscapedPath()
				if step >= len(steps) || route != steps[step] || request.URL.RawQuery != "" {
					testRun.Errorf("unexpected request %d: %s", step, request.URL)
					http.NotFound(response, request)
					return
				}
				if got := request.Header.Get("Authorization"); got != "Bearer operator-token" {
					testRun.Errorf("unexpected authorization on request %d", step)
					response.WriteHeader(http.StatusUnauthorized)
					return
				}
				if route == cancel {
					var body map[string]any
					if err := json.NewDecoder(request.Body).Decode(&body); err != nil || body["superseded"] != "New.ID~2" {
						testRun.Errorf("expected native linked cancel body, got %v (%v)", body, err)
					}
					if test.damagedBody != 0 {
						writeDamagedCancelResponse(testRun, response, test.damagedBody)
						return
					}
				}
				response.Header().Set("Content-Type", "application/json")
				if route == test.denyAt || step == 4 && test.responseCode != 0 && test.denyAt == "" {
					if test.responseCode == http.StatusTemporaryRedirect {
						response.Header().Set("Location", "/ordinary-cancel")
					}
					response.WriteHeader(test.responseCode)
					if test.responseCode == http.StatusOK {
						_, _ = io.WriteString(response, `{"supported":false}`)
					}
					return
				}
				switch {
				case route == capability:
					_, _ = io.WriteString(response, `{"supported":true}`)
				case route == cancel:
					if err := os.Setenv("JOBDB_BEARER_TOKEN", "different-token"); err != nil {
						testRun.Errorf("change environment after opening client: %v", err)
					}
					if test.dropResponse {
						connection, _, err := http.NewResponseController(response).Hijack()
						if err != nil {
							testRun.Errorf("drop cancel response: %v", err)
							return
						}
						_ = connection.Close()
						return
					}
					response.WriteHeader(http.StatusNoContent)
				case step == 4:
					_, _ = io.WriteString(response, test.readback)
				default:
					_, _ = io.WriteString(response, ready)
				}
			}))
			defer server.Close()
			testRun.Setenv(defaults.JobDBEnv, server.URL+"/test-tenant")
			args := []string{"Old_ID-1", "--superseded-by", "New.ID~2"}
			if test.jsonOutput {
				args = append(args, "--json")
			}
			out, err := executeJobCancel(args...)
			wantCount := len(steps)
			for index, route := range steps {
				if route == test.denyAt {
					wantCount = index + 1
					break
				}
			}
			require.EqualValues(testRun, wantCount, count.Load())
			if test.wantError != "" {
				require.ErrorContains(testRun, err, test.wantError)
				require.Empty(testRun, out)
			} else {
				require.NoError(testRun, err)
				if test.jsonOutput {
					require.JSONEq(testRun, `{"tenant_id":"test-tenant","job_id":"Old_ID-1","superseded_by":"New.ID~2"}`, out)
				} else {
					require.Contains(testRun, out, `Confirmed job "Old_ID-1" in tenant "test-tenant" is superseded by "New.ID~2".`)
				}
			}
		})
	}
}

func writeDamagedCancelResponse(testRun *testing.T, response http.ResponseWriter, status int) {
	testRun.Helper()
	connection, stream, err := http.NewResponseController(response).Hijack()
	if err != nil {
		testRun.Errorf("hijack cancel response: %v", err)
		return
	}
	defer connection.Close()
	_, err = fmt.Fprintf(stream, "HTTP/1.1 %d %s\r\nConnection: close\r\nTransfer-Encoding: chunked\r\n\r\ninvalid\r\n", status, http.StatusText(status))
	if err == nil {
		err = stream.Flush()
	}
	if err != nil {
		testRun.Errorf("write damaged response: %v", err)
	}
}

func newPinnedCancelFixture(testRun *testing.T, tenants []string, oldID, newID string) (http.Handler, func(*testing.T, string, string) jobdb.JobInfo) {
	testRun.Helper()
	const token = "exact-cancel-test-token"
	clearJobCancelTaskEnvironment(testRun)
	testRun.Setenv("JOBDB_BEARER_TOKEN", token)

	ctx := celltest.Context(testRun.Context())
	backend, err := sqlite.NewFromConfig(ctx, sqlite.Config{
		DBPath: filepath.Join(testRun.TempDir(), "jobs.db"), Projects: celltest.UnrestrictedProjects{},
	})
	require.NoError(testRun, err)
	testRun.Cleanup(func() { require.NoError(testRun, backend.Close(context.Background())) })
	allowed := make(map[string]bool, len(tenants))
	for _, tenant := range tenants {
		allowed[tenant] = true
		_, err = backend.CreateCell(ctx, jobdb.CreateCellRequest{TenantID: tenant, Name: "test", Repo: "example.test/test"})
		require.NoError(testRun, err)
		for _, id := range []string{oldID, newID} {
			_, err = backend.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{
				TenantId: tenant, JobID: id, JobType: "test", Cell: "test", Data: jobdb.NewTaskDataOrPanic(nil),
			}})
			require.NoError(testRun, err)
		}
	}
	authorize := func(ctx context.Context) context.Context {
		ctx = jobdb.WithJobReadAuthorizer(ctx, func(_ context.Context, key jobdb.JobKey) error {
			if allowed[key.TenantId] && (key.JobId == oldID || key.JobId == newID) {
				return nil
			}
			return jobdb.ErrCellForbidden
		})
		return jobdb.WithJobCancellationAuthorizer(ctx, func(_ context.Context, key jobdb.JobKey) error {
			if allowed[key.TenantId] && key.JobId == oldID {
				return nil
			}
			return jobdb.ErrCellForbidden
		})
	}
	application := remote.NewConsumerServer(backend)
	handler := http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer "+token {
			response.WriteHeader(http.StatusUnauthorized)
			return
		}
		application.ServeHTTP(response, request.WithContext(authorize(celltest.Context(request.Context()))))
	})
	read := func(testRun *testing.T, tenant, id string) jobdb.JobInfo {
		testRun.Helper()
		info, err := backend.GetJob(authorize(ctx), jobdb.JobKey{TenantId: tenant, JobId: id})
		require.NoError(testRun, err)
		return info
	}
	return handler, read
}

func TestJobCancelExactIDsPinnedServer(testRun *testing.T) {
	const tenantID, oldID, newID = "Team_1.dev", "Old_ID-1", "New.ID~2"
	application, read := newPinnedCancelFixture(testRun, []string{tenantID}, oldID, newID)
	oldPath := "/v1/tenants/" + tenantID + "/jobs/" + oldID
	newPath := "/v1/tenants/" + tenantID + "/jobs/" + newID
	expected := []string{"GET " + oldPath, "GET " + newPath, "GET /v1/capabilities/job-supersession", "POST " + oldPath + "/cancel", "GET " + oldPath}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		index := int(requests.Add(1)) - 1
		if index >= len(expected) || request.Method+" "+request.URL.EscapedPath() != expected[index] {
			http.Error(response, "unexpected request", http.StatusBadRequest)
			return
		}
		application.ServeHTTP(response, request)
	}))
	testRun.Cleanup(server.Close)
	for _, test := range []struct {
		name, tenant, old, successor, want string
	}{
		{"unsafe OLD", tenantID, "old%20exact", newID, "nonblank exact job IDs"},
		{"unsafe NEW", tenantID, oldID, "new%20exact", "nonblank exact job IDs"},
		{"unsafe resolved tenant", "tenant%20exact", oldID, newID, "requires an exact tenant ID"},
		{"dot tenant", "..", oldID, newID, "requires an exact tenant ID"},
	} {
		testRun.Run(test.name, func(testRun *testing.T) {
			testRun.Setenv(defaults.JobDBEnv, server.URL+"/"+url.PathEscape(test.tenant))
			out, err := executeJobCancel(test.old, "--superseded-by", test.successor)
			require.ErrorContains(testRun, err, test.want)
			require.Empty(testRun, out)
			require.Zero(testRun, requests.Load())
			for _, id := range []string{oldID, newID} {
				info := read(testRun, tenantID, id)
				require.Equal(testRun, jobdb.JobStatusReady, info.Status)
				require.Empty(testRun, info.Superseded)
			}
		})
	}

	testRun.Setenv(defaults.JobDBEnv, server.URL+"/"+tenantID)
	out, err := executeJobCancel(oldID, "--superseded-by", newID, "--json")
	require.NoError(testRun, err)
	require.JSONEq(testRun, `{"tenant_id":"Team_1.dev","job_id":"Old_ID-1","superseded_by":"New.ID~2"}`, out)
	require.EqualValues(testRun, len(expected), requests.Load())
	old := read(testRun, tenantID, oldID)
	require.Equal(testRun, jobdb.JobStatusCancelled, old.Status)
	require.Equal(testRun, newID, old.Superseded)
	successor := read(testRun, tenantID, newID)
	require.Equal(testRun, jobdb.JobStatusReady, successor.Status)
	require.Empty(testRun, successor.Superseded)
}

func TestJobCancelRejectsLossyTenantPinnedServer(testRun *testing.T) {
	const tenantID, oldID, newID = "trimmed", "same-old", "same-new"
	tenants := []string{tenantID, tenantID + " "}
	application, read := newPinnedCancelFixture(testRun, tenants, oldID, newID)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		application.ServeHTTP(response, request)
	}))
	testRun.Cleanup(server.Close)
	canonical := server.URL + "/" + tenantID
	for _, source := range []string{"flag", "environment", "project scalar", "project command"} {
		for _, suffix := range []string{"%20", " "} {
			testRun.Run(source+"/"+url.PathEscape(suffix), func(testRun *testing.T) {
				testRun.Chdir(testRun.TempDir())
				require.NoError(testRun, os.Mkdir(".c2", 0o755))
				testRun.Setenv(defaults.JobDBEnv, "")
				args := []string{oldID, "--superseded-by", newID}
				input := canonical + suffix
				config := fmt.Sprintf("jobdb: %q\n", canonical)
				switch source {
				case "flag":
					args = append(args, "--jobdb", input)
					testRun.Setenv(defaults.JobDBEnv, canonical)
				case "environment":
					testRun.Setenv(defaults.JobDBEnv, input)
				case "project scalar":
					config = fmt.Sprintf("jobdb: %q\n", input)
				case "project command":
					config = fmt.Sprintf("jobdb:\n  command: |\n    printf '%%s\\n' '%s'\n", input)
				}
				require.NoError(testRun, os.WriteFile(".c2/config.yaml", []byte(config), 0o600))
				out, err := executeJobCancel(args...)
				for _, tenant := range tenants {
					for _, id := range []string{oldID, newID} {
						info := read(testRun, tenant, id)
						require.Equal(testRun, jobdb.JobStatusReady, info.Status, "tenant %q job %q", tenant, id)
						require.Empty(testRun, info.Superseded, "tenant %q job %q", tenant, id)
					}
				}
				require.Zero(testRun, requests.Load())
				require.ErrorContains(testRun, err, "without surrounding whitespace")
				require.Empty(testRun, out)
			})
		}
	}
}

func TestJobCancelDamagedResponsePinnedServer(testRun *testing.T) {
	const tenantID, oldID, newID = "exact-tenant", "old-id", "new-id"
	application, read := newPinnedCancelFixture(testRun, []string{tenantID}, oldID, newID)
	oldPath := "/v1/tenants/" + tenantID + "/jobs/" + oldID
	newPath := "/v1/tenants/" + tenantID + "/jobs/" + newID
	expected := []string{"GET " + oldPath, "GET " + newPath, "GET /v1/capabilities/job-supersession", "POST " + oldPath + "/cancel", "GET " + oldPath}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		index := int(requests.Add(1)) - 1
		if index >= len(expected) || request.Method+" "+request.URL.EscapedPath() != expected[index] {
			testRun.Errorf("unexpected request %d: %s %s", index+1, request.Method, request.URL)
			http.Error(response, "unexpected request", http.StatusBadRequest)
			return
		}
		if request.Method != http.MethodPost {
			application.ServeHTTP(response, request)
			return
		}
		recorder := httptest.NewRecorder()
		application.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusNoContent {
			testRun.Errorf("pinned server refused cancel: %d %s", recorder.Code, recorder.Body)
			response.WriteHeader(recorder.Code)
			return
		}
		if err := os.Setenv("JOBDB_BEARER_TOKEN", "different-token"); err != nil {
			testRun.Errorf("change environment after opening client: %v", err)
		}
		writeDamagedCancelResponse(testRun, response, http.StatusOK)
	}))
	testRun.Cleanup(server.Close)
	testRun.Setenv(defaults.JobDBEnv, server.URL+"/"+tenantID)
	out, err := executeJobCancel(oldID, "--superseded-by", newID, "--json")
	old := read(testRun, tenantID, oldID)
	require.Equal(testRun, jobdb.JobStatusCancelled, old.Status)
	require.Equal(testRun, newID, old.Superseded)
	require.EqualValues(testRun, len(expected), requests.Load())
	require.NoError(testRun, err)
	require.JSONEq(testRun, `{"tenant_id":"exact-tenant","job_id":"old-id","superseded_by":"new-id"}`, out)
}
