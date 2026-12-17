package gitstate

import (
	"context"
	"io/fs"
	"log/slog"
	"path/filepath"
	"time"
)

const baseMaintenanceTimeout = 30 * time.Second

func (store *baseStore) maintain(ctx context.Context, force bool) {
	if store.users != 0 || !store.ready || (!force && !store.prunePending && store.changed < 8) || !store.root.Drained() {
		return
	}
	var bytes uint64
	if err := filepath.WalkDir(filepath.Join(store.repo, "objects"), func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			bytes += uint64(info.Size())
		}
		return err
	}); err != nil || !baseDiskAvailable(store.repo, bytes+(16<<20)) {
		slog.Debug("Deferred worker Git base pruning: could not reserve repack space", "bytes", bytes)
		return
	}
	if _, err := baseGit(ctx, store.repo, "-c", "gc.cruftPacks=false", "-c", "gc.reflogExpire=now", "-c", "gc.reflogExpireUnreachable=now", "gc", "--prune=now"); err != nil {
		slog.Warn("Could not prune worker Git base")
		return
	}
	store.changed = 0
	store.prunePending = false
	slog.Debug("Pruned idle worker Git base", "previous_object_bytes", bytes, "warm_refs", len(store.tips))
}
