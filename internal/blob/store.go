// Package blob stores immutable media bytes with independently editable metadata.
package blob

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/media"
	"github.com/rotemmiz/opcode42/internal/storage"
)

// IDPattern matches the V2 blob identifier format.
const IDPattern = `^blob_[0-9a-f]{12}[0-9A-Za-z]{14}$`

// MetadataLimit is the maximum size of encoded JSON blob metadata.
const MetadataLimit = 100 * 1024

var identifier = regexp.MustCompile(IDPattern)
var contentAddress = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidID reports whether id is a V2 blob identifier.
func ValidID(id string) bool { return identifier.MatchString(id) }

// ErrNotFound indicates that the blob or its object file is missing.
var ErrNotFound = errors.New("blob not found")

// UploadError identifies a read failure in the source stream.
type UploadError struct{ Err error }

func (err UploadError) Error() string { return err.Err.Error() }
func (err UploadError) Unwrap() error { return err.Err }

// Store stores blob metadata in SQLite and content-addressed files on disk.
type Store struct {
	database  *storage.DB
	directory string
}

// NewStore binds a blob store to the daemon's existing database and state directory.
func NewStore(db *storage.DB, directory string) *Store {
	return &Store{database: db, directory: directory}
}

// Times contains the blob's creation and last update times in milliseconds.
type Times struct {
	Created int64 `json:"created"`
	Updated int64 `json:"updated"`
}

// Size describes display dimensions when the metadata contains them.
type Size struct {
	Width  int64 `json:"width"`
	Height int64 `json:"height"`
}

// Info is the public blob metadata and its private content address.
type Info struct {
	Type       string          `json:"type"`
	ID         string          `json:"id"`
	SessionID  *string         `json:"sessionID,omitempty"`
	Name       *string         `json:"name,omitempty"`
	MIME       string          `json:"mime"`
	Bytes      int64           `json:"bytes"`
	Metadata   json.RawMessage `json:"metadata,omitempty"`
	Size       *Size           `json:"size,omitempty"`
	DurationMS *int64          `json:"durationMs,omitempty"`
	Time       Times           `json:"time"`
	hash       string
}

// WriteOptions supplies an optional session label, name, and media type hint.
type WriteOptions struct {
	SessionID *string
	Name      *string
	MIME      string
}

// Patch replaces only the metadata fields that were supplied.
type Patch struct {
	Name     *string         `json:"name"`
	Metadata json.RawMessage `json:"metadata"`
}

const columns = "id, session_id, hash, mime, bytes, name, width, height, duration_ms, metadata, time_created, time_updated"

type scanner interface {
	Scan(...any) error
}

func readInfo(row scanner) (Info, error) {
	var result Info
	var width, height *int64
	var metadata []byte
	err := row.Scan(&result.ID, &result.SessionID, &result.hash, &result.MIME, &result.Bytes, &result.Name,
		&width, &height, &result.DurationMS, &metadata, &result.Time.Created, &result.Time.Updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Info{}, ErrNotFound
	}
	if err != nil {
		return Info{}, err
	}
	result.Type = blobType(result.MIME)
	if result.Type != "image" && result.Type != "video" {
		width, height = nil, nil
	}
	if result.Type != "video" && result.Type != "audio" {
		result.DurationMS = nil
	}
	if width != nil && height != nil {
		result.Size = &Size{Width: *width, Height: *height}
	}
	result.Metadata = metadata
	return result, nil
}

func blobType(mime string) string {
	category, _, found := strings.Cut(mime, "/")
	if found && (category == "image" || category == "video" || category == "audio") {
		return category
	}
	return "file"
}

// Get returns the blob metadata even if the object file has been moved.
func (s *Store) Get(ctx context.Context, id string) (Info, error) {
	return readInfo(s.database.QueryRowContext(ctx, "SELECT "+columns+" FROM blob_v2 WHERE id = ?", id))
}

// OpenContent opens an immutable object's file before the caller starts sending its bytes.
func (s *Store) OpenContent(info Info) (*os.File, error) {
	if !contentAddress.MatchString(info.hash) {
		return nil, ErrNotFound
	}
	file, err := os.OpenInRoot(s.directory, info.hash)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return file, err
}

// Update changes the blob's editable fields. An empty patch leaves its timestamp intact.
func (s *Store) Update(ctx context.Context, id string, patch Patch) (Info, error) {
	if patch.Name == nil && len(patch.Metadata) == 0 {
		return s.Get(ctx, id)
	}
	var metadata *string
	if len(patch.Metadata) != 0 {
		raw := string(patch.Metadata)
		metadata = &raw
	}
	return readInfo(s.database.QueryRowContext(ctx, `
		UPDATE blob_v2 SET name = COALESCE(?, name), metadata = COALESCE(?, metadata), time_updated = ?
		WHERE id = ? RETURNING `+columns, patch.Name, metadata, time.Now().UnixMilli(), id))
}

// Write streams a new blob to disk and publishes its row only after the upload is complete.
func (s *Store) Write(ctx context.Context, source io.Reader, opts WriteOptions) (Info, error) {
	result := Info{ID: id.Descending(id.Blob), SessionID: opts.SessionID, Name: opts.Name}
	if err := s.write(ctx, &result, source, opts.MIME); err != nil {
		var upload UploadError
		if errors.As(err, &upload) {
			return Info{}, err
		}
		return Info{}, fmt.Errorf("could not store blob %s: %w", result.ID, err)
	}
	return result, nil
}

func (s *Store) write(ctx context.Context, info *Info, source io.Reader, hint string) error {
	if err := os.MkdirAll(s.directory, 0o700); err != nil {
		return err
	}
	part := filepath.Join(s.directory, info.ID+".part")
	file, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		_ = file.Close()
		_ = os.Remove(part)
	}()
	digest := sha256.New()
	count, err := io.Copy(io.MultiWriter(file, digest), uploadReader{ctx, source})
	if err != nil {
		return err
	}
	var head [64]byte
	n, err := file.ReadAt(head[:], 0)
	if err != nil && err != io.EOF {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	info.hash, info.Bytes = hex.EncodeToString(digest.Sum(nil)), count
	info.MIME = media.DetectType(head[:n])
	if info.MIME == "" {
		info.MIME = hint
		if info.MIME == "" {
			info.MIME = "application/octet-stream"
		}
	}
	info.Type = blobType(info.MIME)
	stamp := time.Now().UnixMilli()
	info.Time = Times{Created: stamp, Updated: stamp}
	return s.publish(ctx, *info, part)
}

type uploadReader struct {
	ctx context.Context
	src io.Reader
}

func (in uploadReader) Read(buffer []byte) (int, error) {
	if err := in.ctx.Err(); err != nil {
		return 0, UploadError{err}
	}
	n, err := in.src.Read(buffer)
	if err != nil && err != io.EOF {
		return n, UploadError{err}
	}
	return n, err
}

func (s *Store) publish(ctx context.Context, info Info, part string) error {
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Acquire the database write lock before publishing or reclaiming shared bytes.
	_, err = tx.ExecContext(ctx, `INSERT INTO blob_v2 (id, session_id, hash, mime, bytes, name, time_created, time_updated)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, info.ID, info.SessionID, info.hash, info.MIME, info.Bytes, info.Name, info.Time.Created, info.Time.Updated)
	if err != nil {
		return err
	}
	if err := os.Rename(part, filepath.Join(s.directory, info.hash)); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		dir, err := os.Open(s.directory)
		if err != nil {
			return err
		}
		defer func() { _ = dir.Close() }()
		if err := dir.Sync(); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Delete removes the row, then reclaims its bytes if no other row refers to them.
func (s *Store) Delete(ctx context.Context, id string) error {
	var hash string
	err := s.database.QueryRowContext(ctx, "DELETE FROM blob_v2 WHERE id = ? RETURNING hash", id).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if contentAddress.MatchString(hash) {
		s.reclaim(hash)
	}
	return nil
}

func (s *Store) reclaim(hash string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := s.database.Conn(ctx)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	// Commit the logical deletion before unlinking, and serialize the reference
	// check with publishers. An interruption can leave extra bytes, never a
	// committed blob whose shared bytes disappeared during its publication.
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), "ROLLBACK") }()
	var found int
	if err := conn.QueryRowContext(ctx, "SELECT 1 FROM blob_v2 WHERE hash = ? LIMIT 1", hash).Scan(&found); errors.Is(err, sql.ErrNoRows) {
		_ = os.Remove(filepath.Join(s.directory, hash))
	}
}
