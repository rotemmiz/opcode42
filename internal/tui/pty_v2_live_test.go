package tui

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func TestNativePTYAgainstReleasedServer(t *testing.T) {
	endpoint := os.Getenv("OPCODE42_TUI_FIXTURE_URL")
	if endpoint == "" {
		t.Skip("pinned release server is launched by capture_tui_bootstrap.py --check-tui-sdk")
	}
	directory := os.Getenv("OPCODE42_TUI_FIXTURE_DIRECTORY")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	client, err := openv2.New(endpoint, openv2.Options{Password: os.Getenv("OPCODE42_TUI_FIXTURE_PASSWORD")})
	if err != nil {
		t.Fatal(err)
	}
	pty, err := client.CreatePTY(ctx, directory, openv2.PTYCreate{
		Command: "/bin/sh", Args: []string{"-i"}, CWD: directory, Title: "native PTY SDK fixture",
		Env: map[string]string{"PS1": "", "TERM": "dumb"},
	})
	if err != nil || pty.ID == "" || pty.CWD != directory || pty.Status != "running" {
		t.Fatalf("created PTY = %+v, %v", pty, err)
	}
	defer func() { _ = client.DeletePTY(ctx, directory, pty.ID) }()
	attach := func(cursor *int64) *openv2.PTYConn {
		t.Helper()
		conn, err := client.ConnectPTY(ctx, directory, pty.ID, cursor)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	conn := attach(nil)
	var cursor int64
	for {
		frame, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if frame.Cursor != nil {
			cursor = *frame.Cursor
			break
		}
	}
	write := func(conn *openv2.PTYConn, command string) {
		t.Helper()
		if err := conn.Write(ctx, []byte(command+"\n")); err != nil {
			t.Fatal(err)
		}
	}
	readUntil := func(conn *openv2.PTYConn, line string) string {
		t.Helper()
		var output strings.Builder
		for {
			frame, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("PTY waiting for %q, saw %q: %v", line, output.String(), err)
			}
			if frame.Cursor != nil {
				cursor = *frame.Cursor
				continue
			}
			cursor += int64(len(utf16.Encode([]rune(string(frame.Text)))))
			output.Write(frame.Text)
			if strings.Contains("\n"+output.String(), "\n"+line+"\r\n") {
				return output.String()
			}
		}
	}
	write(conn, `printf 'PTY %s\n' READY`)
	readUntil(conn, "PTY READY")
	if _, err := client.ResizePTY(ctx, directory, pty.ID, openv2.PTYSize{Rows: 27, Cols: 103}); err != nil {
		t.Fatal(err)
	}
	write(conn, `printf 'SIZE=%s\n' "$(stty size)"`)
	readUntil(conn, "SIZE=27 103")
	write(conn, `printf 'BEFORE=\316\273\360\237\231\202\n'; sleep 1; printf 'AFTER=\316\273\360\237\231\202\n'`)
	readUntil(conn, "BEFORE=λ🙂")
	_ = conn.Close()
	reconnected := attach(&cursor)
	if output := readUntil(reconnected, "AFTER=λ🙂"); strings.Contains("\n"+output, "\nBEFORE=λ🙂\r\n") {
		t.Fatalf("PTY replay duplicated the prefix: %q", output)
	}
	write(reconnected, "exit 7")
	for {
		current, err := client.PTY(ctx, directory, pty.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.ExitCode != nil {
			if *current.ExitCode != 7 {
				t.Fatalf("PTY exit status = %+v", current)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("PTY did not retain its shell exit status")
		case <-time.After(100 * time.Millisecond):
		}
	}
	if err := client.DeletePTY(ctx, directory, pty.ID); err != nil {
		t.Fatal(err)
	}
	var missing *openv2.HTTPError
	if _, err := client.PTY(ctx, directory, pty.ID); !errors.As(err, &missing) || missing.StatusCode != http.StatusNotFound {
		t.Fatalf("PTY after remove = %v", err)
	}
	t.Log("Verified native scoped terminal, grid resize, ticket renewal and non-BMP replay, retained exit 7 and deletion")
}
