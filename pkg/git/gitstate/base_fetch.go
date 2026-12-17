package gitstate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

var errShallowBase = errors.New("origin supplied shallow Git history")

func (store *baseStore) fetchComplete(ctx context.Context, objects []string) error {
	stage, err := os.MkdirTemp(store.root.Path, "fetch-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	format := objectFormat(objects[0])
	if _, err := baseGit(ctx, stage, "init", "--bare", "--template=", "--object-format="+format); err != nil {
		return err
	}
	alternates := filepath.Join(stage, "objects", "info", "alternates")
	if err := os.WriteFile(alternates, []byte(filepath.Join(store.repo, "objects")+"\n"), 0600); err != nil {
		return err
	}
	if err := store.fetchObjects(ctx, stage, stage, objects); err != nil {
		return err
	}
	return store.installFetchedPacks(stage)
}

func (store *baseStore) fetchObjects(ctx context.Context, dir, gitDir string, objects []string) error {
	if _, err := baseCommand(ctx, dir, strings.NewReader(strings.Join(objects, "\n")+"\n"), "fetch", "--stdin", "--keep", "--update-shallow", "--no-tags", "--no-auto-gc", "--no-write-fetch-head", "--no-recurse-submodules", "--", store.source); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(gitDir, "shallow")); err == nil {
		return errShallowBase
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (store *baseStore) installFetchedPacks(stage string) error {
	packDir := filepath.Join(stage, "objects", "pack")
	entries, err := os.ReadDir(packDir)
	if err != nil {
		return err
	}
	for _, extension := range []string{".pack", ".rev", ".idx"} {
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, "pack-") || filepath.Ext(name) != extension {
				continue
			}
			target := filepath.Join(store.repo, "objects", "pack", name)
			if _, err := os.Stat(target); err == nil {
				continue
			} else if !os.IsNotExist(err) {
				return err
			}
			if err := os.Rename(filepath.Join(packDir, name), target); err != nil {
				return err
			}
		}
	}
	return nil
}
