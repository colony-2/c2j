package cmd

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/colony-2/c2j/cmd/c2j/internal/defaults"
	"github.com/colony-2/c2j/internal/cellsecrettest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/stretchr/testify/require"
)

func TestTenantSecretCLICRUDAndIsolation(t *testing.T) {
	fixture := cellsecrettest.New(t)
	handler := remote.NewDevelopmentServer(fixture.DB)
	var requests, otherRoutes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if !strings.HasPrefix(request.URL.Path, "/dev/v1/tenants/") {
			otherRoutes.Add(1)
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		if request.Header.Get("Authorization") != "Bearer fixture-admin" {
			writer.WriteHeader(http.StatusForbidden)
			return
		}
		handler.ServeHTTP(writer, request)
	}))
	t.Cleanup(server.Close)
	projectURL := server.URL + "/" + cellsecrettest.Project
	otherURL := server.URL + "/" + cellsecrettest.OtherProject
	t.Setenv(defaults.JobDBEnv, projectURL)
	t.Setenv("JOBDB_BEARER_TOKEN", "fixture-admin")
	name := cellsecrettest.Name
	out, err := runCellSecretCLI(t, nil, "list")
	require.NoError(t, err)
	require.JSONEq(t, `["`+name+`"]`, out)

	fromFile := "  " + cellsecrettest.Canary + " ☃\n"
	path := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(path, []byte(fromFile), 0600))
	out, err = runCellSecretCLI(t, nil, "set", name, "-f", path)
	require.NoError(t, err)
	require.Equal(t, "Set tenant secret.\n", out)
	fixture.AssertValue(t, cellsecrettest.Project, fixture.Target, fromFile)

	fromStdin := "\t" + cellsecrettest.Canary + " ♪\n"
	_, err = runCellSecretCLI(t, strings.NewReader(fromStdin), "set", name, "-f", "-")
	require.NoError(t, err)
	fixture.AssertValue(t, cellsecrettest.Project, fixture.Target, fromStdin)
	out, err = runCellSecretCLI(t, nil, "remove", name)
	require.NoError(t, err)
	require.Equal(t, "Removed tenant secret.\n", out)
	out, err = runCellSecretCLI(t, nil, "list")
	require.NoError(t, err)
	require.Equal(t, "[]\n", out)
	out, err = runCellSecretCLI(t, nil, "list", "--jobdb", otherURL)
	require.NoError(t, err)
	require.JSONEq(t, `["`+name+`"]`, out)
	fixture.AssertIsolated(t)
	require.EqualValues(t, 6, requests.Load())
	require.Zero(t, otherRoutes.Load())
}

func TestTenantSecretCLIRejectsCellConditions(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		writer.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	t.Setenv(defaults.JobDBEnv, server.URL+"/"+cellsecrettest.Project)
	for _, args := range [][]string{
		{"set", cellsecrettest.Name, "-f", "-", "--if-match=rev"},
		{"set", cellsecrettest.Name, "-f", "-", "--if-absent=false"},
		{"set", cellsecrettest.Name, "-f", "-", "--if-absent"},
		{"remove", cellsecrettest.Name, "--if-match="},
	} {
		out, err := runCellSecretCLI(t, strings.NewReader(cellsecrettest.Canary), args...)
		require.ErrorContains(t, err, "require --cell")
		require.Empty(t, out)
	}
	require.Zero(t, requests.Load())
}

func TestTenantSecretCLIFailsClosed(t *testing.T) {
	fixture := cellsecrettest.New(t)
	for _, status := range []int{http.StatusForbidden, http.StatusServiceUnavailable, http.StatusNotFound, http.StatusTemporaryRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var requests, otherRoutes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				if !strings.HasPrefix(request.URL.Path, "/dev/v1/tenants/"+cellsecrettest.Project+"/secrets/") {
					otherRoutes.Add(1)
				}
				writer.Header().Set("Location", "/unintended")
				http.Error(writer, cellsecrettest.Canary, status)
			}))
			t.Cleanup(server.Close)
			t.Setenv(defaults.JobDBEnv, server.URL+"/"+cellsecrettest.Project)
			for _, args := range [][]string{{"list"}, {"set", cellsecrettest.Name, "-f", "-"}, {"remove", cellsecrettest.Name}} {
				out, err := runCellSecretCLI(t, strings.NewReader(cellsecrettest.Canary), args...)
				require.ErrorContains(t, err, fmt.Sprintf("HTTP %d", status))
				require.Empty(t, out)
			}
			require.EqualValues(t, 3, requests.Load())
			require.Zero(t, otherRoutes.Load())
		})
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, `[{"name":"signing/key","value":"`+cellsecrettest.Canary+`"}]`)
	}))
	t.Cleanup(server.Close)
	t.Setenv(defaults.JobDBEnv, server.URL+"/"+cellsecrettest.Project)
	out, err := runCellSecretCLI(t, nil, "list")
	require.Error(t, err)
	require.Empty(t, out)
	fixture.AssertValue(t, cellsecrettest.Project, fixture.Target, cellsecrettest.ProjectValue)
	fixture.AssertIsolated(t)
}
