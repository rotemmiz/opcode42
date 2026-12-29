//go:build !linux && !darwin

package serverv2

func shellJobProcessStart(int) (string, error) { return "", nil }
