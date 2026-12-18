package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"

	"github.com/rotemmiz/opcode42/internal/pluginbridge"
)

// A script streams an internal HTTP response over the same RPC connection as
// its tools. Response bodies live for the automation run.
type codeModeAPI struct {
	handler http.Handler
	run     context.Context
	mu      sync.Mutex
	next    uint64
	bodies  map[uint64]codeModeAPIBody
}

type codeModeAPIBody struct {
	reader *io.PipeReader
	cancel context.CancelFunc
}

type codeModeAPIHeaders struct {
	ID      uint64      `json:"id"`
	Status  int         `json:"status"`
	Headers http.Header `json:"headers"`
}

type codeModeAPIWriter struct {
	ready   chan codeModeAPIHeaders
	body    *io.PipeWriter
	reply   codeModeAPIHeaders
	started bool
}

func (w *codeModeAPIWriter) Header() http.Header { return w.reply.Headers }

func (w *codeModeAPIWriter) WriteHeader(status int) {
	if w.started || status < 200 {
		return
	}
	w.started = true
	w.reply.Status = status
	w.ready <- codeModeAPIHeaders{w.reply.ID, status, w.reply.Headers.Clone()}
}

func (w *codeModeAPIWriter) Write(body []byte) (int, error) {
	if !w.started && w.Header().Get("Content-Type") == "" && len(body) > 0 {
		w.Header().Set("Content-Type", http.DetectContentType(body))
	}
	w.WriteHeader(http.StatusOK)
	return w.body.Write(body)
}

func (w *codeModeAPIWriter) Flush() { w.WriteHeader(http.StatusOK) }

func (api *codeModeAPI) open(ctx context.Context, request codeModeFetchRequest, directory string) (any, error) {
	if api.handler == nil {
		return nil, shellToolFault("opencode:// URLs are unavailable in this environment.")
	}
	// This is a new internal request. In particular it must not inherit the
	// outer chi route context or mutate the outer request's location lease.
	reqCtx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(reqCtx, request.Method, "http://opencode.local"+request.internalPath, bytes.NewReader(request.Body))
	if err != nil {
		cancel()
		return nil, err
	}
	for name, values := range request.Headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	req.Header.Del("Authorization")
	if !req.URL.Query().Has("location[directory]") && req.Header.Get("X-Opencode-Directory") == "" {
		req.Header.Set("X-Opencode-Directory", url.PathEscape(directory))
	}
	reader, writer := io.Pipe()
	api.mu.Lock()
	api.next++
	id := api.next
	if api.bodies == nil {
		api.bodies = make(map[uint64]codeModeAPIBody)
	}
	api.bodies[id] = codeModeAPIBody{reader, cancel}
	api.mu.Unlock()
	stop := context.AfterFunc(api.run, func() { api.close(id) })
	response := &codeModeAPIWriter{ready: make(chan codeModeAPIHeaders, 1), body: writer,
		reply: codeModeAPIHeaders{ID: id, Headers: make(http.Header)}}
	go func() {
		defer cancel()
		defer func() { _ = writer.Close() }()
		defer stop()
		defer func() {
			if recover() != nil {
				slog.ErrorContext(reqCtx, "internal Code Mode API handler panicked", "path", req.URL.Path)
				response.WriteHeader(http.StatusInternalServerError)
				_ = writer.CloseWithError(errors.New("the OpenCode API handler failed"))
			}
		}()
		api.handler.ServeHTTP(response, req)
		response.WriteHeader(http.StatusOK)
	}()
	select {
	case headers := <-response.ready:
		return headers, nil
	case <-ctx.Done():
		api.close(id)
		return nil, ctx.Err()
	}
}

func (api *codeModeAPI) close(id uint64) {
	api.mu.Lock()
	body := api.bodies[id]
	delete(api.bodies, id)
	api.mu.Unlock()
	if body.reader != nil {
		body.cancel()
		_ = body.reader.Close()
	}
}

func (api *codeModeAPI) access(ctx context.Context, call pluginbridge.CodeModeCall) (any, error) {
	var input struct {
		ID uint64 `json:"id"`
	}
	if err := json.Unmarshal(call.Input, &input); err != nil {
		return nil, err
	}
	switch call.Name {
	case "close":
		api.close(input.ID)
		return nil, nil
	case "read":
	default:
		return nil, shellToolFault("Unknown Code Mode response operation %q", call.Name)
	}
	api.mu.Lock()
	body := api.bodies[input.ID]
	api.mu.Unlock()
	if body.reader == nil {
		return nil, shellToolFault("The OpenCode response body is closed")
	}
	stop := context.AfterFunc(ctx, func() { api.close(input.ID) })
	defer stop()
	buffer := make([]byte, 32*1024)
	n, err := body.reader.Read(buffer)
	if cancellation := ctx.Err(); cancellation != nil {
		api.close(input.ID)
		return nil, cancellation
	}
	done := errors.Is(err, io.EOF)
	if done {
		api.close(input.ID)
		err = nil
	}
	return struct {
		Data []byte `json:"data,omitempty"`
		Done bool   `json:"done"`
	}{buffer[:n], done}, err
}
