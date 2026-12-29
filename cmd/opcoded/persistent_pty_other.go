//go:build !unix

package main

import (
	"context"

	"github.com/rotemmiz/opcode42/internal/serverv2"
)

func nativePersistentPTY(context.Context, string) (serverv2.PersistentPTYOwner, error) {
	return nil, nil
}
