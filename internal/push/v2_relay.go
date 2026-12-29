package push

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/rotemmiz/opcode42/internal/httptransport"
)

// V2Notification is the payload the phone opens with its registered key.
type V2Notification struct {
	Version   int            `json:"v"`
	Type      string         `json:"type"`
	ID        string         `json:"id"`
	Time      int64          `json:"time"`
	SessionID string         `json:"sessionID"`
	Directory *string        `json:"directory,omitempty"`
	Attention bool           `json:"attention,omitempty"`
	Title     string         `json:"title"`
	Body      string         `json:"body"`
	Data      map[string]any `json:"data"`
}

// V2Delivery holds a callback and the plaintext to encrypt for it.
type V2Delivery struct {
	phone  v2Phone
	text   []byte
	silent bool
}

type v2Sent struct {
	SessionID string   `json:"sessionID"`
	Devices   []string `json:"devices"`
}

// V2Sender prepares encrypted notifications and calls the registered relay.
type V2Sender struct {
	store  *V2Store
	client *http.Client
}

// NewV2Sender uses the daemon's HTTPS trust and disallows callback redirects.
func NewV2Sender(store *V2Store) *V2Sender {
	return &V2Sender{store: store, client: &http.Client{
		Transport: httptransport.WithSystemTrust(), Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Close releases idle connections after the notification worker stops.
func (sender *V2Sender) Close() { sender.client.CloseIdleConnections() }

// Prepare records the phones that should get the message before sending it.
func (sender *V2Sender) Prepare(ctx context.Context, note V2Notification) ([]V2Delivery, error) {
	return pushTx(ctx, sender.store.db, func(tx *sql.Tx) ([]V2Delivery, error) {
		targets, err := readV2Targets(ctx, tx)
		if err != nil || targets.settings.Paused {
			return nil, err
		}
		var deliveries []V2Delivery
		for _, phone := range targets.phones {
			level := phone.Settings.Default
			if bell, ok := targets.sessions[note.SessionID]; ok {
				level = bell.Level
			}
			if bell, ok := phone.Sessions[note.SessionID]; ok {
				level = bell.Level
			}
			if !phone.Paused && (level == "all" || level == "attention" && note.Attention) {
				deliveries = append(deliveries, V2Delivery{phone: phone})
			}
		}
		if len(deliveries) == 0 {
			return nil, nil
		}
		text, err := marshalV2Notification(note)
		if err != nil {
			return nil, err
		}
		sent, err := readPushValue[v2Sent](ctx, tx, "sent", note.ID)
		if err != nil {
			return nil, err
		}
		sent.SessionID = note.SessionID
		for index := range deliveries {
			delivery := &deliveries[index]
			delivery.text = text
			if !slices.Contains(sent.Devices, delivery.phone.ID) {
				sent.Devices = append(sent.Devices, delivery.phone.ID)
			}
		}
		return deliveries, writePushValue(ctx, tx, "sent", note.ID, sent)
	})
}

// Clear prepares silent messages only for the active phones that received an alert.
func (sender *V2Sender) Clear(ctx context.Context, ids []string, session string, time int64) ([]V2Delivery, error) {
	if len(ids) == 0 && session == "" {
		return nil, nil
	}
	return pushTx(ctx, sender.store.db, func(tx *sql.Tx) ([]V2Delivery, error) {
		pending := make(map[string]v2Sent)
		if session != "" {
			sent, err := scanPushValues[v2Sent](ctx, tx, "sent")
			if err != nil {
				return nil, err
			}
			for id, receipt := range sent {
				if receipt.SessionID == session {
					pending[id] = receipt
				}
			}
		}
		for _, id := range ids {
			sent, err := readPushValue[v2Sent](ctx, tx, "sent", id)
			if err != nil {
				return nil, err
			}
			if len(sent.Devices) != 0 {
				pending[id] = sent
			}
		}
		if len(pending) == 0 {
			return nil, nil
		}
		targets, err := readV2Targets(ctx, tx)
		if err != nil {
			return nil, err
		}
		var deliveries []V2Delivery
		for id, sent := range pending {
			message, err := json.Marshal(struct {
				Version int      `json:"v"`
				Type    string   `json:"type"`
				IDs     []string `json:"ids"`
				Time    int64    `json:"time"`
			}{1, "clear", []string{id}, time})
			if err != nil {
				return nil, err
			}
			for _, device := range sent.Devices {
				if phone, ok := targets.phones[device]; ok {
					deliveries = append(deliveries, V2Delivery{phone: phone, text: message, silent: true})
				}
			}
			if _, err := deletePushValue(ctx, tx, "sent", id); err != nil {
				return nil, err
			}
		}
		return deliveries, nil
	})
}

// Deliver sends one box and revokes a callback only if the same URL is still registered.
func (sender *V2Sender) Deliver(ctx context.Context, delivery V2Delivery) (bool, error) {
	phone := delivery.phone
	box, err := sealV2(phone, delivery.text)
	if err != nil {
		return false, err
	}
	payload, err := json.Marshal(struct {
		Box    string `json:"box"`
		Silent bool   `json:"silent,omitempty"`
	}{box, delivery.silent})
	if err != nil {
		return false, err
	}
	for attempt := range 3 {
		status := sender.post(ctx, phone.CallbackURL, payload)
		switch {
		case status == http.StatusNotFound || status == http.StatusGone:
			return pushTx(ctx, sender.store.db, func(tx *sql.Tx) (bool, error) {
				current, err := readPushValue[v2Phone](ctx, tx, "device", phone.ID)
				if err != nil || current.CallbackURL != phone.CallbackURL {
					return false, err
				}
				return deletePushValue(ctx, tx, "device", phone.ID)
			})
		case status > 0 && status < 300:
			return false, nil
		case status > 0 && status < 500:
			slog.Warn("V2 relay rejected notification", "deviceID", phone.ID, "status", status)
			return false, nil
		case attempt < 2:
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(time.Second):
			}
		}
	}
	slog.Warn("V2 relay notification retries exhausted", "deviceID", phone.ID)
	return false, nil
}

func (sender *V2Sender) post(ctx context.Context, callback string, payload []byte) int {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, callback, bytes.NewReader(payload))
	if err != nil {
		return 0
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := sender.client.Do(request)
	if err != nil {
		return 0
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	return response.StatusCode
}
