// Command opcoded serves the native OpenCode V2 HTTP, SSE, and WebSocket API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/mdns"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/storage"
)

// version is the daemon version, overridable at build time via
// -ldflags "-X main.version=...".
var version = "0.0.1"

// options holds the resolved network settings (flags merged with config).
type options struct {
	host              string
	port              int
	mdns              bool
	mdnsDomain        string
	cors              []string
	managedService    bool
	stdio             bool
	stdioFindPort     bool
	resumeInterrupted bool
	v1SessionExports  string
}

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]
	}
	host := flag.String("host", "127.0.0.1", "host/interface to bind")
	flag.StringVar(host, "hostname", "127.0.0.1", "host/interface to bind")
	port := flag.Int("port", 4096, "HTTP listen port (0 = OS-assigned)")
	enableMDNS := flag.Bool("mdns", false, "advertise the daemon over mDNS")
	mdnsDomain := flag.String("mdns-domain", "", "mDNS host (default opencode.local)")
	managedService := flag.Bool("service", false, "register the V2 listener for local OpenCode clients")
	stdio := flag.Bool("stdio", false, "print the V2 listener URL as JSON and stop at stdin EOF")
	resumeInterrupted := flag.Bool("resume-interrupted", false, "recover interrupted V2 executions at startup")
	v1SessionExports := flag.String("import-v1-exports", "", "resume or import a file of V2 session exports from a V1 migration")
	inlineSessionMedia := flag.Bool("inline-session-media", false, "restore inline V2 media before a daemon downgrade and exit")
	var cors []string
	flag.Func("cors", "allow a browser origin on the V2 listener (repeatable)", func(origin string) error {
		if origin == "" {
			return fmt.Errorf("origin must not be empty")
		}
		cors = append(cors, origin)
		return nil
	})
	showVersion := flag.Bool("version", false, "print version and exit")
	if err := flag.CommandLine.Parse(args); err != nil {
		log.Fatal(err)
	}

	if *showVersion {
		fmt.Println(version)
		return
	}
	if *inlineSessionMedia {
		if err := restoreInlineMedia(); err != nil {
			log.Fatalf("restore inline session media: %v", err)
		}
		return
	}

	// Which flags the operator set explicitly — config overrides only unset ones
	// (cli/network.ts:44-61).
	explicit := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	explicit["host"] = explicit["host"] || explicit["hostname"]
	if *managedService && !explicit["port"] {
		*port = 0xc0de
	}

	opts := resolveOptions(options{
		host:              *host,
		port:              *port,
		mdns:              *enableMDNS,
		mdnsDomain:        *mdnsDomain,
		cors:              cors,
		managedService:    *managedService,
		stdio:             *stdio,
		stdioFindPort:     *stdio && !explicit["port"],
		resumeInterrupted: *resumeInterrupted,
		v1SessionExports:  *v1SessionExports,
	}, explicit)

	if err := run(opts); err != nil {
		log.Fatalf("opcoded: %v", err)
	}
}

func restoreInlineMedia() error {
	path := storage.DefaultPath()
	if _, err := os.Stat(path); err != nil {
		return err
	}
	db, err := storage.OpenPrivate(path)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return session.NewStore(db).InlineMediaV2(context.Background())
}

// resolveOptions merges config.server over the flags for any flag the operator
// did not set explicitly (cli/network.ts:44-61). When mDNS is on and no
// hostname is configured, the bind host defaults to 0.0.0.0 so the service is
// reachable on the LAN.
func resolveOptions(o options, explicit map[string]bool) options {
	if o.stdio {
		return o
	}
	s, err := config.LoadServerSettings()
	if err != nil {
		log.Printf("warning: failed to load config for network settings: %v", err)
		return o
	}

	if !explicit["port"] && s.Port != nil {
		o.port = *s.Port
	}
	if !explicit["mdns"] && s.MDNS != nil {
		o.mdns = *s.MDNS
	}
	if !explicit["mdns-domain"] && s.MDNSDomain != nil {
		o.mdnsDomain = *s.MDNSDomain
	}
	if !explicit["cors"] {
		o.cors = s.CORS
	}
	if !explicit["host"] {
		switch {
		case s.Hostname != nil:
			o.host = *s.Hostname
		case o.mdns:
			o.host = "0.0.0.0"
		}
	}
	return o
}

func run(opts options) error {
	if opts.stdio && opts.managedService {
		return errors.New("--service and --stdio cannot be combined")
	}
	return runV2(opts)
}

func newHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

func serveHTTP(lifetime context.Context, srv *http.Server, ln net.Listener, shutdown func() error) error {
	ctx, stop := signal.NotifyContext(lifetime, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// opencode prints this exact prefix; clients scrape it for the bound port.
	log.Printf("opencode server listening on http://%s", ln.Addr().String())

	errCh := make(chan error, 1)
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		return shutdown()
	}
}

// firstNonEmpty returns the first non-empty string among its arguments.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// startMDNS advertises the service on the actually-bound port when mDNS is
// enabled and the host is not loopback (server.ts:158-164). It publishes both
// the opencode-compatible _http._tcp record and Opcode42's richer _opencode._tcp
// record (plan 13 §Discovery); authRequired sets the auth TXT key on the latter.
// Returns nil when nothing was published.
func startMDNS(opts options, ln net.Listener, authRequired bool) *mdns.Service {
	if !opts.mdns {
		return nil
	}
	if !mdns.ShouldPublish(true, opts.host) {
		log.Printf("warning: mDNS enabled but host %q is loopback; skipping mDNS publish", opts.host)
		return nil
	}
	port := ln.Addr().(*net.TCPAddr).Port
	svc, err := mdns.Publish(port, opts.mdnsDomain, authRequired)
	if err != nil {
		log.Printf("warning: mDNS publish failed: %v", err)
		return nil
	}
	log.Printf("mDNS: advertising opencode-%d via _http._tcp.local and _opencode._tcp.local", port)
	return svc
}
