package workerscratch

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func adoptTestOrphans(t *testing.T) func(int) {
	t.Helper()
	require.NoError(t, unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0))
	t.Cleanup(func() { _ = unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 0, 0, 0, 0) })
	return func(group int) {
		t.Helper()
		require.Eventually(t, func() bool {
			pid, err := unix.Wait4(group, nil, unix.WNOHANG, nil)
			return err == nil && pid == group
		}, 10*time.Second, 20*time.Millisecond)
	}
}
