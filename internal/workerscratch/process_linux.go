package workerscratch

import (
	"os"
	"strings"
)

func processScopeID() string {
	boot, bootErr := os.ReadFile("/proc/sys/kernel/random/boot_id")
	namespace, namespaceErr := os.Readlink("/proc/self/ns/pid")
	if bootErr != nil || namespaceErr != nil {
		return ""
	}
	return strings.TrimSpace(string(boot)) + "/" + namespace
}
