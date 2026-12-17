package gitstate

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/colony-2/c2j/internal/workerscratch"
	"github.com/colony-2/c2j/pkg/git/common"
	"github.com/colony-2/c2j/pkg/gitprofile"
	"github.com/colony-2/c2j/pkg/permissions"
	"github.com/colony-2/jobdb/pkg/jobdb"
)

type baseScopeKey struct{}

func WithBaseScope(ctx context.Context, job jobdb.JobKey) context.Context {
	return context.WithValue(ctx, baseScopeKey{}, job)
}

type baseManager struct {
	mu     sync.Mutex
	stores map[[32]byte][]*baseStore
	closed bool
}

type baseStore struct {
	mu           sync.Mutex
	root         *workerscratch.Root
	repo         string
	source       string
	route        string
	authority    string
	local        os.FileInfo
	ready        bool
	filled       bool
	closed       bool
	users        int
	serial       uint64
	changed      int
	prunePending bool
	tips         map[string]string
}

type baseLease struct {
	store *baseStore
	ref   string
}

func NewManagedController() *Controller {
	controller := NewController(nil)
	controller.bases = &baseManager{stores: make(map[[32]byte][]*baseStore)}
	return controller
}

func (controller *Controller) Close() {
	if controller.bases == nil {
		return
	}
	manager := controller.bases
	manager.mu.Lock()
	manager.closed = true
	stores := manager.stores
	manager.stores = nil
	manager.mu.Unlock()
	for _, group := range stores {
		for _, store := range group {
			store.mu.Lock()
			store.closed = true
			if store.users == 0 {
				store.close()
			}
			store.mu.Unlock()
		}
	}
}

func (store *baseStore) close() {
	if err := store.root.Close(); err != nil {
		slog.Warn("Could not remove worker Git base", "error", err)
	}
}

func (task *GitTaskContext) BaseContext(ctx context.Context) context.Context {
	if task.base != nil {
		return task.base.store.root.Context(ctx)
	}
	return ctx
}

func (task *GitTaskContext) ReleaseBase(ctx context.Context, scratchDrained bool) {
	if task.base == nil {
		return
	}
	lease := task.base
	task.base = nil
	store := lease.store
	store.mu.Lock()
	defer store.mu.Unlock()
	store.users--
	if store.closed && store.users == 0 {
		store.close()
		return
	}
	if !scratchDrained && !store.root.Drained() {
		return
	}
	ctx, cancel := context.WithTimeout(taskContextWithoutCancel(ctx), baseMaintenanceTimeout)
	defer cancel()
	ctx = store.root.Context(gitprofile.WithScope(ctx, nil))
	if _, err := baseGit(ctx, store.repo, "update-ref", "-d", lease.ref); err != nil {
		slog.Warn("Could not release worker Git base ref")
		return
	}
	store.maintain(ctx, false)
}

// Release runs after attempt scratch was removed; never register new commands there.
func taskContextWithoutCancel(ctx context.Context) context.Context {
	return workerscratch.WithoutRoots(context.WithoutCancel(ctx))
}

var fullObjectID = regexp.MustCompile(`^[0-9a-fA-F]{40}([0-9a-fA-F]{24})?$`)

type remoteRefs struct {
	refs map[string]string
	head string
}

func queryRemote(ctx context.Context, dir, source string) (remoteRefs, error) {
	output, err := baseGit(ctx, dir, "ls-remote", "--symref", "--", source)
	if err != nil {
		return remoteRefs{}, fmt.Errorf("read workspace origin refs: %w", err)
	}
	refs := remoteRefs{refs: make(map[string]string)}
	for line := range strings.SplitSeq(string(output), "\n") {
		value, ref, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		if ref == "HEAD" && strings.HasPrefix(value, "ref: refs/heads/") {
			refs.head = strings.TrimPrefix(value, "ref: ")
		} else if fullObjectID.MatchString(value) {
			refs.refs[ref] = value
		}
	}
	return refs, nil
}

func (refs remoteRefs) selectRef(selector string) (name string, object string, branch string) {
	if fullObjectID.MatchString(selector) {
		return "", strings.ToLower(selector), ""
	}
	if selector == "HEAD" {
		return selector, refs.refs[selector], strings.TrimPrefix(refs.head, "refs/heads/")
	}
	if object = refs.refs[selector]; object != "" {
		return selector, object, ""
	}
	if refs.head == "refs/heads/"+selector && refs.refs[refs.head] != "" {
		return refs.head, refs.refs[refs.head], selector
	}
	if name = "refs/tags/" + selector; refs.refs[name] != "" {
		return name, refs.refs[name], ""
	}
	name = "refs/heads/" + selector
	return name, refs.refs[name], selector
}

func (manager *baseManager) checkout(ctx context.Context, task *GitTaskContext, source, selector string, thinPack bool) (bool, error) {
	job, _ := ctx.Value(baseScopeKey{}).(jobdb.JobKey)
	if job.JobId == "" {
		return false, nil
	}
	dir := filepath.Dir(task.WorktreePath)
	if !common.IsRemoteRepository(source) && !strings.Contains(source, ":") {
		var err error
		source, err = filepath.Abs(source)
		if err != nil {
			return false, err
		}
	}
	url, err := baseGit(ctx, dir, "ls-remote", "--get-url", "--", source)
	if err != nil {
		return false, err
	}
	route := strings.TrimSpace(string(url))
	var local os.FileInfo
	if strings.HasPrefix(route, "file://") {
		route, err = fileURIToPath(route)
		if err != nil {
			return false, err
		}
	}
	if filepath.IsAbs(route) {
		route, err = filepath.EvalSymlinks(route)
		if err != nil {
			return false, err
		}
		local, err = os.Stat(route)
		if err != nil {
			return false, err
		}
	} else if !gitprofile.WorkspaceCacheSupported(ctx, route) {
		return false, nil
	}
	fetchSource := source
	if local != nil {
		fetchSource = route
	}
	refs, err := queryRemote(ctx, dir, fetchSource)
	if err != nil {
		return false, err
	}
	authority, ok := gitprofile.WorkspaceCacheAdmission(ctx, route, local != nil)
	if !ok {
		return false, nil
	}
	var grant any
	if access := permissions.FromContext(ctx); access != nil {
		grant = access.Grant()
	}
	keyBytes, err := json.Marshal([]any{job, task.BaseRepo, route, authority, grant})
	if err != nil {
		return false, err
	}
	unbind, ok := gitprofile.BindWorkspaceCacheAuth(ctx, route, local != nil, authority)
	if !ok {
		return false, nil
	}
	defer unbind()
	store, err := manager.find(sha256.Sum256(keyBytes), fetchSource, route, authority, local)
	if err != nil {
		return false, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.closed {
		return false, fmt.Errorf("worker Git base is closed")
	}
	ctx = store.root.Context(ctx)
	// A pack is relative to its recorded parent, not the current upstream tip.
	if thinPack && task.PersistHash != "" && fullObjectID.MatchString(restoreRootHash(task, "")) {
		selector = restoreRootHash(task, "")
	}
	name, object, branch := refs.selectRef(selector)
	if object == "" {
		return false, fmt.Errorf("workspace origin ref %q does not exist", selector)
	}
	if !store.ready {
		if _, err := baseGit(ctx, store.root.Path, "init", "--bare", "--template=", "--object-format="+objectFormat(object), "repo"); err != nil {
			return false, err
		}
		store.ready = true
	}
	recordedBase := ""
	if task.PersistHash != "" {
		recordedBase = strings.ToLower(restoreRootHash(task, ""))
	}
	available, err := store.fill(ctx, object, refs, recordedBase)
	if errors.Is(err, errShallowBase) {
		slog.Debug("Using a private clone for a shallow Git origin")
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("fetch workspace revision %s from origin: %w", selector, err)
	}
	if name != "" {
		ref := hashedRef("tips", name)
		if old := store.tips[name]; old != object {
			if err := store.setRef(ctx, ref, object); err != nil {
				return false, err
			}
			if old != "" {
				store.changed++
			}
			store.tips[name] = object
		}
	}
	for tip := range store.tips {
		if refs.refs[tip] == "" {
			if _, err := baseGit(ctx, store.repo, "update-ref", "-d", hashedRef("tips", tip)); err != nil {
				return false, err
			}
			delete(store.tips, tip)
			store.changed++
		}
	}
	if name == "" {
		if err := store.pin(ctx, object); err != nil {
			return false, err
		}
	}
	if recordedBase != object && available[recordedBase] {
		if err := store.pin(ctx, recordedBase); err != nil {
			return false, err
		}
	}
	if task.Workspace != nil && fullObjectID.MatchString(task.Workspace.InitialHash) && (available[task.Workspace.InitialHash] || store.has(ctx, task.Workspace.InitialHash)) {
		if err := store.pin(ctx, task.Workspace.InitialHash); err != nil {
			return false, err
		}
	}
	store.serial++
	lease := &baseLease{store: store, ref: fmt.Sprintf("refs/c2j/attempts/%d", store.serial)}
	if err := store.setRef(ctx, lease.ref, object); err != nil {
		return false, err
	}
	store.users++
	task.base = lease
	if err := store.materialize(ctx, task.WorktreePath, source, object, branch, refs, available); err != nil {
		if !errors.Is(err, errShallowBase) {
			return false, err
		}
		if err := os.RemoveAll(task.WorktreePath); err != nil {
			return false, fmt.Errorf("discard shallow managed checkout: %w", err)
		}
		if _, err := baseGit(ctx, store.repo, "update-ref", "-d", lease.ref); err != nil {
			return false, err
		}
		task.base = nil
		store.users--
		slog.Debug("Using a private clone for shallow advertised Git refs")
		return false, nil
	}
	head, err := common.GetCommitHash(ctx, task.WorktreePath, "HEAD")
	if err != nil {
		return false, err
	}
	task.ResolvedBaseHash = head
	return true, nil
}

func objectFormat(object string) string {
	if len(object) == 64 {
		return "sha256"
	}
	return "sha1"
}

func (manager *baseManager) find(key [32]byte, source, route, authority string, local os.FileInfo) (*baseStore, error) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.closed {
		return nil, fmt.Errorf("worker Git bases are closed")
	}
	for _, store := range manager.stores[key] {
		if (store.local == nil && local == nil) || (store.local != nil && local != nil && os.SameFile(store.local, local)) {
			return store, nil
		}
	}
	root, err := workerscratch.New("base")
	if err != nil {
		return nil, err
	}
	store := &baseStore{root: root, repo: filepath.Join(root.Path, "repo"), source: source, route: route, authority: authority, local: local, tips: make(map[string]string)}
	manager.stores[key] = append(manager.stores[key], store)
	return store, nil
}

func (store *baseStore) has(ctx context.Context, object string) bool {
	_, err := baseGit(ctx, store.repo, "cat-file", "-e", object+"^{object}")
	return err == nil
}

func (store *baseStore) ensure(ctx context.Context, object string) error {
	if store.has(ctx, object) {
		slog.Debug("Reused worker Git base object")
		return nil
	}
	unbind, ok := gitprofile.BindWorkspaceCacheAuth(ctx, store.route, store.local != nil, store.authority)
	if !ok {
		return fmt.Errorf("workspace origin access changed since checkout")
	}
	defer unbind()
	err := store.fetchComplete(ctx, []string{object})
	if err == nil && !store.has(ctx, object) {
		err = fmt.Errorf("origin did not supply exact object %s", object)
	}
	if err == nil {
		slog.Debug("Fetched worker Git base object")
	}
	return err
}

func (store *baseStore) fill(ctx context.Context, selected string, refs remoteRefs, recordedBase string) (map[string]bool, error) {
	required := map[string]bool{selected: true}
	if fullObjectID.MatchString(recordedBase) {
		required[recordedBase] = true
	}
	objects := make(map[string]bool)
	for object := range required {
		objects[object] = false
	}
	for name, object := range refs.refs {
		if visibleRemoteRef(name) {
			objects[object] = false
		}
	}
	order := make([]string, 0, len(objects))
	for object := range objects {
		order = append(order, object)
	}
	sort.Strings(order)
	if err := store.checkObjects(ctx, order, objects); err != nil {
		return nil, err
	}
	var missing []string
	prefetched := false
	for _, object := range order {
		if !objects[object] && (!store.filled || required[object]) {
			missing = append(missing, object)
			prefetched = prefetched || !required[object]
		}
	}
	if len(missing) == 0 {
		slog.Debug("Reused worker Git base", "required_objects", len(required))
		return objects, nil
	}
	if err := store.fetchComplete(ctx, missing); err != nil {
		return nil, err
	}
	store.filled = true
	store.prunePending = store.prunePending || prefetched
	if err := store.checkObjects(ctx, order, objects); err != nil {
		return nil, err
	}
	for object := range required {
		if !objects[object] {
			return nil, fmt.Errorf("origin did not supply exact object %s", object)
		}
	}
	slog.Debug("Filled worker Git base", "requested_objects", len(missing))
	return objects, nil
}

func (store *baseStore) checkObjects(ctx context.Context, order []string, objects map[string]bool) error {
	result, err := baseCommand(ctx, store.repo, strings.NewReader(strings.Join(order, "\n")+"\n"), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(string(result), "\n") {
		if object, kind, ok := strings.Cut(line, " "); ok && kind != "missing" {
			objects[object] = true
		}
	}
	return nil
}

func (store *baseStore) setRef(ctx context.Context, ref, object string) error {
	_, err := baseGit(ctx, store.repo, "update-ref", ref, object)
	return err
}

func visibleRemoteRef(name string) bool {
	return strings.HasPrefix(name, "refs/heads/") || strings.HasPrefix(name, "refs/tags/") && !strings.HasSuffix(name, "^{}")
}

func hashedRef(kind, value string) string {
	return fmt.Sprintf("refs/c2j/%s/%x", kind, sha256.Sum256([]byte(value)))
}

func (store *baseStore) pin(ctx context.Context, object string) error {
	return store.setRef(ctx, "refs/c2j/durable/"+object, object)
}

func (task *GitTaskContext) PinBase(ctx context.Context, commits ...string) error {
	if task.base == nil {
		return nil
	}
	store := task.base.store
	store.mu.Lock()
	defer store.mu.Unlock()
	ctx = store.root.Context(ctx)
	for _, commit := range commits {
		if commit == "" {
			continue
		}
		if !fullObjectID.MatchString(commit) {
			return fmt.Errorf("invalid Git workspace dependency")
		}
		if err := store.ensure(ctx, commit); err != nil {
			if errors.Is(err, errShallowBase) && common.CommitExists(ctx, task.WorktreePath, commit) {
				slog.Debug("Keeping a shallow snapshot dependency on its original recovery path")
				continue
			}
			return fmt.Errorf("source dependency %s unavailable: %w", commit, err)
		}
		if err := store.pin(ctx, commit); err != nil {
			return err
		}
	}
	return nil
}

func (store *baseStore) materialize(ctx context.Context, dir, source, object, branch string, refs remoteRefs, available map[string]bool) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"init", "--template=", "--object-format=" + objectFormat(object)},
		{"remote", "add", "origin", source},
	} {
		if _, err := baseGit(ctx, dir, args...); err != nil {
			return err
		}
	}
	gitDir := filepath.Join(dir, ".git")
	alternates := filepath.Join(gitDir, "objects", "info", "alternates")
	for _, private := range []string{"hooks", "info"} {
		if err := os.MkdirAll(filepath.Join(gitDir, private), 0755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(alternates, []byte(filepath.Join(store.repo, "objects")+"\n"), 0600); err != nil {
		return err
	}
	var updates strings.Builder
	missing := make(map[string]bool)
	for name, hash := range refs.refs {
		if !visibleRemoteRef(name) {
			continue
		}
		if strings.HasPrefix(name, "refs/heads/") {
			name = "refs/remotes/origin/" + strings.TrimPrefix(name, "refs/heads/")
		}
		if !available[hash] {
			missing[hash] = true
		}
		fmt.Fprintf(&updates, "update %s %s\n", name, hash)
	}
	if len(missing) != 0 {
		objects := make([]string, 0, len(missing))
		for hash := range missing {
			objects = append(objects, hash)
		}
		sort.Strings(objects)
		if err := store.fetchObjects(ctx, dir, gitDir, objects); err != nil {
			return fmt.Errorf("fetch advertised refs into private checkout: %w", err)
		}
		slog.Debug("Fetched advertised Git objects into private checkout", "requested_objects", len(objects))
	}
	if updates.Len() > 0 {
		if _, err := baseCommand(ctx, dir, strings.NewReader(updates.String()), "update-ref", "--stdin"); err != nil {
			return err
		}
	}
	if refs.head != "" && refs.refs[refs.head] != "" {
		defaultBranch := strings.TrimPrefix(refs.head, "refs/heads/")
		tracking := "refs/remotes/origin/" + defaultBranch
		if _, err := baseGit(ctx, dir, "symbolic-ref", "refs/remotes/origin/HEAD", tracking); err != nil {
			return err
		}
		if branch != defaultBranch {
			if _, err := baseGit(ctx, dir, "branch", "--track", defaultBranch, tracking); err != nil {
				return err
			}
		}
	}
	if branch != "" {
		_, err := baseGit(ctx, dir, "checkout", "-B", branch, "--track", "refs/remotes/origin/"+branch)
		return err
	}
	_, err := baseGit(ctx, dir, "checkout", "--detach", object+"^{commit}")
	return err
}

func baseGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return baseCommand(ctx, dir, nil, args...)
}

func baseCommand(ctx context.Context, dir string, input *strings.Reader, args ...string) ([]byte, error) {
	cmd := gitprofile.Command(ctx, args...)
	cmd.Dir = dir
	if input != nil {
		cmd.Stdin = input
	}
	var env []string
	for _, entry := range cmd.Env {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE", "GIT_QUARANTINE_PATH":
		case "GIT_CEILING_DIRECTORIES":
		default:
			env = append(env, entry)
		}
	}
	cmd.Env = append(env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir))
	out, err := gitprofile.Output(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", args[0], errors.Join(err, context.Cause(ctx)))
	}
	return out, nil
}
