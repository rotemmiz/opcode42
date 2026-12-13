//go:build !unix

package resource

import (
	"context"
	"os"
)

func lockReferenceRepository(ctx context.Context, _ *os.File) error { return ctx.Err() }
