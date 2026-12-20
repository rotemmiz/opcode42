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

func openWorkspaceFile(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, unix.O_RDONLY|unix.O_NONBLOCK, 0)
}

func openWorkspaceWriteAccess(root *os.Root, name string, flags int) (*os.File, error) {
	return root.OpenFile(name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
}

func unlinkWorkspaceFile(root *os.Root, name string) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return unix.Unlinkat(int(dir.Fd()), name, 0)
}
