//go:build linux || darwin

package workerscratch

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type orphanPaths struct {
	Attempt string
	Spool   string
	Group   int
}

func TestScratchWorkerDeath(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	reapChild := adoptTestOrphans(t)
	live, err := New("attempt")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, live.Close()) })
	independent := filepath.Join(temp, "spool-not-registered")
	require.NoError(t, os.Mkdir(independent, 0700))
	fixture := filepath.Join(temp, "fixture.json")
	worker := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestScratchOrphanHelper$")
	worker.Env = append(os.Environ(), "C2J_SCRATCH_ORPHAN_FIXTURE="+fixture)
	worker.Stdout, worker.Stderr = os.Stdout, os.Stderr
	require.NoError(t, worker.Start())
	t.Cleanup(func() { _ = worker.Process.Kill(); _, _ = worker.Process.Wait() })
	var paths orphanPaths
	require.Eventually(t, func() bool {
		raw, err := os.ReadFile(fixture)
		return err == nil && json.Unmarshal(raw, &paths) == nil
	}, 10*time.Second, 20*time.Millisecond)
	t.Cleanup(func() { _ = syscall.Kill(-paths.Group, syscall.SIGKILL) })
	require.DirExists(t, paths.Attempt)
	require.DirExists(t, paths.Spool)
	require.NoError(t, worker.Process.Kill())
	require.Error(t, worker.Wait())
	second, err := New("attempt")
	require.NoError(t, err)
	defer second.Close()
	require.NoDirExists(t, paths.Spool, "abandoned spool should be removed")
	require.DirExists(t, paths.Attempt, "orphan command is still using its checkout")
	require.DirExists(t, live.Path, "neighboring live worker scratch must be kept")
	require.DirExists(t, independent, "reaping must not escape the registry")
	require.NoError(t, os.WriteFile(filepath.Join(paths.Attempt, "release"), nil, 0600))
	reapChild(paths.Group)
	require.Eventually(t, func() bool { return groupGone(paths.Group) }, 10*time.Second, 20*time.Millisecond)
	third, err := New("attempt")
	require.NoError(t, err)
	defer third.Close()
	require.NoDirExists(t, paths.Attempt)
	require.DirExists(t, live.Path)
	require.DirExists(t, independent)
}

func TestScratchOrphanHelper(t *testing.T) {
	fixture := os.Getenv("C2J_SCRATCH_ORPHAN_FIXTURE")
	if fixture == "" {
		t.Skip("fixture subprocess only")
	}
	attempt, err := New("attempt")
	require.NoError(t, err)
	spool, err := New("spool")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(spool.Path, "staged"), []byte("pending handoff"), 0600))
	command := exec.Command("sh", "-c", `while [ ! -e release ]; do sleep 0.05; done`)
	command.Dir = attempt.Path
	finish, err := Start(attempt.Context(context.Background()), command, command.Start)
	require.NoError(t, err)
	defer finish()
	data, err := json.Marshal(orphanPaths{Attempt: attempt.Path, Spool: spool.Path, Group: command.Process.Pid})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(fixture, data, 0600))
	require.NoError(t, command.Wait())
	t.Fatal("fixture worker should have been killed")
}
