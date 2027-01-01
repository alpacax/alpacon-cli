//go:build unix

package utils

import (
	"os"

	"golang.org/x/sys/unix"
)

func inputReady(file *os.File) bool {
	fds := []unix.PollFd{{Fd: int32(file.Fd()), Events: unix.POLLIN}}
	n, err := unix.Poll(fds, 0)
	return err == nil && n != 0 && fds[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0
}
