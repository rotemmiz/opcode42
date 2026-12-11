package tui

import (
	"bytes"
	"testing"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func TestPersistentPTYKeepsSplitUTF8AndCursorAcrossDetach(t *testing.T) {
	m := NewV2(Config{URL: "http://localhost:4096"})
	m.width, m.height = 90, 30
	m.cfg.SessionID = "ses_owner"
	m.beginPTYPane()
	m.pty.id = "pty_persistent"
	m.pty.persistent = persistentPTYPane{
		owner: m.cfg.SessionID, client: m.native, lease: "previous-lease", role: openv2.PersistentPTYController,
	}
	term := m.pty.term
	output := []byte("λ")
	m.applyPersistentPTYOutput(output[:1])
	if m.pty.cursor != 1 || !bytes.Equal(m.pty.persistent.partial, output[:1]) {
		t.Fatalf("unexpected first decoded fragment: offset=%d partial=%q", m.pty.cursor, m.pty.persistent.partial)
	}

	if cleanup := m.detachPersistentPTYForSession("ses_other"); cleanup != nil || m.pty.open {
		t.Fatal("session navigation must detach without deleting the remote shell")
	}
	if resume := m.nativePersistentPTYResume; resume.id != "pty_persistent" || resume.owner != "ses_owner" || resume.cursor != 1 {
		t.Fatalf("unexpected saved persistent terminal: %+v", resume)
	}
	m.beginPTYPane()
	m.pty.persistent = persistentPTYPane{owner: "ses_other", client: m.native}
	m.restorePersistentPTY()
	if m.pty.id != "" || m.pty.cursor != 0 || m.pty.term == term {
		t.Fatal("another session inherited a persistent terminal")
	}

	m.beginPTYPane()
	m.pty.persistent = persistentPTYPane{owner: "ses_owner", client: m.native}
	m.restorePersistentPTY()
	m.applyPersistentPTYOutput(output[1:])
	if m.pty.term != term || m.pty.cursor != int64(len(output)) || len(m.pty.persistent.partial) != 0 {
		t.Fatalf("resume discarded screen or UTF-8 state at offset %d, partial %q", m.pty.cursor, m.pty.persistent.partial)
	}
	if got := m.pty.term.Cell(0, 0).Char; got != 'λ' {
		t.Fatalf("split rune rendered as %q", got)
	}
}
