package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/rotemmiz/opcode42/internal/auth"
	"github.com/rotemmiz/opcode42/internal/blob"
	"github.com/rotemmiz/opcode42/internal/credential"
	"github.com/rotemmiz/opcode42/internal/engine/catalog"
	"github.com/rotemmiz/opcode42/internal/engine/runstate"
	"github.com/rotemmiz/opcode42/internal/pluginbridge"
	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/serverv2"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/storage"
	"github.com/rotemmiz/opcode42/internal/transcript"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

func runV2(opts options) error {
	if opts.host == "" {
		opts.host = "127.0.0.1"
	}
	address, err := nativeListenAddress(opts.host)
	if err != nil {
		return fmt.Errorf("resolve listen host: %w", err)
	}
	authCfg := auth.V2FromEnv()
	if opts.stdio {
		authCfg.Password = firstNonEmpty(authCfg.Password, os.Getenv("OPENCODE_SERVER_PASSWORD"))
		// The lease credential must not reach tools or plugin subprocesses.
		_ = os.Unsetenv("OPENCODE_PASSWORD")
		_ = os.Unsetenv("OPENCODE_SERVER_PASSWORD")
	}
	if (opts.managedService || opts.stdio) && !authCfg.Required() {
		authCfg.Password = rand.Text()
	}
	if !authCfg.Required() {
		if !address.IsLoopback() {
			return fmt.Errorf("refusing to bind non-loopback host %q without OPENCODE_PASSWORD", opts.host)
		}
		log.Printf("warning: OPENCODE_PASSWORD is not set; server is unauthenticated")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return fmt.Errorf("resolve startup directory: %w", err)
	}

	// Bind the address family chosen by the resolver so discovery and the
	// listener agree for hostnames and wildcard addresses.
	network := "tcp6"
	if address.Is4() {
		network = "tcp4"
	}
	port := opts.port
	ln, err := net.Listen(network, net.JoinHostPort(address.String(), strconv.Itoa(port)))
	for opts.stdioFindPort && errors.Is(err, syscall.EADDRINUSE) && port < 65535 {
		port++
		ln, err = net.Listen(network, net.JoinHostPort(address.String(), strconv.Itoa(port)))
	}
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer func() { _ = ln.Close() }()

	dbPath := storage.DefaultPath()
	db, err := storage.OpenPrivate(dbPath)
	if err != nil {
		return fmt.Errorf("open V2 storage: %w", err)
	}
	defer func() { _ = db.Close() }()

	stopping, stop := context.WithCancel(context.Background())
	defer stop()
	projects := project.NewCatalog(db)
	if err := projects.IncludeLegacyProjects(stopping); err != nil {
		return fmt.Errorf("include V1 projects in V2 catalog: %w", err)
	}
	credentials := credential.NewStore(db, dbPath)
	if err := credentials.ImportLegacy(stopping); err != nil {
		return fmt.Errorf("import V1 credentials: %w", err)
	}
	persistentPTY, err := nativePersistentPTY(stopping, dbPath)
	if err != nil {
		return err
	}
	if persistentPTY != nil {
		defer persistentPTY.Close()
	}
	pluginScript := os.Getenv("OPCODE42_V2_PLUGIN_HOST")
	pluginRuntime := os.Getenv("OPCODE42_V2_PLUGIN_RUNTIME")
	if executable, err := os.Executable(); err == nil {
		directory := filepath.Dir(executable)
		pluginScript = firstNonEmpty(pluginScript, filepath.Join(directory, "opcode42-plugin-host", "worker.ts"))
		if pluginRuntime == "" {
			pluginRuntime, _ = exec.LookPath(filepath.Join(directory, "bun"))
		}
	}
	handler, err := serverv2.New(serverv2.Options{
		Version:           version,
		Auth:              authCfg,
		Cwd:               cwd,
		Address:           ln.Addr().(*net.TCPAddr),
		Projects:          projects,
		Sessions:          session.NewStore(db),
		Runs:              runstate.New(),
		Transcript:        transcript.NewStore(db),
		CORS:              opts.cors,
		Stopping:          stopping.Done(),
		PromptContext:     stopping,
		ManagedService:    opts.managedService,
		ResumeInterrupted: opts.resumeInterrupted || opts.managedService,
		Provider:          v2provider.New(catalog.NewLive(""), nil).WithCredentials(credentials),
		Credentials:       credentials,
		ShellStateDir:     filepath.Join(filepath.Dir(dbPath), "shell"),
		ToolOutputDir:     filepath.Join(filepath.Dir(dbPath), "tool-output"),
		SnapshotDir:       filepath.Join(filepath.Dir(dbPath), "snapshot"),
		WorktreeDir:       filepath.Join(filepath.Dir(dbPath), "worktree"),
		V1SessionExports:  opts.v1SessionExports,
		PersistentPTY:     persistentPTY,
		Plugins:           pluginbridge.NewV2Host(db, firstNonEmpty(pluginRuntime, "bun"), pluginScript),
		Database:          db,
		Blobs:             blob.NewStore(db, filepath.Join(filepath.Dir(dbPath), "blobs")),
	})
	if err != nil {
		return err
	}

	mdnsSvc := startMDNS(opts, ln, authCfg.Required())
	defer mdnsSvc.Shutdown()
	srv := newHTTPServer(handler)
	var serveErr error
	if opts.managedService {
		var remove func()
		remove, serveErr = registerManagedService(stopping, stop, ln.Addr().String(), authCfg.Password)
		if serveErr == nil {
			defer remove()
			fmt.Printf("server listening on http://%s\n", ln.Addr())
		}
	}
	if opts.stdio {
		serveErr = json.NewEncoder(os.Stdout).Encode(map[string]string{"url": "http://" + ln.Addr().String()})
		if serveErr == nil {
			go func() {
				_, _ = io.Copy(io.Discard, os.Stdin)
				stop()
			}()
		}
	}
	if serveErr == nil {
		serveErr = serveHTTP(stopping, srv, ln, func() error {
			stop()
			mdnsSvc.Shutdown()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return srv.Shutdown(ctx)
		})
	}
	stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return errors.Join(serveErr, handler.Close(ctx))
}

func nativeListenAddress(host string) (netip.Addr, error) {
	if address, err := netip.ParseAddr(host); err == nil {
		return address.Unmap(), nil
	}
	addresses, err := net.DefaultResolver.LookupNetIP(context.Background(), "ip", host)
	if err != nil {
		return netip.Addr{}, err
	}
	return addresses[0].Unmap(), nil
}
