//go:build unix

package serverv2

import (
	"os"

	"golang.org/x/sys/unix"
)

func openLocationDirectory(path string) (*os.File, error) {
	return os.OpenFile(path, unix.O_RDONLY|unix.O_DIRECTORY, 0)
}

func openLocationID(path string) (*os.File, error) {
	return os.OpenFile(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
}
