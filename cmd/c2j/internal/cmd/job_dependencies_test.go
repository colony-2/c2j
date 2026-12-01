package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/colony-2/c2j/internal/buildinfo"
	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
	"github.com/stretchr/testify/require"
)

func TestExactJobCLIHasNoGoalCommandOrFlags(t *testing.T) {
	for _, arguments := range [][]string{{"goals", "list"}, {"submit", "--goal", "old"}, {"submit", "--wait-goal", "old"}, {"list", "--goal", "old"}, {"restart", "source", "--goal", "new"}} {
		command := newRootCmd(buildinfo.Info{})
		command.SetOut(new(bytes.Buffer))
		command.SetErr(new(bytes.Buffer))
		command.SetArgs(arguments)
		require.ErrorContains(t, command.Execute(), "unknown")
	}
}

func TestExactJobCLIDependencyReads(t *testing.T) {
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		if strings.HasPrefix(key, "C2J_CURRENT_") || strings.HasPrefix(key, "C2J_CHILD_JOB_") {
			t.Setenv(key, "")
		}
	}
	ctx := celltest.Context(context.Background())
	runtime, err := sqlite.NewFromConfig(ctx, sqlite.Config{DBPath: filepath.Join(t.TempDir(), "jobs.db"), Projects: jobdbcelltest.UnrestrictedProjects{}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, runtime.Close(ctx)) })
	celltest.Create(t, runtime, "tenant", "app", "example.test/app")
	for _, id := range []string{"producer", "consumer-a", "consumer-b"} {
		job := jobdb.SubmitJob{TenantId: "tenant", JobID: id, JobType: "work", Cell: "app", Data: jobdb.NewTaskDataOrPanic(nil)}
		if id != "producer" {
			job.Dependencies = []jobdb.Dependency{{Target: jobdb.DependencyTarget{JobID: "producer"}, Condition: jobdb.JobPrereqComplete}}
		}
		_, err := runtime.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: job})
		require.NoError(t, err)
	}
	var deny atomic.Bool
	var unexpected atomic.Int32
	var reads atomic.Int32
	handler := remote.NewConsumerServer(runtime)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		if !strings.Contains(r.URL.Path, "dependency-waits") {
			unexpected.Add(1)
			http.NotFound(w, r)
			return
		}
		if deny.Load() {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	run := func(args ...string) (string, error) {
		command := newRootCmd(buildinfo.Info{})
		var out bytes.Buffer
		command.SilenceErrors, command.SilenceUsage = true, true
		command.SetOut(&out)
		command.SetErr(&out)
		command.SetArgs(append(append([]string{"job", "dependencies"}, args...), "--jobdb", server.URL+"/tenant"))
		err := command.Execute()
		return out.String(), err
	}
	output, err := run("show", "consumer-a", "submission")
	require.NoError(t, err)
	var wait jobdb.DependencyWaitInfo
	require.NoError(t, json.Unmarshal([]byte(output), &wait))
	require.Equal(t, "consumer-a", wait.JobKey.JobId)
	require.Equal(t, "producer", wait.Dependencies[0].Target.JobID)
	output, err = run("history", "consumer-a", "--state", "pending")
	require.NoError(t, err)
	var history jobdb.ListDependencyWaitsResponse
	require.NoError(t, json.Unmarshal([]byte(output), &history))
	require.Equal(t, []jobdb.DependencyWaitInfo{wait}, history.Waits)
	output, err = run("pending", "producer", "--page-size", "1")
	require.NoError(t, err)
	var first, second jobdb.ListDependencyWaitsResponse
	require.NoError(t, json.Unmarshal([]byte(output), &first))
	require.Len(t, first.Waits, 1)
	require.NotEmpty(t, first.NextPageToken)
	output, err = run("pending", "producer", "--page-size", "1", "--page-token", first.NextPageToken)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(output), &second))
	require.Len(t, second.Waits, 1)
	require.NotEqual(t, first.Waits[0].JobKey, second.Waits[0].JobKey)
	require.Empty(t, second.NextPageToken)
	deny.Store(true)
	for _, args := range [][]string{{"show", "consumer-a", "submission"}, {"history", "consumer-a"}, {"pending", "producer", "--page-token", first.NextPageToken}} {
		output, err := run(args...)
		require.ErrorIs(t, err, jobdb.ErrLeasePermissionDenied)
		require.Empty(t, output)
	}
	for name, value := range jobcontext.EnvForCurrent(jobcontext.Current{TenantID: "tenant", JobID: "consumer-a"}) {
		t.Setenv(name, value)
	}
	before := reads.Load()
	output, err = run("history", "consumer-a")
	require.ErrorContains(t, err, "unavailable through the task broker")
	require.Empty(t, output)
	require.Equal(t, before, reads.Load())
	require.Zero(t, unexpected.Load())
}
