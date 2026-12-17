package cmd

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colony-2/c2j/cmd/c2j/internal/swfruntime"
	"github.com/colony-2/c2j/internal/buildinfo"
	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/segmentio/ksuid"
	"github.com/stretchr/testify/require"
)

func TestWorkspaceScratchPacketTrace(t *testing.T) {
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	for _, steps := range []int{2, 10} {
		t.Run(fmt.Sprint(steps), func(t *testing.T) {
			root := t.TempDir()
			tmp, err := os.MkdirTemp("/tmp", "c2j-scratch-test-")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, os.RemoveAll(tmp)) })
			for _, dir := range []string{"bin", "home", "repo"} {
				require.NoError(t, os.Mkdir(filepath.Join(root, dir), 0700))
			}
			repo := filepath.Join(root, "repo")
			gitRun := func(arguments ...string) {
				t.Helper()
				command := exec.Command(git, arguments...)
				command.Dir = repo
				output, err := command.CombinedOutput()
				require.NoError(t, err, string(output))
			}
			gitRun("init", "-b", "main")
			gitRun("-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "--allow-empty", "-m", "first")
			require.NoError(t, os.WriteFile(filepath.Join(repo, "tracked"), []byte("origin\n"), 0600))
			gitRun("add", "tracked")
			gitRun("-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-m", "second")
			require.NoError(t, os.WriteFile(filepath.Join(root, "artifact.bin"), make([]byte, 8<<20), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(root, "bin", "git"), []byte(`#!/bin/sh
export GIT_TRACE_PACKET="$C2J_SCRATCH_TEST_ROOT/packets"
printf '%s\n' "$1" >> "$C2J_SCRATCH_TEST_ROOT/git-commands"
exec "$C2J_SCRATCH_TEST_GIT" "$@"
`), 0700))
			var recipe strings.Builder
			recipe.WriteString("id: scratch-probe\nversion: '1'\nsequence:\n")
			for step := 1; step <= steps; step++ {
				fmt.Fprintf(&recipe, `  - id: step%d
    const: true
    op: command_execution
    artifacts:
      artifact.bin: ${{ context.artifacts["artifact.bin"] }}
    inputs:
      working_directory: ${{ context.environment.op.worktree_path }}
      env:
        INBOX: ${{ context.environment.op.inbox }}
        OUTBOX: ${{ context.environment.op.outbox }}
      run: |
        set -eu
        test "$(git rev-list --count HEAD)" = 2
        test "$(cat tracked)" = origin
        test ! -e ignored
        test -z "$(git config --local --get test.local || true)"
        test -z "$(git branch --list private)"
        test ! -e .git/hooks/private
        printf 'changed\n' > tracked
        touch ignored
        printf 'ignored\n' >> .git/info/exclude
        git add tracked
        git branch private
        git config test.local yes
        mkdir -p .git/hooks && touch .git/hooks/private
        test "$(wc -c < "$INBOX/artifact.bin" | tr -d ' ')" = 8388608
        head -c 64 "$INBOX/artifact.bin" > "$OUTBOX/result-%d.bin"
        attempt=$(dirname "$INBOX")
        registry=$(dirname "$attempt")
        test "$(find "$registry" -maxdepth 1 -type d -name 'attempt-*' | wc -l | tr -d ' ')" = 1
        test -z "$(find "$registry" -maxdepth 1 -type d -name 'spool-*' -print)"
        cache=$(find "$registry" -maxdepth 1 -type d -name 'base-*')
        printf 'step %d: attempt KiB=' >> "$C2J_SCRATCH_TEST_ROOT/samples"
        du -sk "$attempt" | cut -f1 | tr '\n' ' ' >> "$C2J_SCRATCH_TEST_ROOT/samples"
        printf 'base KiB=' >> "$C2J_SCRATCH_TEST_ROOT/samples"
        du -sk "$cache" | cut -f1 | tr '\n' ' ' >> "$C2J_SCRATCH_TEST_ROOT/samples"
        printf 'home/JobDB KiB=' >> "$C2J_SCRATCH_TEST_ROOT/samples"
        du -sk "$HOME" | cut -f1 >> "$C2J_SCRATCH_TEST_ROOT/samples"
`, step, step, step)
			}
			require.NoError(t, os.WriteFile(filepath.Join(root, "recipe.yaml"), []byte(recipe.String()), 0600))
			command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWorkspaceScratchCLIHelper$", "-test.v")
			command.Dir = repo
			command.Env = []string{
				"C2J_SCRATCH_TEST_ROOT=" + root, "C2J_SCRATCH_TEST_GIT=" + git,
				"TMPDIR=" + tmp, "HOME=" + filepath.Join(root, "home"),
				"PATH=" + filepath.Join(root, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
			}
			output, err := command.CombinedOutput()
			require.NoError(t, err, string(output))
			commands, err := os.ReadFile(filepath.Join(root, "git-commands"))
			require.NoError(t, err)
			require.Zero(t, strings.Count("\n"+string(commands), "\nclone\n"), string(commands))
			packets, err := os.ReadFile(filepath.Join(root, "packets"))
			require.NoError(t, err)
			require.Equal(t, 1, strings.Count(string(packets), "sideband< PACK"), string(packets))
			for line := range strings.SplitSeq(string(packets), "\n") {
				if strings.Contains(line, "fetch> want ") || strings.Contains(line, "sideband< PACK") {
					t.Log(line)
				}
			}
			samples, err := os.ReadFile(filepath.Join(root, "samples"))
			require.NoError(t, err)
			require.Equal(t, steps, strings.Count(string(samples), "step "))
			remaining, err := filepath.Glob(filepath.Join(tmp, "c2j-worker-*", "*-*"))
			require.NoError(t, err)
			require.Empty(t, remaining)
			t.Logf("clones=0 history_transfers=1 remaining_roots=%d durable_outputs=%d\n%s", len(remaining), steps, samples)
		})
	}
}

func TestWorkspaceScratchCLIHelper(t *testing.T) {
	root := os.Getenv("C2J_SCRATCH_TEST_ROOT")
	if root == "" {
		t.Skip("fixture subprocess only")
	}
	repo := filepath.Join(root, "repo")
	locator := celltest.Repo(repo)
	ctx := celltest.Context(t.Context())
	handle, err := swfruntime.Open(ctx, "embed:///")
	require.NoError(t, err)
	celltest.Create(t, handle.Runtime, "0", "fixture", locator)
	require.NoError(t, handle.Cleanup())
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".c2"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".c2", "config.yaml"), []byte("self:\n  cell: fixture\n  repo: "+locator+"\n  ref: main\n"), 0600))
	command := newRootCmd(buildinfo.Info{})
	key := jobdb.JobKey{TenantId: "0", JobId: ksuid.New().String()}
	command.SetArgs([]string{"submit", "--self", "--embed", "--run", "--job-id", key.JobId, "--advanced-recipe-file", filepath.Join(root, "recipe.yaml"), "--artifact", filepath.Join(root, "artifact.bin"), "scratch probe"})
	require.NoError(t, command.ExecuteContext(ctx))
	handle, err = swfruntime.Open(ctx, "embed:///")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, handle.Cleanup()) })
	chapters, err := handle.Runtime.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: key})
	require.NoError(t, err)
	seen := make(map[string]bool)
	for _, chapter := range chapters {
		for _, artifact := range chapter.Artifacts {
			if !strings.HasPrefix(artifact.Name, "result-") || seen[artifact.Name] {
				continue
			}
			stored, err := handle.Runtime.OpenArtifact(ctx, jobdb.ArtifactRef{JobKey: key, Ordinal: chapter.Ordinal, Name: artifact.Name})
			require.NoError(t, err)
			reader, err := stored.Open()
			require.NoError(t, err)
			data, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.NoError(t, reader.Close())
			require.Equal(t, make([]byte, 64), data)
			seen[artifact.Name] = true
		}
	}
	samples, err := os.ReadFile(filepath.Join(root, "samples"))
	require.NoError(t, err)
	require.Len(t, seen, strings.Count(string(samples), "step "))
}
