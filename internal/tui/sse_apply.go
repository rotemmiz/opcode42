package tui

import (
	"fmt"

	tea "charm.land/bubbletea/v2"

	opcode42client "github.com/rotemmiz/opcode42/sdk/go"
)

// applySSEBatch applies one or more SSE events in a single Update turn and
// issues one rerenderFull — the streaming hot path (plan 08 16ms batch /
// opencode sdk.tsx). A burst of message.part.delta must not pay a full body
// rebuild per token.
func (m Model) applySSEBatch(evs []opcode42client.SSEEvent) (Model, tea.Cmd) {
	if len(evs) == 0 {
		return m, listenCmd(m.stream)
	}

	prevQ := questionID(m.pendingQuestion())
	wasAtTail := m.scroll.AtTail()
	var (
		cmds        []tea.Cmd
		bell        bool
		todoWrite   bool
		lspUpdated  bool
		sessionIdle bool
		autoPermIDs []string
	)

	for _, ev := range evs {
		m.eventCount++
		// Plan 08e §E4: when a local question reply is in flight, defer applying
		// question.replied/rejected for OUR own pending question.
		if m.qBody.replying && (ev.Type == "question.replied" || ev.Type == "question.rejected") {
			var p struct {
				RequestID string `json:"requestID"`
			}
			if m.qBody.requestID != "" && decode(ev.Properties, &p) && p.RequestID == m.qBody.requestID {
				m.qDeferredSSE = ev
				continue
			}
		}
		if ev.Type == "" {
			continue
		}
		if nm, cmd, ok := m.handleTUIControlEvent(ev.Type, ev.Properties); ok {
			m = nm
			if cmd != nil {
				cmds = append(cmds, cmd)
			}
			continue
		}
		m.store = m.store.Reduce(ev)
		if ev.Type == "permission.asked" || ev.Type == "question.asked" {
			bell = true
		}
		if m.tasksOpen && m.cfg.SessionID != "" && isTodoWriteEvent(ev) {
			todoWrite = true
		}
		if ev.Type == "lsp.updated" {
			lspUpdated = true
		}
		if ev.Type == "session.status" && m.cfg.SessionID != "" && isSessionIdleFor(ev, m.cfg.SessionID) {
			sessionIdle = true
		}
		if m.cfg.AutoPermissions && ev.Type == "permission.asked" {
			var p struct {
				ID string `json:"id"`
			}
			if decode(ev.Properties, &p) && p.ID != "" {
				autoPermIDs = append(autoPermIDs, p.ID)
			}
		}
	}

	if wasAtTail {
		m.scroll.ToTail()
	}
	if questionID(m.pendingQuestion()) != prevQ {
		if !m.qBody.replying {
			m = m.resetQuestion()
		}
	}
	m.status = fmt.Sprintf("connected · %d events · %d sessions", m.eventCount, len(m.store.sessions))
	// One full re-render for the whole batch (not per event).
	m = m.rerenderFull()

	cmds = append([]tea.Cmd{listenCmd(m.stream)}, cmds...)
	if bell && m.immersive.sound {
		cmds = append(cmds, bellCmd())
	}
	if sessionIdle && m.immersive.sound {
		cmds = append(cmds, bellCmd())
	}
	if todoWrite {
		cmds = append(cmds, loadTodosCmd(m.ctx, m.client, m.cfg.SessionID))
	}
	if lspUpdated {
		cmds = append(cmds, loadLSPCmd(m.ctx, m.client))
	}
	if sessionIdle {
		cmds = append(cmds, reconcilePendingCmd(m.ctx, m.client))
	}
	if kick := m.maybeKickAnim(); kick != nil {
		cmds = append(cmds, kick)
	}
	for _, id := range autoPermIDs {
		cmds = append(cmds, replyPermissionCmd(m.ctx, m.client, id, "once", ""))
	}
	return m, tea.Batch(cmds...)
}
