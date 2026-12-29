package serverv2

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rotemmiz/opcode42/internal/pty"
	"github.com/rotemmiz/opcode42/internal/ptyhelper"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

// PersistentPTYOwner supplies the listener's private retained-terminal helper.
type PersistentPTYOwner interface {
	Client(context.Context, bool) (*ptyhelper.Client, error)
	PrepareHandoff(context.Context) (*ptyhelper.Handoff, error)
	Shutdown(context.Context) error
	Close()
}

type persistentPTYRoutes struct {
	owner    PersistentPTYOwner
	shells   *v2shell.Manager
	events   *eventFeed
	cwd      string
	cors     []string
	stopping <-chan struct{}
	tickets  *nativePTYTickets

	selectionMu sync.Mutex
	current     map[string]int64
	handoffMu   sync.Mutex
	prepared    *ptyhelper.Handoff
	prepareBy   time.Time
}

type persistentPTYSize struct {
	Rows int `json:"rows"`
	Cols int `json:"cols"`
}

type persistentPTYCursor struct {
	X int `json:"x"`
	Y int `json:"y"`
}

type persistentPTYOutput struct {
	Head int64 `json:"head"`
	Tail int64 `json:"tail"`
}

type persistentPTYWireInfo struct {
	pty.Info
	SessionID         string              `json:"sessionID"`
	UserTitle         *string             `json:"userTitle"`
	ForegroundProcess *string             `json:"foregroundProcess"`
	Size              persistentPTYSize   `json:"size"`
	Output            persistentPTYOutput `json:"output"`
}

const persistentPTYPrefix = "pty_persistent_"

func persistentPTYID(id int64) string {
	return persistentPTYPrefix + strconv.FormatInt(id, 10)
}

func persistentPTYInfo(terminal ptyhelper.Terminal) persistentPTYWireInfo {
	info := pty.Info{
		ID: persistentPTYID(terminal.ID), Title: terminal.PTY.Title,
		Cwd: terminal.Cwd, Status: "exited", Pid: terminal.PID, Args: []string{},
	}
	if len(terminal.Command) > 0 {
		info.Command, info.Args = terminal.Command[0], terminal.Command[1:]
	}
	switch terminal.Lifecycle.Status {
	case "running":
		info.Status = "running"
	case "exited":
		info.ExitCode = terminal.Lifecycle.ExitCode
	}
	return persistentPTYWireInfo{
		Info: info, SessionID: terminal.Group, UserTitle: terminal.PTY.UserTitle,
		ForegroundProcess: terminal.PTY.ForegroundProcess,
		Size:              persistentPTYSize{Rows: terminal.PTY.Rows, Cols: terminal.PTY.Cols},
		Output:            persistentPTYOutput{Head: terminal.OutputHead, Tail: terminal.OutputTail},
	}
}

func (routes *persistentPTYRoutes) client(ctx context.Context, start bool) (*ptyhelper.Client, error) {
	if routes.owner != nil {
		return routes.owner.Client(ctx, start)
	}
	if start {
		return nil, errors.New("opencode-pty helper is unavailable")
	}
	return nil, nil
}

func (routes *persistentPTYRoutes) resolve(ctx context.Context, id string) (*ptyhelper.Client, *ptyhelper.Terminal, error) {
	suffix, prefix := strings.CutPrefix(id, persistentPTYPrefix)
	number, valid := parseQueryInteger(suffix)
	if !prefix || !valid || number < 1 {
		return nil, nil, pty.ErrNotFound
	}
	client, err := routes.client(ctx, false)
	if err != nil {
		return nil, nil, err
	}
	if client == nil {
		return nil, nil, pty.ErrNotFound
	}
	terminal, err := client.FindTerminal(ctx, number)
	if err != nil {
		return nil, nil, err
	}
	if terminal == nil {
		return nil, nil, pty.ErrNotFound
	}
	if terminal.PTY == nil {
		return nil, nil, errors.New("opencode-pty response omitted terminal metadata")
	}
	return client, terminal, nil
}

func writePersistentPTYError(w http.ResponseWriter, id string, err error) {
	if errors.Is(err, pty.ErrNotFound) {
		writeNativePTYNotFound(w, id)
		return
	}
	writeJSON(w, http.StatusServiceUnavailable, struct {
		apiError
		Service string `json:"service"`
	}{apiError{Tag: "ServiceUnavailableError", Message: err.Error()}, "opencode-pty"})
}

func (routes *persistentPTYRoutes) list(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok {
		return
	}
	terminals, err := routes.listTerminals(r.Context(), sessionID)
	if err != nil {
		writePersistentPTYError(w, "", err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[[]persistentPTYWireInfo]{terminals})
}

func (routes *persistentPTYRoutes) listTerminals(ctx context.Context, sessionID string) ([]persistentPTYWireInfo, error) {
	result := []persistentPTYWireInfo{}
	client, err := routes.client(ctx, false)
	if err != nil || client == nil {
		return result, err
	}
	terminals, err := client.ListTerminals(ctx)
	if err != nil {
		return nil, err
	}
	for _, terminal := range terminals {
		if terminal.Group == sessionID && terminal.PTY != nil {
			result = append(result, persistentPTYInfo(terminal))
		}
	}
	return result, nil
}

func (routes *persistentPTYRoutes) create(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	value, ok := readV2Payload(w, r, "persistentPTYCreate")
	if !ok {
		return
	}
	var body struct {
		Command *string            `json:"command"`
		Args    []string           `json:"args"`
		Cwd     *string            `json:"cwd"`
		Title   string             `json:"title"`
		Env     map[string]string  `json:"env"`
		Size    *persistentPTYSize `json:"size"`
	}
	if invalid := decodeSessionWritePayload(value, &body); invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	cwd := "/"
	if body.Cwd != nil {
		cwd = resolveLocationPath(routes.cwd, *body.Cwd)
	}
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		writeJSON(w, http.StatusBadRequest, struct {
			apiError
			Kind  string `json:"kind"`
			Field string `json:"field"`
		}{apiError{Tag: "InvalidRequestError", Message: "cwd is not a directory: " + cwd}, "invalid_cwd", "cwd"})
		return
	}
	size := persistentPTYSize{Rows: 24, Cols: 80}
	if body.Size != nil {
		size = *body.Size
	}
	program := pty.ResolveNativeShell("", false)
	if body.Command != nil {
		program = *body.Command
	}
	client, err := routes.client(r.Context(), true)
	if err != nil {
		writePersistentPTYError(w, "", err)
		return
	}
	terminal, err := client.CreateTerminal(r.Context(), ptyhelper.CreateTerminal{
		Program: program, Args: body.Args, Cwd: cwd, Title: body.Title, Group: sessionID,
		Env: body.Env, Rows: size.Rows, Cols: size.Cols,
	})
	if err != nil {
		writePersistentPTYError(w, "", err)
		return
	}
	if terminal.PTY == nil {
		writePersistentPTYError(w, "", errors.New("opencode-pty response omitted terminal metadata"))
		return
	}
	result := persistentPTYInfo(terminal)
	routes.publishTerminal("persistent-pty.added", result)
	writeJSON(w, http.StatusOK, dataResponse[persistentPTYWireInfo]{result})
}

func (routes *persistentPTYRoutes) get(w http.ResponseWriter, r *http.Request) {
	id, ok := nativePTYPathID(w, r)
	if !ok {
		return
	}
	_, terminal, err := routes.resolve(r.Context(), id)
	if err != nil {
		writePersistentPTYError(w, id, err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[persistentPTYWireInfo]{persistentPTYInfo(*terminal)})
}

func (routes *persistentPTYRoutes) update(w http.ResponseWriter, r *http.Request) {
	id, ok := nativePTYPathID(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	value, ok := readV2Payload(w, r, "persistentPTYUpdate")
	if !ok {
		return
	}
	var body struct {
		Size         *persistentPTYSize `json:"size"`
		AttachmentID *string            `json:"attachmentID"`
	}
	if invalid := decodeSessionWritePayload(value, &body); invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	client, terminal, err := routes.resolve(r.Context(), id)
	if err != nil {
		writePersistentPTYError(w, id, err)
		return
	}
	if body.Size != nil {
		err := client.TerminalCommand(r.Context(), "resize", terminal.ID, map[string]any{
			"cols": body.Size.Cols, "rows": body.Size.Rows, "attachment_id": body.AttachmentID,
		})
		if err != nil {
			writePersistentPTYError(w, id, err)
			return
		}
		routes.selectTerminal(terminal.Group, terminal.ID)
	}
	title, rename := value["title"]
	if rename {
		if err := client.TerminalCommand(r.Context(), "rename", terminal.ID, map[string]any{"title": title}); err != nil {
			writePersistentPTYError(w, id, err)
			return
		}
	}
	if body.Size != nil || rename {
		_, terminal, err = routes.resolve(r.Context(), id)
		if err != nil {
			writePersistentPTYError(w, id, err)
			return
		}
	}
	result := persistentPTYInfo(*terminal)
	if rename {
		routes.publishTerminal("persistent-pty.updated", result)
	}
	writeJSON(w, http.StatusOK, dataResponse[persistentPTYWireInfo]{result})
}

func (routes *persistentPTYRoutes) publishTerminal(kind string, terminal persistentPTYWireInfo) {
	routes.events.publishVolatile(kind, "", struct {
		SessionID string                `json:"sessionID"`
		Terminal  persistentPTYWireInfo `json:"terminal"`
	}{terminal.SessionID, terminal})
}

func (routes *persistentPTYRoutes) selectTerminal(sessionID string, id int64) {
	routes.selectionMu.Lock()
	defer routes.selectionMu.Unlock()
	routes.current[sessionID] = id
}

func (routes *persistentPTYRoutes) clearSelection(sessionID string, id int64) {
	routes.selectionMu.Lock()
	defer routes.selectionMu.Unlock()
	if routes.current[sessionID] == id {
		delete(routes.current, sessionID)
	}
}

func (routes *persistentPTYRoutes) read(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok {
		return
	}
	var lines *int
	value, reason := queryString(r.URL.RawQuery, "lines")
	if reason == "" && value != nil {
		count, valid := parseQueryInteger(*value)
		switch {
		case !valid:
			reason = "Expected an integer"
		case count <= 0:
			reason = "Expected a value greater than 0"
		case count > 65535:
			reason = "Expected a value less than or equal to 65535"
		default:
			rows := int(count)
			lines = &rows
		}
	}
	if reason != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "lines", reason))
		return
	}
	routes.selectionMu.Lock()
	selected := routes.current[sessionID]
	routes.selectionMu.Unlock()
	client, terminal, err := routes.resolve(r.Context(), persistentPTYID(selected))
	if errors.Is(err, pty.ErrNotFound) || (terminal != nil && terminal.Group != sessionID) {
		routes.clearSelection(sessionID, selected)
		writeJSON(w, http.StatusOK, dataResponse[any]{nil})
		return
	}
	if err != nil {
		writePersistentPTYError(w, "", err)
		return
	}
	view, err := client.ReadTerminalRows(r.Context(), selected, lines)
	if err != nil {
		writePersistentPTYError(w, "", err)
		return
	}
	info := persistentPTYInfo(view.Process)
	type screen struct {
		persistentPTYSize
		Text   string              `json:"text"`
		Cursor persistentPTYCursor `json:"cursor"`
	}
	writeJSON(w, http.StatusOK, dataResponse[any]{struct {
		PtyID             string  `json:"ptyID"`
		Title             string  `json:"title"`
		Cwd               string  `json:"cwd"`
		ForegroundProcess *string `json:"foregroundProcess"`
		Screen            screen  `json:"screen"`
	}{info.ID, info.Title, info.Cwd, info.ForegroundProcess,
		screen{info.Size, strings.Join(view.Lines, "\n"), persistentPTYCursor{view.CursorX, view.CursorY}}}})
}

func (routes *persistentPTYRoutes) snapshot(w http.ResponseWriter, r *http.Request) {
	id, ok := nativePTYPathID(w, r)
	if !ok {
		return
	}
	client, terminal, err := routes.resolve(r.Context(), id)
	if err != nil {
		writePersistentPTYError(w, id, err)
		return
	}
	view, err := client.SnapshotTerminal(r.Context(), terminal.ID)
	if err != nil {
		writePersistentPTYError(w, id, err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[any]{struct {
		Info       persistentPTYWireInfo `json:"info"`
		Text       string                `json:"text"`
		Checkpoint []byte                `json:"checkpoint"`
		Cursor     persistentPTYCursor   `json:"cursor"`
	}{persistentPTYInfo(view.Process), view.Text, view.Checkpoint, persistentPTYCursor{view.CursorX, view.CursorY}}})
}

func (routes *persistentPTYRoutes) remove(w http.ResponseWriter, r *http.Request) {
	id, ok := nativePTYPathID(w, r)
	if !ok {
		return
	}
	if err := routes.removeTerminal(r.Context(), id); err != nil {
		writePersistentPTYError(w, id, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (routes *persistentPTYRoutes) removeTerminal(ctx context.Context, id string) error {
	client, terminal, err := routes.resolve(ctx, id)
	if err != nil {
		return err
	}
	return routes.removePersistentPTY(ctx, client, *terminal)
}

func (routes *persistentPTYRoutes) removePersistentPTY(ctx context.Context, client *ptyhelper.Client, terminal ptyhelper.Terminal) error {
	if err := client.TerminalCommand(ctx, "terminate", terminal.ID, nil); err != nil {
		return err
	}
	routes.clearSelection(terminal.Group, terminal.ID)
	routes.events.publishVolatile("persistent-pty.removed", "", struct {
		SessionID string `json:"sessionID"`
		PtyID     string `json:"ptyID"`
	}{terminal.Group, persistentPTYID(terminal.ID)})
	return nil
}

func (routes *persistentPTYRoutes) removeSessions(sessions []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := routes.client(ctx, false)
	if err != nil {
		slog.Warn("read retained PTYs for deleted sessions", "error", err)
		return
	}
	if client == nil {
		return
	}
	terminals, err := client.ListTerminals(ctx)
	if err != nil {
		slog.Warn("list retained PTYs for deleted sessions", "error", err)
		return
	}
	deleted := make(map[string]bool, len(sessions))
	for _, id := range sessions {
		deleted[id] = true
	}
	for _, terminal := range terminals {
		if deleted[terminal.Group] {
			if err := routes.removePersistentPTY(ctx, client, terminal); err != nil {
				slog.Warn("remove retained PTY for deleted session", "session", terminal.Group, "error", err)
			}
		}
	}
}

func (routes *persistentPTYRoutes) handoff(w http.ResponseWriter, r *http.Request) {
	routes.handoffMu.Lock()
	defer routes.handoffMu.Unlock()
	if routes.owner != nil && !time.Now().Before(routes.prepareBy) {
		prepared, err := routes.owner.PrepareHandoff(r.Context())
		if err != nil {
			writePersistentPTYError(w, "", err)
			return
		}
		routes.prepared = prepared
		routes.prepareBy = time.Now().Add(2 * time.Minute)
		if prepared != nil {
			routes.prepareBy = time.UnixMilli(prepared.ExpiresAt)
			if routes.shells != nil {
				routes.shells.PrepareHandoff(routes.prepareBy)
			}
		}
	}
	writeJSON(w, http.StatusOK, struct {
		Handoff *ptyhelper.Handoff `json:"handoff"`
	}{routes.prepared})
}

func (routes *persistentPTYRoutes) shutdown(w http.ResponseWriter, r *http.Request) {
	routes.handoffMu.Lock()
	defer routes.handoffMu.Unlock()
	if routes.owner != nil {
		if err := routes.owner.Shutdown(r.Context()); err != nil {
			writePersistentPTYError(w, "", err)
			return
		}
	}
	routes.prepared, routes.prepareBy = nil, time.Time{}
	if routes.shells != nil {
		routes.shells.PrepareHandoff(time.Time{})
	}
	routes.selectionMu.Lock()
	clear(routes.current)
	routes.selectionMu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}
