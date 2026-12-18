package serverv2

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEventFeedClosesOnlyOverflowingSubscriber(t *testing.T) {
	feed := newEventFeed(nil)
	slow := feed.subscribe(nil)
	defer feed.unsubscribe(slow)
	filtered := feed.subscribe(eventFilter{"session.created": {}})
	defer feed.unsubscribe(filtered)

	for i := range eventBufferSize {
		feed.publishSession("session.renamed", int64(i), 1, "", map[string]string{"sessionID": "ses1"}, "ses1", 1)
	}
	select {
	case <-slow.done:
		t.Fatal("subscriber closed before overflowing")
	default:
	}
	feed.publishSession("session.renamed", eventBufferSize, 1, "", map[string]string{"sessionID": "ses1"}, "ses1", 1)
	select {
	case <-slow.done:
	default:
		t.Fatal("overflowing subscriber stayed open")
	}

	feed.publishSession("session.created", 0, 1, "/one", map[string]string{"sessionID": "ses2"}, "ses2", 1)
	select {
	case <-filtered.done:
		t.Fatal("an unrelated overflow closed the filtered subscriber")
	case frame := <-filtered.frames:
		if !strings.Contains(string(frame), "session.created") {
			t.Fatalf("unexpected frame %s", frame)
		}
	default:
		t.Fatal("healthy subscriber did not receive a matching event")
	}
}

func TestEventFeedClosesWhenQueuedBytesExhausted(t *testing.T) {
	feed := newEventFeed(nil)
	sub := feed.subscribe(nil)
	defer feed.unsubscribe(sub)

	metadata := strings.Repeat("x", eventBufferBytes/2)
	feed.publishSession("session.created", 0, 1, "/one", metadata, "ses1", 1)
	select {
	case <-sub.done:
		t.Fatal("a frame within the budget closed the stream")
	default:
	}
	feed.publishSession("session.created", 0, 1, "/one", metadata, "ses2", 1)
	select {
	case <-sub.done:
	default:
		t.Fatal("a second large frame exceeded the queue budget without closing the stream")
	}
}

func TestPluginLifecycleOverflowIsReported(t *testing.T) {
	feed := newEventFeed(nil)
	stream, err := feed.subscribePlugin([]string{"session.deleted"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	for seq := range eventBufferSize + 1 {
		feed.publishSessionID("", "session.deleted", int64(seq), 2, "", struct{}{}, "ses1", 1)
	}
	select {
	case <-stream.Done:
		if !stream.Overflowed() {
			t.Fatal("overflow was not reported")
		}
	default:
		t.Fatal("overflow did not close the subscription")
	}
	ctx, cancel := context.WithCancel(t.Context())
	other, err := feed.subscribePlugin([]string{"session.deleted"})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer other.Close()
	cancel()
	if _, err := other.Next(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("unrelated subscription returned %v", err)
	}
}

func TestEventFeedEndsWhenDaemonStops(t *testing.T) {
	stop := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(newEventFeed(stop).serve))
	defer server.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Get(server.URL + "?types=rpc.")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()

	reader := bufio.NewReader(response.Body)
	connected, err := reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(connected, "data: ") || !strings.Contains(connected, "server.connected") {
		t.Fatalf("unexpected connected frame %q: %v", connected, err)
	}
	if line, err := reader.ReadString('\n'); err != nil || line != "\n" {
		t.Fatalf("expected connected frame delimiter, got %q: %v", line, err)
	}
	if line, err := reader.ReadString('\n'); err != nil || line != ": heartbeat\n" {
		t.Fatalf("expected immediate heartbeat comment, got %q: %v", line, err)
	}
	if line, err := reader.ReadString('\n'); err != nil || line != "\n" {
		t.Fatalf("expected heartbeat frame delimiter, got %q: %v", line, err)
	}

	close(stop)
	if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("event stream remained open after daemon shutdown: %v", err)
	}
}
