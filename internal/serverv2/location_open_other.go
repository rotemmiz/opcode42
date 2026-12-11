//go:build !unix

package serverv2

import "os"

func openLocationDirectory(path string) (*os.File, error) { return os.Open(path) }

func openLocationID(path string) (*os.File, error) { return os.Open(path) }

func openWorkspaceFile(root *os.Root, name string) (*os.File, error) { return root.Open(name) }

func openWorkspaceWriteAccess(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_WRONLY, 0)
}
