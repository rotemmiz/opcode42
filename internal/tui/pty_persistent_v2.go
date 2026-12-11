package tui

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/hinshun/vt10x"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

type persistentPTYPane struct {
	owner      string
	client     *openv2.Client
	conn       *openv2.PersistentPTYConn
	lease      string
	role       openv2.PersistentPTYRole
	partial    []byte
	replaying  bool
	exited     bool
	removing   bool
	retries    int
	remoteSize openv2.PTYSize
}

// The most recently detached pane can reuse its rendered screen and byte
// cursor within this connection. Other shells can still reopen from replay.
type persistentPTYResume struct {
	client  *openv2.Client
	owner   string
	id      string
	lease   string
	role    openv2.PersistentPTYRole
	cursor  int64
	term    vt10x.Terminal
	partial []byte
}

type nativePersistentPTYMessage interface {
	applyNativePersistentPTY(Model) (tea.Model, tea.Cmd)
}

type persistentPTYOpened struct {
	client *openv2.Client
	owner  string
	gen    int
	info   openv2.PersistentPTYInfo
	conn   *openv2.PersistentPTYConn
	err    error
	retry  bool
}

type persistentPTYFrame struct {
	gen   int
	conn  *openv2.PersistentPTYConn
	frame openv2.PersistentPTYFrame
	err   error
}

type persistentPTYRetry struct{ gen int }

type persistentPTYWrite struct {
	gen  int
	conn *openv2.PersistentPTYConn
	size *openv2.PTYSize
	err  error
}

type persistentPTYRemoved struct {
	client *openv2.Client
	gen    int
	err    error
}

func (m Model) openPersistentPTY() (tea.Model, tea.Cmd) {
	switch {
	case !m.nativePersistentPTYAvailable || m.native == nil:
		m.status = "Persistent terminals are unavailable on this connection"
	case m.cfg.SessionID == "":
		m.status = "Open a session to use its persistent terminal"
	case m.pty.open && m.pty.persistent.owner == "":
		m.status = "Close the standard terminal before opening a persistent terminal"
	default:
		if m.pty.persistent.owner == m.cfg.SessionID && (m.pty.connecting || m.pty.persistent.conn != nil && !m.pty.persistent.exited) {
			m.pty.focused = true
			return m.rerenderChrome(), nil
		}
		m.closePTY()
		m.beginPTYPane()
		m.pty.persistent = persistentPTYPane{owner: m.cfg.SessionID, client: m.native}
		m.restorePersistentPTY()
		cmd := m.openPersistentPTYCmd()
		return m.rerenderChrome(), cmd
	}
	return m.rerenderChrome(), nil
}

func (m *Model) restorePersistentPTY() {
	p := &m.pty.persistent
	resume := m.nativePersistentPTYResume
	if resume.client != p.client || resume.owner != p.owner || resume.id == "" || resume.term == nil {
		return
	}
	m.pty.id, m.pty.cursor, m.pty.term = resume.id, resume.cursor, resume.term
	p.lease, p.role, p.partial = resume.lease, resume.role, resume.partial
}

func (m *Model) rememberPersistentPTY() {
	p := &m.pty.persistent
	if m.pty.id == "" || p.exited || p.removing {
		if m.nativePersistentPTYResume.client == p.client && m.nativePersistentPTYResume.id == m.pty.id {
			m.nativePersistentPTYResume = persistentPTYResume{}
		}
		return
	}
	m.nativePersistentPTYResume = persistentPTYResume{
		client: p.client, owner: p.owner, id: m.pty.id, lease: p.lease,
		role: p.role, cursor: m.pty.cursor, term: m.pty.term, partial: p.partial,
	}
}

func (m *Model) detachPersistentPTYForSession(nextSessionID string) tea.Cmd {
	if owner := m.pty.persistent.owner; owner != "" && owner != nextSessionID {
		return m.closePTY()
	}
	return nil
}

func (m Model) detachPersistentPTY() (tea.Model, tea.Cmd) {
	if m.pty.persistent.owner != "" {
		cmd := m.closePTY()
		m.status = "Persistent terminal detached"
		return m.rerenderChrome(), cmd
	}
	return m, nil
}

func (m Model) deletePersistentPTY() (tea.Model, tea.Cmd) {
	p := &m.pty.persistent
	if p.owner == "" || p.owner != m.cfg.SessionID || m.pty.id == "" {
		m.status = "Open the persistent terminal before removing it"
		return m.rerenderChrome(), nil
	}
	if p.removing {
		return m, nil
	}
	p.removing = true
	m.pty.writes, m.pty.writing = nil, false
	client, ctx, id, gen := p.client, m.ctx, m.pty.id, m.pty.gen
	return m.rerenderChrome(), func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		err := client.DeletePersistentPTY(ctx, id)
		if isPersistentPTYGone(err) {
			err = nil
		}
		return persistentPTYRemoved{client: client, gen: gen, err: err}
	}
}

func (msg persistentPTYRemoved) applyNativePersistentPTY(m Model) (tea.Model, tea.Cmd) {
	if m.pty.gen != msg.gen || m.pty.persistent.client != msg.client {
		return m, nil
	}
	if msg.err != nil {
		m.pty.persistent.removing = false
		m.status = "Remove persistent terminal: " + msg.err.Error()
		return m.rerenderChrome(), nil
	}
	cmd := m.closePTY()
	m.status = "Persistent terminal removed"
	return m.rerenderChrome(), cmd
}

func (m Model) takeoverPersistentPTY() (tea.Model, tea.Cmd) {
	p := &m.pty.persistent
	if p.owner == "" || p.owner != m.cfg.SessionID || m.pty.id == "" || p.exited || p.removing {
		m.status = "Open a live persistent terminal before taking control"
		return m.rerenderChrome(), nil
	}
	if p.conn != nil && p.conn.ControlsTerminal() {
		m.pty.focused = true
		return m.rerenderChrome(), nil
	}
	m.ptyGen++
	m.pty.gen = m.ptyGen
	m.resetPersistentPTYConnection()
	p.role, p.lease, p.retries = openv2.PersistentPTYController, "", 0
	m.pty.focused = true
	cmd := m.reattachPersistentPTY(true, false)
	return m.rerenderChrome(), cmd
}

func (m Model) openPersistentPTYCmd() tea.Cmd {
	p := m.pty.persistent
	result := persistentPTYOpened{client: p.client, owner: p.owner, gen: m.pty.gen}
	ctx, wanted, cursor := m.ctx, m.pty.id, m.pty.cursor
	size := boundedPersistentPTYSize(openv2.PTYSize{Rows: m.pty.rows, Cols: m.pty.cols})
	return func() tea.Msg {
		rows, err := p.client.PersistentPTYs(ctx, p.owner)
		if err != nil {
			result.err = err
			return result
		}
		for _, row := range rows {
			if row.Status != "running" {
				continue
			}
			if row.ID == wanted {
				result.info = row
				break
			}
			if result.info.ID == "" {
				result.info = row
			}
		}
		if result.info.ID == "" {
			session, err := p.client.Session(ctx, p.owner)
			if err != nil {
				result.err = err
				return result
			}
			if session.ID != p.owner || session.Location.Directory == "" {
				result.err = openv2.ErrProtocol
				return result
			}
			result.info, result.err = p.client.CreatePersistentPTY(ctx, p.owner, openv2.PersistentPTYCreate{
				CWD: session.Location.Directory, Title: "Terminal", Size: &size,
			})
			if result.err != nil {
				return result
			}
		}
		opts := openv2.PersistentPTYAttachOptions{SessionID: p.owner}
		if result.info.ID == wanted {
			opts.Cursor, opts.AttachmentID, opts.Role = cursor, p.lease, p.role
		}
		result.conn, result.err = connectPersistentPTY(ctx, p.client, result.info.ID, opts)
		return result
	}
}

func connectPersistentPTY(ctx context.Context, client *openv2.Client, id string, opts openv2.PersistentPTYAttachOptions) (*openv2.PersistentPTYConn, error) {
	conn, err := client.ConnectPersistentPTY(ctx, id, opts)
	var refused *openv2.PersistentPTYAttachError
	if !opts.Takeover && opts.Role != openv2.PersistentPTYObserver && errors.As(err, &refused) && refused.Code == 4404 {
		opts.AttachmentID, opts.Role = "", openv2.PersistentPTYObserver
		return client.ConnectPersistentPTY(ctx, id, opts)
	}
	return conn, err
}

func (m Model) reattachPersistentPTY(takeover, retry bool) tea.Cmd {
	p := m.pty.persistent
	ctx, id, cursor := m.ctx, m.pty.id, m.pty.cursor
	result := persistentPTYOpened{client: p.client, owner: p.owner, gen: m.pty.gen, retry: retry}
	return func() tea.Msg {
		result.info, result.err = p.client.PersistentPTY(ctx, id)
		if result.err != nil || result.info.Status == "exited" {
			return result
		}
		result.conn, result.err = connectPersistentPTY(ctx, p.client, id, openv2.PersistentPTYAttachOptions{
			AttachmentID: p.lease, SessionID: p.owner, Role: p.role, Cursor: cursor, Takeover: takeover,
		})
		return result
	}
}

func (msg persistentPTYOpened) applyNativePersistentPTY(m Model) (tea.Model, tea.Cmd) {
	p := &m.pty.persistent
	if msg.gen != m.pty.gen || msg.client != m.native || p.owner != msg.owner || m.cfg.SessionID != msg.owner {
		if msg.conn != nil {
			_ = msg.conn.Close()
		}
		return m, nil
	}
	m.pty.connecting = false
	if msg.info.ID != "" && msg.info.ID != m.pty.id {
		m.pty.id, m.pty.cursor = msg.info.ID, 0
		p.partial = nil
		m.pty.term = vt10x.New(vt10x.WithSize(m.pty.cols, m.pty.rows))
	}
	if msg.err != nil {
		if msg.retry && !isPersistentPTYGone(msg.err) && p.retries < 3 {
			cmd := m.schedulePersistentPTYRetry()
			return m.rerenderChrome(), cmd
		}
		m.pty.err = msg.err
		m.pty.focused = false
		return m.rerenderChrome(), nil
	}
	if msg.info.Status == "exited" {
		p.exited, m.pty.exitCode, m.pty.focused = true, msg.info.ExitCode, false
		return m.rerenderChrome(), nil
	}
	p.conn, p.replaying, p.retries = msg.conn, true, 0
	attachment := msg.conn.Attachment()
	p.lease, p.role, p.remoteSize = attachment.ID, attachment.Role, attachment.Info.Size
	m.pty.err = nil
	start := min(attachment.Replay.EndOffset, max(attachment.Replay.AvailableOffset, attachment.Replay.RequestedOffset))
	if attachment.Replay.Truncated || start != m.pty.cursor {
		m.replacePersistentPTYScreen(attachment.Info.Size, nil)
		p.partial = nil
		m.pty.cursor = start
	} else {
		size := boundedPersistentPTYSize(attachment.Info.Size)
		m.pty.term.Resize(size.Cols, size.Rows)
	}
	m.pendingPTYRemote = true
	return m.rerenderChrome(), readPersistentPTYCmd(m.ctx, msg.conn, msg.gen)
}

func isPersistentPTYGone(err error) bool {
	var failure *openv2.HTTPError
	return errors.As(err, &failure) && failure.StatusCode == http.StatusNotFound
}

func readPersistentPTYCmd(ctx context.Context, conn *openv2.PersistentPTYConn, gen int) tea.Cmd {
	return func() tea.Msg {
		frame, err := conn.Read(ctx)
		return persistentPTYFrame{gen: gen, conn: conn, frame: frame, err: err}
	}
}

func (msg persistentPTYFrame) applyNativePersistentPTY(m Model) (tea.Model, tea.Cmd) {
	p := &m.pty.persistent
	if msg.gen != m.pty.gen || msg.conn != p.conn {
		return m, nil
	}
	if msg.err != nil {
		m.resetPersistentPTYConnection()
		if p.exited || p.removing {
			m.pty.connecting = false
			return m.rerenderChrome(), nil
		}
		cmd := m.schedulePersistentPTYRetry()
		return m.rerenderChrome(), cmd
	}
	var resize tea.Cmd
	switch {
	case len(msg.frame.Output) != 0:
		m.applyPersistentPTYOutput(msg.frame.Output)
	case msg.frame.ReplayComplete != nil:
		m.pty.cursor = *msg.frame.ReplayComplete
		p.replaying = false
		resize = m.flushPersistentPTYResize()
	case msg.frame.Resized != nil:
		p.remoteSize = msg.frame.Resized.PTYSize
		m.replacePersistentPTYScreen(p.remoteSize, msg.frame.Resized.Checkpoint)
	case msg.frame.Controller != nil && p.role == openv2.PersistentPTYController && !msg.conn.ControlsTerminal():
		m.resetPersistentPTYConnection()
		p.role, p.lease = openv2.PersistentPTYObserver, ""
		if p.removing {
			m.pty.connecting = false
			return m.rerenderChrome(), nil
		}
		return m.rerenderChrome(), m.reattachPersistentPTY(false, true)
	case msg.frame.Exited != nil:
		p.exited, m.pty.exitCode, m.pty.focused = true, msg.frame.Exited.Code, false
		m.pty.writes, m.pty.writing = nil, false
	}
	return m.rerenderChrome(), tea.Batch(readPersistentPTYCmd(m.ctx, msg.conn, msg.gen), resize)
}

func (m *Model) resetPersistentPTYConnection() {
	p := &m.pty.persistent
	if p.conn != nil {
		_ = p.conn.Close()
	}
	p.conn, p.replaying = nil, false
	m.pty.connecting, m.pty.resizing = true, false
	m.pty.writes, m.pty.writing = nil, false
}

func (m *Model) schedulePersistentPTYRetry() tea.Cmd {
	m.pty.connecting = true
	m.pty.persistent.retries++
	gen := m.pty.gen
	delay := time.Duration(m.pty.persistent.retries) * 250 * time.Millisecond
	return tea.Tick(delay, func(time.Time) tea.Msg { return persistentPTYRetry{gen: gen} })
}

func (msg persistentPTYRetry) applyNativePersistentPTY(m Model) (tea.Model, tea.Cmd) {
	p := m.pty.persistent
	if m.pty.gen == msg.gen && m.pty.connecting && p.conn == nil && !p.removing && !p.exited {
		return m, m.reattachPersistentPTY(false, true)
	}
	return m, nil
}

func boundedPersistentPTYSize(size openv2.PTYSize) openv2.PTYSize {
	return openv2.PTYSize{
		Cols: min(1024, max(1, size.Cols)),
		Rows: min(256, max(1, size.Rows)),
	}
}

func (m *Model) replacePersistentPTYScreen(size openv2.PTYSize, checkpoint []byte) {
	size = boundedPersistentPTYSize(size)
	m.pty.term = vt10x.New(vt10x.WithSize(size.Cols, size.Rows))
	if len(checkpoint) != 0 {
		_, _ = m.pty.term.Write(checkpoint)
	}
}

// vt10x.Write parses each slice independently. Retain an incomplete UTF-8
// suffix across binary frames and detaches, while counting the original bytes.
func (m *Model) applyPersistentPTYOutput(output []byte) {
	p := &m.pty.persistent
	m.pty.cursor += int64(len(output))
	data := output
	if len(p.partial) != 0 {
		data = append(p.partial, data...)
	}
	length := 0
	for length < len(data) && utf8.FullRune(data[length:]) {
		_, width := utf8.DecodeRune(data[length:])
		length += width
	}
	_, _ = m.pty.term.Write(data[:length])
	p.partial = append([]byte(nil), data[length:]...)
}

func (m *Model) queuePersistentPTYInput(input []byte) tea.Cmd {
	p := m.pty.persistent
	if len(input) == 0 || p.conn == nil || p.replaying || p.exited || p.removing || !p.conn.ControlsTerminal() {
		return nil
	}
	if len(m.pty.writes) >= 256 {
		m.status = "Terminal input is backed up"
		return nil
	}
	m.pty.writes = append(m.pty.writes, input)
	return m.flushPersistentPTYInput()
}

func (m *Model) flushPersistentPTYInput() tea.Cmd {
	conn := m.pty.persistent.conn
	if m.pty.writing || m.pty.resizing || conn == nil || len(m.pty.writes) == 0 || !conn.ControlsTerminal() {
		return nil
	}
	m.pty.writing = true
	ctx, gen, first := m.ctx, m.pty.gen, m.pty.writes[0]
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return persistentPTYWrite{gen: gen, conn: conn, err: conn.Write(ctx, first)}
	}
}

func (m *Model) flushPersistentPTYResize() tea.Cmd {
	p := m.pty.persistent
	if !m.pendingPTYRemote || m.resizePending || m.pty.resizing || m.pty.writing || p.replaying ||
		p.conn == nil || p.exited || p.removing || !p.conn.ControlsTerminal() {
		return nil
	}
	m.pendingPTYRemote = false
	size := boundedPersistentPTYSize(openv2.PTYSize{Rows: m.pty.rows, Cols: m.pty.cols})
	if size == p.remoteSize {
		return nil
	}
	m.pty.resizing = true
	ctx, gen := m.ctx, m.pty.gen
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return persistentPTYWrite{gen: gen, conn: p.conn, size: &size, err: p.conn.Resize(ctx, size)}
	}
}

func (msg persistentPTYWrite) applyNativePersistentPTY(m Model) (tea.Model, tea.Cmd) {
	if msg.gen != m.pty.gen || msg.conn != m.pty.persistent.conn {
		return m, nil
	}
	if msg.size != nil {
		m.pty.resizing = false
		if msg.err == nil {
			m.pty.persistent.remoteSize = *msg.size
		}
	} else {
		m.pty.writing = false
		if len(m.pty.writes) > 0 {
			m.pty.writes = m.pty.writes[1:]
		}
	}
	if msg.err != nil {
		m.pty.writes = nil
		if !errors.Is(msg.err, openv2.ErrPersistentPTYNotController) {
			m.status = "Persistent terminal: " + msg.err.Error()
		}
		return m.rerenderChrome(), nil
	}
	if cmd := m.flushPersistentPTYResize(); cmd != nil {
		return m, cmd
	}
	cmd := m.flushPersistentPTYInput()
	return m, cmd
}

func (m Model) persistentPTYPaneView(width int) string {
	p := m.pty.persistent
	title := "persistent terminal"
	switch {
	case p.removing:
		title += " · removing"
	case p.exited && m.pty.exitCode != nil:
		title += " · shell exited " + strconv.Itoa(*m.pty.exitCode)
	case p.exited:
		title += " · shell exited"
	case m.pty.connecting:
		title += " · connecting…"
	case p.replaying:
		title += " · replaying…"
	case p.conn != nil && p.conn.ControlsTerminal():
		title += " · controller"
	case p.conn != nil:
		title += " · observer"
	}
	if m.pty.focused {
		title += " ⌨"
	} else {
		title += " · Ctrl+] to detach"
	}
	bar := lipgloss.NewStyle().Foreground(m.styles.P.Purple).Render("▌ " + title)
	if m.pty.err != nil {
		bar += " " + m.styles.Faint.Render(m.pty.err.Error())
	}
	return lipgloss.JoinVertical(lipgloss.Left, bar, m.renderGrid(width))
}
