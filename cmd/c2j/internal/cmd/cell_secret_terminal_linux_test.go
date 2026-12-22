package cmd

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestCellSecretRejectTerminal(t *testing.T) {
	terminal, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NONBLOCK, 0)
	require.NoError(t, err)
	defer terminal.Close()
	_, err = readCellSecretValue(terminal, "-")
	require.ErrorContains(t, err, "refusing to read a secret value from a terminal")
}
