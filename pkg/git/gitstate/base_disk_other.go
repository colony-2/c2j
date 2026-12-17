//go:build !linux && !darwin

package gitstate

func baseDiskAvailable(string, uint64) bool { return false }
