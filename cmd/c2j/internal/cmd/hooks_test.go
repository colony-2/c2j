package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/colony-2/c2j/cmd/c2j/internal/swfruntime"
	"github.com/colony-2/c2j/internal/buildinfo"
	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/internal/consumerfixture"
	"github.com/colony-2/c2j/pkg/gitprofile"
	"github.com/colony-2/c2j/pkg/hookpolicy"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	jobconfiguration "github.com/colony-2/jobdb/pkg/jobdb/configuration"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/toy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHookPermissionCLI(t *testing.T) {
	t.Setenv(gitprofile.SocketEnv, "")
	rt := toy.New(toy.WithProjects(jobdbcelltest.UnrestrictedProjects{}))
	ctx := hookAdminContext(celltest.Context(t.Context()))
	owner, createErr := rt.CreateCell(ctx, jobdb.CreateCellRequest{TenantID: "tenant", Name: "service", Repo: "example.com/service"})
	require.NoError(t, createErr)
	server := hookAdminServer(rt)
	defer server.Close()
	hook := ".c2/hooks/check.yaml"
	run := func(args ...string) string {
		t.Helper()
		c := newRootCmd(buildinfo.Info{})
		c.SetArgs(append([]string{"hooks", "perms", "--json", "--jobdb", server.URL + "/tenant"}, args...))
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&out)
		require.NoError(t, c.Execute(), out.String())
		require.True(t, json.Valid(out.Bytes()), "--json must emit only JSON for every operation: %s", out.String())
		return out.String()
	}
	run("add", hook, "--tenant-wide", "--secret", "A", "--submit-jobs", "--trust-candidate-code")
	read := func(expectedSource string) hookPolicyReadOutput {
		t.Helper()
		var value hookPolicyReadOutput
		require.NoError(t, json.Unmarshal([]byte(run("get", hook, "--cell", "service")), &value))
		require.Equal(t, expectedSource, value.Hooks[hook].Source)
		require.Equal(t, owner.ID, value.Cell.CellID)
		require.NotEmpty(t, value.Cell.Revision)
		require.NotEmpty(t, value.Tenant.Revision)
		return value
	}
	initial := read("tenant")
	require.Nil(t, initial.Cell.Value)
	run("clear", hook, "--cell", "service", "--expected-revision", initial.Cell.Revision)
	cleared := read("cell")
	require.Equal(t, initial.Tenant, cleared.Tenant)
	require.NotEqual(t, initial.Cell.Revision, cleared.Cell.Revision)
	require.Empty(t, cleared.Hooks[hook].Effective.Perms.JobDB.Secrets.Resolve)
	run("add", hook, "--cell", "service", "--secret", "C", "--submit-jobs", "--trust-candidate-code")
	run("remove", hook, "--cell", "service", "--secret", "C")
	require.Empty(t, read("cell").Hooks[hook].Effective.Perms.JobDB.Secrets.Resolve)
	run("inherit", hook, "--cell", "service")
	require.Nil(t, read("tenant").Cell.Value)
	const entry = `{"perms":{"jobdb":{"jobs":{"submit":true}}},"source_trust":{"jobdb.jobs.submit":{"mode":"commit","commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}`
	run("set", hook, "--cell", "service", "--policy-json", entry)
	stored := read("cell")
	ownerKey := jobdb.CellKey{TenantID: "tenant", CellID: owner.ID}
	newRepo, newName := "example.com/reassigned", "renamed"
	updated, err := rt.UpdateCell(ctx, jobdb.UpdateCellRequest{CellKey: ownerKey, IfMatch: strconv.Quote(owner.Revision), Repo: &newRepo, Name: &newName})
	require.NoError(t, err)
	require.Equal(t, owner.ID, updated.ID)
	require.Equal(t, stored, read("cell"), "old name is an alias for the same ID")
	var fromName hookPolicyReadOutput
	require.NoError(t, json.Unmarshal([]byte(run("get", hook, "--cell", newName)), &fromName))
	require.Equal(t, stored, fromName)
	former, err := rt.CreateCell(ctx, jobdb.CreateCellRequest{TenantID: "tenant", Name: "former-repo", Repo: owner.Repo})
	require.NoError(t, err)
	legacy := hookpolicy.CellKey(owner.Repo)
	_, err = rt.SetTenantConfigurationValue(ctx, jobdb.SetTenantConfigurationValueRequest{TenantID: "tenant", Name: legacy, Value: json.RawMessage(`null`)})
	require.NoError(t, err)
	run("clear", hook, "--tenant-wide")
	var oldRepo hookPolicyReadOutput
	require.NoError(t, json.Unmarshal([]byte(run("get", hook, "--cell", former.Name)), &oldRepo))
	require.Equal(t, former.ID, oldRepo.Cell.CellID)
	require.Nil(t, oldRepo.Cell.Value)
	require.Equal(t, "tenant", oldRepo.Hooks[hook].Source)
	require.False(t, oldRepo.Hooks[hook].Effective.Perms.JobDB.Jobs.Submit)
	require.Equal(t, stored.Cell, read("cell").Cell)
	all := run("list", "--all-cells")
	require.Contains(t, all, owner.ID)
	require.NotContains(t, all, former.ID)
	require.NotContains(t, all, legacy)
	unedited, err := rt.GetTenantConfiguration(ctx, "tenant")
	require.NoError(t, err)
	require.Equal(t, "null", string(unedited.Values[legacy]))
}

func hookAdminContext(ctx context.Context) context.Context {
	return jobdb.WithTenantConfigurationPolicy(ctx, func(tenant string, action jobdb.TenantConfigurationAction) bool {
		return tenant == "tenant"
	})
}

func hookAdminServer(rt jobdb.ConsumerRuntime) *httptest.Server {
	return httptest.NewServer(hookAdminHandler(rt))
}

func hookAdminHandler(rt jobdb.ConsumerRuntime) http.Handler {
	handler := remote.NewConsumerServer(rt)
	return celltest.Handler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		handler.ServeHTTP(writer, request.WithContext(hookAdminContext(request.Context())))
	}))
}
func TestHookPermissionCLIRejectsAmbiguousScopeAndExecution(t *testing.T) {
	for _, args := range [][]string{{"get", "hook.yaml"}, {"get", "hook.yaml", "--tenant-wide", "--cell", "foo"}, {"add", "hook.yaml", "--tenant-wide", "--secret", "A"}, {"inherit", "hook.yaml", "--tenant-wide"}} {
		c := newHooksCmd()
		c.SetArgs(append([]string{"perms"}, args...))
		c.SetOut(&bytes.Buffer{})
		c.SetErr(&bytes.Buffer{})
		require.Error(t, c.Execute())
	}
	t.Setenv(gitprofile.SocketEnv, "live-execution")
	c := newHooksCmd()
	c.SetArgs([]string{"perms", "get", "hook.yaml", "--tenant-wide"})
	require.ErrorContains(t, c.Execute(), "provisioning context")
}

func TestHookPermissionCLIRejectsNoncanonicalTrustWithoutWriting(t *testing.T) {
	t.Setenv(gitprofile.SocketEnv, "")
	runtime := toy.New(toy.WithProjects(jobdbcelltest.UnrestrictedProjects{}))
	ctx := hookAdminContext(celltest.Context(t.Context()))
	cell, err := runtime.CreateCell(ctx, jobdb.CreateCellRequest{TenantID: "tenant", Name: "service", Repo: "example.test/service"})
	require.NoError(t, err)
	key := jobdb.CellKey{TenantID: "tenant", CellID: cell.ID}
	editor := hookpolicy.Editor{TenantAdmin: runtime, CellAdmin: runtime}
	server := hookAdminServer(runtime)
	defer server.Close()
	const canonical = `{"perms":{"jobdb":{"jobs":{"submit":true}}},"source_trust":{"jobdb.jobs.submit":{"mode":"commit","commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}`
	for _, test := range []struct {
		name string
		args []string
	}{
		{"tenant", []string{"--tenant-wide"}},
		{"cell", []string{"--cell", "service"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := func(raw string, extra ...string) (string, error) {
				var stdout, stderr bytes.Buffer
				command := newRootCmd(buildinfo.Info{})
				command.SetOut(&stdout)
				command.SetErr(&stderr)
				args := []string{"hooks", "perms", "set", "check.yaml", "--json", "--jobdb", server.URL + "/tenant", "--policy-json", raw}
				command.SetArgs(append(append(args, test.args...), extra...))
				err := command.Execute()
				return stdout.String(), err
			}
			_, err := run(canonical)
			require.NoError(t, err)
			before, err := editor.ReadCellView(ctx, key)
			require.NoError(t, err)
			changed := strings.ReplaceAll(canonical, strings.Repeat("a", 40), strings.Repeat("b", 40))
			ambiguous := strings.Replace(changed, `"mode":"commit"`, `"mode":"commit","Mode":"commit"`, 1)
			revision := before.Tenant.Revision
			if test.name == "cell" {
				revision = before.Cell.Revision
			}
			output, editErr := run(ambiguous, "--expected-revision", revision)
			after, err := editor.ReadCellView(ctx, key)
			require.NoError(t, err)
			assert.Equal(t, before, after, "rejected replacement changes neither value nor revision")
			require.ErrorContains(t, editErr, "unknown field")
			require.Empty(t, output)
		})
	}
}

// The toy backend supplies these ports but has no development-secret store.
type hookConflictPorts interface {
	jobdb.ConsumerRuntime
	consumerfixture.Ports
}

type hookConflictRuntime struct{ hookConflictPorts }

func (r hookConflictRuntime) SetTenantConfigurationValue(ctx context.Context, req jobdb.SetTenantConfigurationValueRequest) (string, error) {
	if req.Name == hookpolicy.TenantKey {
		_, err := r.hookConflictPorts.SetTenantConfigurationValue(ctx, jobdb.SetTenantConfigurationValueRequest{TenantID: req.TenantID, Name: "concurrent_edit", Value: json.RawMessage(`true`)})
		if err != nil {
			return "", err
		}
	}
	return r.hookConflictPorts.SetTenantConfigurationValue(ctx, req)
}
func TestHookPermissionCLIRejectsConcurrentEdit(t *testing.T) {
	t.Setenv(gitprofile.SocketEnv, "")
	rt := toy.New(toy.WithProjects(jobdbcelltest.UnrestrictedProjects{}))
	_, createErr := rt.CreateCell(celltest.Context(context.Background()), jobdb.CreateCellRequest{TenantID: "tenant", Name: "service", Repo: "example.com/service"})
	require.NoError(t, createErr)
	server := httptest.NewServer(celltest.Handler(remote.NewConsumerServer(hookConflictRuntime{rt})))
	defer server.Close()
	c := newRootCmd(buildinfo.Info{})
	c.SetOut(&bytes.Buffer{})
	c.SetErr(&bytes.Buffer{})
	c.SetArgs([]string{"hooks", "perms", "add", "hook.yaml", "--tenant-wide", "--secret", "A", "--trust-candidate-code", "--jobdb", server.URL + "/tenant"})
	require.ErrorContains(t, c.Execute(), "reread before retrying")
	snapshot, err := rt.GetTenantConfiguration(celltest.Context(context.Background()), "tenant")
	require.NoError(t, err)
	require.NotContains(t, snapshot.Values, hookpolicy.TenantKey)
	require.Contains(t, snapshot.Values, "concurrent_edit")
}

func TestHookPermissionCLITextOutput(t *testing.T) {
	t.Setenv(gitprofile.SocketEnv, "")
	rt := toy.New(toy.WithProjects(jobdbcelltest.UnrestrictedProjects{}))
	owner, createErr := rt.CreateCell(celltest.Context(context.Background()), jobdb.CreateCellRequest{TenantID: "tenant", Name: "service", Repo: "example.com/service"})
	require.NoError(t, createErr)
	server := hookAdminServer(rt)
	defer server.Close()
	run := func(args ...string) string {
		t.Helper()
		cmd := newRootCmd(buildinfo.Info{})
		var stdout, stderr bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs(append([]string{"hooks", "perms", "--jobdb", server.URL + "/tenant"}, args...))
		require.NoError(t, cmd.Execute(), stderr.String())
		require.Empty(t, stderr.String())
		require.False(t, json.Valid(stdout.Bytes()), "default output should be readable text")
		return stdout.String()
	}
	hook := ".c2/hooks/check.yaml"
	sha := strings.Repeat("a", 40)
	require.Contains(t, run("list", "--all-cells"), "No hook policies configured.")
	require.Contains(t, run("list", "--tenant-wide"), "No hook entries configured.")
	require.Contains(t, run("get", hook, "--tenant-wide"), "Source: none (no grants)")
	out := run("add", hook, "--tenant-wide", "--secret", "Z_TOKEN", "--secret", "A_TOKEN", "--submit-jobs", "--candidate-commit", sha)
	for _, want := range []string{"Updated hook permissions.", "Tenant: tenant", "Tenant defaults", "Revision:", "Hook: " + hook, "Source: tenant default", "A_TOKEN (trust: candidate commit " + sha + ")", "Submit jobs: allowed"} {
		require.Contains(t, out, want)
	}
	require.Less(t, strings.Index(out, "A_TOKEN"), strings.Index(out, "Z_TOKEN"))
	require.Contains(t, run("get", hook, "--cell", "service"), "Source: tenant default")
	out = run("clear", hook, "--cell", "service")
	require.Contains(t, out, "explicit deny")
	require.Contains(t, out, "Source: cell override")
	require.Contains(t, out, "Secret resolution: none")
	require.Contains(t, out, "Submit jobs: denied")
	out = run("inherit", hook, "--cell", "service")
	require.Contains(t, out, "inherits tenant defaults")
	out = run("get", hook, "--cell", "service")
	require.Contains(t, out, "Source: tenant default")
	require.Contains(t, out, "A_TOKEN")
	entry := `{"perms":{"jobdb":{"jobs":{"submit":true}},"limit":{"jobdb":{"jobs":{"submit":true}}}},"source_trust":{"jobdb.jobs.submit":{"mode":"candidate"}}}`
	out = run("set", hook, "--cell", "service", "--policy-json", entry)
	require.Contains(t, out, "Updated hook permissions.")
	require.Contains(t, out, "Submit jobs: allowed (trust: candidate code)")
	require.Contains(t, out, "Limits:\n    Secret resolution: none\n    Submit jobs: allowed")
	out = run("list", "--all-cells")
	require.Contains(t, out, "Tenant defaults")
	require.Contains(t, out, "Cell ID: "+owner.ID)
	require.Less(t, strings.Index(out, "Tenant defaults"), strings.Index(out, "Cell ID: "+owner.ID))
	require.Contains(t, out, "separate worker rollout")
}

func TestHookPermissionCLIEmbedded(t *testing.T) {
	t.Setenv(gitprofile.SocketEnv, "")
	t.Setenv("HOME", t.TempDir())
	run := func(args ...string) string {
		t.Helper()
		cmd := newRootCmd(buildinfo.Info{})
		var stdout, stderr bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute(), stderr.String())
		return stdout.String()
	}
	handle, err := swfruntime.Open(t.Context(), "embed:///")
	require.NoError(t, err)
	_, createErr := handle.Runtime.CreateCell(t.Context(), jobdb.CreateCellRequest{TenantID: "0", Name: "service", Repo: "example.test/service"})
	require.NoError(t, handle.Cleanup())
	require.NoError(t, createErr)
	const hook = "check.yaml"
	run("hooks", "perms", "clear", hook, "--cell", "service", "--embed")
	var cleared hookPolicyReadOutput
	require.NoError(t, json.Unmarshal([]byte(run("hooks", "perms", "get", hook, "--cell", "service", "--embed", "--json")), &cleared))
	require.NotEmpty(t, cleared.Cell.CellID)
	require.NotNil(t, cleared.Cell.Value)
	require.Nil(t, cleared.Tenant.Value)
	require.Equal(t, "cell", cleared.Hooks[hook].Source)
	run("hooks", "perms", "inherit", hook, "--cell", "service", "--embed", "--expected-revision", cleared.Cell.Revision)
	var inherited hookPolicyReadOutput
	require.NoError(t, json.Unmarshal([]byte(run("hooks", "perms", "get", hook, "--cell", "service", "--embed", "--json")), &inherited))
	require.Nil(t, inherited.Cell.Value)
	require.Equal(t, cleared.Tenant, inherited.Tenant)
	require.Equal(t, "none", inherited.Hooks[hook].Source)
}

func TestHookPermissionAdminTransport(t *testing.T) {
	for _, transport := range []string{"direct", "tenant-http", "project-http"} {
		t.Run(transport, func(t *testing.T) {
			const tenant, hook = "tenant", "check.yaml"
			ctx := hookAdminContext(celltest.Context(t.Context()))
			backend := toy.New(toy.WithProjects(jobdbcelltest.UnrestrictedProjects{}))
			owner, err := backend.CreateCell(ctx, jobdb.CreateCellRequest{TenantID: tenant, Name: "service", Repo: "example.test/service"})
			require.NoError(t, err)
			key := jobdb.CellKey{TenantID: tenant, CellID: owner.ID}
			_, err = backend.SetTenantConfigurationValue(ctx, jobdb.SetTenantConfigurationValueRequest{TenantID: tenant, Name: hookpolicy.CellLocalKey, Value: json.RawMessage(`null`)})
			require.NoError(t, err)
			cellConfig, err := backend.GetCellConfiguration(ctx, key)
			require.NoError(t, err)
			_, err = backend.SetCellConfigurationValue(ctx, jobdb.SetCellConfigurationValueRequest{CellKey: key, Name: hookpolicy.TenantKey, Value: json.RawMessage(`null`), ExpectedRevision: cellConfig.Revision})
			require.NoError(t, err)
			editor := hookpolicy.Editor{TenantAdmin: backend, CellAdmin: backend}
			if transport != "direct" {
				server := hookAdminServer(backend)
				defer server.Close()
				constructor := remote.New
				if transport == "project-http" {
					constructor = remote.NewProjectRuntime
				}
				client, err := constructor(server.URL, server.Client())
				require.NoError(t, err)
				editor = hookpolicy.Editor{TenantAdmin: client, CellAdmin: client}
			}
			first, err := editor.ReadCellView(ctx, key)
			require.NoError(t, err)
			require.Nil(t, first.Tenant.Value)
			require.Nil(t, first.Cell.Value)
			second, err := editor.ReadCellView(ctx, key)
			require.NoError(t, err)
			require.Equal(t, first, second)
			clear := hookpolicy.PolicyEdit{Hook: hook, Operation: "clear"}
			add := hookpolicy.PolicyEdit{Hook: hook, Operation: "add", SubmitJobs: true, Trust: hookpolicy.Trust{Mode: "candidate"}}
			newTenant, err := editor.Apply(ctx, first.Tenant, add)
			require.NoError(t, err)
			_, err = editor.Apply(ctx, second.Tenant, clear)
			require.ErrorIs(t, err, jobdb.ErrConfigurationRevisionMismatch)
			_, err = editor.Apply(ctx, *second.Cell, add)
			require.ErrorIs(t, err, hookpolicy.ErrLocalEntryRequired)
			local, err := editor.Apply(ctx, *first.Cell, clear)
			require.NoError(t, err, "tenant changes do not stale the cell snapshot")
			_, err = editor.Apply(ctx, *second.Cell, clear)
			require.ErrorIs(t, err, jobdb.ErrConfigurationRevisionMismatch)
			staleRemoval := local
			clear.Hook = "other.yaml"
			local, err = editor.Apply(ctx, local, clear)
			require.NoError(t, err)
			_, err = editor.Apply(ctx, staleRemoval, hookpolicy.PolicyEdit{Hook: hook, Operation: "inherit"})
			require.ErrorIs(t, err, jobdb.ErrConfigurationRevisionMismatch)
			view, err := editor.ReadCellView(ctx, key)
			require.NoError(t, err)
			require.Equal(t, newTenant, view.Tenant)
			require.Equal(t, local, *view.Cell)
			_, err = backend.SetCellConfigurationValue(ctx, jobdb.SetCellConfigurationValueRequest{CellKey: key, Name: hookpolicy.CellLocalKey, Value: json.RawMessage(`null`), ExpectedRevision: local.Revision})
			require.NoError(t, err)
			view, err = editor.ReadCellView(ctx, key)
			require.NoError(t, err)
			require.Equal(t, "null", string(view.Cell.Value))
			entries, err := view.Entries(hook)
			require.ErrorContains(t, err, "nulls")
			require.Nil(t, entries)
		})
	}
}

func TestHookPermissionAdminDenial(t *testing.T) {
	backend := toy.New(toy.WithProjects(jobdbcelltest.UnrestrictedProjects{}))
	ctx := hookAdminContext(celltest.Context(t.Context()))
	owner, err := backend.CreateCell(ctx, jobdb.CreateCellRequest{TenantID: "tenant", Name: "service", Repo: "example.test/service"})
	require.NoError(t, err)
	key := jobdb.CellKey{TenantID: "tenant", CellID: owner.ID}
	authorized := hookpolicy.Editor{TenantAdmin: backend, CellAdmin: backend}
	before, err := authorized.ReadCellView(ctx, key)
	require.NoError(t, err)
	edit := hookpolicy.PolicyEdit{Hook: "check.yaml", Operation: "clear"}
	_, err = authorized.Apply(t.Context(), *before.Cell, edit)
	require.ErrorIs(t, err, jobdb.ErrConfigurationForbidden)
	core := remote.NewConsumerServer(backend)
	server := httptest.NewServer(celltest.Handler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !strings.Contains(request.URL.Path, "/cells/") && strings.Contains(request.URL.Path, "/configuration") {
			jobconfiguration.WriteError(writer, jobdb.ErrConfigurationForbidden)
			return
		}
		readOnly := jobdb.WithTenantConfigurationPolicy(request.Context(), func(tenant string, action jobdb.TenantConfigurationAction) bool {
			return tenant == key.TenantID && action == jobdb.TenantConfigurationRead
		})
		core.ServeHTTP(writer, request.WithContext(readOnly))
	})))
	defer server.Close()
	client, err := remote.New(server.URL, server.Client())
	require.NoError(t, err)
	denied := hookpolicy.Editor{TenantAdmin: client, CellAdmin: client}
	_, err = denied.ReadCell(t.Context(), key)
	require.NoError(t, err, "only the cell read succeeds")
	read, err := denied.ReadCellView(t.Context(), key)
	require.ErrorIs(t, err, jobdb.ErrConfigurationForbidden)
	require.Empty(t, read, "a failed scope read yields no partial view")
	for _, snapshot := range []hookpolicy.PolicySnapshot{before.Tenant, *before.Cell} {
		_, err := denied.Apply(t.Context(), snapshot, edit)
		require.ErrorIs(t, err, jobdb.ErrConfigurationForbidden)
	}
	after, err := authorized.ReadCellView(ctx, key)
	require.NoError(t, err)
	require.Equal(t, before, after)
}
