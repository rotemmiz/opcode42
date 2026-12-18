//go:build !unix

package filelock

import (
	"context"
	"os"
)

// Acquire checks the context on non-Unix builds.
func Acquire(ctx context.Context, _ *os.File) error { return ctx.Err() }
