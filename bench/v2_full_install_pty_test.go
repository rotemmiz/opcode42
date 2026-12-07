//go:build bench && (darwin || linux)

package bench

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	v2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

type fullInstallPersistentPTY struct {
	api  *v2.Client
	info v2.PersistentPTYInfo
	conn *v2.PersistentPTYConn
}

func openFullInstallPersistentPTY(ctx context.Context, api *v2.Client, sessionID, dir string) (*fullInstallPersistentPTY, error) {
	ctx, cancel := context.WithTimeout(ctx, soakPTYTimeout)
	defer cancel()

	const script = `while IFS= read -r sequence; do
	printf 'opcode42-persistent-%s\n' "$sequence"
done`
	info, err := api.CreatePersistentPTY(ctx, sessionID, v2.PersistentPTYCreate{
		Command: "/bin/sh", Args: []string{"-c", script}, CWD: dir, Title: "Full-install benchmark",
		Size: &v2.PTYSize{Cols: 100, Rows: 30},
	})
	if err != nil {
		return nil, fmt.Errorf("create persistent PTY: %w", err)
	}
	terminal := &fullInstallPersistentPTY{api: api, info: info}
	if info.CWD != dir || info.SessionID != sessionID || info.Status != "running" || info.PID <= 0 {
		err := fmt.Errorf("unexpected persistent PTY scope or process: %+v", info)
		return terminal, err
	}
	terminal.conn, err = api.ConnectPersistentPTY(ctx, info.ID, v2.PersistentPTYAttachOptions{
		SessionID: sessionID, Role: v2.PersistentPTYController,
	})
	if err != nil {
		return terminal, fmt.Errorf("attach persistent PTY: %w", err)
	}
	if !terminal.conn.ControlsTerminal() || terminal.conn.Attachment().Info.PID != info.PID {
		return terminal, errors.New("persistent PTY attachment does not control the created shell")
	}
	return terminal, nil
}

func (p *fullInstallPersistentPTY) probe(ctx context.Context, sequence int) error {
	ctx, cancel := context.WithTimeout(ctx, soakPTYTimeout)
	defer cancel()
	value := strconv.Itoa(sequence)
	if err := p.conn.Write(ctx, []byte(value+"\n")); err != nil {
		return fmt.Errorf("write persistent PTY %s probe: %w", p.info.ID, err)
	}
	const outputBudget = 8192
	var pending string
	for received := 0; received < outputBudget; {
		frame, err := p.conn.Read(ctx)
		if err != nil {
			return fmt.Errorf("read persistent PTY %s probe: %w", p.info.ID, err)
		}
		if frame.Exited != nil {
			return fmt.Errorf("persistent PTY %s exited during probe", p.info.ID)
		}
		data := frame.Output[:min(len(frame.Output), outputBudget-received)]
		received += len(data)
		pending += string(data)
		for {
			line, rest, complete := strings.Cut(pending, "\n")
			if !complete {
				break
			}
			if strings.TrimSuffix(line, "\r") == "opcode42-persistent-"+value {
				return nil
			}
			pending = rest
		}
	}
	return fmt.Errorf("persistent PTY %s did not emit probe %d", p.info.ID, sequence)
}

func (p *fullInstallPersistentPTY) cleanup(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, soakPTYTimeout)
	defer cancel()
	var closeErr error
	if p.conn != nil {
		closeErr = p.conn.Close()
	}
	deleteErr := p.api.DeletePersistentPTY(ctx, p.info.ID)
	if deleteErr != nil && !soakPTYNotFound(deleteErr) {
		return errors.Join(closeErr, fmt.Errorf("delete persistent PTY %s: %w", p.info.ID, deleteErr))
	}
	_, err := p.api.PersistentPTY(ctx, p.info.ID)
	if !soakPTYNotFound(err) {
		return errors.Join(closeErr, fmt.Errorf("persistent PTY %s deletion returned unexpected result: %v", p.info.ID, err))
	}
	rows, err := p.api.PersistentPTYs(ctx, p.info.SessionID)
	if err != nil {
		return errors.Join(closeErr, err)
	}
	if slices.ContainsFunc(rows, func(row v2.PersistentPTYInfo) bool { return row.ID == p.info.ID }) {
		return errors.Join(closeErr, fmt.Errorf("persistent PTY %s is still listed in its session", p.info.ID))
	}
	return closeErr
}
