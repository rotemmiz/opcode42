package serverv2

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rotemmiz/opcode42/internal/engine/message"
	"github.com/rotemmiz/opcode42/internal/engine/runstate"
)

func TestSessionActiveReportsInFlightWork(t *testing.T) {
	runs := runstate.New()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_, _ = runs.EnsureRunning(ctx, "ses_running", func(runCtx context.Context) (message.WithParts, error) {
			close(started)
			<-runCtx.Done()
			return message.WithParts{}, runCtx.Err()
		})
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("run did not start")
	}

	handler := sessionActiveHandler(runs, &promptRuntime{})
	assertActive := func(expected string) {
		t.Helper()
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/session/active", nil))
		if recorder.Code != http.StatusOK || recorder.Body.String() != expected {
			t.Fatalf("active response %d: %s", recorder.Code, recorder.Body)
		}
	}
	assertActive(`{"data":{"ses_running":{"type":"running"}}}`)
	runs.Cancel("ses_running")
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("run did not stop")
	}
	assertActive(`{"data":{}}`)
}
