//go:build linux || darwin

package gitstate

import "golang.org/x/sys/unix"

func baseDiskAvailable(path string, needed uint64) bool {
	var stats unix.Statfs_t
	return unix.Statfs(path, &stats) == nil && uint64(stats.Bavail)*uint64(stats.Bsize) > needed
}
