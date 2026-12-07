//go:build bench && (darwin || linux)

package bench

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	v2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

const (
	soakPTYTimeout  = 10 * time.Second
	soakPTYMarker   = "opcode42-soak-"
	soakPTYExitCode = 42
)

type soakPTY struct {
	api       *v2.Client
	directory string
	info      v2.PTYInfo
	conn      *v2.PTYConn
	deleted   bool
}

func openSoakPTY(ctx context.Context, api *v2.Client, directory string) (*soakPTY, error) {
	ctx, cancel := context.WithTimeout(ctx, soakPTYTimeout)
	defer cancel()

	// The terminal can echo the input sequence, but only the shell adds the marker prefix.
	script := fmt.Sprintf(`while IFS= read -r sequence; do
	[ "$sequence" != exit ] || exit %d
	printf '%%s%%s\n' '%s' "$sequence"
done`, soakPTYExitCode, soakPTYMarker)
	info, err := api.CreatePTY(ctx, directory, v2.PTYCreate{
		Command: "/bin/sh", Args: []string{"-c", script}, CWD: directory, Title: "Lifecycle soak",
	})
	if err != nil {
		return nil, fmt.Errorf("create soak PTY: %w", err)
	}
	if info.ID == "" {
		return nil, errors.New("create soak PTY: missing ID")
	}
	terminal := &soakPTY{api: api, directory: directory, info: info}
	if info.Status != "running" || info.PID <= 0 || info.CWD != directory {
		err := fmt.Errorf("new soak PTY %s has status %q, PID %d and cwd %q (want %q)",
			info.ID, info.Status, info.PID, info.CWD, directory)
		return nil, errors.Join(err, terminal.close(context.WithoutCancel(ctx)))
	}

	terminal.conn, err = api.ConnectPTY(ctx, directory, info.ID, nil)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("attach soak PTY %s: %w", info.ID, err),
			terminal.close(context.WithoutCancel(ctx)))
	}
	return terminal, nil
}

func (p *soakPTY) probe(ctx context.Context, n int) error {
	ctx, cancel := context.WithTimeout(ctx, soakPTYTimeout)
	defer cancel()

	sequence := strconv.Itoa(n)
	if err := p.conn.Write(ctx, []byte(sequence+"\n")); err != nil {
		return fmt.Errorf("write soak PTY %s probe %d: %w", p.info.ID, n, err)
	}

	const outputBudget = 4096
	marker := soakPTYMarker + sequence
	var pending string
	for received := 0; received < outputBudget; {
		frame, err := p.conn.Read(ctx)
		if err != nil {
			return fmt.Errorf("read soak PTY %s probe %d: %w", p.info.ID, n, err)
		}
		text := frame.Text[:min(len(frame.Text), outputBudget-received)]
		received += len(text)
		pending += string(text)
		for {
			line, rest, complete := strings.Cut(pending, "\n")
			if !complete {
				break
			}
			if strings.TrimSuffix(line, "\r") == marker {
				return nil
			}
			pending = rest
		}
	}
	return fmt.Errorf("soak PTY %s did not emit probe %d marker in the first %d bytes", p.info.ID, n, outputBudget)
}

func (p *soakPTY) finish(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, soakPTYTimeout)
	defer cancel()

	if err := p.conn.Write(ctx, []byte("exit\n")); err != nil {
		return fmt.Errorf("request exit of soak PTY %s: %w", p.info.ID, err)
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		info, err := p.api.PTY(ctx, p.directory, p.info.ID)
		if err != nil {
			return fmt.Errorf("get exit status of soak PTY %s: %w", p.info.ID, err)
		}
		if info.ID != p.info.ID || (info.Status != "running" && info.Status != "exited") {
			return fmt.Errorf("get exit status of soak PTY %s: got ID %q and status %q", p.info.ID, info.ID, info.Status)
		}
		if info.Status == "exited" {
			if info.ExitCode == nil {
				return fmt.Errorf("soak PTY %s exited without an exit code", p.info.ID)
			}
			if *info.ExitCode != soakPTYExitCode {
				return fmt.Errorf("soak PTY %s exited with code %d, want %d", p.info.ID, *info.ExitCode, soakPTYExitCode)
			}
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for soak PTY %s to exit: %w", p.info.ID, ctx.Err())
		case <-ticker.C:
		}
	}

	if err := p.api.DeletePTY(ctx, p.directory, p.info.ID); err != nil {
		return fmt.Errorf("delete exited soak PTY %s: %w", p.info.ID, err)
	}
	_, err := p.api.PTY(ctx, p.directory, p.info.ID)
	if err == nil {
		return fmt.Errorf("soak PTY %s is still present after deletion", p.info.ID)
	}
	if !soakPTYNotFound(err) {
		return fmt.Errorf("verify deletion of soak PTY %s: %w", p.info.ID, err)
	}
	p.deleted = true
	return p.close(ctx)
}

func (p *soakPTY) close(ctx context.Context) error {
	var closeErr error
	if p.conn != nil {
		if err := p.conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			closeErr = fmt.Errorf("close soak PTY %s attachment: %w", p.info.ID, err)
		}
		p.conn = nil
	}
	if !p.deleted {
		ctx, cancel := context.WithTimeout(ctx, soakPTYTimeout)
		defer cancel()
		if err := p.api.DeletePTY(ctx, p.directory, p.info.ID); err != nil && !soakPTYNotFound(err) {
			return errors.Join(closeErr, fmt.Errorf("clean up soak PTY %s: %w", p.info.ID, err))
		}
		p.deleted = true
	}
	return closeErr
}

func soakPTYNotFound(err error) bool {
	var failure *v2.HTTPError
	return errors.As(err, &failure) && failure.StatusCode == http.StatusNotFound && failure.Kind == "PtyNotFoundError"
}
