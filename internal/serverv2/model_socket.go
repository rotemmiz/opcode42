package serverv2

import (
	"context"
	"encoding/hex"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/engine/provider/openai"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

type sessionModelSocket struct {
	directory string
	owner     *openai.ResponsesSocket
}

func (runtime *promptRuntime) streamModel(ctx context.Context, row session.ReadRow, directory string, selected v2provider.Selection,
	request *llm.Request,
) (<-chan llm.Event, error) {
	client, supported := selected.Provider.(*openai.ResponsesClient)
	if !selected.WebSocket || !supported {
		runtime.closeModelSocket(row.ID)
		return selected.Provider.Stream(ctx, request)
	}
	runtime.mu.Lock()
	if err := ctx.Err(); err != nil {
		runtime.mu.Unlock()
		return nil, err
	}
	socket := runtime.sockets[row.ID]
	if socket.owner == nil || socket.directory != directory {
		if socket.owner != nil {
			socket.owner.Close()
		}
		socket = sessionModelSocket{directory, openai.NewResponsesSocket(runtime.parent)}
		if runtime.sockets == nil {
			runtime.sockets = make(map[string]sessionModelSocket)
		}
		runtime.sockets[row.ID] = socket
	}
	runtime.mu.Unlock()
	affinity := sessionAffinity(row)
	if digest, ok := strings.CutPrefix(affinity, "ses_"); ok && len(digest) == 64 && strings.ToLower(digest) == digest {
		if _, err := hex.DecodeString(digest); err == nil {
			affinity = digest
		}
	}
	return client.StreamSocket(ctx, request, socket.owner, affinity)
}

func (runtime *promptRuntime) closeModelSocket(sessionID string) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if socket, ok := runtime.sockets[sessionID]; ok {
		socket.owner.Close()
		delete(runtime.sockets, sessionID)
	}
}

func (runtime *promptRuntime) closeLocationModelSockets(directory string) {
	if runtime == nil {
		return
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	for id, socket := range runtime.sockets {
		if directory == "" || socket.directory == directory {
			socket.owner.Close()
			delete(runtime.sockets, id)
		}
	}
}
