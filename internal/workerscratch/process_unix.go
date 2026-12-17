//go:build linux || darwin

package workerscratch

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func drained(path string) bool {
	entries, err := os.ReadDir(path)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "launch-") {
			continue
		}
		marker := filepath.Join(path, entry.Name())
		file, busy, err := lock(marker, true)
		if err != nil || busy {
			return false
		}
		data, err := os.ReadFile(marker)
		_ = file.Close()
		scope, groupID, ok := strings.Cut(string(data), " ")
		group, parseErr := strconv.Atoi(groupID)
		if err != nil || !ok || scope == "" || scope != processScopeID() || parseErr != nil || group < 2 {
			slog.Debug("Cannot prove worker scratch launch drained", "root", path)
			return false
		}
		if !groupGone(group) {
			return false
		}
	}
	return true
}

func groupGone(group int) bool { return errors.Is(syscall.Kill(-group, 0), syscall.ESRCH) }

func Start(ctx context.Context, cmd *exec.Cmd, start func() error) (func(), error) {
	roots := rootsFrom(ctx)
	if len(roots) == 0 {
		return func() {}, start()
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	var markers []string
	var leases []*os.File
	previousFiles := cmd.ExtraFiles
	defer func() {
		cmd.ExtraFiles = previousFiles
		for _, lease := range leases {
			_ = lease.Close()
		}
	}()
	remove := func() {
		for _, marker := range markers {
			_ = os.Remove(marker)
		}
	}
	for _, root := range roots {
		file, err := os.CreateTemp(root.Path, "launch-")
		if err != nil {
			remove()
			return nil, err
		}
		markers = append(markers, file.Name())
		_ = file.Close()
		lease, _, err := lock(file.Name(), false)
		if err != nil {
			remove()
			return nil, err
		}
		leases = append(leases, lease)
		cmd.ExtraFiles = append(cmd.ExtraFiles, lease)
	}
	if err := start(); err != nil {
		remove()
		return nil, err
	}
	group := cmd.Process.Pid
	for _, lease := range leases {
		if _, err := lease.WriteString(processScopeID() + " " + strconv.Itoa(group)); err != nil {
			slog.Warn("Could not record worker scratch process group", "error", err)
		}
	}
	return func() {
		if groupGone(group) {
			for _, marker := range markers {
				if file, busy, err := lock(marker, true); err == nil && !busy {
					_ = os.Remove(marker)
					_ = file.Close()
				}
			}
		}
	}, nil
}
