package pluginbridge

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

func TestV2PluginEventStreamsLimitAndRetire(t *testing.T) {
	var streams v2PluginEventStreams
	opened := 0
	newStream := func() (V2PluginEvents, error) {
		opened++
		done := make(chan struct{})
		closeOnce := sync.OnceFunc(func() { close(done) })
		return V2PluginEvents{Close: closeOnce, Done: done, Overflowed: func() bool { return false }}, nil
	}
	for range maxV2PluginEventStreams {
		if _, err := streams.open(t.Context(), newStream, func() {}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := streams.open(t.Context(), newStream, func() {}); err == nil || opened != maxV2PluginEventStreams {
		t.Fatalf("extra subscriptions were allocated: %d, %v", opened, err)
	}

	var slow v2PluginEventStreams
	done, reading, retired := make(chan struct{}), make(chan struct{}), make(chan struct{})
	id, err := slow.open(t.Context(), func() (V2PluginEvents, error) {
		return V2PluginEvents{
			Close:      func() {},
			Done:       done,
			Overflowed: func() bool { return true },
			Next: func(ctx context.Context) (json.RawMessage, error) {
				close(reading)
				select {
				case <-done:
					return nil, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
		}, nil
	}, func() { close(retired) })
	if err != nil {
		t.Fatal(err)
	}
	readFinished := make(chan error, 1)
	go func() {
		_, err := slow.next(t.Context(), id)
		readFinished <- err
	}()
	select {
	case <-reading:
	case <-time.After(time.Second):
		t.Fatal("subscription read did not start")
	}
	if _, err := slow.next(t.Context(), id); err == nil {
		t.Fatal("allowed a second reader")
	}
	close(done)
	select {
	case <-retired:
	case <-time.After(time.Second):
		t.Fatal("overflow did not retire the worker without another read")
	}
	select {
	case err := <-readFinished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("subscription reader remained blocked after retirement")
	}
}
