package cmd

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"testing"

	"github.com/colony-2/c2j/internal/buildinfo"
	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/gitprofile"
	"github.com/colony-2/c2j/pkg/hookpolicy"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/toy"
	"github.com/stretchr/testify/require"
)

const (
	deleteFixtureTenant = "tenant"
	deleteFixtureCell   = "service"
	deleteFixtureRepo   = "example.test/service"
	deleteFixtureHook   = "check.yaml"
	deleteFixtureOther  = "other.yaml"
	deleteFixtureConfig = "fixture_unrelated"
)

var serveHookPolicyFixture = flag.Bool("hook-policy-fixture", false, "serve a synthetic, loopback-only JobDB hook admin fixture")

func seedHookDeletionFixture(t *testing.T, twoEntries bool) (*toy.Runtime, jobdb.CellKey) {
	t.Helper()
	ctx := hookAdminContext(celltest.Context(t.Context()))
	backend := toy.New(toy.WithProjects(jobdbcelltest.UnrestrictedProjects{}))
	owner, err := backend.CreateCell(ctx, jobdb.CreateCellRequest{TenantID: deleteFixtureTenant, Name: deleteFixtureCell, Repo: deleteFixtureRepo})
	require.NoError(t, err)
	key := jobdb.CellKey{TenantID: deleteFixtureTenant, CellID: owner.ID}
	editor := hookpolicy.Editor{TenantAdmin: backend, CellAdmin: backend}
	tenant, err := editor.ReadTenant(ctx, deleteFixtureTenant)
	require.NoError(t, err)
	edit := hookpolicy.PolicyEdit{Hook: deleteFixtureHook, Operation: "add", SubmitJobs: true, Trust: hookpolicy.Trust{Mode: "candidate"}}
	tenant, err = editor.Apply(ctx, tenant, edit)
	require.NoError(t, err)
	if twoEntries {
		edit.Hook, edit.SubmitJobs, edit.Secrets = deleteFixtureOther, false, []string{"FIXTURE_TOKEN"}
		_, err = editor.Apply(ctx, tenant, edit)
		require.NoError(t, err)
	}
	local, err := editor.ReadCell(ctx, key)
	require.NoError(t, err)
	_, err = editor.Apply(ctx, local, hookpolicy.PolicyEdit{Hook: deleteFixtureHook, Operation: "clear"})
	require.NoError(t, err)
	for name, value := range map[string]json.RawMessage{
		deleteFixtureConfig:                   json.RawMessage(`{"preserve":true}`),
		hookpolicy.CellKey(deleteFixtureRepo): json.RawMessage(`{"version":1,"repository":"example.test/service","hooks":{}}`),
	} {
		_, err := backend.SetTenantConfigurationValue(ctx, jobdb.SetTenantConfigurationValueRequest{TenantID: deleteFixtureTenant, Name: name, Value: value})
		require.NoError(t, err)
	}
	return backend, key
}

func TestServeHookPermissionAdminFixture(t *testing.T) {
	if !*serveHookPolicyFixture {
		return
	}
	backend, key := seedHookDeletionFixture(t, true)
	server := hookAdminServer(backend)
	defer server.Close()
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt)
	defer stop()
	ready, err := json.Marshal(map[string]string{
		"jobdb": server.URL + "/" + key.TenantID, "endpoint": server.URL, "tenant_id": key.TenantID,
		"cell_id": key.CellID, "cell_name": deleteFixtureCell, "hook": deleteFixtureHook, "other_hook": deleteFixtureOther,
	})
	require.NoError(t, err)
	fmt.Println(string(ready))
	<-ctx.Done()
}

type hookAdminRequest struct{ method, path, ifMatch string }

func TestHookPermissionTenantDeletion(t *testing.T) {
	const endpoint = "/v1/tenants/tenant/configuration"
	for _, tc := range []struct {
		name            string
		twoEntries      bool
		stale           bool
		cellScope       bool
		missingRevision bool
		invalidPolicy   bool
		missingEntry    bool
		writePath       string
		wantError       error
	}{
		{name: "selected-entry-only", twoEntries: true, writePath: endpoint + "/set"},
		{name: "last-entry-only-policy-key", writePath: endpoint + "/remove"},
		{name: "stale-set", twoEntries: true, stale: true, writePath: endpoint + "/set", wantError: jobdb.ErrConfigurationRevisionMismatch},
		{name: "stale-remove", stale: true, writePath: endpoint + "/remove", wantError: jobdb.ErrConfigurationRevisionMismatch},
		{name: "wrong-scope", cellScope: true, wantError: jobdb.ErrInvalidConfigurationRequest},
		{name: "missing-revision", missingRevision: true, wantError: jobdb.ErrConfigurationConditionRequired},
		{name: "invalid-policy", invalidPolicy: true},
		{name: "missing-entry", missingEntry: true, wantError: hookpolicy.ErrTenantEntryNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			adminCtx := hookAdminContext(celltest.Context(ctx))
			backend, key := seedHookDeletionFixture(t, tc.twoEntries)
			var lock sync.Mutex
			var requests []hookAdminRequest
			handler := hookAdminHandler(backend)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				lock.Lock()
				requests = append(requests, hookAdminRequest{r.Method, r.URL.Path, r.Header.Get("If-Match")})
				lock.Unlock()
				handler.ServeHTTP(w, r)
			}))
			defer server.Close()
			client, err := remote.New(server.URL, server.Client())
			require.NoError(t, err)
			editor := hookpolicy.Editor{TenantAdmin: client, CellAdmin: client}
			if tc.invalidPolicy {
				_, err := backend.SetTenantConfigurationValue(adminCtx, jobdb.SetTenantConfigurationValueRequest{
					TenantID: key.TenantID, Name: hookpolicy.TenantKey,
					Value: json.RawMessage(`{"version":1,"hooks":{"check.yaml":{"perms":{"jobdb":{}}},"other.yaml":null}}`),
				})
				require.NoError(t, err)
			}
			view, err := editor.ReadCellView(ctx, key)
			require.NoError(t, err)
			if tc.stale {
				_, err := backend.SetTenantConfigurationValue(adminCtx, jobdb.SetTenantConfigurationValueRequest{
					TenantID: key.TenantID, Name: deleteFixtureConfig, Value: json.RawMessage(`{"concurrent":true}`), ExpectedRevision: &view.Tenant.Revision,
				})
				require.NoError(t, err)
			}
			tenantBefore, err := backend.GetTenantConfiguration(adminCtx, key.TenantID)
			require.NoError(t, err)
			cellBefore, err := backend.GetCellConfiguration(adminCtx, key)
			require.NoError(t, err)
			from, hook := view.Tenant, deleteFixtureHook
			if tc.cellScope {
				from = *view.Cell
			}
			if tc.missingRevision {
				from.Revision = ""
			}
			if tc.missingEntry {
				hook = "missing.yaml"
			}
			lock.Lock()
			requests = nil
			lock.Unlock()
			saved, err := editor.Apply(ctx, from, hookpolicy.PolicyEdit{Hook: hook, Operation: hookpolicy.DeleteTenantEntry})
			lock.Lock()
			actualRequests := append([]hookAdminRequest(nil), requests...)
			lock.Unlock()
			if tc.writePath == "" {
				require.Empty(t, actualRequests)
			} else {
				require.Equal(t, []hookAdminRequest{{http.MethodPost, tc.writePath, strconv.Quote(from.Revision)}}, actualRequests,
					"one conditional write; no read, retry or other-scope request")
			}
			tenantAfter, readErr := backend.GetTenantConfiguration(adminCtx, key.TenantID)
			require.NoError(t, readErr)
			cellAfter, readErr := backend.GetCellConfiguration(adminCtx, key)
			require.NoError(t, readErr)
			require.Equal(t, cellBefore, cellAfter)
			if tc.wantError != nil || tc.invalidPolicy {
				if tc.invalidPolicy {
					require.ErrorContains(t, err, "invalid hook policy")
				} else {
					require.ErrorIs(t, err, tc.wantError)
				}
				require.Empty(t, saved)
				require.Equal(t, tenantBefore, tenantAfter)
				return
			}
			require.NoError(t, err)
			require.NotEqual(t, from.Revision, saved.Revision)
			require.Equal(t, hookpolicy.PolicySnapshot{TenantID: key.TenantID, Revision: tenantAfter.Revision, Value: tenantAfter.Values[hookpolicy.TenantKey]}, saved)
			if tc.twoEntries {
				before, err := from.Document()
				require.NoError(t, err)
				after, err := saved.Document()
				require.NoError(t, err)
				require.NotNil(t, after)
				require.Equal(t, map[string]hookpolicy.Entry{deleteFixtureOther: before.Hooks[deleteFixtureOther]}, after.Hooks)
			} else {
				require.NotContains(t, tenantAfter.Values, hookpolicy.TenantKey)
			}
			delete(tenantBefore.Values, hookpolicy.TenantKey)
			delete(tenantAfter.Values, hookpolicy.TenantKey)
			require.Equal(t, tenantBefore.Values, tenantAfter.Values)
		})
	}
}

func TestHookPermissionDeletionDistinctFromCLI(t *testing.T) {
	t.Setenv(gitprofile.SocketEnv, "")
	backend, _ := seedHookDeletionFixture(t, false)
	server := hookAdminServer(backend)
	defer server.Close()
	run := func(args ...string) ([]byte, error) {
		cmd := newRootCmd(buildinfo.Info{})
		var stdout, stderr bytes.Buffer
		cmd.SetArgs(append([]string{"hooks", "perms", "--json", "--jobdb", server.URL + "/" + deleteFixtureTenant}, args...))
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		err := cmd.Execute()
		return stdout.Bytes(), err
	}
	read := func() hookPolicyReadOutput {
		t.Helper()
		data, err := run("get", deleteFixtureHook, "--cell", deleteFixtureCell)
		require.NoError(t, err)
		var view hookPolicyReadOutput
		require.NoError(t, json.Unmarshal(data, &view))
		return view
	}
	initial := read()
	_, err := run(hookpolicy.DeleteTenantEntry, deleteFixtureHook, "--tenant-wide")
	require.Error(t, err)
	require.Equal(t, initial, read())
	_, err = run("inherit", deleteFixtureHook, "--cell", deleteFixtureCell, "--expected-revision", initial.Cell.Revision)
	require.NoError(t, err)
	inherited := read()
	require.Equal(t, initial.Tenant, inherited.Tenant)
	require.Nil(t, inherited.Cell.Value)
	require.Equal(t, "tenant", inherited.Hooks[deleteFixtureHook].Source)
	require.True(t, inherited.Hooks[deleteFixtureHook].Effective.Perms.JobDB.Jobs.Submit)
	_, err = run("remove", deleteFixtureHook, "--tenant-wide", "--submit-jobs", "--expected-revision", inherited.Tenant.Revision)
	require.NoError(t, err)
	removed := read()
	require.Equal(t, inherited.Cell, removed.Cell)
	require.NotNil(t, removed.Tenant.Value)
	require.Equal(t, "tenant", removed.Hooks[deleteFixtureHook].Source)
	require.False(t, removed.Hooks[deleteFixtureHook].Effective.Perms.JobDB.Jobs.Submit)
	_, err = run("add", deleteFixtureHook, "--tenant-wide", "--secret", "FIXTURE_TOKEN", "--trust-candidate-code")
	require.NoError(t, err)
	_, err = run("clear", deleteFixtureHook, "--tenant-wide")
	require.NoError(t, err)
	cleared := read()
	require.NotNil(t, cleared.Tenant.Value)
	require.Equal(t, "tenant", cleared.Hooks[deleteFixtureHook].Source)
	require.Empty(t, cleared.Hooks[deleteFixtureHook].Effective.Perms.JobDB.Secrets.Resolve)
	require.Equal(t, removed.Cell, cleared.Cell)
}
