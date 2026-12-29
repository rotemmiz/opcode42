package credential

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/rotemmiz/opcode42/internal/filelock"
)

// OAuthExpiring reports whether a known access-token lifetime is within the V2 refresh window.
func OAuthExpiring(expires int64, now time.Time) bool {
	return expires != 0 && expires <= now.Add(5*time.Minute).UnixMilli()
}

// LockRefresh serializes refreshes for a credential across daemons using the same database.
func (s *Store) LockRefresh(ctx context.Context, id string) (func(), error) {
	if s.path == ":memory:" {
		return func() {}, ctx.Err()
	}
	path, err := filepath.EvalSymlinks(s.path)
	if err != nil {
		return nil, err
	}
	directory := path + ".oauth-refresh"
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(id))
	file, err := os.OpenFile(filepath.Join(directory, hex.EncodeToString(digest[:])), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	closeFile := func() { _ = file.Close() }
	if err := filelock.Acquire(ctx, file); err != nil {
		closeFile()
		return nil, err
	}
	return closeFile, nil
}

// ReplaceValue commits a refresh only while the original credential still exists.
func (s *Store) ReplaceValue(ctx context.Context, previous Entry, value json.RawMessage) (bool, error) {
	result, err := s.db.ExecContext(ctx, `
		UPDATE v2_credential SET value = ? WHERE id = ? AND integration_id = ? AND value = ?`,
		string(value), previous.ID, previous.IntegrationID, string(previous.Value))
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}
