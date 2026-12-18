package openai

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

const (
	responsesSocketVersion = "responses_websockets=2026-02-06"
	socketConnectTimeout   = 15 * time.Second
	socketIdleTimeout      = 30 * time.Minute
	socketMaxAge           = 55 * time.Minute
	socketFailureLimit     = 5
)

// ResponsesSocket owns one session's connection and continuation. Calls use
// the current provider configuration, so a changed destination or token rotates it.
type ResponsesSocket struct {
	ctx    context.Context
	cancel context.CancelFunc
	gate   chan struct{}

	wire       *responsesSocketWire
	fallback   bool
	failures   int
	checkpoint responsesContinuation
}

// NewResponsesSocket ties a session socket to its owning daemon.
func NewResponsesSocket(parent context.Context) *ResponsesSocket {
	ctx, cancel := context.WithCancel(parent)
	return &ResponsesSocket{ctx: ctx, cancel: cancel, gate: make(chan struct{}, 1)}
}

// Close cancels the current exchange and releases the connection.
func (s *ResponsesSocket) Close() { s.cancel() }

// StreamSocket streams a primary model step over its session's Responses socket.
func (c *ResponsesClient) StreamSocket(ctx context.Context, req *llm.Request, socket *ResponsesSocket, cacheKey string) (<-chan llm.Event, error) {
	body, err := c.build(req)
	if err != nil {
		return nil, err
	}
	body.CacheKey = cacheKey
	events := make(chan llm.Event)
	go func() {
		defer close(events)
		ctx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(socket.ctx, cancel)
		defer stop()
		defer cancel()
		select {
		case <-ctx.Done():
			return
		case socket.gate <- struct{}{}:
			defer func() { <-socket.gate }()
		}
		c.consumeFrames(ctx, events, func(yield func(responsesFrame) bool) error {
			fallback, err := socket.exchange(ctx, c.client, req, body, yield)
			if !fallback || err != nil {
				return err
			}
			resp, err := c.client.post(ctx, "/responses", "text/event-stream", req, body)
			if err != nil {
				return err
			}
			if resp.StatusCode != http.StatusOK {
				emit(ctx, events, responseFailure(resp))
				return nil
			}
			defer func() { _ = resp.Body.Close() }()
			return scanResponses(resp.Body, yield)
		})
	}()
	return events, nil
}

func (s *ResponsesSocket) exchange(ctx context.Context, client *Client, req *llm.Request, body responsesRequest,
	yield func(responsesFrame) bool,
) (fallback bool, err error) {
	if s.fallback {
		return true, nil
	}
	endpoint := client.endpoint(req, "/responses")
	headers := client.requestHeaders(req, "text/event-stream")
	if headers.Get("OpenAI-Beta") == "" {
		headers.Set("OpenAI-Beta", responsesSocketVersion)
	}
	wire, err := s.connection(ctx, client.HTTPClient, endpoint, headers)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		s.fallback = true
		return true, nil
	}
	body.Stream = false
	for retry := false; ; retry = true {
		create := responsesCreate{responsesRequest: body, Type: "response.create"}
		if !retry {
			create = s.checkpoint.continueRequest(create)
		}
		s.checkpoint = responsesContinuation{}
		err = wire.request(ctx, create)
		if err != nil {
			s.disconnect()
			if ctx.Err() == nil {
				s.failed()
			}
			return false, err
		}
		terminal, err := wire.receive(ctx, body, create.PreviousResponseID != "", !retry, yield)
		switch {
		case err != nil:
			s.disconnect()
			if ctx.Err() == nil {
				if terminal.rejected && websocket.CloseStatus(err) == websocket.StatusMessageTooBig {
					s.fallback = true
					return true, nil
				}
				s.failed()
			}
			return false, err
		case terminal.retry:
			s.disconnect()
			wire, err = s.connection(ctx, client.HTTPClient, endpoint, headers)
			if err != nil && ctx.Err() == nil {
				s.fallback = true
				return true, nil
			}
			if err != nil {
				return false, err
			}
		default:
			if terminal.keep && ctx.Err() == nil {
				s.checkpoint = terminal.checkpoint
				s.failures = 0
			} else {
				s.disconnect()
			}
			return false, ctx.Err()
		}
	}
}

func (s *ResponsesSocket) failed() {
	s.failures++
	s.fallback = s.failures >= socketFailureLimit
}

func (s *ResponsesSocket) disconnect() {
	if s.wire != nil {
		s.wire.cancel()
		s.wire = nil
	}
	s.checkpoint = responsesContinuation{}
}

func (s *ResponsesSocket) connection(ctx context.Context, client *http.Client, endpoint string, headers http.Header) (*responsesSocketWire, error) {
	key := socketKey(endpoint, headers)
	if wire := s.wire; wire != nil && wire.key == key && time.Since(wire.opened) < socketMaxAge && wire.idle() {
		return wire, nil
	}
	s.disconnect()
	dialCtx, cancel := context.WithTimeout(ctx, socketConnectTimeout)
	defer cancel()
	httpClient := *client
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// The library upgrades http(s) to ws(s) and uses the same client transport.
	//nolint:bodyclose // websocket.Dial owns the response body.
	conn, _, err := websocket.Dial(dialCtx, endpoint, &websocket.DialOptions{HTTPClient: &httpClient, HTTPHeader: headers})
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(16 << 20)
	wireCtx, closeWire := context.WithCancel(s.ctx)
	wire := &responsesSocketWire{
		conn: conn, key: key, opened: time.Now(), messages: make(chan []byte), done: make(chan struct{}), cancel: closeWire,
	}
	s.wire = wire
	go wire.read(wireCtx)
	return wire, nil
}

func socketKey(endpoint string, headers http.Header) [32]byte {
	encoded, _ := json.Marshal(headers)
	return sha256.Sum256(append(append([]byte(endpoint), 0), encoded...))
}

type responsesSocketWire struct {
	conn      *websocket.Conn
	key       [32]byte
	opened    time.Time
	messages  chan []byte
	done      chan struct{}
	cancel    context.CancelFunc
	readError error
	active    atomic.Bool
}

func (wire *responsesSocketWire) idle() bool {
	select {
	case <-wire.done:
		return false
	case <-wire.messages:
		return false
	default:
		return true
	}
}

func (wire *responsesSocketWire) read(ctx context.Context) {
	defer close(wire.done)
	defer func() { _ = wire.conn.CloseNow() }()
	for {
		kind, raw, err := wire.conn.Read(ctx)
		if err != nil {
			wire.readError = err
			return
		}
		if !wire.active.Load() {
			wire.readError = errors.New("unsolicited Responses WebSocket frame")
			return
		}
		if kind != websocket.MessageText {
			wire.readError = errors.New("non-text Responses WebSocket frame")
			return
		}
		select {
		case <-ctx.Done():
			wire.readError = ctx.Err()
			return
		case wire.messages <- raw:
		}
	}
}

func (wire *responsesSocketWire) request(ctx context.Context, create responsesCreate) error {
	raw, err := json.Marshal(create)
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, socketConnectTimeout)
	defer cancel()
	wire.active.Store(true)
	if err := wire.conn.Write(writeCtx, websocket.MessageText, raw); err != nil {
		return fmt.Errorf("send Responses WebSocket request: %w", err)
	}
	return nil
}

type responsesSocketOutcome struct {
	keep       bool
	retry      bool
	rejected   bool
	checkpoint responsesContinuation
}

func (wire *responsesSocketWire) receive(ctx context.Context, body responsesRequest, incremental, canRetry bool,
	yield func(responsesFrame) bool,
) (responsesSocketOutcome, error) {
	var responseID string
	var output []map[string]any
	timer := time.NewTimer(socketIdleTimeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return responsesSocketOutcome{}, ctx.Err()
		case <-wire.done:
			return responsesSocketOutcome{rejected: responseID == ""}, fmt.Errorf("read Responses WebSocket: %w", wire.readError)
		case <-timer.C:
			return responsesSocketOutcome{}, errors.New("timed out waiting for a Responses WebSocket event")
		case raw := <-wire.messages:
			timer.Reset(socketIdleTimeout)
			var frame responsesFrame
			if err := json.Unmarshal(raw, &frame); err != nil {
				return responsesSocketOutcome{}, fmt.Errorf("decode Responses WebSocket event: %w", err)
			}
			switch frame.Type {
			case "error", "response.failed":
				wire.active.Store(false)
				if frame.Response.ID != "" && responseID != "" && frame.Response.ID != responseID {
					return responsesSocketOutcome{}, errors.New("changed Responses WebSocket response ID")
				}
				if canRetry && responseID == "" && frame.retryRejectedResponse(incremental) {
					return responsesSocketOutcome{retry: true}, nil
				}
				yield(frame)
				return responsesSocketOutcome{}, nil
			case "response.created":
				if responseID != "" || frame.Response.ID == "" {
					return responsesSocketOutcome{}, errors.New("invalid Responses WebSocket response.created")
				}
				responseID = frame.Response.ID
			default:
				if strings.HasPrefix(frame.Type, "response.") && (responseID == "" || (frame.Response.ID != "" && responseID != frame.Response.ID)) {
					return responsesSocketOutcome{}, errors.New("missing or changed Responses WebSocket response ID")
				}
			}
			switch frame.Type {
			case "response.output_item.done":
				output = append(output, socketOutputItem(raw))
			case "response.completed":
				wire.active.Store(false)
				checkpoint := makeResponsesContinuation(responseID, body, socketOutput(raw, output))
				yield(frame)
				return responsesSocketOutcome{keep: true, checkpoint: checkpoint}, nil
			case "response.incomplete":
				wire.active.Store(false)
				yield(frame)
				return responsesSocketOutcome{keep: true}, nil
			default:
				if !yield(frame) {
					return responsesSocketOutcome{}, nil
				}
			}
		}
	}
}
