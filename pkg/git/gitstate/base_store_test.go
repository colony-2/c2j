package gitstate

import (
	"context"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/workerscratch"
	"github.com/colony-2/c2j/pkg/gitprofile"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

func testBaseGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	out, err := baseGit(t.Context(), repo, args...)
	require.NoError(t, err)
	return strings.TrimSpace(string(out))
}

func testBaseTask(t *testing.T, ctx context.Context, controller *Controller, global GlobalGitTaskContext, pack jobdb.Artifact) (*GitTaskContext, func()) {
	t.Helper()
	root, err := workerscratch.New("attempt")
	require.NoError(t, err)
	task := &GitTaskContext{GlobalGitTaskContext: &global, WorktreePath: filepath.Join(root.Path, "repo")}
	closeTask := func() {
		closeErr := root.Close()
		task.ReleaseBase(ctx, closeErr == nil)
		require.NoError(t, closeErr)
	}
	t.Cleanup(closeTask)
	require.NoError(t, controller.Restore(root.Context(ctx), task, pack))
	return task, closeTask
}

func testBaseCommit(t *testing.T, repo, path, text string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(repo, path), []byte(text), 0600))
	testBaseGit(t, repo, "add", "--", path)
	testBaseGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-m", path)
	return testBaseGit(t, repo, "rev-parse", "HEAD")
}

func testBaseObjectBytes(t *testing.T, store *baseStore) int64 {
	t.Helper()
	var bytes int64
	require.NoError(t, filepath.WalkDir(filepath.Join(store.repo, "objects"), func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			bytes += info.Size()
		}
		return err
	}))
	return bytes
}

func TestManagedBaseMatchesLegacyRefSelection(t *testing.T) {
	repo := t.TempDir()
	testBaseGit(t, repo, "init", "-b", "main")
	older := testBaseCommit(t, repo, "older", "tagged content")
	testBaseGit(t, repo, "tag", "main")
	testBaseGit(t, repo, "tag", "release")
	tip := testBaseCommit(t, repo, "tip", "branch content")
	testBaseGit(t, repo, "branch", "release", "refs/heads/main")
	testBaseGit(t, repo, "branch", "feature", "refs/heads/main")
	ctx := WithBaseScope(t.Context(), jobdb.JobKey{TenantId: "tenant", JobId: "ref-collision"})
	legacy := NewController(nil)
	managed := NewManagedController()
	t.Cleanup(managed.Close)
	for _, fixture := range []struct {
		selector string
		commit   string
		branch   string
	}{
		{"main", tip, "main"},
		{"HEAD", tip, "main"},
		{"refs/tags/main", older, ""},
		{"refs/heads/main", tip, ""},
		{"release", older, ""},
		{"feature", tip, "feature"},
		{older, older, ""},
	} {
		t.Run(fixture.selector, func(t *testing.T) {
			global := GlobalGitTaskContext{BaseRepo: repo, BaseRef: fixture.selector}
			private, _ := testBaseTask(t, ctx, legacy, global, nil)
			reused, _ := testBaseTask(t, ctx, managed, global, nil)
			require.Nil(t, private.base)
			require.NotNil(t, reused.base)
			require.Equal(t, fixture.commit, private.ResolvedBaseHash)
			require.Equal(t, private.ResolvedBaseHash, reused.ResolvedBaseHash)
			require.Equal(t, fixture.commit, testBaseGit(t, reused.WorktreePath, "rev-parse", "HEAD"))
			for _, task := range []*GitTaskContext{private, reused} {
				require.Equal(t, tip, testBaseGit(t, task.WorktreePath, "rev-parse", "--verify", "refs/heads/main"))
				require.Equal(t, fixture.branch, testBaseGit(t, task.WorktreePath, "branch", "--show-current"))
				if fixture.branch != "" {
					require.Equal(t, "refs/heads/"+fixture.branch, testBaseGit(t, task.WorktreePath, "config", "--get", "branch."+fixture.branch+".merge"))
				}
			}
		})
	}
}

func TestManagedBasePreservesAdvertisedRefsAfterPrune(t *testing.T) {
	repo := t.TempDir()
	testBaseGit(t, repo, "init", "-b", "main")
	main := testBaseCommit(t, repo, "main", "selected content")
	testBaseGit(t, repo, "checkout", "--orphan", "topic")
	testBaseGit(t, repo, "rm", "-rf", ".")
	topicRoot := testBaseCommit(t, repo, "topic-root", "independent topic history")
	blob := make([]byte, 1<<20)
	_, _ = rand.New(rand.NewSource(2)).Read(blob)
	topic := testBaseCommit(t, repo, "topic.bin", string(blob))
	topicBlob := testBaseGit(t, repo, "rev-parse", "HEAD:topic.bin")
	testBaseGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "tag", "-a", "topic-release", "-m", "topic release")
	tag := testBaseGit(t, repo, "rev-parse", "refs/tags/topic-release")
	testBaseGit(t, repo, "checkout", "main")

	ctx := WithBaseScope(t.Context(), jobdb.JobKey{TenantId: "tenant", JobId: "advertised-refs"})
	managed := NewManagedController()
	t.Cleanup(managed.Close)
	global := GlobalGitTaskContext{BaseRepo: repo, BaseRef: "main"}
	legacy, _ := testBaseTask(t, ctx, NewController(nil), global, nil)
	assertRefs := func(task *GitTaskContext) {
		t.Helper()
		require.Equal(t, main, testBaseGit(t, task.WorktreePath, "rev-parse", "HEAD"))
		for ref, want := range map[string]string{
			"origin/topic": topic, "topic-release": tag, "topic-release^{commit}": topic,
			"origin/topic^": topicRoot, "topic-release:topic.bin": topicBlob,
		} {
			require.Equal(t, want, testBaseGit(t, task.WorktreePath, "rev-parse", "--verify", ref), ref)
		}
	}
	assertRefs(legacy)
	cold, releaseCold := testBaseTask(t, ctx, managed, global, nil)
	require.NotNil(t, cold.base)
	assertRefs(cold)
	store := cold.base.store
	coldBytes := testBaseObjectBytes(t, store)
	releaseCold()
	prunedBytes := testBaseObjectBytes(t, store)
	require.Less(t, prunedBytes, coldBytes)
	require.False(t, store.has(ctx, topic))
	require.False(t, store.has(ctx, topicBlob))
	require.False(t, store.has(ctx, tag))

	trace := filepath.Join(t.TempDir(), "warm.packets")
	t.Setenv("GIT_TRACE_PACKET", trace)
	warm, releaseWarm := testBaseTask(t, ctx, managed, global, nil)
	require.NotNil(t, warm.base)
	require.Same(t, store, warm.base.store)
	assertRefs(warm)
	require.False(t, store.has(ctx, topic))
	require.False(t, store.has(ctx, tag))
	privateBytes := testBaseObjectBytes(t, &baseStore{repo: filepath.Join(warm.WorktreePath, ".git")})
	packets, err := os.ReadFile(trace)
	require.NoError(t, err)
	transfers := strings.Count(string(packets), "sideband< PACK")
	require.Equal(t, 1, transfers, string(packets))
	require.NotContains(t, string(packets), "want "+main)
	require.Contains(t, string(packets), "want "+topic)
	releaseWarm()
	require.NoDirExists(t, warm.WorktreePath)
	require.Equal(t, prunedBytes, testBaseObjectBytes(t, store))
	t.Logf("retained objects: %d -> %d logical bytes after idle prune; warm private objects: %d logical bytes, %d transfer (no main want), removed on release", coldBytes, prunedBytes, privateBytes, transfers)
}

func TestManagedBaseShallowOriginUsesPrivateClone(t *testing.T) {
	upstream := t.TempDir()
	testBaseGit(t, upstream, "init", "-b", "main")
	initial := testBaseCommit(t, upstream, "initial", "initial content")
	shallowOrigin := filepath.Join(t.TempDir(), "origin")
	testBaseGit(t, upstream, "clone", "--no-local", upstream, shallowOrigin)
	ctx := WithBaseScope(t.Context(), jobdb.JobKey{TenantId: "tenant", JobId: "shallow-origin"})
	owner := NewManagedController()
	t.Cleanup(owner.Close)
	global := GlobalGitTaskContext{BaseRepo: shallowOrigin, BaseRef: "main"}
	first, _ := testBaseTask(t, ctx, owner, global, nil)
	require.NotNil(t, first.base)
	store := first.base.store

	intermediate := testBaseCommit(t, upstream, "intermediate", "history omitted by shallow fetch")
	tip := testBaseCommit(t, upstream, "tip", "new origin tip")
	testBaseGit(t, shallowOrigin, "fetch", "--depth=1", "origin", "main")
	require.Equal(t, "true", testBaseGit(t, shallowOrigin, "rev-parse", "--is-shallow-repository"))
	testBaseGit(t, shallowOrigin, "branch", "topic", tip)
	private, releasePrivate := testBaseTask(t, ctx, owner, global, nil)
	require.Nil(t, private.base, "shallow history for an advertised ref must fall back to a private clone")
	require.Equal(t, initial, testBaseGit(t, private.WorktreePath, "rev-parse", "HEAD"))
	require.Equal(t, tip, testBaseGit(t, private.WorktreePath, "rev-parse", "origin/topic"))
	require.Equal(t, "true", testBaseGit(t, private.WorktreePath, "rev-parse", "--is-shallow-repository"))
	require.False(t, store.has(ctx, tip))
	require.Equal(t, 1, store.users, "the fallback must release its managed checkout lease")
	releasePrivate()
	require.NoDirExists(t, private.WorktreePath)

	testBaseGit(t, shallowOrigin, "reset", "--hard", tip)
	for range 2 {
		private, _ := testBaseTask(t, ctx, owner, global, nil)
		require.Nil(t, private.base)
		require.Equal(t, tip, testBaseGit(t, private.WorktreePath, "rev-parse", "HEAD"))
		require.Equal(t, "true", testBaseGit(t, private.WorktreePath, "rev-parse", "--is-shallow-repository"))
		require.Equal(t, "1", testBaseGit(t, private.WorktreePath, "rev-list", "--count", "HEAD"))
		require.False(t, store.has(ctx, tip), "the live base must not expose an incomplete object graph")
	}
	require.Equal(t, initial, testBaseGit(t, first.WorktreePath, "rev-parse", "HEAD"))
	require.Equal(t, "false", testBaseGit(t, first.WorktreePath, "rev-parse", "--is-shallow-repository"))

	testBaseGit(t, shallowOrigin, "fetch", "--unshallow", "origin", "main")
	deepened, _ := testBaseTask(t, ctx, owner, global, nil)
	require.NotNil(t, deepened.base)
	require.Same(t, store, deepened.base.store)
	require.Equal(t, tip, testBaseGit(t, deepened.WorktreePath, "rev-parse", "HEAD"))
	require.Equal(t, intermediate, testBaseGit(t, deepened.WorktreePath, "rev-parse", "HEAD^"))
	require.Equal(t, "3", testBaseGit(t, deepened.WorktreePath, "rev-list", "--count", "HEAD"))
}

func TestManagedBasePinsPruneAndRestore(t *testing.T) {
	repo := t.TempDir()
	testBaseGit(t, repo, "init", "-b", "main")
	ancestor := testBaseCommit(t, repo, "ancestor", "persistent content")
	pinned := testBaseCommit(t, repo, "base", "pinned content")
	testBaseGit(t, repo, "checkout", "--orphan", "unused")
	testBaseGit(t, repo, "rm", "-rf", ".")
	unusedData := make([]byte, 1<<20)
	_, _ = rand.New(rand.NewSource(1)).Read(unusedData)
	unused := testBaseCommit(t, repo, "unused", string(unusedData))
	unusedBlob := testBaseGit(t, repo, "rev-parse", "HEAD:unused")
	testBaseGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "tag", "-a", "unused-tag", "-m", "unused tag")
	unusedTag := testBaseGit(t, repo, "rev-parse", "refs/tags/unused-tag")
	testBaseGit(t, repo, "checkout", "main")
	ctx := WithBaseScope(t.Context(), jobdb.JobKey{TenantId: "tenant", JobId: "same-job"})
	owner := NewManagedController()
	t.Cleanup(owner.Close)
	global := GlobalGitTaskContext{BaseRepo: repo, BaseRef: "main"}
	first, releaseFirst := testBaseTask(t, ctx, owner, global, nil)
	store := first.base.store
	require.True(t, store.has(ctx, unused))
	baseBefore := testBaseGit(t, first.WorktreePath, "rev-parse", "HEAD")
	require.Equal(t, pinned, baseBefore)
	require.Equal(t, repo, testBaseGit(t, first.WorktreePath, "config", "--get", "remote.origin.url"))
	require.Equal(t, unused, testBaseGit(t, first.WorktreePath, "rev-parse", "origin/unused"))
	localCommit := testBaseCommit(t, first.WorktreePath, "candidate", "durable patch")
	testBaseGit(t, first.WorktreePath, "config", "fixture.private", "true")
	testBaseGit(t, first.WorktreePath, "branch", "private")
	require.NoError(t, os.WriteFile(filepath.Join(first.WorktreePath, ".git", "hooks", "private"), nil, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(first.WorktreePath, "ignored"), nil, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(first.WorktreePath, ".git", "info", "exclude"), []byte("ignored\n"), 0600))
	second, releaseSecond := testBaseTask(t, ctx, owner, global, nil)
	require.Same(t, store, second.base.store)
	require.False(t, store.has(ctx, localCommit))
	require.Equal(t, pinned, testBaseGit(t, second.WorktreePath, "rev-parse", "HEAD"))
	require.Equal(t, "", testBaseGit(t, second.WorktreePath, "branch", "--list", "private"))
	require.NotContains(t, testBaseGit(t, second.WorktreePath, "config", "--local", "--list"), "fixture.private")
	for _, path := range []string{"candidate", "ignored", ".git/hooks/private"} {
		_, err := os.Stat(filepath.Join(second.WorktreePath, path))
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	_, artifacts, err := owner.PersistWithDiffs(ctx, first)
	require.NoError(t, err)
	var saved jobdb.Artifact
	for _, artifact := range artifacts {
		if artifact.Name() == ThinPackArtifactName {
			data, err := artifact.Bytes(ctx)
			require.NoError(t, err)
			saved = jobdb.NewArtifactFromBytes(ThinPackArtifactName, data)
		}
		t.Cleanup(func() { require.NoError(t, artifact.Cleanup()) })
	}
	require.NotNil(t, saved)
	checkpoint := *first.GlobalGitTaskContext
	require.NoError(t, first.PinBase(ctx, checkpoint.ParentHash))
	other := NewManagedController()
	t.Cleanup(other.Close)
	cold, closeCold := testBaseTask(t, ctx, other, checkpoint, saved)
	require.NotSame(t, store, cold.base.store)
	require.Equal(t, checkpoint.PersistHash, testBaseGit(t, cold.WorktreePath, "rev-parse", "HEAD"))
	closeCold()

	testBaseGit(t, repo, "checkout", "--orphan", "next")
	testBaseGit(t, repo, "rm", "-rf", ".")
	newTip := testBaseCommit(t, repo, "latest", "force moved")
	testBaseGit(t, repo, "branch", "-f", "main", newTip)
	testBaseGit(t, repo, "reflog", "expire", "--expire=now", "--all")
	testBaseGit(t, repo, "gc", "--prune=now")
	require.False(t, (&baseStore{repo: repo}).has(ctx, pinned))
	third, releaseThird := testBaseTask(t, ctx, owner, global, nil)
	require.Equal(t, newTip, testBaseGit(t, third.WorktreePath, "rev-parse", "HEAD"))
	store.maintain(ctx, true)
	require.True(t, store.has(ctx, unused), "maintenance must wait for borrowers")
	beforeBytes := testBaseObjectBytes(t, store)
	started := time.Now()
	releaseFirst()
	releaseSecond()
	releaseThird()
	afterBytes := testBaseObjectBytes(t, store)
	t.Logf("idle prune: Git object storage %d -> %d logical bytes in %s", beforeBytes, afterBytes, time.Since(started))
	require.Less(t, afterBytes, beforeBytes)
	require.Equal(t, unused, testBaseGit(t, repo, "rev-parse", "refs/heads/unused"))
	require.Equal(t, unusedTag, testBaseGit(t, repo, "rev-parse", "refs/tags/unused-tag"))
	require.False(t, store.has(ctx, unused))
	require.False(t, store.has(ctx, unusedBlob))
	require.False(t, store.has(ctx, unusedTag))
	require.True(t, store.has(ctx, ancestor))
	require.True(t, store.has(ctx, pinned))
	warm, _ := testBaseTask(t, ctx, owner, checkpoint, saved)
	require.Equal(t, checkpoint.PersistHash, testBaseGit(t, warm.WorktreePath, "rev-parse", "HEAD"))
	require.Equal(t, "persistent content", testBaseGit(t, warm.WorktreePath, "show", ancestor+":ancestor"))
	main, _ := testBaseTask(t, ctx, owner, global, nil)
	require.Equal(t, newTip, main.ResolvedBaseHash)
	require.False(t, store.has(ctx, unused), "a warm restore or main checkout must not fetch an unused branch again")
	require.False(t, store.has(ctx, unusedTag), "a warm checkout must not fetch an unused tag again")
	selected := GlobalGitTaskContext{BaseRepo: repo, BaseRef: "unused"}
	later, _ := testBaseTask(t, ctx, owner, selected, nil)
	require.Same(t, store, later.base.store)
	require.Equal(t, unused, later.ResolvedBaseHash)
	require.Equal(t, "refs/heads/unused", testBaseGit(t, later.WorktreePath, "config", "--get", "branch.unused.merge"))
	require.True(t, store.has(ctx, unusedBlob))
	require.False(t, store.has(ctx, unusedTag), "selecting the branch must not pull in the unrelated tag object")
	selected.BaseRef = "refs/tags/unused-tag"
	tag, _ := testBaseTask(t, ctx, owner, selected, nil)
	require.Equal(t, unused, tag.ResolvedBaseHash)
	require.Equal(t, "", testBaseGit(t, tag.WorktreePath, "branch", "--show-current"))
	isolated := NewManagedController()
	t.Cleanup(isolated.Close)
	missing := &GitTaskContext{GlobalGitTaskContext: &checkpoint, WorktreePath: filepath.Join(t.TempDir(), "missing")}
	require.ErrorContains(t, isolated.Restore(ctx, missing, saved), "from origin")
}

func TestManagedBaseDoesNotShareAcrossJobOrProfile(t *testing.T) {
	repo := t.TempDir()
	testBaseGit(t, repo, "init", "-b", "main")
	testBaseCommit(t, repo, "base", "content")
	owner := NewManagedController()
	t.Cleanup(owner.Close)
	job := jobdb.JobKey{TenantId: "tenant", JobId: "job"}
	ctx := WithBaseScope(t.Context(), job)
	global := GlobalGitTaskContext{BaseRepo: repo, BaseRef: "main"}
	first, _ := testBaseTask(t, ctx, owner, global, nil)
	second, _ := testBaseTask(t, WithBaseScope(ctx, jobdb.JobKey{TenantId: "other", JobId: job.JobId}), owner, global, nil)
	require.NotSame(t, first.base.store, second.base.store)
	profile, err := gitprofile.NewScope(ctx, gitprofile.Selection{}, jobdb.ConfigurationSnapshot{}, nil, "", "different routing namespace")
	require.NoError(t, err)
	t.Cleanup(profile.Close)
	third, _ := testBaseTask(t, profile.Context(), owner, global, nil)
	require.NotSame(t, first.base.store, third.base.store)
}
