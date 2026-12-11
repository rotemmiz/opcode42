package v2

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

const maxEventSize = maxAttachmentResponse

// Event is the native SSE JSON envelope. Data depends on the event Type.
type Event struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Created  float64            `json:"created"`
	Data     json.RawMessage    `json:"data"`
	Location *LocationReference `json:"location,omitempty"`
}

// EventStream owns a live /api/event response. Recv is for one consumer.
type EventStream struct {
	body    io.ReadCloser
	scanner *bufio.Scanner
}

// Events opens the native authenticated SSE stream. The caller owns cancellation and Close.
func (c *Client) Events(ctx context.Context) (*EventStream, error) {
	request, err := c.request(ctx, http.MethodGet, nil, nil, "api", "event")
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "text/event-stream")
	response, err := c.stream.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		defer func() { _ = response.Body.Close() }()
		return nil, readHTTPError(response)
	}
	if !matchesMediaType(response, "text/event-stream") {
		_ = response.Body.Close()
		return nil, ErrProtocol
	}
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 16*1024), maxEventSize)
	return &EventStream{body: response.Body, scanner: scanner}, nil
}

// Recv returns the next native event, ignoring comments and SSE keepalives.
func (s *EventStream) Recv() (Event, error) {
	var data strings.Builder
	for s.scanner.Scan() {
		line := s.scanner.Text()
		if line == "" {
			if data.Len() == 0 {
				continue
			}
			var event Event
			if json.Unmarshal([]byte(data.String()), &event) != nil || event.ID == "" || event.Type == "" {
				return Event{}, ErrProtocol
			}
			return event, nil
		}
		value, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		value, _ = strings.CutPrefix(value, " ")
		if data.Len()+len(value)+1 > maxEventSize {
			return Event{}, errors.New("OpenCode V2 event exceeded the size limit")
		}
		if data.Len() > 0 {
			data.WriteByte('\n')
		}
		data.WriteString(value)
	}
	if err := s.scanner.Err(); err != nil {
		return Event{}, err
	}
	return Event{}, io.EOF
}

// Close ends the live event stream.
func (s *EventStream) Close() error { return s.body.Close() }
