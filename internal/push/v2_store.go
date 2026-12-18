// Package push manages encrypted OpenCode V2 phone notifications.
package push

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"slices"
	"time"
)

// ErrNotFound identifies an absent push device.
var ErrNotFound = errors.New("push: device not found")

// V2Store owns the callback registrations and notification state for OpenCode phones.
type V2Store struct{ db *sql.DB }

// NewV2Store uses the daemon's private database.
func NewV2Store(db *sql.DB) *V2Store { return &V2Store{db: db} }

// V2Invalid is an invalid push setting or registration.
type V2Invalid string

func (err V2Invalid) Error() string { return string(err) }

const invalidV2Key V2Invalid = "publicKey must be a base64 uncompressed P-256 public key"

// V2Bell overrides notification delivery for one session.
type V2Bell struct {
	Level string `json:"level"`
	Until *int64 `json:"until,omitempty"`
}

// V2Settings controls the server-wide pause.
type V2Settings struct {
	Paused bool   `json:"paused"`
	Until  *int64 `json:"until,omitempty"`
}

// V2DeviceSettings controls the phone's default delivery level.
type V2DeviceSettings struct {
	Default string `json:"default"`
}

// V2DevicePatch applies the settings explicitly supplied by the phone.
type V2DevicePatch struct {
	Paused   *bool             `json:"paused"`
	Settings *V2DeviceSettings `json:"settings"`
}

// V2Registration renews a phone's encrypted callback.
type V2Registration struct {
	CallbackURL string            `json:"callbackURL"`
	PublicKey   string            `json:"publicKey"`
	Name        string            `json:"name"`
	Platform    string            `json:"platform"`
	ExpiresAt   int64             `json:"expiresAt"`
	Settings    *V2DeviceSettings `json:"settings"`
}

// V2Device is the phone's public settings and registration timestamps.
type V2Device struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Platform  string            `json:"platform"`
	ExpiresAt int64             `json:"expiresAt"`
	Settings  V2DeviceSettings  `json:"settings"`
	Paused    bool              `json:"paused"`
	Sessions  map[string]V2Bell `json:"sessions"`
	Time      struct {
		Created int64 `json:"created"`
		Updated int64 `json:"updated"`
	} `json:"time"`
}

type v2Phone struct {
	V2Device
	CallbackURL string
	PhoneKey    string
	ServerKey   string
	Secret      []byte
}

// V2Info is the notification settings visible to clients.
type V2Info struct {
	Settings V2Settings        `json:"settings"`
	Devices  []V2Device        `json:"devices"`
	Sessions map[string]V2Bell `json:"sessions"`
}

type v2Targets struct {
	settings V2Settings
	phones   map[string]v2Phone
	sessions map[string]V2Bell
}

// Register keeps delivery preferences and the current key on a same-key renewal.
func (store *V2Store) Register(ctx context.Context, id string, input V2Registration) (string, error) {
	callback, err := url.Parse(input.CallbackURL)
	if err != nil || callback.Scheme != "https" || callback.Hostname() == "" || callback.User != nil {
		return "", V2Invalid("callbackURL must be an https URL with no username or password")
	}
	return pushTx(ctx, store.db, func(tx *sql.Tx) (string, error) {
		now := time.Now().UnixMilli()
		if input.ExpiresAt <= now {
			return "", V2Invalid("expiresAt must be in the future")
		}
		phone, err := readPushValue[v2Phone](ctx, tx, "device", id)
		if err != nil {
			return "", err
		}
		if phone.ExpiresAt <= now {
			phone = v2Phone{}
			phone.ID, phone.Sessions = id, make(map[string]V2Bell)
			phone.Time.Created = now
			phone.Settings.Default = "all"
		}
		if phone.PhoneKey != input.PublicKey || phone.ServerKey == "" {
			phone.ServerKey, phone.Secret, err = agreeV2(id, input.PublicKey)
			if err != nil {
				return "", err
			}
			phone.PhoneKey = input.PublicKey
		}
		phone.CallbackURL, phone.Name, phone.Platform = input.CallbackURL, input.Name, input.Platform
		phone.ExpiresAt, phone.Time.Updated = input.ExpiresAt, now
		if input.Settings != nil {
			phone.Settings = *input.Settings
		}
		return phone.ServerKey, writePushValue(ctx, tx, "device", id, phone)
	})
}

// Remove revokes a phone's callback and preferences.
func (store *V2Store) Remove(ctx context.Context, id string) (bool, error) {
	return deletePushValue(ctx, store.db, "device", id)
}

// Update changes preferences for an active phone.
func (store *V2Store) Update(ctx context.Context, id string, patch V2DevicePatch) (V2Device, error) {
	device, _, err := store.changeDevice(ctx, id, func(phone *v2Phone, now int64) (bool, error) {
		if patch.Paused != nil {
			phone.Paused = *patch.Paused
		}
		if patch.Settings != nil {
			phone.Settings = *patch.Settings
		}
		pruneBells(phone.Sessions, now)
		return true, nil
	})
	return device, err
}

// DeviceBell sets or removes a phone override for the session.
func (store *V2Store) DeviceBell(ctx context.Context, id, session string, bell *V2Bell) (bool, error) {
	_, changed, err := store.changeDevice(ctx, id, func(phone *v2Phone, now int64) (bool, error) {
		if bell == nil {
			_, changed := phone.Sessions[session]
			delete(phone.Sessions, session)
			return changed, nil
		}
		if expired(bell.Until, now) {
			return false, V2Invalid("until must be in the future")
		}
		phone.Sessions[session] = *bell
		return true, nil
	})
	return changed, err
}

func (store *V2Store) changeDevice(ctx context.Context, id string, edit func(*v2Phone, int64) (bool, error)) (V2Device, bool, error) {
	var changed bool
	device, err := pushTx(ctx, store.db, func(tx *sql.Tx) (V2Device, error) {
		now := time.Now().UnixMilli()
		phone, err := readPushValue[v2Phone](ctx, tx, "device", id)
		if err != nil {
			return V2Device{}, err
		}
		if phone.ExpiresAt <= now {
			return V2Device{}, ErrNotFound
		}
		changed, err = edit(&phone, now)
		if err == nil && changed {
			phone.Time.Updated = now
			err = writePushValue(ctx, tx, "device", id, phone)
		}
		return phone.V2Device, err
	})
	return device, changed && err == nil, err
}

// SessionBell sets or removes the shared override for the session.
func (store *V2Store) SessionBell(ctx context.Context, session string, bell *V2Bell) (bool, error) {
	if bell == nil {
		return deletePushValue(ctx, store.db, "session", session)
	}
	if expired(bell.Until, time.Now().UnixMilli()) {
		return false, V2Invalid("until must be in the future")
	}
	err := writePushValue(ctx, store.db, "session", session, *bell)
	return err == nil, err
}

// SetSettings sets or clears the server-wide pause.
func (store *V2Store) SetSettings(ctx context.Context, settings V2Settings) (V2Settings, error) {
	if !settings.Paused {
		settings.Until = nil
	} else if expired(settings.Until, time.Now().UnixMilli()) {
		return V2Settings{}, V2Invalid("until must be in the future")
	}
	return settings, writePushValue(ctx, store.db, "settings", "", settings)
}

// Info returns current settings and active devices without their callback material.
func (store *V2Store) Info(ctx context.Context) (V2Info, error) {
	targets, err := pushTx(ctx, store.db, func(tx *sql.Tx) (v2Targets, error) {
		return readV2Targets(ctx, tx)
	})
	if err != nil {
		return V2Info{}, err
	}
	result := V2Info{Settings: targets.settings, Sessions: targets.sessions, Devices: make([]V2Device, 0, len(targets.phones))}
	for _, id := range slices.Sorted(maps.Keys(targets.phones)) {
		result.Devices = append(result.Devices, targets.phones[id].V2Device)
	}
	return result, nil
}

func readV2Targets(ctx context.Context, tx *sql.Tx) (v2Targets, error) {
	var targets v2Targets
	now := time.Now().UnixMilli()
	settings, err := readPushValue[V2Settings](ctx, tx, "settings", "")
	if err != nil {
		return targets, err
	}
	if expired(settings.Until, now) {
		if _, err := deletePushValue(ctx, tx, "settings", ""); err != nil {
			return targets, err
		}
		settings = V2Settings{}
	}
	phones, err := scanPushValues[v2Phone](ctx, tx, "device")
	if err != nil {
		return targets, err
	}
	for id, phone := range phones {
		if phone.ExpiresAt <= now {
			if _, err := deletePushValue(ctx, tx, "device", id); err != nil {
				return targets, err
			}
			delete(phones, id)
		} else if pruneBells(phone.Sessions, now) {
			if err := writePushValue(ctx, tx, "device", id, phone); err != nil {
				return targets, err
			}
		}
	}
	sessions, err := scanPushValues[V2Bell](ctx, tx, "session")
	if err != nil {
		return targets, err
	}
	for id, bell := range sessions {
		if expired(bell.Until, now) {
			if _, err := deletePushValue(ctx, tx, "session", id); err != nil {
				return targets, err
			}
			delete(sessions, id)
		}
	}
	return v2Targets{settings: settings, phones: phones, sessions: sessions}, nil
}

// HasDevices avoids building notification payloads when no phone is registered.
func (store *V2Store) HasDevices(ctx context.Context) (bool, error) {
	var found bool
	err := store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM push_v2 WHERE kind = 'device')`).Scan(&found)
	return found, err
}

// ForgetSession removes all bells for a deleted session.
func (store *V2Store) ForgetSession(ctx context.Context, session string) (bool, error) {
	return pushTx(ctx, store.db, func(tx *sql.Tx) (bool, error) {
		changed, err := deletePushValue(ctx, tx, "session", session)
		if err != nil {
			return false, err
		}
		phones, err := scanPushValues[v2Phone](ctx, tx, "device")
		if err != nil {
			return false, err
		}
		for id, phone := range phones {
			if _, ok := phone.Sessions[session]; ok {
				changed = true
				delete(phone.Sessions, session)
				if err := writePushValue(ctx, tx, "device", id, phone); err != nil {
					return false, err
				}
			}
		}
		return changed, nil
	})
}

func expired(until *int64, now int64) bool { return until != nil && *until <= now }

func pruneBells(bells map[string]V2Bell, now int64) bool {
	before := len(bells)
	maps.DeleteFunc(bells, func(_ string, bell V2Bell) bool { return expired(bell.Until, now) })
	return len(bells) < before
}

type pushDB interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func pushTx[T any](ctx context.Context, db *sql.DB, run func(*sql.Tx) (T, error)) (T, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		var zero T
		return zero, err
	}
	defer func() { _ = tx.Rollback() }()
	value, err := run(tx)
	if err == nil {
		err = tx.Commit()
	}
	return value, err
}

func writePushValue(ctx context.Context, db pushDB, kind, id string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO push_v2 (kind, id, body) VALUES (?, ?, ?)
		ON CONFLICT(kind,id) DO UPDATE SET body = excluded.body`, kind, id, string(raw))
	return err
}

func readPushValue[T any](ctx context.Context, db pushDB, kind, id string) (T, error) {
	var raw []byte
	var value T
	err := db.QueryRowContext(ctx, `SELECT body FROM push_v2 WHERE kind = ? AND id = ?`, kind, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return value, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &value)
	}
	return value, err
}

func scanPushValues[T any](ctx context.Context, db pushDB, kind string) (map[string]T, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, body FROM push_v2 WHERE kind = ?`, kind)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	values := make(map[string]T)
	for rows.Next() {
		var id string
		var raw []byte
		var value T
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		values[id] = value
	}
	return values, rows.Err()
}

func deletePushValue(ctx context.Context, db pushDB, kind, id string) (bool, error) {
	result, err := db.ExecContext(ctx, `DELETE FROM push_v2 WHERE kind = ? AND id = ?`, kind, id)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count != 0, err
}
