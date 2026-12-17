//go:build linux || darwin

package workerscratch

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

func scratchName() string { return "c2j-worker-v1-" + strconv.Itoa(os.Geteuid()) }

func lockRegistry() func() { return func() {} }

func validateParent(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("unsafe worker scratch directory %s", path)
	}
	return nil
}

func lock(path string, nonblock bool) (*os.File, bool, error) {
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, false, err
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, false, errors.Join(fmt.Errorf("invalid worker scratch lock %s", path), err)
	}
	mode := unix.LOCK_EX
	if nonblock {
		mode |= unix.LOCK_NB
	}
	for {
		err = unix.Flock(fd, mode)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		file.Close()
		if nonblock && errors.Is(err, unix.EWOULDBLOCK) {
			return nil, true, nil
		}
		return nil, false, err
	}
	return file, false, nil
}
