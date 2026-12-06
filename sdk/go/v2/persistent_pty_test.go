package v2

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"testing"
	"time"
)

func TestPersistentPTYAgainstReleasedServer(t *testing.T) {
	endpoint := os.Getenv("OPCODE42_TUI_FIXTURE_URL")
	if endpoint == "" {
		t.Skip("requires a disposable, digest-verified OpenCode 2.4.5 fixture")
	}
	directory := os.Getenv("OPCODE42_TUI_FIXTURE_DIRECTORY")
	if directory == "" {
		t.Fatal("fixture directory is required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	c, err := New(endpoint, Options{Password: os.Getenv("OPCODE42_TUI_FIXTURE_PASSWORD")})
	if err != nil {
		t.Fatal(err)
	}
	info, err := c.Info(ctx)
	if err != nil || info.Version != "2.4.5" || info.Capabilities == nil || !info.Capabilities.PersistentPTY {
		t.Fatalf("expected the released server with persistent terminal capability: %+v, %v", info, err)
	}

	newSession := func(title string) Session {
		t.Helper()
		row, err := c.CreateSession(ctx, SessionCreate{Title: title, Location: &LocationReference{Directory: directory}})
		if err != nil || row.ID == "" {
			t.Fatalf("create session: %+v, %v", row, err)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = c.DeleteSession(cleanup, row.ID)
		})
		return row
	}
	owner, other := newSession("Go persistent terminal owner"), newSession("Other Go persistent terminal session")
	size := PTYSize{Rows: 24, Cols: 80}
	row, err := c.CreatePersistentPTY(ctx, owner.ID, PersistentPTYCreate{
		Command: "/bin/sh", Args: []string{"-i"}, CWD: directory, Title: "Go persistent terminal fixture",
		Env: map[string]string{"TERM": "dumb", "PS1": ""}, Size: &size,
	})
	if err != nil || row.ID == "" || row.SessionID != owner.ID || row.Size != size || row.Status != "running" {
		t.Fatalf("create persistent terminal: %+v, %v", row, err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = c.DeletePersistentPTY(cleanup, row.ID)
	})
	if terminals, err := c.PersistentPTYs(ctx, owner.ID); err != nil || len(terminals) != 1 || terminals[0].ID != row.ID {
		t.Fatalf("owner list: %+v, %v", terminals, err)
	}
	if terminals, err := c.PersistentPTYs(ctx, other.ID); err != nil || len(terminals) != 0 {
		t.Fatalf("another session's list: %+v, %v", terminals, err)
	}
	attach := func(opts PersistentPTYAttachOptions) *PersistentPTYConn {
		t.Helper()
		opts.SessionID = owner.ID
		conn, err := c.ConnectPersistentPTY(ctx, row.ID, opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	read := func(conn *PersistentPTYConn) PersistentPTYFrame {
		t.Helper()
		frame, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return frame
	}
	write := func(conn *PersistentPTYConn, command string) {
		t.Helper()
		if err := conn.Write(ctx, []byte(command+"\n")); err != nil {
			t.Fatal(err)
		}
	}

	control := attach(PersistentPTYAttachOptions{})
	if control.Attachment().InputProtocol != 1 || control.Attachment().ID == "" || !control.ControlsTerminal() {
		t.Fatalf("controller did not negotiate framed input: %+v", control.Attachment())
	}
	var cursor int64
	for {
		frame := read(control)
		if frame.ReplayComplete != nil {
			cursor = *frame.ReplayComplete
			break
		}
	}
	newSize := PTYSize{Rows: 27, Cols: 103}
	if err := control.Resize(ctx, newSize); err != nil {
		t.Fatal(err)
	}
	for {
		frame := read(control)
		cursor += int64(len(frame.Output))
		if frame.Resized != nil && frame.Resized.PTYSize == newSize {
			break
		}
	}
	readLine := func(conn *PersistentPTYConn, line string) []byte {
		t.Helper()
		var output []byte
		for {
			frame := read(conn)
			if frame.ReplayComplete != nil {
				cursor = *frame.ReplayComplete
			}
			cursor += int64(len(frame.Output))
			output = append(output, frame.Output...)
			if bytes.Contains(append([]byte{'\n'}, output...), []byte("\n"+line+"\r\n")) {
				return output
			}
			if frame.Exited != nil {
				t.Fatalf("shell exited waiting for %q, output %q", line, output)
			}
		}
	}
	write(control, `printf 'SIZE=%s\n' "$(stty size)"`)
	readLine(control, "SIZE=27 103")
	write(control, `printf 'BEFORE=\316\273\360\237\231\202\n'; sleep 2; printf 'AFTER=\316\273\360\237\231\202\n'`)
	readLine(control, "BEFORE=λ🙂")
	if err := control.Close(); err != nil {
		t.Fatal(err)
	}
	lease := control.Attachment().ID
	cut := cursor
	wantTail := cut + int64(len("AFTER=λ🙂\r\n"))
	for {
		detached, err := c.PersistentPTY(ctx, row.ID)
		if err != nil {
			t.Fatal(err)
		}
		if detached.Output.Tail >= wantTail {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("the detached terminal did not produce the replay suffix")
		case <-time.After(50 * time.Millisecond):
		}
	}
	resumed := attach(PersistentPTYAttachOptions{Cursor: cut, AttachmentID: lease})
	if replay := resumed.Attachment().Replay; replay.RequestedOffset != cut || replay.EndOffset < wantTail || replay.Truncated {
		t.Fatalf("unexpected replay range: %+v", replay)
	}
	if output := readLine(resumed, "AFTER=λ🙂"); bytes.Contains(output, []byte("BEFORE=λ🙂\r\n")) {
		t.Fatalf("replay repeated the consumed Unicode output: %q", output)
	}

	if refused, err := c.ConnectPersistentPTY(ctx, row.ID, PersistentPTYAttachOptions{}); err == nil {
		_ = refused.Close()
		t.Fatal("competing controller attached without an explicit takeover")
	} else {
		var attachmentErr *PersistentPTYAttachError
		if !errors.As(err, &attachmentErr) || attachmentErr.Code != 4404 {
			t.Fatalf("competing control outcome: %v", err)
		}
	}
	observer := attach(PersistentPTYAttachOptions{Role: PersistentPTYObserver, Cursor: cursor})
	if observer.ControlsTerminal() || !errors.Is(observer.Write(ctx, []byte("ignored")), ErrPersistentPTYNotController) ||
		!errors.Is(observer.Resize(ctx, newSize), ErrPersistentPTYNotController) {
		t.Fatal("observer can send terminal input")
	}
	takeover := attach(PersistentPTYAttachOptions{Takeover: true, Cursor: cursor})
	if !takeover.ControlsTerminal() {
		t.Fatal("explicit takeover did not obtain the controller lease")
	}
	for {
		frame := read(resumed)
		if frame.Controller == nil || frame.Controller.Generation < takeover.Attachment().Generation {
			continue
		}
		if frame.Controller.AttachmentID == nil || *frame.Controller.AttachmentID != takeover.Attachment().ID ||
			resumed.ControlsTerminal() ||
			!errors.Is(resumed.Write(ctx, []byte("ignored")), ErrPersistentPTYNotController) {
			t.Fatalf("old controller retained the lease: %+v", frame.Controller)
		}
		break
	}
	write(takeover, "exit 7")
	for {
		frame := read(takeover)
		if frame.Exited == nil {
			continue
		}
		if frame.Exited.Code == nil || *frame.Exited.Code != 7 || frame.Exited.FinalOffset < cursor || takeover.ControlsTerminal() {
			t.Fatalf("incorrect exit: %+v", frame.Exited)
		}
		break
	}
	// Released 2.4.5 can remove the terminal record around the exit frame.
	// Check its durable fields whenever they are still retrievable.
	var missing *HTTPError
	for {
		exited, err := c.PersistentPTY(ctx, row.ID)
		if errors.As(err, &missing) && missing.StatusCode == http.StatusNotFound {
			t.Log("Released terminal detail was already absent after the typed exit")
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if exited.Status == "exited" {
			if exited.ExitCode == nil || *exited.ExitCode != 7 || exited.Size != newSize {
				t.Fatalf("durable exit: %+v", exited)
			}
			t.Log("Released terminal detail briefly retained exit code 7")
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("persistent terminal did not exit")
		case <-time.After(50 * time.Millisecond):
		}
	}

	running, err := c.CreatePersistentPTY(ctx, other.ID, PersistentPTYCreate{
		Command: "/bin/sh", Args: []string{"-i"}, Title: "Go persistent terminal removal fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = c.DeletePersistentPTY(cleanup, running.ID)
	})
	if err := c.DeletePersistentPTY(ctx, running.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PersistentPTY(ctx, running.ID); !errors.As(err, &missing) || missing.StatusCode != http.StatusNotFound {
		t.Fatalf("running terminal after removal: %v", err)
	}
	if terminals, err := c.PersistentPTYs(ctx, other.ID); err != nil || len(terminals) != 0 {
		t.Fatalf("session list after removal: %+v, %v", terminals, err)
	}
	t.Log("Verified session ownership, framed input and resize, Unicode byte replay, refused competing control, observer guard, takeover, typed exit and active shell removal")
}
