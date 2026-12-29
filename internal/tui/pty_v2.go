package tui

import (
	"context"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

type nativePTYOpenedMsg struct {
	client    *openv2.Client
	gen       int
	directory string
	info      openv2.PTYInfo
	conn      *openv2.PTYConn
	err       error
}

type nativePTYFrameMsg struct {
	gen   int
	conn  *openv2.PTYConn
	frame openv2.PTYFrame
	err   error
}

type nativePTYRetryMsg struct {
	gen int
}

type nativePTYWriteMsg struct {
	gen  int
	conn *openv2.PTYConn
	err  error
}

func (m Model) openNativePTY(directory string, cols, rows, gen int) tea.Cmd {
	return func() tea.Msg {
		result := nativePTYOpenedMsg{client: m.native, gen: gen, directory: directory}
		if m.native == nil || m.serverVersion == "" {
			result.err = fmt.Errorf("OpenCode V2 is not connected")
			return result
		}
		result.info, result.err = m.native.CreatePTY(m.ctx, directory, openv2.PTYCreate{CWD: directory})
		if result.err == nil {
			_, result.err = m.native.ResizePTY(m.ctx, directory, result.info.ID, openv2.PTYSize{Rows: rows, Cols: cols})
		}
		if result.err == nil {
			result.conn, result.err = m.native.ConnectPTY(m.ctx, directory, result.info.ID, nil)
		}
		return result
	}
}

func (m Model) reconnectNativePTY() tea.Cmd {
	return func() tea.Msg {
		result := nativePTYOpenedMsg{client: m.native, gen: m.pty.gen, directory: m.pty.directory}
		result.info, result.err = m.native.PTY(m.ctx, result.directory, m.pty.id)
		if result.err == nil && result.info.ExitCode == nil {
			result.conn, result.err = m.native.ConnectPTY(m.ctx, result.directory, m.pty.id, &m.pty.cursor)
		}
		return result
	}
}

func nativePTYReadCmd(ctx context.Context, conn *openv2.PTYConn, gen int) tea.Cmd {
	return func() tea.Msg {
		frame, err := conn.Read(ctx)
		return nativePTYFrameMsg{gen: gen, conn: conn, frame: frame, err: err}
	}
}

func nativePTYDeleteCmd(client *openv2.Client, directory, id string) tea.Cmd {
	if client == nil || id == "" {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = client.DeletePTY(ctx, directory, id)
		return nil
	}
}

func (m Model) nativePTYOpened(msg nativePTYOpenedMsg) (tea.Model, tea.Cmd) {
	if msg.gen != m.pty.gen || msg.client != m.native {
		if msg.conn != nil {
			_ = msg.conn.Close()
		}
		return m, nativePTYDeleteCmd(msg.client, msg.directory, msg.info.ID)
	}
	m.pty.connecting = false
	if msg.info.ID != "" {
		m.pty.id, m.pty.directory = msg.info.ID, msg.directory
	}
	if msg.info.ExitCode != nil {
		m.pty.exitCode = msg.info.ExitCode
		m.pty.focused = false
		return m.rerenderChrome(), nil
	}
	if msg.err != nil {
		m.pty.err = msg.err
		return m.rerenderChrome(), nil
	}
	m.pty.nativeConn = msg.conn
	m.pty.err = nil
	m.pendingPTYRemote = true
	cmd := tea.Batch(nativePTYReadCmd(m.ctx, msg.conn, m.pty.gen), m.flushPTYResize())
	return m.rerenderChrome(), cmd
}

func (m Model) nativePTYFrame(msg nativePTYFrameMsg) (tea.Model, tea.Cmd) {
	if msg.gen != m.pty.gen || msg.conn != m.pty.nativeConn {
		return m, nil
	}
	if msg.err != nil {
		_ = msg.conn.Close()
		m.pty.nativeConn = nil
		m.pty.connecting = true
		m.pty.writes, m.pty.writing = nil, false
		gen := m.pty.gen
		return m.rerenderChrome(), tea.Tick(300*time.Millisecond, func(time.Time) tea.Msg { return nativePTYRetryMsg{gen} })
	}
	if msg.frame.Cursor != nil {
		m.pty.cursor = *msg.frame.Cursor
	}
	if len(msg.frame.Text) > 0 {
		m.pty.cursor += int64(utf16Units(string(msg.frame.Text)))
		if m.pty.term != nil {
			_, _ = m.pty.term.Write(msg.frame.Text)
		}
		m = m.rerenderChrome()
	}
	return m, nativePTYReadCmd(m.ctx, msg.conn, msg.gen)
}

func (m *Model) queueNativePTYInput(input []byte) tea.Cmd {
	if len(m.pty.writes) >= 256 {
		m.status = "Terminal input is backed up"
		return nil
	}
	m.pty.writes = append(m.pty.writes, input)
	return m.flushNativePTYInput()
}

func (m *Model) flushNativePTYInput() tea.Cmd {
	conn := m.pty.nativeConn
	if m.pty.writing || conn == nil || len(m.pty.writes) == 0 {
		return nil
	}
	m.pty.writing = true
	ctx, gen, first := m.ctx, m.pty.gen, m.pty.writes[0]
	return func() tea.Msg {
		return nativePTYWriteMsg{gen: gen, conn: conn, err: conn.Write(ctx, first)}
	}
}
