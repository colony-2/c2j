//go:build !linux && !darwin

package workerscratch

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"sync"
)

func scratchName() string         { return "c2j-worker-v1-process-" + strconv.Itoa(os.Getpid()) }
func validateParent(string) error { return nil }

var registryMu sync.Mutex

func lockRegistry() func() {
	registryMu.Lock()
	return registryMu.Unlock
}
func drained(string) bool { return true }
func Start(_ context.Context, _ *exec.Cmd, start func() error) (func(), error) {
	return func() {}, start()
}
func lock(path string, nonblock bool) (*os.File, bool, error) {
	if nonblock {
		return nil, true, nil
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	return file, false, err
}
