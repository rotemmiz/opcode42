package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// SessionURI is the prefix for a content-addressed session attachment.
const SessionURI = "media:"

// SessionHashPattern accepts the lowercase SHA-256 used in session media URIs.
const SessionHashPattern = "^[0-9a-f]{64}$"

var sessionHash = regexp.MustCompile(SessionHashPattern)

// ValidSessionHash reports whether hash is a valid session media identifier.
func ValidSessionHash(hash string) bool { return sessionHash.MatchString(hash) }

// SessionOwner identifies the transcript or inbox row that keeps media alive.
type SessionOwner struct {
	ID    string
	Inbox bool
}

func (owner SessionOwner) column() string {
	if owner.Inbox {
		return "inbox_id"
	}
	return "message_id"
}

// SessionBlob holds media bytes and the MIME type of their first attachment.
type SessionBlob struct {
	MIME string
	Data []byte
}

type externalizeKey struct{}

// WithSessionExternalization enables deduplicated storage for a mutation.
func WithSessionExternalization(ctx context.Context) context.Context {
	return context.WithValue(ctx, externalizeKey{}, true)
}

// SplitSessionPayload removes inline media from a new record when enabled.
// Only bytes supplied with the record may establish new ownership.
func SplitSessionPayload(ctx context.Context, raw json.RawMessage, kind string) (json.RawMessage, map[string]SessionBlob, error) {
	if ctx.Value(externalizeKey{}) != true {
		return raw, nil, nil
	}
	var blobs map[string]SessionBlob
	out, err := rewriteFiles(raw, kind, func(file map[string]any, tool bool) (bool, error) {
		data, ok := file["data"].(string)
		if tool {
			uri, _ := file["uri"].(string)
			header, body, found := strings.Cut(uri, ",")
			data, ok = body, found && strings.HasPrefix(header, "data:") && strings.HasSuffix(header, ";base64")
		}
		if !ok {
			return false, nil
		}
		rawBytes, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			rawBytes, err = base64.RawStdEncoding.DecodeString(data)
		}
		if err != nil {
			return false, nil
		}
		hashBytes := sha256.Sum256(rawBytes)
		hash := hex.EncodeToString(hashBytes[:])
		if blobs == nil {
			blobs = make(map[string]SessionBlob)
		}
		if _, exists := blobs[hash]; !exists {
			mime, _ := file["mime"].(string)
			blobs[hash] = SessionBlob{MIME: mime, Data: rawBytes}
		}
		delete(file, "data")
		file["uri"] = SessionURI + hash
		return true, nil
	})
	return out, blobs, err
}

// SaveSessionRefs records the bytes and their owning row in the caller's transaction.
func SaveSessionRefs(ctx context.Context, tx *sql.Tx, owner SessionOwner, blobs map[string]SessionBlob, replace bool) error {
	for hash, blob := range blobs {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_v2_media (hash, mime, data) VALUES (?, ?, ?) ON CONFLICT(hash) DO NOTHING`,
			hash, blob.MIME, blob.Data); err != nil {
			return fmt.Errorf("save session media: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_v2_media_ref (hash, `+owner.column()+`) VALUES (?, ?) ON CONFLICT DO NOTHING`,
			hash, owner.ID); err != nil {
			return fmt.Errorf("save session media reference: %w", err)
		}
	}
	if !replace {
		return nil
	}
	hashes := make([]string, 0, len(blobs))
	for hash := range blobs {
		hashes = append(hashes, hash)
	}
	keep, err := json.Marshal(hashes)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		DELETE FROM session_v2_media_ref WHERE `+owner.column()+` = ?
		AND hash NOT IN (SELECT value FROM json_each(?))`, owner.ID, string(keep))
	return err
}

// CopySessionRefs keeps a blob alive for the message copied from another owner.
func CopySessionRefs(ctx context.Context, tx *sql.Tx, from SessionOwner, messageID string) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO session_v2_media_ref (hash, message_id)
		SELECT hash, ? FROM session_v2_media_ref WHERE `+from.column()+` = ?
		ON CONFLICT DO NOTHING`, messageID, from.ID)
	return err
}

// ReadSessionBlob returns only media with an extant transcript or inbox owner.
func ReadSessionBlob(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, hash string, withBytes bool) (SessionBlob, error) {
	var blob SessionBlob
	err := db.QueryRowContext(ctx, `
		SELECT mime, CASE WHEN ? THEN data END FROM session_v2_media WHERE hash = ?
		AND EXISTS (SELECT 1 FROM session_v2_media_ref WHERE hash = ?)`, withBytes, hash, hash).Scan(&blob.MIME, &blob.Data)
	return blob, err
}

// ProjectSessionPayload restores inline data or returns owned refs with their byte sizes.
func ProjectSessionPayload(ctx context.Context, tx *sql.Tx, owner SessionOwner, raw json.RawMessage, kind string, refs bool) (json.RawMessage, error) {
	if !bytes.Contains(raw, []byte(SessionURI)) {
		return raw, nil
	}
	return rewriteFiles(raw, kind, func(file map[string]any, tool bool) (bool, error) {
		uri, _ := file["uri"].(string)
		hash, ok := strings.CutPrefix(uri, SessionURI)
		if !ok || !ValidSessionHash(hash) {
			return false, nil
		}
		var size int64
		var data []byte
		var err error
		query := ` FROM session_v2_media_ref AS ref JOIN session_v2_media AS media USING (hash)
			WHERE ref.` + owner.column() + ` = ? AND ref.hash = ?`
		if refs {
			err = tx.QueryRowContext(ctx, "SELECT length(media.data)"+query, owner.ID, hash).Scan(&size)
		} else {
			err = tx.QueryRowContext(ctx, "SELECT media.data"+query, owner.ID, hash).Scan(&data)
		}
		mime, _ := file["mime"].(string)
		if errors.Is(err, sql.ErrNoRows) {
			label := mime
			if name, ok := file["name"].(string); ok {
				label = name + " (" + mime + ")"
			}
			text := "[media unavailable: " + label + "]"
			if tool {
				clear(file)
				file["type"], file["text"] = "text", text
			} else {
				delete(file, "uri")
				file["mime"], file["data"] = "text/plain", base64.StdEncoding.EncodeToString([]byte(text))
			}
			return true, nil
		}
		if err != nil {
			return false, fmt.Errorf("read session media reference: %w", err)
		}
		if refs {
			if !tool {
				file["bytes"] = size
			}
		} else if tool {
			file["uri"] = "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
		} else {
			delete(file, "uri")
			file["data"] = base64.StdEncoding.EncodeToString(data)
		}
		return !tool || !refs, nil
	})
}

func rewriteFiles(raw json.RawMessage, kind string, rewrite func(map[string]any, bool) (bool, error)) (json.RawMessage, error) {
	if kind != "user" && kind != "assistant" {
		return raw, nil
	}
	if kind == "user" && !bytes.Contains(raw, []byte(`"files"`)) ||
		kind == "assistant" && !bytes.Contains(raw, []byte(`"tool"`)) {
		return raw, nil
	}
	var payload map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&payload); err != nil {
		return nil, err
	}
	changed := false
	apply := func(items []any, tool bool) error {
		for _, value := range items {
			file, _ := value.(map[string]any)
			if file == nil || tool && file["type"] != "file" {
				continue
			}
			updated, err := rewrite(file, tool)
			if err != nil {
				return err
			}
			changed = changed || updated
		}
		return nil
	}
	if kind == "user" {
		files, _ := payload["files"].([]any)
		if err := apply(files, false); err != nil {
			return nil, err
		}
	} else {
		parts, _ := payload["content"].([]any)
		for _, value := range parts {
			part, _ := value.(map[string]any)
			state, _ := part["state"].(map[string]any)
			if part["type"] != "tool" || state["status"] != "completed" && state["status"] != "error" {
				continue
			}
			items, _ := state["content"].([]any)
			if err := apply(items, true); err != nil {
				return nil, err
			}
		}
	}
	if !changed {
		return raw, nil
	}
	return json.Marshal(payload)
}
