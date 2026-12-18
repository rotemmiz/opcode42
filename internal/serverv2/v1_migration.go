package serverv2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync/atomic"

	"github.com/rotemmiz/opcode42/internal/session"
)

type v1MigrationStatus struct {
	Status   string               `json:"status"`
	Progress *v1MigrationProgress `json:"progress,omitempty"`
	Error    string               `json:"error,omitempty"`
}

type v1MigrationProgress struct {
	Label       string `json:"label"`
	Numerator   *int64 `json:"numerator,omitempty"`
	Denominator *int64 `json:"denominator,omitempty"`
}

type v1ExportStep struct {
	checkpoint session.V1ExportCheckpoint
	nextOffset int64
	location   *sessionProjectCache
}

type v1Migration struct {
	writer sessionWriter
	state  atomic.Pointer[v1MigrationStatus]
	cancel context.CancelFunc
	done   chan struct{}
}

func (m *v1Migration) status(w http.ResponseWriter, r *http.Request) {
	state := m.state.Load()
	if state == nil {
		pending, err := m.writer.sessions.V1ExportImportPending(r.Context())
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		state = &v1MigrationStatus{Status: "completed"}
		if pending {
			state.Status = "required"
		}
	}
	writeJSON(w, http.StatusOK, state)
}

func (m *v1Migration) start(ctx context.Context, path string) {
	if path == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, m.cancel = context.WithCancel(ctx)
	m.done = make(chan struct{})
	m.state.Store(&v1MigrationStatus{Status: "running", Progress: &v1MigrationProgress{Label: "Migrating sessions"}})
	go func() {
		defer close(m.done)
		if err := m.run(ctx, path); err != nil {
			if ctx.Err() == nil {
				slog.Error("V1 migration failed", "error", err)
				m.state.Store(&v1MigrationStatus{Status: "error", Error: err.Error()})
			}
			return
		}
		m.state.Store(&v1MigrationStatus{Status: "completed"})
	}()
}

func (m *v1Migration) close(ctx context.Context) error {
	if m.cancel == nil {
		return nil
	}
	m.cancel()
	select {
	case <-m.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *v1Migration) run(ctx context.Context, path string) error {
	initial, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !initial.Mode().IsRegular() {
		return errors.New("V1 session exports must be a regular file")
	}
	source, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	digest, total, err := inspectV1Exports(ctx, source)
	if err != nil {
		return err
	}
	if err := checkV1ExportSource(source, initial); err != nil {
		return err
	}
	progress, err := m.writer.sessions.V1ExportImport(ctx, digest, total)
	if err != nil {
		return err
	}
	start := progress.Offset
	if _, err := source.Seek(start, io.SeekStart); err != nil {
		return err
	}
	decoder := json.NewDecoder(source)
	var raw json.RawMessage
	var location sessionProjectCache
	for progress.Imported < total {
		m.state.Store(&v1MigrationStatus{Status: "running", Progress: &v1MigrationProgress{
			Label: "Migrating sessions", Numerator: new(progress.Imported), Denominator: &total,
		}})
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := decoder.Decode(&raw); err != nil {
			return fmt.Errorf("read session export %d: %w", progress.Imported+1, err)
		}
		if err := checkV1ExportSource(source, initial); err != nil {
			return err
		}
		payload, invalid, err := decodeImportPayload(bytes.NewReader(raw))
		if invalid != nil {
			err = invalid
		}
		step := v1ExportStep{checkpoint: progress, nextOffset: start + decoder.InputOffset(), location: &location}
		if err == nil {
			_, err = m.writer.importPayload(ctx, payload, &step)
		}
		if err != nil {
			return fmt.Errorf("import session export %d: %w", progress.Imported+1, err)
		}
		progress.Imported++
		progress.Offset = step.nextOffset
	}
	return nil
}

func inspectV1Exports(ctx context.Context, r io.Reader) (string, int64, error) {
	hash := sha256.New()
	decoder := json.NewDecoder(io.TeeReader(r, hash))
	var raw json.RawMessage
	for count := int64(0); ; count++ {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		err := decoder.Decode(&raw)
		if errors.Is(err, io.EOF) {
			return fmt.Sprintf("%x", hash.Sum(nil)), count, nil
		}
		if err != nil {
			return "", 0, fmt.Errorf("read session export %d: %w", count+1, err)
		}
	}
}

func checkV1ExportSource(source *os.File, initial os.FileInfo) error {
	current, err := source.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(initial, current) || initial.Size() != current.Size() || !initial.ModTime().Equal(current.ModTime()) {
		return errors.New("V1 session export file changed during import")
	}
	return nil
}
