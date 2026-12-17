package workerscratch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

type Root struct {
	Path  string
	lease *os.File
	once  sync.Once
	err   error
}

func New(kind string) (*Root, error) {
	if kind != "attempt" && kind != "spool" && kind != "base" {
		return nil, fmt.Errorf("unknown worker scratch kind %q", kind)
	}
	parent := filepath.Join(os.TempDir(), scratchName())
	if err := os.Mkdir(parent, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if err := validateParent(parent); err != nil {
		return nil, err
	}
	unlock := lockRegistry()
	defer unlock()
	registry, _, err := lock(filepath.Join(parent, "registry"), false)
	if err != nil {
		return nil, err
	}
	defer registry.Close()
	reap(parent)
	pending, err := os.MkdirTemp(parent, "pending-")
	if err != nil {
		return nil, err
	}
	lease, _, err := lock(filepath.Join(pending, "lease"), false)
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(pending))
	}
	path := filepath.Join(parent, kind+"-"+strings.TrimPrefix(filepath.Base(pending), "pending-"))
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.Join(fmt.Errorf("could not reserve unique worker scratch path"), err, lease.Close(), os.RemoveAll(pending))
	}
	if err := os.Rename(pending, path); err != nil {
		return nil, errors.Join(err, lease.Close(), os.RemoveAll(pending))
	}
	return &Root{Path: path, lease: lease}, nil
}

func reap(parent string) {
	entries, err := os.ReadDir(parent)
	if err != nil {
		slog.Warn("Could not list worker scratch", "error", err)
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() && strings.HasPrefix(name, "pending-") {
			if err := os.RemoveAll(filepath.Join(parent, name)); err != nil {
				slog.Warn("Could not remove incomplete worker scratch registration", "error", err)
			}
			continue
		}
		if !entry.IsDir() || (!strings.HasPrefix(name, "attempt-") && !strings.HasPrefix(name, "spool-") && !strings.HasPrefix(name, "base-")) {
			continue
		}
		path := filepath.Join(parent, name)
		marker := filepath.Join(path, "lease")
		if _, err := os.Lstat(marker); errors.Is(err, os.ErrNotExist) {
			continue
		}
		lease, busy, err := lock(marker, true)
		if busy {
			continue
		}
		if err != nil {
			slog.Warn("Could not check worker scratch owner", "root", path, "error", err)
			continue
		}
		if !drained(path) {
			lease.Close()
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			slog.Warn("Could not reap abandoned worker scratch", "root", path, "error", err)
		} else {
			slog.Debug("Reaped abandoned worker scratch", "root", path)
		}
		lease.Close()
	}
}

func (root *Root) Close() error {
	root.once.Do(func() {
		if root.Drained() {
			root.err = os.RemoveAll(root.Path)
		} else {
			root.err = fmt.Errorf("worker scratch still has unconfirmed users: %s", root.Path)
		}
		root.err = errors.Join(root.err, root.lease.Close())
	})
	return root.err
}

func (root *Root) Drained() bool { return drained(root.Path) }

type rootKey struct{}

func (root *Root) Context(ctx context.Context) context.Context {
	roots := append([]*Root(nil), rootsFrom(ctx)...)
	for _, existing := range roots {
		if existing == root {
			return ctx
		}
	}
	return context.WithValue(ctx, rootKey{}, append(roots, root))
}

func rootsFrom(ctx context.Context) []*Root {
	roots, _ := ctx.Value(rootKey{}).([]*Root)
	return roots
}

func Managed(ctx context.Context) bool { return len(rootsFrom(ctx)) != 0 }

func WithoutRoots(ctx context.Context) context.Context {
	return context.WithValue(ctx, rootKey{}, []*Root(nil))
}

func TempDir(ctx context.Context) string {
	if roots := rootsFrom(ctx); len(roots) != 0 {
		return roots[0].Path
	}
	return ""
}

func Run(ctx context.Context, cmd *exec.Cmd) error {
	finish, err := Start(ctx, cmd, cmd.Start)
	if err != nil {
		return err
	}
	defer finish()
	return cmd.Wait()
}
