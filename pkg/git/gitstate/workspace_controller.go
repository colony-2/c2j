package gitstate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/colony-2/c2j/internal/workerscratch"
	"github.com/colony-2/c2j/pkg/git/common"
	"github.com/colony-2/c2j/pkg/git/gitcommit"
	"github.com/colony-2/c2j/pkg/git/internal/transportclone"
	"github.com/colony-2/jobdb/pkg/jobdb"
)

const ThinPackArtifactName = "__git_state_thin_pack__"

// Controller orchestrates cloning, restoring, and persisting git state per activity invocation.
type Controller struct {
	adapters map[string]StorageAdapter
	bases    *baseManager
}

// NewController constructs a Controller with the supplied adapters. If nil, a default file adapter is used.
func NewController(adapters map[string]StorageAdapter) *Controller {
	if adapters == nil {
		adapters = map[string]StorageAdapter{}
	}
	if _, ok := adapters["file"]; !ok {
		adapters["file"] = FileAdapter{}
	}
	return &Controller{
		adapters: adapters,
	}
}

// PrepareWorkspace ensures the worktree exists.
func (c *Controller) prepareWorkspace(ctx context.Context, task *GitTaskContext, thinPack ...bool) error {
	if task == nil || task.GlobalGitTaskContext == nil {
		return fmt.Errorf("git workspace requires task context")
	}
	if task.GetWorktreePath() == "" {
		return fmt.Errorf("git workspace requires worktree path")
	}
	if task.GetBaseRepo() == "" {
		return fmt.Errorf("git workspace requires base repository path")
	}
	if task.GetBaseRef() == "" {
		return fmt.Errorf("git workspace requires base ref")
	}

	if err := c.cloneIfNeeded(ctx, task, len(thinPack) != 0 && thinPack[0]); err != nil {
		return err
	}

	if task.ResolvedBaseHash == "" && !task.emptyBase() {
		if head, err := common.GetCommitHash(ctx, task.GetWorktreePath(), "HEAD"); err == nil {
			task.ResolvedBaseHash = head
		}
	}

	return common.EnsureGitIdentityWithFallback(task.BaseContext(ctx), task.GetWorktreePath(), task.GetGitAuthor())
}

// Restore prepares the workspace and ensures the recorded base is available for persistence.
// It replays thin packs when the target persist hash differs from the workspace state.
func (c *Controller) Restore(ctx context.Context, task *GitTaskContext, thinPack jobdb.Artifact) error {
	return c.restore(ctx, task, thinPack, "")
}

func (c *Controller) restore(attemptCtx context.Context, task *GitTaskContext, thinPack jobdb.Artifact, exactRoot string) error {
	err := c.prepareWorkspace(attemptCtx, task, thinPack != nil)
	if err != nil {
		return err
	}
	ctx := task.BaseContext(attemptCtx)

	if task.GetWorktreePath() == "" {
		return fmt.Errorf("git workspace requires worktree path")
	}

	if task.emptyBase() {
		if task.PersistHash == "" {
			// Restore the unborn branch while retaining local identity/config.
			ref := "refs/heads/" + strings.TrimPrefix(task.BaseRef, "refs/heads/")
			for _, args := range [][]string{{"symbolic-ref", "HEAD", ref}, {"update-ref", "-d", ref}, {"read-tree", "--empty"}, {"clean", "-fdx"}} {
				if _, err := common.ExecuteGitCommand(ctx, task.WorktreePath, args...); err != nil {
					return err
				}
			}
			return nil
		}
		if thinPack == nil {
			return fmt.Errorf("snapshot artifact required to restore empty-base workspace")
		}
		dir, err := os.MkdirTemp(workerscratch.TempDir(ctx), "empty-base-restore-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		pack := filepath.Join(dir, "snapshot-empty-empty.pack")
		if err := thinPack.SaveToFile(ctx, pack); err != nil {
			return err
		}
		_, err = gitcommit.RestoreCommit(ctx, gitcommit.RestoreCommitActivity{RepoPath: task.WorktreePath, TargetCommit: task.PersistHash, StorageLocation: dir, EmptyBase: true, Force: true})
		if err != nil {
			return err
		}
		return c.ensureCleanAfterRestore(ctx, task)
	}
	targetRef := strings.TrimSpace(task.GetBaseRef())
	if task.Workspace != nil && task.Workspace.InitialHash != "" {
		targetRef = strings.TrimSpace(task.ResolvedBaseHash)
		if targetRef == "" {
			targetRef = task.Workspace.InitialHash
		}
		if task.Workspace.FollowsRef() && task.PersistHash == "" {
			targetRef = task.BaseRef
			if targetRef == "" {
				return fmt.Errorf("floating workspace requires a durable operation base")
			}
		}
	}
	targetHash := strings.TrimSpace(task.GetPersistHash())

	if !dirExists(filepath.Join(task.GetWorktreePath(), ".git")) {
		return fmt.Errorf("git workspace missing .git directory: %s", task.GetWorktreePath())
	}

	if targetRef == "" && targetHash == "" {
		return nil
	}

	// Ref-first path: follow the ref tip and update resolved hash without thin packs.
	if targetHash == "" && targetRef != "" {
		if task.base == nil {
			hash, err := checkoutAndTrackRef(ctx, task.GetWorktreePath(), targetRef)
			if err != nil {
				return err
			}
			task.ResolvedBaseHash = hash
		}
		task.ParentHash = ""
		task.PersistHash = ""
		return c.ensureCleanAfterRestore(ctx, task)
	}

	// if hashes are populated, operate in hash mode

	// Matching HEAD avoids reading the artifact, but persistence still needs the base.
	current, err := common.GetCommitHash(ctx, task.GetWorktreePath(), "HEAD")
	if err != nil {
		return fmt.Errorf("determine current commit: %w", err)
	}
	rootHash := exactRoot
	if rootHash == "" {
		rootHash = restoreRootHash(task, targetHash)
	}
	if rootHash == "" {
		return fmt.Errorf("git workspace requires resolved base hash for restore")
	}
	atTarget := hashesEqual(current, targetHash)
	if !atTarget && thinPack == nil {
		return fmt.Errorf("thin pack artifact required for restore to commit %s but none provided", targetHash)
	}

	// A shallow checkout can contain the candidate without its recorded base.
	// Retrieve only a missing base, including when no thin pack needs replaying.
	if !common.CommitExists(ctx, task.GetWorktreePath(), rootHash) {
		if task.base != nil {
			if err := task.PinBase(ctx, rootHash); err != nil {
				return err
			}
		} else if _, err := common.ExecuteGitCommand(ctx, task.GetWorktreePath(), "fetch", "origin", rootHash); err != nil {
			return fmt.Errorf("fetch snapshot base %s from origin: %w", rootHash, err)
		}
		if !common.CommitExists(ctx, task.GetWorktreePath(), rootHash) {
			return fmt.Errorf("snapshot base %s unavailable after fetch from origin", rootHash)
		}
	}
	if atTarget {
		task.ResolvedBaseHash = rootHash
		return c.ensureCleanAfterRestore(ctx, task)
	}

	// Create temp directory for this restore operation
	thinPackDir, err := os.MkdirTemp(workerscratch.TempDir(ctx), "thin-pack-restore-*")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(thinPackDir)

	// Extract artifact to temp directory with appropriate filename
	// Format: {commit_hash}-{parent_hash}-{root_hash}.pack
	expectedCommit := shortHash(task.GetPersistHash())
	expectedParent := shortHash(rootHash)
	expectedRoot := shortHash(rootHash)
	thinPackFilename := fmt.Sprintf("%s-%s-%s.pack", expectedCommit, expectedParent, expectedRoot)
	thinPackPath := filepath.Join(thinPackDir, thinPackFilename)

	if err := thinPack.SaveToFile(ctx, thinPackPath); err != nil {
		return fmt.Errorf("extract thin pack artifact: %w", err)
	}

	// Restore using thin pack
	restoreInput := gitcommit.RestoreCommitActivity{
		RepoPath:        task.GetWorktreePath(),
		TargetCommit:    task.GetPersistHash(),
		RootHash:        rootHash,
		StorageLocation: thinPackDir,
		Force:           true,
	}
	if _, err := gitcommit.RestoreCommit(ctx, restoreInput); err != nil {
		return fmt.Errorf("restore git state: %w", err)
	}
	if task.base != nil {
		if _, err := common.ExecuteGitCommand(ctx, task.WorktreePath, "rev-list", "--quiet", "HEAD", "^"+rootHash); err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			if restoreErr := c.restorePrivateSnapshot(attemptCtx, task, thinPackPath, rootHash); restoreErr != nil {
				return errors.Join(fmt.Errorf("verify cached snapshot ancestry: %w", err), restoreErr)
			}
			return nil
		}
	}

	if err := c.ensureCleanAfterRestore(ctx, task); err != nil {
		return err
	}
	task.ResolvedBaseHash = rootHash
	return nil
}

func (c *Controller) restorePrivateSnapshot(ctx context.Context, task *GitTaskContext, packPath, exactRoot string) error {
	artifact, err := jobdb.NewArtifactFromFileNoCleanup(ThinPackArtifactName, packPath)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(task.WorktreePath); err != nil {
		return fmt.Errorf("discard incomplete cached checkout: %w", err)
	}
	task.ReleaseBase(ctx, true)
	private := &Controller{adapters: c.adapters}
	return private.restore(ctx, task, artifact, exactRoot)
}

// Persist captures repository changes, writes thin packs, and returns the commit output and a thin pack artifact (or nil if no changes).
func (c *Controller) Persist(ctx context.Context, task *GitTaskContext) (*gitcommit.PersistCommitOutput, jobdb.Artifact, error) {
	scopePath, err := c.prepareScopedWorkspace(ctx, task)
	if err != nil {
		return nil, nil, err
	}

	// Create temp directory for thin pack persist operation
	thinPackDir, err := os.MkdirTemp(workerscratch.TempDir(ctx), "thin-pack-persist-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create temp dir: %w", err)
	}

	rootHash, err := persistRootHash(ctx, task)
	if err != nil {
		os.RemoveAll(thinPackDir)
		return nil, nil, err
	}

	commitMessage := buildCommitMessage(task, "pending", "")
	author := persistAuthor(task)

	persistInput := gitcommit.PersistCommitActivity{
		RepoPath:         task.GetWorktreePath(),
		StorageLocation:  thinPackDir,
		RootHash:         rootHash,
		EmptyBase:        task.emptyBase(),
		ExpectedHeadHash: persistExpectedHeadHash(task, rootHash),
		CommitMessage:    commitMessage,
		Author:           author,
	}

	output, err := gitcommit.PersistCommit(ctx, persistInput)
	if err != nil {
		os.RemoveAll(thinPackDir)
		return nil, nil, fmt.Errorf("persist commit failed %w", err)
	}

	if scopePath != "" {
		// Ensure the worktree remains clean after persistence.
		if err := common.EnsureCleanAfterRestore(ctx, task.GetWorktreePath(), scopePath, output.CommitHash); err != nil {
			os.RemoveAll(thinPackDir)
			return nil, nil, fmt.Errorf("failed to ensure clean repo after persist: %w", err)
		}
	}

	// Update task context with persist results
	if output.HasChanges {
		task.ParentHash = rootHash
		task.PersistHash = output.CommitHash
		task.ResolvedBaseHash = rootHash
	} else {
		task.PersistHash = ""
		task.ResolvedBaseHash = rootHash
	}

	// If no changes or no thin pack written, clean up immediately and return output with nil artifact
	if !output.HasChanges || output.ThinPackPath == "" {
		os.RemoveAll(thinPackDir)
		return output, nil, nil
	}

	// Create lazy artifact with cleanup callback
	// The temp directory will be cleaned up by SWF after the artifact is consumed
	thinPackPath := output.ThinPackPath
	artifact := jobdb.NewArtifact(
		ThinPackArtifactName,
		func() (io.ReadCloser, int64, error) {
			f, err := os.Open(thinPackPath)
			if err != nil {
				return nil, 0, fmt.Errorf("open thin pack: %w", err)
			}
			info, err := f.Stat()
			if err != nil {
				f.Close()
				return nil, 0, fmt.Errorf("stat thin pack: %w", err)
			}
			return f, info.Size(), nil
		},
		func() error {
			return os.RemoveAll(thinPackDir)
		},
	)

	return output, artifact, nil
}

// PersistWithDiffs captures repository changes, writes thin packs and diffs, and returns the commit output with three artifacts:
// 1. Thin pack artifact (like Persist)
// 2. Diff from parent hash artifact
// 3. Diff from base hash artifact
func (c *Controller) PersistWithDiffs(ctx context.Context, task *GitTaskContext) (*gitcommit.PersistWithDiffsOutput, []jobdb.Artifact, error) {
	scopePath, err := c.prepareScopedWorkspace(ctx, task)
	if err != nil {
		return nil, nil, err
	}

	// Create temp directory for thin pack and diff persist operation
	persistDir, err := os.MkdirTemp(workerscratch.TempDir(ctx), "persist-with-diffs-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create temp dir: %w", err)
	}

	rootHash, err := persistRootHash(ctx, task)
	if err != nil {
		os.RemoveAll(persistDir)
		return nil, nil, err
	}

	commitMessage := buildCommitMessage(task, "pending", "")
	author := persistAuthor(task)

	persistInput := gitcommit.PersistCommitActivity{
		RepoPath:         task.GetWorktreePath(),
		StorageLocation:  persistDir,
		RootHash:         rootHash,
		EmptyBase:        task.emptyBase(),
		ExpectedHeadHash: persistExpectedHeadHash(task, rootHash),
		CommitMessage:    commitMessage,
		Author:           author,
	}

	output, err := gitcommit.PersistCommitWithDiffs(ctx, persistInput, rootHash)
	if err != nil {
		os.RemoveAll(persistDir)
		return nil, nil, fmt.Errorf("persist with diffs failed: %w", err)
	}

	if scopePath != "" {
		// Ensure the worktree remains clean after persistence.
		if err := common.EnsureCleanAfterRestore(ctx, task.GetWorktreePath(), scopePath, output.CommitHash); err != nil {
			os.RemoveAll(persistDir)
			return nil, nil, fmt.Errorf("failed to ensure clean repo after persist: %w", err)
		}
	}

	// Update task context with persist results
	if output.HasChanges {
		task.ParentHash = rootHash
		task.PersistHash = output.CommitHash
		task.ResolvedBaseHash = rootHash
	} else {
		task.PersistHash = ""
		task.ResolvedBaseHash = rootHash
	}

	// If no changes, clean up and return empty artifacts
	if !output.HasChanges {
		os.RemoveAll(persistDir)
		return output, nil, nil
	}

	// Create artifacts for thin pack and diffs
	var artifacts []jobdb.Artifact

	// Determine which artifacts we'll create
	hasThinPack := output.ThinPackPath != ""
	hasDiffParent := output.DiffFromParentPath != ""
	hasDiffBase := output.DiffFromBasePath != ""

	// 1. Thin pack artifact (same as regular Persist)
	if hasThinPack {
		thinPackPath := output.ThinPackPath
		thinPackArtifact := jobdb.NewArtifact(
			ThinPackArtifactName,
			func() (io.ReadCloser, int64, error) {
				f, err := os.Open(thinPackPath)
				if err != nil {
					return nil, 0, fmt.Errorf("open thin pack: %w", err)
				}
				info, err := f.Stat()
				if err != nil {
					f.Close()
					return nil, 0, fmt.Errorf("stat thin pack: %w", err)
				}
				return f, info.Size(), nil
			},
			nil, // No cleanup yet
		)
		artifacts = append(artifacts, thinPackArtifact)
	}

	// 2. Diff from parent artifact
	if hasDiffParent {
		diffFromParentPath := output.DiffFromParentPath
		// Add cleanup callback if this is the last artifact
		var cleanup func() error
		if !hasDiffBase {
			cleanup = func() error { return os.RemoveAll(persistDir) }
		}
		diffFromParentArtifact := jobdb.NewArtifact(
			"diff_from_parent.diff",
			func() (io.ReadCloser, int64, error) {
				f, err := os.Open(diffFromParentPath)
				if err != nil {
					return nil, 0, fmt.Errorf("open diff from parent: %w", err)
				}
				info, err := f.Stat()
				if err != nil {
					f.Close()
					return nil, 0, fmt.Errorf("stat diff from parent: %w", err)
				}
				return f, info.Size(), nil
			},
			cleanup,
		)
		artifacts = append(artifacts, diffFromParentArtifact)
	}

	// 3. Diff from base artifact (always last if present)
	if hasDiffBase {
		diffFromBasePath := output.DiffFromBasePath
		diffFromBaseArtifact := jobdb.NewArtifact(
			"diff_from_base.diff",
			func() (io.ReadCloser, int64, error) {
				f, err := os.Open(diffFromBasePath)
				if err != nil {
					return nil, 0, fmt.Errorf("open diff from base: %w", err)
				}
				info, err := f.Stat()
				if err != nil {
					f.Close()
					return nil, 0, fmt.Errorf("stat diff from base: %w", err)
				}
				return f, info.Size(), nil
			},
			func() error { return os.RemoveAll(persistDir) }, // Cleanup on last artifact
		)
		artifacts = append(artifacts, diffFromBaseArtifact)
	}

	// If no artifacts were created but we still need to clean up
	if len(artifacts) == 0 {
		os.RemoveAll(persistDir)
	}

	return output, artifacts, nil
}

func restoreRootHash(task *GitTaskContext, targetHash string) string {
	if rootHash := strings.TrimSpace(task.GetParentHash()); rootHash != "" {
		return rootHash
	}
	if rootHash := strings.TrimSpace(task.GetResolvedBaseHash()); rootHash != "" {
		return rootHash
	}
	return strings.TrimSpace(targetHash)
}

func persistRootHash(ctx context.Context, task *GitTaskContext) (string, error) {
	if task.emptyBase() {
		return "", nil
	}
	rootHash := strings.TrimSpace(task.GetParentHash())
	if rootHash == "" {
		rootHash = strings.TrimSpace(task.GetResolvedBaseHash())
	}
	if rootHash == "" {
		var err error
		rootHash, err = common.GetCommitHash(ctx, task.GetWorktreePath(), "HEAD")
		if err != nil {
			return "", fmt.Errorf("resolve base hash: %w", err)
		}
	}
	task.ResolvedBaseHash = rootHash
	return rootHash, nil
}

func persistExpectedHeadHash(task *GitTaskContext, rootHash string) string {
	if expected := strings.TrimSpace(task.GetPersistHash()); expected != "" {
		return expected
	}
	return rootHash
}

func (c *Controller) prepareScopedWorkspace(ctx context.Context, task *GitTaskContext) (string, error) {
	worktree := strings.TrimSpace(task.GetWorktreePath())
	if worktree == "" {
		return "", fmt.Errorf("git workspace requires worktree path")
	}

	scope, err := c.resolveScopePath(ctx, task)
	if err != nil {
		return "", err
	}

	if scope == "" {
		return "", nil
	}

	if _, err := common.PrepareScopedCommit(ctx, worktree, scope); err != nil {
		return "", err
	}

	return scope, nil
}

func (c *Controller) ensureCleanAfterRestore(ctx context.Context, task *GitTaskContext) error {
	worktree := strings.TrimSpace(task.GetWorktreePath())
	if worktree == "" {
		return fmt.Errorf("git workspace requires worktree path")
	}

	scope, err := c.resolveScopePath(ctx, task)
	if err != nil {
		return err
	}
	if scope == "" {
		scope = "."
	}

	return common.EnsureCleanAfterRestore(ctx, worktree, scope, task.GetPersistHash())
}

func (c *Controller) resolveScopePath(ctx context.Context, task *GitTaskContext) (string, error) {
	return ".", nil
}

func (c *Controller) adapterFor(uri string) (StorageAdapter, error) {
	scheme := "file"
	if uri != "" {
		if parsed, err := url.Parse(uri); err == nil {
			if parsed.Scheme != "" {
				scheme = strings.ToLower(parsed.Scheme)
			}
		} else if idx := strings.Index(uri, ":"); idx > 0 {
			scheme = strings.ToLower(uri[:idx])
		}
	}
	adapter, ok := c.adapters[scheme]
	if !ok {
		return nil, fmt.Errorf("no storage adapter configured for scheme %s", scheme)
	}
	return adapter, nil
}

func checkoutAndTrackRef(ctx context.Context, repoPath, ref string) (string, error) {
	if strings.TrimSpace(ref) == "" {
		return "", fmt.Errorf("checkout requires ref")
	}

	if _, err := common.ExecuteGitCommand(ctx, repoPath, "fetch", "--all", "--tags", "--prune"); err != nil {
		return "", fmt.Errorf("fetch ref %s: %w", ref, err)
	}
	if _, err := common.ExecuteGitCommand(ctx, repoPath, "checkout", ref); err != nil {
		return "", fmt.Errorf("checkout ref %s: %w", ref, err)
	}

	hash, err := common.GetCommitHash(ctx, repoPath, "HEAD")
	if err != nil {
		return "", fmt.Errorf("resolve ref %s: %w", ref, err)
	}
	return hash, nil
}

func persistAuthor(task *GitTaskContext) string {
	if task == nil {
		return common.DefaultGitAuthor
	}
	if author := strings.TrimSpace(task.GetGitAuthor()); author != "" {
		return author
	}
	return "" // Git configuration, then the common bot fallback, supplies identity.
}

func (c *Controller) cloneIfNeeded(ctx context.Context, task *GitTaskContext, thinPack bool) error {
	if dirExists(filepath.Join(task.GetWorktreePath(), ".git")) {
		return nil
	}

	if task.emptyBase() {
		if err := os.MkdirAll(task.WorktreePath, 0o755); err != nil {
			return err
		}
		branch := strings.TrimPrefix(task.BaseRef, "refs/heads/")
		if _, err := common.ExecuteGitCommand(ctx, task.WorktreePath, "init", "--initial-branch="+branch); err != nil {
			return err
		}
		_, err := common.ExecuteGitCommand(ctx, task.WorktreePath, "remote", "add", "origin", task.BaseRepo)
		return err
	}
	source := task.GetBaseRepo()
	if strings.HasPrefix(source, "file://") {
		path, err := fileURIToPath(source)
		if err != nil {
			return err
		}
		source = path
	}

	if err := os.MkdirAll(filepath.Dir(task.GetWorktreePath()), 0o755); err != nil {
		return fmt.Errorf("prepare worktree dir: %w", err)
	}

	cloneRef := task.GetBaseRef()
	if task.Workspace != nil && task.Workspace.InitialHash != "" {
		cloneRef = task.ResolvedBaseHash
		if cloneRef == "" {
			cloneRef = task.Workspace.InitialHash
		}
		if task.Workspace.FollowsRef() && task.PersistHash == "" {
			cloneRef = task.BaseRef
			if cloneRef == "" {
				return fmt.Errorf("floating workspace requires a durable operation base")
			}
		}
	}
	if task.ParentHash != "" && task.ParentHash == task.PersistHash {
		cloneRef = task.ParentHash
	}
	if c.bases != nil {
		if managed, err := c.bases.checkout(ctx, task, source, cloneRef, thinPack); managed || err != nil {
			return err
		}
	}
	if err := transportclone.Clone(ctx, source, task.GetWorktreePath(), cloneRef, transportclone.RetainHistory); err != nil {
		return fmt.Errorf("clone workspace: %w", err)
	}

	if head, err := common.GetCommitHash(ctx, task.GetWorktreePath(), "HEAD"); err == nil {
		task.ResolvedBaseHash = head
	}
	return nil
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.IsDir()
}

func hashesEqual(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if len(a) > 7 {
		a = a[:7]
	}
	if len(b) > 7 {
		b = b[:7]
	}
	return strings.EqualFold(a, b)
}

func shortHash(hash string) string {
	if len(hash) >= 7 {
		return hash[:7]
	}
	return hash
}

func (task *GitTaskContext) emptyBase() bool {
	return task.Workspace.HasEmptyBase(task.ResolvedBaseHash, task.ParentHash)
}
