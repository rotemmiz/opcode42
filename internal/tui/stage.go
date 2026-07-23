package tui

// stage.go — plan 08i §D/E/G: tool stage, cinema, ambient presence, sound.

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
)

// immersiveFlags holds throwaway 08i UX toggles that are not viewState.
type immersiveFlags struct {
	cinema      bool // hide sidebar + widen stream
	stagePinned bool // keep tool stage visible when idle
	sound       bool // BEL on permission/done (default off)
	presence    bool // ambient pulse while streaming
}

// toolStageView renders a one-panel strip for the latest in-flight tool.
func (m Model) toolStageView(width int) string {
	if width < 20 {
		return ""
	}
	st, title, body := m.latestToolStage()
	if st == "" && !m.immersive.stagePinned {
		return ""
	}
	if st == "" {
		st = "idle"
		title = "stage"
		body = "pinned · waiting for tool"
	}
	s := m.styles
	ink := s.On(s.P.BgElev)
	inner := width - 4
	if inner < 8 {
		inner = 8
	}
	head := ink.Section.Render("STAGE") + ink.Space() + ink.Faint.Render(st) +
		ink.Space() + ink.Base.Render(truncate(title, inner/2))
	lines := []string{
		ink.Row(inner, head),
		ink.Row(inner, ink.Faint.Render(truncate(body, inner))),
	}
	return lipgloss.NewStyle().
		Border(lipgloss.NormalBorder()).
		BorderForeground(s.P.BorderSoft).
		BorderBackground(s.P.BgElev).
		Background(s.P.BgElev).
		Padding(0, 1).
		Width(width).
		Render(lipgloss.JoinVertical(lipgloss.Left, lines...))
}

// latestToolStage finds the most recent tool part and summarizes it for the stage.
func (m Model) latestToolStage() (status, title, body string) {
	sid := m.cfg.SessionID
	if sid == "" {
		return "", "", ""
	}
	msgs := m.store.messages[sid]
	for i := len(msgs) - 1; i >= 0; i-- {
		parts := m.store.parts[msgs[i].ID]
		for j := len(parts) - 1; j >= 0; j-- {
			p := parts[j]
			if p.Type != "tool" {
				continue
			}
			st, _ := parseToolState(p.State)
			status = st.Status
			if status == "" {
				status = "unknown"
			}
			title = p.Tool
			if st.Title != "" {
				title = st.Title
			}
			switch strings.ToLower(p.Tool) {
			case "bash", "shell":
				body = firstLine(toolInputString(st, "command"))
				if body == "" {
					body = firstLine(st.Output)
				}
			case "read", "write", "edit":
				body = toolInputString(st, "filePath")
				if body == "" {
					body = firstLine(st.Output)
				}
			default:
				body = firstLine(st.Output)
				if body == "" {
					body = firstLine(st.Error)
				}
			}
			if status != "running" && status != "pending" && !m.immersive.stagePinned {
				return "", "", ""
			}
			return status, title, body
		}
	}
	return "", "", ""
}

func toolInputString(st toolState, key string) string {
	if len(st.Input) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(st.Input, &obj); err != nil {
		return ""
	}
	v, ok := obj[key]
	if !ok {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	default:
		return fmt.Sprint(t)
	}
}

// fireGhostCursor pulses a line in the peek after an edit (plan 08i §D2).
func (m Model) fireGhostCursor(path string, line int) Model {
	if m.noAnim || !m.peek.open || m.peek.path != path || line <= 0 {
		return m
	}
	m.peek.ghostLine = line
	m.peek.ghostAt = time.Now()
	m.peek.lineHint = line
	m.peek.scroll = max(0, line-3)
	return m
}

// maybeBeep emits BEL when sound is enabled (plan 08i §G1).
func (m Model) maybeBeep() {
	if !m.immersive.sound {
		return
	}
	_, _ = os.Stdout.Write([]byte{0x07})
}
