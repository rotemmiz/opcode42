package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/sync/errgroup"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/pty"
)

type ptyRoutes struct {
	cwd      string
	feed     *eventFeed
	cors     []string
	stopping <-chan struct{}
	tickets  *nativePTYTickets

	mu       sync.Mutex
	empty    *pty.Manager
	managers map[string]*pty.Manager
	closed   bool
}

type ptyResponse[T any] struct {
	Location sessionLocation `json:"location"`
	Data     T               `json:"data"`
}

func newPTYRoutes(cwd string, feed *eventFeed) *ptyRoutes {
	return &ptyRoutes{
		cwd: cwd, feed: feed, tickets: newNativePTYTickets(),
		empty: pty.NewManager("", ""), managers: make(map[string]*pty.Manager),
	}
}

func (routes *ptyRoutes) close(ctx context.Context) error {
	routes.mu.Lock()
	routes.closed = true
	managers := make([]*pty.Manager, 0, len(routes.managers))
	for _, manager := range routes.managers {
		managers = append(managers, manager)
	}
	routes.mu.Unlock()

	var group errgroup.Group
	for _, manager := range managers {
		group.Go(func() error { return manager.Close(ctx) })
	}
	return group.Wait()
}

func (routes *ptyRoutes) evict(ctx context.Context, directory string) error {
	routes.mu.Lock()
	manager := routes.managers[directory]
	delete(routes.managers, directory)
	routes.mu.Unlock()
	if manager != nil {
		return manager.Close(ctx)
	}
	return nil
}

func (routes *ptyRoutes) manager(directory string, create bool) (*pty.Manager, error) {
	routes.mu.Lock()
	defer routes.mu.Unlock()
	if create && routes.closed {
		return nil, pty.ErrClosed
	}
	if manager := routes.managers[directory]; manager != nil {
		return manager, nil
	}
	if !create {
		return routes.empty, nil
	}
	publishInfo := func(kind string, info pty.Info) {
		routes.feed.publishVolatile(kind, directory, struct {
			Info pty.Info `json:"info"`
		}{info})
	}
	manager := pty.NewRetainingManager(directory, "", pty.Lifecycle{
		Created: func(info pty.Info) { publishInfo("pty.created", info) },
		Updated: func(info pty.Info) { publishInfo("pty.updated", info) },
		Exited: func(info pty.Info) {
			routes.feed.publishVolatile("pty.exited", directory, struct {
				ID       string `json:"id"`
				ExitCode int    `json:"exitCode"`
			}{info.ID, *info.ExitCode})
		},
		Deleted: func(id string) {
			routes.feed.publishVolatile("pty.deleted", directory, struct {
				ID string `json:"id"`
			}{id})
		},
	})
	routes.managers[directory] = manager
	return manager, nil
}

func (routes *ptyRoutes) locationDirectory(r *http.Request) string {
	return normalizeRequestedDirectory(requestDirectory(r, routes.cwd))
}

func (routes *ptyRoutes) location(w http.ResponseWriter, r *http.Request) (sessionLocation, bool) {
	directory := routes.locationDirectory(r)
	info, err := os.Stat(resolveLocationPath(routes.cwd, directory))
	switch {
	case errors.Is(err, os.ErrNotExist):
		writeJSON(w, http.StatusNotFound, locationNotFound{
			Tag: "LocationNotFoundError", Location: map[string]string{"directory": directory},
			Message: "Location not found: " + directory,
		})
	case err != nil:
		writeUnexpected(w, r, err)
	case !info.IsDir():
		writeUnexpected(w, r, errors.New("location is not a directory"))
	default:
		holdLocation(r.Context(), directory)
		return sessionLocation{Directory: directory}, true
	}
	return sessionLocation{}, false
}

func (routes *ptyRoutes) target(w http.ResponseWriter, r *http.Request) (*pty.Manager, sessionLocation, string, bool) {
	location, ok := routes.location(w, r)
	if !ok {
		return nil, location, "", false
	}
	id, ok := nativePTYPathID(w, r)
	if !ok {
		return nil, location, "", false
	}
	manager, _ := routes.manager(location.Directory, false)
	return manager, location, id, true
}

func (routes *ptyRoutes) list(w http.ResponseWriter, r *http.Request) {
	location, ok := routes.location(w, r)
	if !ok {
		return
	}
	manager, _ := routes.manager(location.Directory, false)
	writeJSON(w, http.StatusOK, ptyResponse[[]pty.Info]{location, manager.List()})
}

func (routes *ptyRoutes) create(w http.ResponseWriter, r *http.Request) {
	location, ok := routes.location(w, r)
	if !ok {
		return
	}
	var input pty.CreateInput
	if !readNativePTYBody(w, r, "ptyCreate", &input) {
		return
	}
	if input.Command == "" {
		cfg, err := config.LoadV2(resolveLocationPath(routes.cwd, location.Directory))
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		configured, _ := cfg["shell"].(string)
		input.Command = pty.ResolveNativeShell(configured, false)
	}
	if input.Cwd == "" {
		input.Cwd = location.Directory
	}
	processDir := resolveLocationPath(routes.cwd, input.Cwd)
	if info, err := os.Stat(processDir); errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
		// The released POSIX PTY inherits HOME when its requested cwd is absent.
		home, err := os.UserHomeDir()
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		processDir = filepath.Clean(home)
	}
	manager, err := routes.manager(location.Directory, true)
	if err != nil {
		writeNativePTYError(w, r, "", err)
		return
	}
	info, err := manager.CreateWithWorkingDirectory(input, processDir)
	if err != nil {
		writeNativePTYError(w, r, "", err)
		return
	}
	writeJSON(w, http.StatusOK, ptyResponse[pty.Info]{location, info})
}

func (routes *ptyRoutes) get(w http.ResponseWriter, r *http.Request) {
	manager, location, id, ok := routes.target(w, r)
	if !ok {
		return
	}
	info, err := manager.Get(id)
	if err != nil {
		writeNativePTYError(w, r, id, err)
		return
	}
	writeJSON(w, http.StatusOK, ptyResponse[pty.Info]{location, info})
}

func (routes *ptyRoutes) update(w http.ResponseWriter, r *http.Request) {
	manager, location, id, ok := routes.target(w, r)
	if !ok {
		return
	}
	var payload struct {
		Title string `json:"title"`
		Size  *struct {
			Rows int64 `json:"rows"`
			Cols int64 `json:"cols"`
		} `json:"size"`
	}
	if !readNativePTYBody(w, r, "ptyUpdate", &payload) {
		return
	}
	input := pty.UpdateInput{Title: payload.Title}
	if payload.Size != nil {
		// The native API accepts safe integers. The POSIX winsize fields hold
		// the low sixteen bits, including when the requested grid is larger.
		input.Size = &pty.Size{Rows: uint16(payload.Size.Rows), Cols: uint16(payload.Size.Cols)}
	}
	info, err := manager.Update(id, input)
	if err != nil {
		writeNativePTYError(w, r, id, err)
		return
	}
	writeJSON(w, http.StatusOK, ptyResponse[pty.Info]{location, info})
}

func (routes *ptyRoutes) remove(w http.ResponseWriter, r *http.Request) {
	manager, _, id, ok := routes.target(w, r)
	if !ok {
		return
	}
	if err := manager.Remove(id); err != nil {
		writeNativePTYError(w, r, id, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeNativePTYNotFound(w http.ResponseWriter, id string) {
	writeJSON(w, http.StatusNotFound, struct {
		apiError
		ID string `json:"ptyID"`
	}{apiError{Tag: "PtyNotFoundError", Message: "PTY session not found: " + id}, id})
}

func writeNativePTYError(w http.ResponseWriter, r *http.Request, id string, err error) {
	switch {
	case errors.Is(err, pty.ErrNotFound):
		writeNativePTYNotFound(w, id)
	case errors.Is(err, pty.ErrClosed):
		writeJSON(w, http.StatusServiceUnavailable, struct {
			apiError
			Service string `json:"service"`
		}{apiError{Tag: "ServiceUnavailableError", Message: "PTY service is shutting down"}, "pty"})
	default:
		writeUnexpected(w, r, err)
	}
}

func readNativePTYBody(w http.ResponseWriter, r *http.Request, operation string, result any) bool {
	if !acceptJSON(w, r) {
		return false
	}
	if r.Body == nil {
		writeJSON(w, http.StatusBadRequest, invalidSessionPayload("", "Expected object"))
		return false
	}
	raw, err := jsonschema.UnmarshalJSON(r.Body)
	if err != nil {
		message := "Expected a valid JSON body"
		if errors.Is(err, io.EOF) {
			message = "Expected object"
		}
		writeJSON(w, http.StatusBadRequest, invalidSessionPayload("", message))
		return false
	}
	value, err := decodeSessionWriteValue(sessionWriteSchemas()[operation], raw, "")
	if err != nil {
		var invalid *invalidRequestError
		if !errors.As(err, &invalid) {
			writeUnexpected(w, r, err)
		} else {
			writeJSON(w, http.StatusBadRequest, normalizeNativePTYBodyError(operation, raw, invalid))
		}
		return false
	}
	if invalid := decodeSessionWritePayload(value.(map[string]any), result); invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return false
	}
	return true
}

func normalizeNativePTYBodyError(operation string, raw any, invalid *invalidRequestError) *invalidRequestError {
	if invalid.Message == "Expected "+operation {
		return invalidSessionPayload("", "Expected object")
	}
	object, _ := raw.(map[string]any)
	if operation == "ptyCreate" && strings.HasSuffix(invalid.Message, "\n  at [\"env\"]") {
		env, _ := object["env"].(map[string]any)
		keys := make([]string, 0)
		for key, value := range env {
			if _, valid := value.(string); !valid {
				keys = append(keys, key)
			}
		}
		if len(keys) > 0 {
			slices.Sort(keys)
			return invalidSessionPayload(writePropertyPath(`["env"]`, keys[0]), "Expected string")
		}
	}
	if operation == "ptyUpdate" {
		size, _ := object["size"].(map[string]any)
		for _, field := range []string{"rows", "cols"} {
			path := writePropertyPath(`["size"]`, field)
			if cell, present := size[field]; present && strings.HasSuffix(invalid.Message, "\n  at "+path) {
				return invalidSessionPayload(path, nativePTYSizeIssue(cell))
			}
		}
	}
	return invalid
}

func nativePTYSizeIssue(value any) string {
	number, ok := value.(json.Number)
	if !ok {
		return "Expected number"
	}
	cell, err := number.Float64()
	switch {
	case err != nil:
		return "Expected a finite number"
	case math.Trunc(cell) != cell || math.Abs(cell) > (1<<53)-1:
		return "Expected an integer"
	default:
		return "Expected a value greater than 0"
	}
}
