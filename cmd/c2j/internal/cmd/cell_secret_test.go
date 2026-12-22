package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colony-2/c2j/cmd/c2j/internal/defaults"
	"github.com/colony-2/c2j/internal/buildinfo"
	"github.com/colony-2/c2j/internal/cellsecrettest"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

func runCellSecretCLI(t *testing.T, input io.Reader, args ...string) (string, error) {
	t.Helper()
	command := newRootCmd(buildinfo.Info{})
	var stdout, stderr bytes.Buffer
	command.SetIn(input)
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs(append([]string{"secret"}, args...))
	err := command.ExecuteContext(t.Context())
	for _, canary := range []string{cellsecrettest.Canary, cellsecrettest.ProjectValue, cellsecrettest.SiblingValue, cellsecrettest.OtherValue, cellsecrettest.OtherDefault} {
		require.NotContains(t, stdout.String()+stderr.String()+fmt.Sprint(err), canary)
	}
	require.Empty(t, stderr.String())
	return stdout.String(), err
}

func cellSecretMetadata(t *testing.T, fields map[string]string, project, cell string) string {
	t.Helper()
	require.Len(t, fields, 4)
	require.Equal(t, project, fields["projectId"])
	require.Equal(t, cell, fields["cellId"])
	require.Equal(t, cellsecrettest.Name, fields["name"])
	require.NotEmpty(t, fields["revision"])
	return fields["revision"]
}

func TestCellSecretCLICRUDIsolationAndConditions(t *testing.T) {
	fixture := cellsecrettest.New(t)
	server, calls := fixture.Serve(t, 0)
	project, name := cellsecrettest.Project, cellsecrettest.Name
	t.Setenv("JOBDB_BEARER_TOKEN", "both")
	t.Setenv(defaults.JobDBEnv, server.URL+"/"+project)
	list := func() string {
		out, err := runCellSecretCLI(t, nil, "list", "--cell", "payments")
		require.NoError(t, err)
		return out
	}
	require.Equal(t, "[]\n", list())

	const fromFile = "  " + cellsecrettest.Canary + " ☃\n"
	valuePath := filepath.Join(t.TempDir(), "value.txt")
	require.NoError(t, os.WriteFile(valuePath, []byte(fromFile), 0600))
	out, err := runCellSecretCLI(t, nil, "set", name, "--cell", "payments", "-f", valuePath, "--if-absent")
	require.NoError(t, err)
	var firstFields map[string]string
	require.NoError(t, json.Unmarshal([]byte(out), &firstFields))
	first := cellSecretMetadata(t, firstFields, project, fixture.Target.ID)
	fixture.AssertValue(t, project, fixture.Target, fromFile)

	set := func(value string, condition ...string) (string, error) {
		return runCellSecretCLI(t, strings.NewReader(value), append([]string{"set", name, "--cell", "billing", "--value-file", "-"}, condition...)...)
	}
	remove := func(condition ...string) (string, error) {
		return runCellSecretCLI(t, nil, append([]string{"remove", name, "--cell", "billing"}, condition...)...)
	}
	_, err = set("duplicate "+cellsecrettest.Canary, "--if-absent")
	require.ErrorIs(t, err, jobdb.ErrCellSecretPreconditionFailed)
	fixture.AssertValue(t, project, fixture.Target, fromFile)

	const fromStdin = "\t" + cellsecrettest.Canary + " ♪ \n"
	stdinFile, err := os.CreateTemp(t.TempDir(), "redirected-stdin")
	require.NoError(t, err)
	t.Cleanup(func() { _ = stdinFile.Close() })
	_, err = stdinFile.WriteString(fromStdin)
	require.NoError(t, err)
	_, err = stdinFile.Seek(0, io.SeekStart)
	require.NoError(t, err)
	out, err = runCellSecretCLI(t, stdinFile, "set", name, "--cell", "payments", "--value-file", "-", "--if-match", first)
	require.NoError(t, err)
	var secondFields map[string]string
	require.NoError(t, json.Unmarshal([]byte(out), &secondFields))
	second := cellSecretMetadata(t, secondFields, project, fixture.Target.ID)
	require.NotEqual(t, first, second)
	_, err = set("stale "+cellsecrettest.Canary, "--if-match", first)
	require.ErrorIs(t, err, jobdb.ErrCellSecretPreconditionFailed)
	_, err = remove("--if-match", first)
	require.ErrorIs(t, err, jobdb.ErrCellSecretPreconditionFailed)
	var listed []map[string]string
	require.NoError(t, json.Unmarshal([]byte(list()), &listed))
	require.Equal(t, []map[string]string{secondFields}, listed)
	fixture.AssertValue(t, project, fixture.Target, fromStdin)
	out, err = remove("--if-match", second)
	require.NoError(t, err)
	require.Equal(t, "Removed explicit cell secret override.\n", out)
	require.Equal(t, "[]\n", list())
	fixture.AssertValue(t, project, fixture.Target, cellsecrettest.ProjectValue)

	_, err = set(cellsecrettest.Canary)
	require.NoError(t, err)
	_, err = set("")
	require.NoError(t, err)
	fixture.AssertValue(t, project, fixture.Target, "")
	_, err = remove()
	require.NoError(t, err)
	fixture.AssertValue(t, project, fixture.Target, cellsecrettest.ProjectValue)
	fixture.AssertIsolated(t)
	require.Zero(t, calls.LegacyWrites.Load())
}

func TestCellSecretCLIProjectSelectionAndInvalidTargets(t *testing.T) {
	fixture := cellsecrettest.New(t)
	server, calls := fixture.Serve(t, 0)
	directory := t.TempDir()
	t.Chdir(directory)
	require.NoError(t, os.Mkdir(".c2", 0700))
	projectURL, otherURL := server.URL+"/"+cellsecrettest.Project, server.URL+"/"+cellsecrettest.OtherProject
	require.NoError(t, os.WriteFile(".c2/config.yaml", []byte("jobdb: "+otherURL+"\n"), 0600))
	t.Setenv("JOBDB_BEARER_TOKEN", "other-project")
	t.Setenv(defaults.JobDBEnv, "")
	out, err := runCellSecretCLI(t, nil, "list", "--cell", "billing")
	require.NoError(t, err)
	var other []map[string]string
	require.NoError(t, json.Unmarshal([]byte(out), &other))
	require.Len(t, other, 1)
	require.Equal(t, fixture.OtherMetadata.Revision, cellSecretMetadata(t, other[0], cellsecrettest.OtherProject, fixture.Other.ID))

	t.Setenv("JOBDB_BEARER_TOKEN", "both")
	t.Setenv(defaults.JobDBEnv, projectURL)
	out, err = runCellSecretCLI(t, nil, "list", "--cell", "billing")
	require.NoError(t, err)
	require.Equal(t, "[]\n", out)
	t.Setenv(defaults.JobDBEnv, otherURL)
	out, err = runCellSecretCLI(t, nil, "list", "--cell", "payments", "--jobdb", projectURL)
	require.NoError(t, err)
	require.Equal(t, "[]\n", out)
	_, err = runCellSecretCLI(t, nil, "list", "--cell", "payments")
	require.ErrorIs(t, err, jobdb.ErrCellNotFound)
	t.Setenv(defaults.JobDBEnv, projectURL)
	before := calls.Protected.Load()
	for _, scenario := range []struct {
		name string
		args []string
	}{
		{"empty-list-cell", []string{"list", "--cell="}},
		{"empty-set-cell", []string{"set", cellsecrettest.Name, "-f", "-", "--cell="}},
		{"empty-remove-cell", []string{"remove", cellsecrettest.Name, "--cell="}},
		{"invalid-name", []string{"set", cellsecrettest.Name, "-f", "-", "--cell", "example.test/billing"}},
		{"unknown-name", []string{"set", cellsecrettest.Name, "-f", "-", "--cell", "missing"}},
		{"retired-name", []string{"set", cellsecrettest.Name, "-f", "-", "--cell", "retired"}},
		{"no-project-path", []string{"set", cellsecrettest.Name, "-f", "-", "--cell", "billing", "--jobdb", server.URL}},
		{"no-embedded-admin", []string{"set", cellsecrettest.Name, "-f", "-", "--cell", "billing", "--jobdb", "embed:///"}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			out, err := runCellSecretCLI(t, strings.NewReader(cellsecrettest.Canary), scenario.args...)
			require.Error(t, err)
			require.Empty(t, out)
		})
	}
	t.Setenv(defaults.JobDBEnv, "")
	t.Chdir(t.TempDir())
	_, err = runCellSecretCLI(t, strings.NewReader(cellsecrettest.Canary), "set", cellsecrettest.Name, "-f", "-", "--cell", "billing")
	require.ErrorContains(t, err, "requires a remote JobDB project")
	t.Setenv(defaults.JobDBEnv, projectURL)
	t.Setenv("JOBDB_BEARER_TOKEN", "registry-denied")
	_, err = runCellSecretCLI(t, strings.NewReader(cellsecrettest.Canary), "set", cellsecrettest.Name, "-f", "-", "--cell", "billing")
	require.Error(t, err)
	require.Equal(t, before, calls.Protected.Load())
	require.Zero(t, calls.TenantLists.Load())
	require.Zero(t, calls.LegacyWrites.Load())
	fixture.AssertValue(t, cellsecrettest.Project, fixture.Target, cellsecrettest.ProjectValue)
	fixture.AssertIsolated(t)
}

func TestCellSecretCLIAuthorizationAndFailure(t *testing.T) {
	fixture := cellsecrettest.New(t)
	project, name := cellsecrettest.Project, cellsecrettest.Name
	key := cellsecrettest.Key(project, fixture.Target)
	for _, scenario := range []struct {
		name, token string
		status      int
		list, edit  error
	}{
		{"inventory-only", "inventory", 0, nil, jobdb.ErrCellSecretAdminDenied},
		{"edit-only", "edit", 0, jobdb.ErrCellSecretAdminDenied, nil},
		{"unverified", "unknown", 0, jobdb.ErrCellSecretAdminDenied, jobdb.ErrCellSecretAdminDenied},
		{"wrong-project", "other-project", 0, jobdb.ErrCellSecretAdminDenied, jobdb.ErrCellSecretAdminDenied},
		{"unsupported", "both", http.StatusNotImplemented, jobdb.ErrCellSecretAdminUnsupported, jobdb.ErrCellSecretAdminUnsupported},
		{"missing-route", "both", http.StatusNotFound, jobdb.ErrCellNotFound, jobdb.ErrCellNotFound},
		{"unavailable", "both", http.StatusServiceUnavailable, jobdb.ErrSecretsUnavailable, jobdb.ErrSecretsUnavailable},
		{"no-redirect", "both", http.StatusTemporaryRedirect, jobdb.ErrSecretResolutionFailed, jobdb.ErrSecretResolutionFailed},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			server, calls := fixture.Serve(t, scenario.status)
			t.Setenv("JOBDB_BEARER_TOKEN", scenario.token)
			t.Setenv(defaults.JobDBEnv, server.URL+"/"+project)
			ctx := t.Context()
			edit := cellsecrettest.Grant(ctx, project, jobdb.CellSecretEdit)
			before, err := fixture.DB.SetCellSecretOverride(edit, jobdb.SetCellSecretOverrideRequest{CellKey: key, Name: name, Value: "original"})
			require.NoError(t, err)
			_, err = runCellSecretCLI(t, nil, "list", "--cell", "billing")
			require.ErrorIs(t, err, scenario.list)
			_, err = runCellSecretCLI(t, strings.NewReader(cellsecrettest.Canary), "set", name, "--cell", "billing", "-f", "-")
			require.ErrorIs(t, err, scenario.edit)
			if scenario.edit == nil {
				fixture.AssertValue(t, project, fixture.Target, cellsecrettest.Canary)
			}
			_, err = runCellSecretCLI(t, nil, "remove", name, "--cell", "billing")
			require.ErrorIs(t, err, scenario.edit)
			items, err := fixture.DB.ListCellSecretOverrides(cellsecrettest.Grant(ctx, project, jobdb.CellSecretInventory), key)
			require.NoError(t, err)
			if scenario.edit != nil {
				require.Equal(t, []jobdb.CellSecretOverride{before}, items)
				fixture.AssertValue(t, project, fixture.Target, "original")
				require.NoError(t, fixture.DB.RemoveCellSecretOverride(edit, jobdb.RemoveCellSecretOverrideRequest{CellKey: key, Name: name}))
			} else {
				require.Empty(t, items)
			}
			fixture.AssertValue(t, project, fixture.Target, cellsecrettest.ProjectValue)
			fixture.AssertIsolated(t)
			require.EqualValues(t, 3, calls.Protected.Load())
			require.Zero(t, calls.Redirected.Load())
			require.Zero(t, calls.TenantLists.Load())
			require.Zero(t, calls.LegacyWrites.Load())
		})
	}
}

func TestCellSecretCLIInvalidInput(t *testing.T) {
	fixture := cellsecrettest.New(t)
	server, calls := fixture.Serve(t, 0)
	t.Setenv("JOBDB_BEARER_TOKEN", "both")
	t.Setenv(defaults.JobDBEnv, server.URL+"/"+cellsecrettest.Project)
	limit := int(jobdb.SecretLimits{}.WithDefaults().MaxResponseBytes)
	for _, scenario := range []struct {
		name, value, diagnostic string
		args                    []string
	}{
		{"missing-file-flag", "", "value-file", nil},
		{"empty-file-flag", "", "file path", []string{"-f", ""}},
		{"unreadable-file", "", "could not open", []string{"-f", filepath.Join(t.TempDir(), cellsecrettest.Canary)}},
		{"too-large", strings.Repeat("x", limit+1), jobdb.ErrSecretRequestTooLarge.Error(), []string{"-f", "-"}},
		{"invalid-utf8", cellsecrettest.Canary + "\xff", "UTF-8", []string{"-f", "-"}},
		{"empty-if-match", "", "nonempty revision", []string{"-f", "-", "--if-match="}},
		{"conflicting-conditions", "", "cannot be combined", []string{"-f", "-", "--if-match=revision", "--if-absent"}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			out, err := runCellSecretCLI(t, strings.NewReader(scenario.value), append([]string{"set", cellsecrettest.Name, "--cell", "billing"}, scenario.args...)...)
			require.ErrorContains(t, err, scenario.diagnostic)
			require.Empty(t, out)
		})
	}
	_, err := runCellSecretCLI(t, nil, "remove", cellsecrettest.Name, "--cell", "billing", "--if-match=")
	require.ErrorContains(t, err, "nonempty revision")
	require.Zero(t, calls.Protected.Load())
	require.Zero(t, calls.LegacyWrites.Load())
}
