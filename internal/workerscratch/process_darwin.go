package workerscratch

import "golang.org/x/sys/unix"

func processScopeID() string {
	boot, _ := unix.Sysctl("kern.bootsessionuuid")
	return boot
}
