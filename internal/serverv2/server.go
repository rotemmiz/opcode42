// Package serverv2 serves the native OpenCode V2 HTTP protocol.
package serverv2

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/rotemmiz/opcode42/conformance/rewrite/openapi"
	"github.com/rotemmiz/opcode42/internal/auth"
	"github.com/rotemmiz/opcode42/internal/blob"
	"github.com/rotemmiz/opcode42/internal/credential"
	"github.com/rotemmiz/opcode42/internal/engine/runstate"
	"github.com/rotemmiz/opcode42/internal/pluginbridge"
	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/push"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/storage"
	"github.com/rotemmiz/opcode42/internal/transcript"
	"github.com/rotemmiz/opcode42/internal/v2provider"
	"github.com/rotemmiz/opcode42/internal/v2shell"
	"github.com/rotemmiz/opcode42/internal/websearch"
)

// ManagedServiceVersion is the pinned OpenCode identity used for managed-service adoption.
const ManagedServiceVersion = "2.4.5"

// Options provides the daemon identity and the listener's actual bound address.
type Options struct {
	Version           string
	Auth              auth.Config
	Cwd               string
	Address           *net.TCPAddr
	Projects          *project.Catalog
	Sessions          *session.Store
	Runs              *runstate.RunState
	Transcript        *transcript.Store
	CORS              []string
	Stopping          <-chan struct{}
	PromptContext     context.Context
	ManagedService    bool
	ResumeInterrupted bool
	Provider          *v2provider.Resolver
	PromptResolver    PromptResolver
	ShellStateDir     string
	ToolOutputDir     string
	SnapshotDir       string
	WorktreeDir       string
	V1SessionExports  string
	Credentials       *credential.Store
	PersistentPTY     PersistentPTYOwner
	Plugins           *pluginbridge.V2Host
	Database          *storage.DB
	Blobs             *blob.Store
}

type serverCapabilities struct {
	PersistentPTY bool `json:"persistentPty"`
}

type serverInfo struct {
	Version      string              `json:"version"`
	PID          int                 `json:"pid"`
	Hostname     string              `json:"hostname,omitempty"`
	URLs         []string            `json:"urls"`
	Capabilities *serverCapabilities `json:"capabilities,omitempty"`
	Paths        struct {
		Tmp string `json:"tmp"`
	} `json:"paths"`
}

// Server serves the native V2 API and owns its background prompt workers.
type Server struct {
	http.Handler
	prompts       *promptRuntime
	shells        *v2shell.Manager
	sessionShell  *sessionShellRoutes
	terminals     *ptyRoutes
	persistentPTY PersistentPTYOwner
	plugins       *pluginbridge.V2Host
	browser       *browserTunnel
	mcp           *nativeMCP
	config        *configRoutes
	fileWatches   *fileWatches
	migration     *v1Migration
	signIns       *integrationAttempts
	videos        *videoRuntime
	mobilePush    *pushRuntime
	automations   *automationRuntime
	wellKnown     *wellKnownSources
}

// Wait waits for prompt workers after the daemon cancels their lifecycle context.
func (server *Server) Wait(ctx context.Context) error {
	return server.prompts.wait(ctx)
}

// Close finishes canceled prompt workers and stops all owned shell processes.
func (server *Server) Close(ctx context.Context) error {
	server.prompts.closeLocationModelSockets("")
	if server.browser != nil {
		server.browser.close()
	}
	if server.persistentPTY != nil {
		defer server.persistentPTY.Close()
	}
	err := errors.Join(server.signIns.close(ctx), server.migration.close(ctx), server.terminals.close(ctx), server.fileWatches.close())
	if server.sessionShell != nil {
		err = errors.Join(err, server.sessionShell.shutdown(ctx))
	}
	err = errors.Join(err, server.Wait(ctx))
	err = errors.Join(err, server.mcp.close(ctx), server.videos.close(ctx), server.mobilePush.close(ctx), server.automations.close(ctx), server.wellKnown.close(ctx))
	err = errors.Join(err, server.config.wait(ctx))
	if server.plugins != nil {
		err = errors.Join(err, server.plugins.Close(ctx))
	}
	if server.shells != nil {
		return errors.Join(err, server.shells.Close(ctx))
	}
	return err
}

// New builds a listener that serves native V2 routes.
func New(opts Options) (*Server, error) {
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
	if opts.ManagedService {
		info.Version = ManagedServiceVersion
	}
	if opts.PersistentPTY != nil {
		info.Capabilities = &serverCapabilities{PersistentPTY: true}
	}
	info.Paths.Tmp = realTmp
	mux := chi.NewRouter()
	mux.Use(routeEscapedPath, middleware.GetHead)
	mux.NotFound(notFound)
	mux.MethodNotAllowed(notFound)
	mux.Get("/openapi.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, openapi.Reference())
	})
	pairing := &pairingRoutes{config: opts.Auth, codes: make(map[string]time.Time)}
	mux.Post("/api/pair", pairing.issue)
	mux.Get(pairingPrefix+"{code}", pairing.redeem)
	mux.Get("/api/info", func(w http.ResponseWriter, _ *http.Request) {
		response := info
		response.URLs = connectionURLs(opts.Address)
		writeJSON(w, http.StatusOK, response)
	})
	events := newEventFeed(opts.Stopping)
	mux.Get("/api/event", events.serve)
	if opts.Database != nil {
		spaces, err := newSpaceRoutes(context.Background(), opts.Database.DB, events)
		if err != nil {
			return nil, fmt.Errorf("initialize V2 spaces: %w", err)
		}
		spaces.register(mux)
	}
	mux.Get("/api/location", locationHandler(opts.Cwd, opts.Projects, events))
	mux.Post(machineFileTicketPath, machineFileTicketHandler(opts.Auth))
	mux.Get("/api/project", projectListHandler(opts.Projects))
	mux.Patch("/api/project/{projectID}", projectUpdateHandler(opts.Projects, events))
	mcpRuntime := newNativeMCP(opts.PromptContext, opts.Cwd, events)
	mcpRuntime.skillDB = opts.Database
	configRoutes := newConfigRoutes(opts.Cwd, opts.Version, mcpRuntime)
	mcpRuntime.config = configRoutes
	var sources *wellKnownSources
	if opts.Database != nil && opts.Provider != nil && opts.Credentials != nil {
		sources = newWellKnownSources(opts.Database.DB, configRoutes, events)
		if err := sources.reload(mcpRuntime.ctx); err != nil {
			return nil, fmt.Errorf("load well-known integrations: %w", err)
		}
		configRoutes.loader.Integrations = sources.documents
		opts.Provider.WithConfigLoader(configRoutes.loader)
	}
	worktrees := &worktreeRoutes{config: configRoutes, catalog: opts.Projects, events: events, state: opts.WorktreeDir}
	mux.Get("/api/worktree", worktrees.list)
	mux.Post("/api/worktree", worktrees.create)
	mux.Delete("/api/worktree", worktrees.remove)
	mux.Post("/api/worktree/refresh", worktrees.refresh)
	var videoJobs *videoRuntime
	catalog := catalogRoutes{config: configRoutes, cwd: opts.Cwd, provider: opts.Provider}
	if opts.Provider != nil {
		mux.Get("/api/provider", catalog.providers)
		mux.Get("/api/provider/{providerID}", catalog.providers)
		mux.Get("/api/model", catalog.models)
		mux.Get("/api/model/default", catalog.defaultModel)
		mux.Get("/api/agent", catalog.agents)
		mux.Get("/api/agent/{agentID}", catalog.agents)
		generation := generationRoutes{provider: opts.Provider, sessions: opts.Sessions}
		mux.Post("/api/experimental/generate", generation.text)
		mux.Post("/api/experimental/generate/text", generation.text)
		mux.Post("/api/experimental/generate/decisions", generation.decisions)
		mux.Post("/api/experimental/generate/image", generation.image)
		if opts.Database != nil && opts.Blobs != nil {
			videoJobs = &videoRuntime{db: opts.Database, blobs: opts.Blobs, provider: opts.Provider}
			mux.Post("/api/experimental/generate/video", videoJobs.create)
			mux.Get("/api/experimental/generate/video/{id}", videoJobs.get)
		}
		if opts.PromptResolver == nil {
			opts.PromptResolver = opts.Provider
		}
	}
	files := filesystemRoutes{cwd: opts.Cwd, watches: newFileWatches(events)}
	mux.Get("/api/fs/list", files.list)
	mux.Get("/api/fs/find", files.find)
	mux.Get("/api/fs/read", files.read)
	mux.Get("/api/fs/read/*", files.read)
	mux.Post("/api/experimental/fs/write", files.write)
	mux.Post("/api/experimental/fs/watch", files.watch)
	mux.Delete("/api/experimental/fs/watch", files.unwatch)
	terminals := newPTYRoutes(opts.Cwd, events)
	terminals.config = configRoutes
	terminals.cors = opts.CORS
	terminals.stopping = opts.Stopping
	mux.Get("/api/pty", terminals.list)
	mux.Post("/api/pty", terminals.create)
	mux.Get("/api/pty/{ptyID}", terminals.get)
	mux.Put("/api/pty/{ptyID}", terminals.update)
	mux.Delete("/api/pty/{ptyID}", terminals.remove)
	mux.Post("/api/pty/{ptyID}/connect-token", terminals.connectToken)
	mux.Get("/api/pty/{ptyID}/connect", terminals.connect)
	retained := &persistentPTYRoutes{
		owner: opts.PersistentPTY, events: events, cwd: opts.Cwd, cors: opts.CORS,
		stopping: opts.Stopping, tickets: newNativePTYTickets(), current: make(map[string]int64),
	}
	mux.Get("/api/experimental/session/{sessionID}/terminal", retained.list)
	mux.Post("/api/experimental/session/{sessionID}/terminal", retained.create)
	mux.Get("/api/experimental/session/{sessionID}/terminal/read", retained.read)
	mux.Post("/api/experimental/persistent-pty/handoff", retained.handoff)
	mux.Post("/api/experimental/persistent-pty/shutdown", retained.shutdown)
	mux.Get("/api/experimental/persistent-pty/{ptyID}", retained.get)
	mux.Put("/api/experimental/persistent-pty/{ptyID}", retained.update)
	mux.Get("/api/experimental/persistent-pty/{ptyID}/snapshot", retained.snapshot)
	mux.Delete("/api/experimental/persistent-pty/{ptyID}", retained.remove)
	mux.Post("/api/experimental/persistent-pty/{ptyID}/connect-token", retained.connectToken)
	mux.Get("/api/experimental/persistent-pty/{ptyID}/connect", retained.connect)
	writer := sessionWriter{
		cwd: opts.Cwd, version: opts.Version, projects: opts.Projects, sessions: opts.Sessions,
		events: events, mutations: &sync.Mutex{}, config: configRoutes,
	}
	port := 0
	if opts.Address != nil {
		port = opts.Address.Port
	}
	browser := newBrowserTunnel(writer, opts.CORS, port)
	writer.revokeBrowser = browser.revokeSession
	if opts.Plugins != nil {
		opts.Plugins.EnableBrowser(func(ctx context.Context, directory string, owner *pluginbridge.V2Plugin,
			method string, raw json.RawMessage,
		) (any, error) {
			return browser.callback(ctx, directory, owner, method, raw)
		})
	}
	mux.Get(browserTunnelPath, browser.connect)
	if opts.PersistentPTY != nil {
		writer.removeTerminals = retained.removeSessions
	}
	prompts := newPromptRuntime(opts.PromptContext, writer, opts.Transcript, opts.PromptResolver)
	mux.Get("/api/experimental/job", prompts.listJobs)
	if opts.Blobs != nil {
		blobRoutes{store: opts.Blobs, sessions: opts.Sessions}.register(mux)
	}
	mux.Post("/api/experimental/job/{id}/cancel", prompts.cancelJob)
	prompts.snapshotDir = opts.SnapshotDir
	prompts.temporaryDir = realTmp
	writer.removeRuns = prompts.removeSession
	forms := newV2Forms(writer)
	permissions := newPermissionRuntime(writer)
	var shells *v2shell.Manager
	var sessionShell *sessionShellRoutes
	var recoveredShells []v2shell.RecoveredToolShell
	if opts.ShellStateDir != "" {
		shells, err = v2shell.NewManager(opts.ShellStateDir, func(location string, info v2shell.Info) {
			events.publishVolatile("shell.exited", location, struct {
				ID     string         `json:"id"`
				Status v2shell.Status `json:"status"`
				Exit   *int           `json:"exit,omitempty"`
			}{info.ID, info.Status, info.Exit})
		})
		if err != nil {
			return nil, err
		}
		retained.shells = shells
		if opts.PersistentPTY != nil {
			ctx, cancel := context.WithTimeout(prompts.parent, 5*time.Second)
			recoveredShells, err = shells.UsePipeHelper(ctx, opts.PersistentPTY)
			cancel()
			if err != nil {
				return nil, fmt.Errorf("recover retained shells: %w", err)
			}
		}
		sessionShell = newSessionShellRoutes(writer, shells, opts.Stopping)
		mux.Post("/api/session/{sessionID}/shell", sessionShell.execute)
		mux.Put("/api/session/{sessionID}/environment", sessionShell.setEnvironment)
		routes := shellRoutes{config: configRoutes, manager: shells, events: events, cwd: opts.Cwd}
		mux.Get("/api/shell", routes.list)
		mux.Post("/api/shell", routes.create)
		mux.Get("/api/shell/{id}", routes.get)
		mux.Delete("/api/shell/{id}", routes.remove)
		mux.Get("/api/shell/{id}/output", routes.output)
	}
	mux.Get("/api/config", configRoutes.get)
	mux.Get("/api/config/shell", configRoutes.shells)
	mux.Get("/api/experimental/flag", configRoutes.flags)
	mux.Get("/api/experimental/media/{hash}", writer.mediaContent)
	mux.Get("/api/skill", configRoutes.listSkills)
	mux.Get("/api/reference", configRoutes.listReferences)
	mux.Get("/api/experimental/skill/{skillID}/file", configRoutes.skillFile)
	mux.Get("/api/experimental/skill/{skillID}/file/*", configRoutes.skillFile)
	mux.Patch("/api/experimental/config", configRoutes.patch)
	prompts.tools = &promptTools{shells: shells, permissions: permissions, forms: forms, mcp: mcpRuntime, videos: videoJobs,
		ripgrep: findRipgrep(), outputDir: opts.ToolOutputDir}
	if opts.Database != nil && opts.Provider != nil {
		prompts.tools.images = &imageRuntime{db: opts.Database, prompts: prompts, provider: opts.Provider,
			active: make(map[string]context.CancelFunc)}
	}
	if opts.Database != nil && opts.Plugins != nil {
		prompts.codeModeJobs = &codeModeJobs{db: opts.Database, prompts: prompts, active: make(map[string]*codeModeRun)}
	}
	clientMCP := clientMCPRoutes{runtime: mcpRuntime, tickets: terminals.tickets, cors: opts.CORS}
	mux.Get(clientMCPPath, clientMCP.connect)
	mux.Post(clientMCPPath+"/token", clientMCP.token)
	mux.Get("/api/mcp", mcpRuntime.list)
	mux.Get("/api/mcp/resource", mcpRuntime.resources)
	mux.Put("/api/experimental/mcp/{server}", mcpRuntime.change("add"))
	mux.Delete("/api/experimental/mcp/{server}", mcpRuntime.change("remove"))
	mux.Post("/api/experimental/mcp/{server}/connect", mcpRuntime.change("connect"))
	mux.Post("/api/experimental/mcp/{server}/disconnect", mcpRuntime.change("disconnect"))
	writer.removeDecisions = func(sessionID, directory string) {
		forms.sessionDeleted(sessionID, directory)
		permissions.removeSession(sessionID)
		if shells != nil {
			sessionShell.forgetSession(sessionID)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := shells.RemoveSession(ctx, sessionID); err != nil {
				slog.Error("remove shells owned by deleted session", "session", sessionID, "error", err)
			}
		}
	}
	plugins := &pluginRoutes{host: opts.Plugins, cwd: opts.Cwd, config: configRoutes, permissions: permissions, browser: browser}
	prompts.plugins = plugins
	configRoutes.plugins = plugins
	inbox := promptInbox{writer: writer, wake: prompts.wake, wakeSkill: prompts.wakeSkill, plugins: plugins}
	plugins.inbox = inbox
	plugins.events = events
	worktrees.plugins = plugins
	catalog.plugins = plugins
	mux.Get("/api/command", catalog.commands)
	mux.Get("/api/plugin", plugins.list)
	mux.Get("/api/plugin/gui", plugins.gui)
	mux.Post("/api/plugin/check", plugins.checkPackages)
	mux.Post("/api/plugin/update", plugins.updatePackages)
	mux.Post("/api/rpc/{rpcID}/{method}", plugins.rpc)
	var signIns *integrationAttempts
	var oauth *oauthCredentials
	if opts.Credentials != nil {
		credentials := &credentialRoutes{config: configRoutes, store: opts.Credentials, events: events, sources: sources}
		mux.Get("/api/credential", credentials.list)
		mux.Post("/api/credential", credentials.create)
		mux.Patch("/api/credential/{credentialID}", credentials.rename)
		mux.Delete("/api/credential/{credentialID}", credentials.remove)
		mux.Post("/api/credential/{credentialID}/activate", credentials.action(opts.Credentials.Activate))
		if opts.Provider != nil {
			integrations := integrationRoutes{config: configRoutes, cwd: opts.Cwd, provider: opts.Provider, credentials: credentials, plugins: plugins, sources: sources}
			if sources != nil {
				mux.Post(wellKnownPath, integrations.addWellKnown)
			}
			oauth = &oauthCredentials{integrations: integrations, lifetime: prompts.parent}
			opts.Provider.WithOAuthRefresh(oauth.resolve)
			voice := voiceRoutes{oauth: oauth, client: newVoiceClient()}
			mux.Get("/api/experimental/voice/models", voice.models)
			mux.Post("/api/experimental/voice/session", voice.session)
			credentials.revoke = oauth.revoke
			mux.Get("/api/experimental/usage/limits", oauth.usage)
			mux.Get("/api/integration", func(w http.ResponseWriter, r *http.Request) { integrations.read(w, r, false) })
			mux.Get("/api/integration/{integrationID}", func(w http.ResponseWriter, r *http.Request) { integrations.read(w, r, true) })
			mux.Post("/api/integration/{integrationID}/connect/key", integrations.connect("key", "integrationKey"))
			mux.Post("/api/integration/{integrationID}/connect/external", integrations.connect("external", "integrationExternal"))
			signIns = &integrationAttempts{routes: integrations, attempts: make(map[string]*integrationAttempt)}
			path := "/api/integration/{integrationID}/connect/command"
			mux.Post(path, signIns.connectCommand)
			mux.Get(path+"/{attemptID}", signIns.lookup("Command"))
			mux.Delete(path+"/{attemptID}", signIns.lookup("Command"))
			path = "/api/integration/{integrationID}/connect/oauth"
			mux.Post(path, signIns.connectOAuth)
			mux.Get(path+"/{attemptID}", signIns.lookup("OAuth"))
			mux.Delete(path+"/{attemptID}", signIns.lookup("OAuth"))
			mux.Post(path+"/{attemptID}/complete", signIns.completeOAuth)
		}
	}
	search := webSearchRoutes{config: configRoutes, credentials: opts.Credentials, client: websearch.New(), console: oauth}
	mux.Get("/api/websearch/provider", search.serve)
	mux.Post("/api/websearch", search.serve)
	locations := &locationLifecycle{
		cwd: opts.Cwd, config: configRoutes, mcp: mcpRuntime, plugins: plugins, terminals: terminals,
		forms: forms, permissions: permissions, signIns: signIns, prompts: prompts, loaded: make(map[string]*liveLocation),
	}
	mcpRuntime.locations = locations
	vcs := vcsRoutes{cwd: opts.Cwd, projects: opts.Projects, locations: locations, events: events}
	mux.Get("/api/vcs", vcs.get)
	mux.Post("/api/vcs/init", vcs.initRepository)
	mux.Get("/api/vcs/base", vcs.base)
	mux.Get("/api/vcs/branch", vcs.branches)
	mux.Get("/api/vcs/diff", vcs.diff)
	mux.Get("/api/vcs/status", vcs.status)
	mux.Get("/api/debug/location", locations.list)
	mux.Delete("/api/debug/location", locations.evict)
	mux.Post("/api/debug/heap-dump", heapDumpHandler(filepath.Join(filepath.Dir(storage.DefaultPath()), "log")))
	mux.Post("/api/location/reload", locations.reload)
	mux.Post("/api/session/{sessionID}/prompt", inbox.admit)
	mux.Post("/api/session/{sessionID}/generate", prompts.generate)
	mux.Post("/api/session/{sessionID}/compact", prompts.admitCompaction)
	mux.Post("/api/session/{sessionID}/synthetic", inbox.admitSynthetic)
	mux.Post("/api/session/{sessionID}/command", inbox.command)
	mux.Get("/api/session/{sessionID}/inbox", inbox.list)
	mux.Patch("/api/session/{sessionID}/inbox/{inboxID}", inbox.changeDelivery)
	mux.Delete("/api/session/{sessionID}/inbox/{inboxID}", inbox.cancel)
	mux.Post("/api/session/{sessionID}/interrupt", prompts.interrupt)
	mux.Post("/api/session/{sessionID}/background", prompts.background)
	mux.Post("/api/experimental/session/{sessionID}/wait", prompts.waitSession)
	mux.Post("/api/experimental/session/{sessionID}/skill", inbox.activateSkill)
	mux.Get("/api/form", forms.listGlobalForms)
	mux.Get("/api/session/{sessionID}/form", forms.listForms)
	mux.Post("/api/session/{sessionID}/form", forms.createForm)
	mux.Get("/api/session/{sessionID}/form/{formID}", forms.getForm)
	mux.Delete("/api/session/{sessionID}/form/{formID}", forms.cancelForm)
	mux.Post("/api/session/{sessionID}/form/{formID}/reply", forms.replyForm)
	mux.Get("/api/permission/request", permissions.listRequests)
	mux.Get("/api/permission/saved", permissions.listSaved)
	mux.Patch("/api/permission/saved/{id}", permissions.updateSaved)
	mux.Delete("/api/permission/saved/{id}", permissions.removeSaved)
	mux.Get("/api/session/{sessionID}/permission", permissions.list)
	mux.Post("/api/session/{sessionID}/permission", permissions.ask)
	mux.Get("/api/session/{sessionID}/permission/{requestID}", permissions.get)
	mux.Post("/api/session/{sessionID}/permission/{requestID}/reply", permissions.reply)
	mux.Post("/api/session", writer.create)
	migration := &v1Migration{writer: writer}
	mux.Get("/api/experimental/migration/v1", migration.status)
	mux.Post("/api/experimental/session/import", writer.importSession)
	mux.Get("/api/experimental/session/stats", sessionStatsHandler(opts.Sessions))
	if opts.Database != nil {
		(&artifactRoutes{db: opts.Database, writer: writer, console: oauth, plugins: plugins}).register(mux)
	}
	mux.Get("/api/experimental/session/{sessionID}/export", sessionExportHandler(opts.Sessions, opts.Transcript))
	mux.Get("/api/experimental/session/{sessionID}/log", sessionLogHandler(opts.Sessions, opts.Stopping))
	mux.Get("/api/experimental/session/{sessionID}/instructions/entries", writer.listInstructions)
	mux.Put("/api/experimental/session/{sessionID}/instructions/entries/{key}", writer.putInstruction)
	mux.Delete("/api/experimental/session/{sessionID}/instructions/entries/{key}", writer.removeInstruction)
	mux.Get("/api/session", sessionListHandler(opts.Sessions))
	mux.Get("/api/session/active", sessionActiveHandler(opts.Runs, prompts))
	mux.Get("/api/session/{sessionID}", sessionGetHandler(opts.Sessions))
	mux.Patch("/api/session/{sessionID}", writer.update)
	mux.Post("/api/session/{sessionID}/fork", writer.fork)
	mux.Post("/api/session/{sessionID}/agent", writer.selectAgent)
	mux.Post("/api/session/{sessionID}/model", writer.selectModel)
	mux.Post("/api/session/{sessionID}/view", writer.view)
	mux.Post("/api/session/{sessionID}/move", prompts.move)
	mux.Delete("/api/session/{sessionID}", writer.remove)
	reverts := revertRoutes{writer: writer, history: opts.Transcript, prompts: prompts, state: opts.SnapshotDir}
	mux.Post("/api/session/{sessionID}/revert/stage", reverts.stage)
	mux.Delete("/api/session/{sessionID}/revert", reverts.clear)
	mux.Post("/api/session/{sessionID}/revert/commit", reverts.commit)
	mux.Get("/api/session/{sessionID}/diff", sessionDiffHandler(opts.Sessions, opts.Transcript, prompts, opts.SnapshotDir, opts.Cwd))
	mux.Get("/api/session/{sessionID}/context", sessionContextHandler(opts.Transcript))
	mux.Get("/api/session/{sessionID}/message", sessionHistoryHandler(opts.Transcript, prompts))
	mux.Get("/api/session/{sessionID}/message/{messageID}", sessionMessageHandler(opts.Transcript, prompts))
	if err := prompts.recoverShellJobs(recoveredShells, opts.ResumeInterrupted); err != nil {
		return nil, fmt.Errorf("recover shell jobs: %w", err)
	}
	migration.start(opts.PromptContext, opts.V1SessionExports)
	if videoJobs != nil {
		videoJobs.prompts = prompts
		videoJobs.start(prompts.parent)
	}
	prompts.startJobReconciliation()
	if opts.ManagedService && opts.Plugins != nil {
		// The desktop reads the default plugin inventory before it opens a workspace.
		directory := normalizeRequestedDirectory(opts.Cwd)
		release := locations.acquire(directory)
		scope, err := configRoutes.location(directory)
		if err == nil {
			err = plugins.start(directory, scope)
		}
		release()
		if err != nil {
			slog.Warn("activate managed service plugins", "directory", directory, "error", err)
		}
	}
	authConfig := opts.Auth
	httpAPI := authorize(authConfig, locations.middleware(mux))
	// Internal requests use the same router. Add the credential here, after
	// the script has passed its shell permission check and supplied headers.
	prompts.tools.codeModeAPI = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authConfig.Required() {
			r.SetBasicAuth(authConfig.Username, authConfig.Password)
		}
		httpAPI.ServeHTTP(w, r)
	})
	var mobilePush *pushRuntime
	var automations *automationRuntime
	if opts.Database != nil {
		newMachineRuntime(prompts.parent, opts.Database.DB, opts.Auth).register(mux)
		mobilePush = &pushRuntime{
			pushRoutes: pushRoutes{store: push.NewV2Store(opts.Database.DB), sessions: opts.Sessions, events: events},
			prompts:    prompts,
		}
		mobilePush.register(mux)
		mobilePush.start(prompts.parent)
		var database string
		if err := opts.Database.QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&database); err != nil {
			return nil, fmt.Errorf("load automation database path: %w", err)
		}
		automations = &automationRuntime{db: opts.Database.DB, inbox: inbox, prompts: prompts, permissions: permissions, shells: shells}
		if database != "" {
			automations.lockPath = database + ".automation-write"
		}
		automations.register(mux)
		automations.start(prompts.parent)
	}
	if sources != nil {
		sources.start(prompts.parent)
	}
	return &Server{
		Handler: withCORS(withRequestSite(httpAPI, opts.CORS), opts.CORS),
		prompts: prompts, shells: shells,
		sessionShell: sessionShell, terminals: terminals, persistentPTY: opts.PersistentPTY,
		plugins: opts.Plugins, browser: browser, mcp: mcpRuntime, config: configRoutes, fileWatches: files.watches, migration: migration, signIns: signIns, videos: videoJobs, mobilePush: mobilePush, automations: automations, wellKnown: sources,
	}, nil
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
		if isPairingConnect(r) || isTicketedNativePTYConnect(r) || isTicketedPersistentPTYConnect(r) || isTicketedClientMCPConnect(r) ||
			isMachineLinkRequest(r) || isTicketedMachineRead(r, config) || isTicketedBrowserTunnel(r) ||
			config.AuthorizesBasic(r.Header.Get("Authorization"), firstFormValue(r.URL.RawQuery, "auth_token")) || authorizesSessionCookie(config, r) {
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

func writeServiceUnavailable(w http.ResponseWriter, service, message string) {
	writeJSON(w, http.StatusServiceUnavailable, struct {
		apiError
		Service string `json:"service"`
	}{apiError{Tag: "ServiceUnavailableError", Message: message}, service})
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

func writeInvalidField(w http.ResponseWriter, message, field, kind string) {
	writeJSON(w, http.StatusBadRequest, struct {
		apiError
		Field string `json:"field"`
		Kind  string `json:"kind,omitempty"`
	}{apiError: apiError{Tag: "InvalidRequestError", Message: message}, Field: field, Kind: kind})
}

type unexpectedError struct {
	apiError
	Ref string `json:"ref"`
}

func writeUnexpected(w http.ResponseWriter, r *http.Request, err error) {
	writeUnexpectedMessage(w, r, err, "Server failed to handle the request. Check server logs for details.")
}

func writeUnexpectedMessage(w http.ResponseWriter, r *http.Request, err error, message string) {
	var bytes [4]byte
	_, _ = rand.Read(bytes[:])
	ref := "err_" + hex.EncodeToString(bytes[:])
	slog.ErrorContext(r.Context(), "V2 request failed", "ref", ref, "error", err)
	writeJSON(w, http.StatusInternalServerError, unexpectedError{
		apiError: apiError{
			Tag:     "UnknownError",
			Message: message,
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
