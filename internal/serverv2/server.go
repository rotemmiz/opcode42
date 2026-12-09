// Package serverv2 serves the native OpenCode V2 HTTP protocol.
package serverv2

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/rotemmiz/opcode42/internal/auth"
	"github.com/rotemmiz/opcode42/internal/engine/runstate"
	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

// Options provides the daemon identity and the listener's actual bound address.
type Options struct {
	Version    string
	Auth       auth.Config
	Cwd        string
	Address    *net.TCPAddr
	Projects   *project.Catalog
	Sessions   *session.Store
	Runs       *runstate.RunState
	Transcript *transcript.Store
	CORS       []string
	Stopping   <-chan struct{}
}

type serverInfo struct {
	Version  string   `json:"version"`
	PID      int      `json:"pid"`
	Hostname string   `json:"hostname,omitempty"`
	URLs     []string `json:"urls"`
	Paths    struct {
		Tmp string `json:"tmp"`
	} `json:"paths"`
}

// New builds a listener that serves native V2 routes.
func New(opts Options) (http.Handler, error) {
	if opts.Projects == nil {
		return nil, errors.New("V2 project catalog is required")
	}
	if opts.Sessions == nil || opts.Runs == nil {
		return nil, errors.New("V2 session store and run registry are required")
	}
	if opts.Transcript == nil {
		return nil, errors.New("V2 transcript store is required")
	}
	tmp := filepath.Join(os.TempDir(), "opencode")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return nil, fmt.Errorf("create server temporary directory: %w", err)
	}
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		return nil, fmt.Errorf("resolve server temporary directory: %w", err)
	}
	realTmp, err = filepath.Abs(realTmp)
	if err != nil {
		return nil, fmt.Errorf("resolve absolute temporary directory: %w", err)
	}

	hostname, _ := os.Hostname()
	info := serverInfo{Version: opts.Version, PID: os.Getpid(), Hostname: hostname}
	info.Paths.Tmp = realTmp
	mux := chi.NewRouter()
	mux.Use(routeEscapedPath, middleware.GetHead)
	mux.NotFound(notFound)
	mux.MethodNotAllowed(notFound)
	mux.Get("/api/info", func(w http.ResponseWriter, _ *http.Request) {
		response := info
		response.URLs = connectionURLs(opts.Address)
		writeJSON(w, http.StatusOK, response)
	})
	mux.Get("/api/location", locationHandler(opts.Cwd, opts.Projects))
	mux.Get("/api/project", projectListHandler(opts.Projects))
	events := newEventFeed(opts.Stopping)
	mux.Get("/api/event", events.serve)
	writer := sessionWriter{
		cwd: opts.Cwd, version: opts.Version, projects: opts.Projects, sessions: opts.Sessions,
		events: events, mutations: &sync.Mutex{},
	}
	mux.Post("/api/session", writer.create)
	mux.Post("/api/experimental/session/import", writer.importSession)
	mux.Get("/api/session", sessionListHandler(opts.Sessions))
	mux.Get("/api/session/active", sessionActiveHandler(opts.Runs))
	mux.Get("/api/session/{sessionID}", sessionGetHandler(opts.Sessions))
	mux.Patch("/api/session/{sessionID}", writer.update)
	mux.Delete("/api/session/{sessionID}", writer.remove)
	mux.Get("/api/session/{sessionID}/message", sessionHistoryHandler(opts.Transcript))
	return withCORS(withRequestSite(authorize(opts.Auth, mux), opts.CORS), opts.CORS), nil
}

func notFound(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }

func routeEscapedPath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.EscapedPath()
		if trimmed := strings.TrimRight(path, "/"); trimmed != "" {
			path = trimmed
		}
		chi.RouteContext(r.Context()).RoutePath = path
		next.ServeHTTP(w, r)
	})
}

func connectionURLs(bound *net.TCPAddr) []string {
	if !bound.IP.IsUnspecified() {
		address := url.URL{Scheme: "http", Host: bound.String()}
		return []string{address.String()}
	}

	ipv4 := bound.IP.To4() != nil
	loopback := net.IPv6loopback
	if ipv4 {
		loopback = net.IPv4(127, 0, 0, 1)
	}
	urlFor := func(ip net.IP) string {
		return "http://" + (&net.TCPAddr{IP: ip, Port: bound.Port}).String()
	}
	urls := []string{urlFor(loopback)}
	interfaces, _ := net.Interfaces()
	for _, iface := range interfaces {
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, _ := iface.Addrs()
		for _, address := range addresses {
			ip, _, err := net.ParseCIDR(address.String())
			if err != nil || (ip.To4() != nil) != ipv4 {
				continue
			}
			addressURL := urlFor(ip)
			if !slices.Contains(urls, addressURL) {
				urls = append(urls, addressURL)
			}
		}
	}
	return urls
}

func authorize(config auth.Config, next http.Handler) http.Handler {
	if !config.Required() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if config.AuthorizesBasic(r.Header.Get("Authorization"), firstFormValue(r.URL.RawQuery, "auth_token")) {
			next.ServeHTTP(w, r)
			return
		}
		mode := r.Header.Values("Sec-Fetch-Mode")
		if len(mode) == 0 || (len(mode) == 1 && mode[0] == "navigate") {
			w.Header().Set("WWW-Authenticate", auth.BasicChallenge)
		}
		writeJSON(w, http.StatusUnauthorized, apiError{
			Tag:     "UnauthorizedError",
			Message: "Authentication required",
		})
	})
}

type apiError struct {
	Tag     string `json:"_tag"`
	Message string `json:"message"`
}

type invalidRequestError struct {
	apiError
	Kind string `json:"kind"`
}

func invalidRequest(kind, key, reason string) *invalidRequestError {
	return &invalidRequestError{
		apiError: apiError{Tag: "InvalidRequestError", Message: fmt.Sprintf("%s\n  at [%q]", reason, key)},
		Kind:     kind,
	}
}

type unexpectedError struct {
	apiError
	Ref string `json:"ref"`
}

func writeUnexpected(w http.ResponseWriter, r *http.Request, err error) {
	var bytes [4]byte
	_, _ = rand.Read(bytes[:])
	ref := "err_" + hex.EncodeToString(bytes[:])
	slog.ErrorContext(r.Context(), "V2 request failed", "ref", ref, "error", err)
	writeJSON(w, http.StatusInternalServerError, unexpectedError{
		apiError: apiError{
			Tag:     "UnknownError",
			Message: "Server failed to handle the request. Check server logs for details.",
		},
		Ref: ref,
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
