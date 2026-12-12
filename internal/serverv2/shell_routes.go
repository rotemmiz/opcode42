package serverv2

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/pty"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

const defaultShellOutputLimit = 65536

var shellDecimal = regexp.MustCompile(`^[+-]?(?:\d+(?:\.\d+)?|\.\d+)(?:[Ee][+-]?\d+)?$`)

type shellRoutes struct {
	manager *v2shell.Manager
	events  *eventFeed
	cwd     string
}

type shellResponse[T any] struct {
	Location sessionLocation `json:"location"`
	Data     T               `json:"data"`
}

type shellCreatePayload struct {
	Command  string         `json:"command"`
	Cwd      string         `json:"cwd"`
	Timeout  int64          `json:"timeout"`
	Metadata map[string]any `json:"metadata"`
}

func (routes shellRoutes) list(w http.ResponseWriter, r *http.Request) {
	location, ok := routes.location(w, r)
	if ok {
		writeJSON(w, http.StatusOK, shellResponse[[]v2shell.Info]{location, routes.manager.List(location.Directory)})
	}
}

func (routes shellRoutes) create(w http.ResponseWriter, r *http.Request) {
	location, ok := routes.location(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	input, ok := readShellCreate(w, r)
	if !ok {
		return
	}
	directory := location.Directory
	cfg, err := config.LoadV2(resolveLocationPath(routes.cwd, directory))
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	configuredShell, _ := cfg["shell"].(string)
	shell := pty.ResolveNativeShell(configuredShell, false)
	cwd := resolveLocationPath(directory, input.Cwd)
	if !filepath.IsAbs(cwd) {
		writeShellSpawnError(w, input.Command, shell, syscall.ENOENT)
		return
	}
	// The wire duration covers the full JS safe integer range in milliseconds.
	// Saturate at Go's maximum duration instead of wrapping into an early timeout.
	timeout := time.Duration(min(input.Timeout, math.MaxInt64/int64(time.Millisecond))) * time.Millisecond
	var created v2shell.Info
	_, err = routes.manager.Start(r.Context(), v2shell.StartOptions{
		Location: directory, Cwd: cwd, Command: input.Command, Shell: shell,
		Metadata: input.Metadata, Timeout: timeout,
	}, func(info v2shell.Info) {
		created = info
		routes.events.publishVolatile("shell.created", directory, struct {
			Info v2shell.Info `json:"info"`
		}{info})
	})
	if err != nil {
		writeShellSpawnError(w, input.Command, shell, err)
		return
	}
	writeJSON(w, http.StatusOK, shellResponse[v2shell.Info]{location, created})
}

func readShellCreate(w http.ResponseWriter, r *http.Request) (shellCreatePayload, bool) {
	var input shellCreatePayload
	value, err := readSessionWritePayload(r, "shellCreate")
	var invalid *invalidRequestError
	switch {
	case errors.As(err, &invalid):
		switch invalid.Message {
		case "Expected shellCreate":
			invalid = invalidSessionPayload("", "Expected object")
		case "Expected integer\n  at [\"timeout\"]":
			invalid = invalidSessionPayload(`["timeout"]`, "Expected number")
		case "Expected a value less than or equal to 9007199254740991\n  at [\"timeout\"]":
			invalid = invalidSessionPayload(`["timeout"]`, "Expected an integer")
		}
	case err != nil:
		writeUnexpected(w, r, err)
		return input, false
	default:
		invalid = decodeSessionWritePayload(value, &input)
	}
	if invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return input, false
	}
	return input, true
}

func writeShellSpawnError(w http.ResponseWriter, command, shell string, err error) {
	writeShellUnavailable(w, shellSpawnMessage(command, shell, err))
}

func shellSpawnMessage(command, shell string, err error) string {
	reason := err.Error()
	var errno syscall.Errno
	if errors.As(err, &errno) {
		msg := errno.Error()
		first, length := utf8.DecodeRuneInString(msg)
		reason = fmt.Sprintf("failed to spawn %s: %c%s (os error %d)", shell, unicode.ToUpper(first), msg[length:], errno)
	}
	return "Command failed: " + command + ": " + reason
}

func writeShellUnavailable(w http.ResponseWriter, message string) {
	writeJSON(w, http.StatusServiceUnavailable, struct {
		apiError
		Service string `json:"service"`
	}{apiError{Tag: "ServiceUnavailableError", Message: message}, "shell"})
}

func (routes shellRoutes) get(w http.ResponseWriter, r *http.Request) {
	location, id, ok := routes.target(w, r)
	if !ok {
		return
	}
	process, err := routes.manager.Get(location.Directory, id)
	if err != nil {
		writeShellReadError(w, r, id, err)
		return
	}
	writeJSON(w, http.StatusOK, shellResponse[v2shell.Info]{location, process.Info()})
}

func (routes shellRoutes) remove(w http.ResponseWriter, r *http.Request) {
	location, id, ok := routes.target(w, r)
	if !ok {
		return
	}
	removed, err := routes.manager.Remove(r.Context(), location.Directory, id)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if removed {
		routes.events.publishVolatile("shell.deleted", location.Directory, struct {
			ID string `json:"id"`
		}{id})
	}
	w.WriteHeader(http.StatusNoContent)
}

func (routes shellRoutes) output(w http.ResponseWriter, r *http.Request) {
	location, id, ok := routes.target(w, r)
	if !ok {
		return
	}
	cursor, invalid := shellOutputNumber(r.URL.RawQuery, "cursor", 0)
	if invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	limit, invalid := shellOutputNumber(r.URL.RawQuery, "limit", defaultShellOutputLimit)
	if invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	process, err := routes.manager.Get(location.Directory, id)
	if err != nil {
		writeShellReadError(w, r, id, err)
		return
	}
	page, err := process.ReadOutput(cursor, limit)
	if err != nil {
		writeShellReadError(w, r, id, err)
		return
	}
	writeJSON(w, http.StatusOK, shellResponse[v2shell.Output]{location, page})
}

func shellOutputNumber(raw, field string, fallback int64) (int64, *invalidRequestError) {
	value, issue := queryString(raw, field)
	if issue != "" {
		return 0, invalidRequest("Query", field, issue)
	}
	if value == nil {
		return fallback, nil
	}
	number, err := strconv.ParseFloat(*value, 64)
	switch {
	case err != nil || !shellDecimal.MatchString(*value):
		return 0, invalidRequest("Query", field, "Expected a string representing a finite number")
	case math.Trunc(number) != number || math.Abs(number) > (1<<53)-1:
		return 0, invalidRequest("Query", field, "Expected an integer")
	case number < 0:
		return 0, invalidRequest("Query", field, "Expected a value greater than or equal to 0")
	default:
		return int64(number), nil
	}
}

func (routes shellRoutes) target(w http.ResponseWriter, r *http.Request) (sessionLocation, string, bool) {
	location, ok := routes.location(w, r)
	if !ok {
		return location, "", false
	}
	id, err := url.PathUnescape(chi.URLParam(r, "id"))
	switch {
	case err != nil || !utf8.ValidString(id):
		notFound(w, r)
	case !strings.HasPrefix(id, "sh_"):
		writeJSON(w, http.StatusBadRequest, invalidRequest("Params", "id", `Expected a string starting with "sh_"`))
	default:
		return location, id, true
	}
	return location, "", false
}

func (routes shellRoutes) location(w http.ResponseWriter, r *http.Request) (sessionLocation, bool) {
	directory := normalizeRequestedDirectory(requestDirectory(r, routes.cwd))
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
		return sessionLocation{Directory: directory}, true
	}
	return sessionLocation{}, false
}

func writeShellReadError(w http.ResponseWriter, r *http.Request, id string, err error) {
	if errors.Is(err, v2shell.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		writeJSON(w, http.StatusNotFound, struct {
			apiError
			ID string `json:"id"`
		}{apiError{Tag: "ShellNotFoundError", Message: "Shell command not found: " + id}, id})
		return
	}
	writeUnexpected(w, r, err)
}
