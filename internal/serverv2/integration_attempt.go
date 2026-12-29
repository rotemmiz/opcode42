package serverv2

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/rotemmiz/opcode42/internal/v2provider"
)

const (
	integrationAttemptLifetime  = 10 * time.Minute
	integrationAttemptRetention = time.Minute
)

type integrationAttemptTime struct {
	Created int64 `json:"created"`
	Expires int64 `json:"expires"`
}

type integrationAttemptStart struct {
	ID   string                 `json:"attemptID"`
	Time integrationAttemptTime `json:"time"`
}

type integrationAttemptStatus struct {
	Status  string                 `json:"status"`
	Message string                 `json:"message,omitempty"`
	Time    integrationAttemptTime `json:"time"`
}

type integrationAttempt struct {
	kind        string
	directory   string
	integration v2provider.Integration
	status      integrationAttemptStatus
	progress    func() string
	oauth       *oauthSignIn
	cancel      context.CancelFunc
	retention   *time.Timer
}

type integrationAttempts struct {
	routes   integrationRoutes
	mu       sync.Mutex
	attempts map[string]*integrationAttempt
	workers  sync.WaitGroup
	closed   bool
}

func (attempts *integrationAttempts) start(id string, attempt *integrationAttempt, expires *int64,
	run func(context.Context),
) (integrationAttemptStart, error) {
	attempts.mu.Lock()
	defer attempts.mu.Unlock()
	if attempts.closed {
		return integrationAttemptStart{}, context.Canceled
	}
	now := time.Now()
	deadline := now.Add(integrationAttemptLifetime)
	if expires != nil {
		deadline = time.UnixMilli(*expires)
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	start := integrationAttemptStart{id, integrationAttemptTime{now.UnixMilli(), deadline.UnixMilli()}}
	attempt.status = integrationAttemptStatus{Status: "pending", Time: start.Time}
	attempt.cancel = cancel
	attempts.attempts[id] = attempt
	attempts.workers.Go(func() {
		defer cancel()
		run(ctx)
	})
	return start, nil
}

// settle and cancel serialize with credential publication. A removed attempt
// cannot publish a credential when its background work returns.
func (attempts *integrationAttempts) settle(ctx context.Context, id string, attempt *integrationAttempt,
	value any, message string, label *string,
) error {
	attempts.mu.Lock()
	defer attempts.mu.Unlock()
	if attempts.attempts[id] != attempt {
		return nil
	}
	var err error
	switch {
	case ctx.Err() != nil:
		attempt.status.Status = "expired"
	case message != "":
		attempt.status.Status, attempt.status.Message = "failed", message
	default:
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err = attempts.routes.save(persist, attempt.integration, value, label)
		cancel()
		if err != nil {
			slog.Error("Save sign-in credential", "integration", attempt.integration.ID, "error", err)
			attempt.status.Status, attempt.status.Message = "failed", "Authentication failed"
		} else {
			attempt.status.Status = "complete"
		}
	}
	attempt.retention = time.AfterFunc(integrationAttemptRetention, func() {
		attempts.mu.Lock()
		defer attempts.mu.Unlock()
		delete(attempts.attempts, id)
	})
	return err
}

func (attempts *integrationAttempts) find(kind, directory, integrationID, id string) *integrationAttempt {
	attempt := attempts.attempts[id]
	if attempt == nil || attempt.kind != kind || attempt.integration.ID != integrationID || attempt.directory != directory {
		return nil
	}
	return attempt
}

func integrationAttemptPath(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	integrationID, ok := catalogPathID(w, r, "integrationID")
	if !ok || !validLocationQuery(w, r) {
		return "", "", false
	}
	attemptID, ok := catalogPathID(w, r, "attemptID")
	return integrationID, attemptID, ok
}

func writeAttemptNotFound(w http.ResponseWriter, kind, integrationID, attemptID string) {
	writeJSON(w, http.StatusNotFound, map[string]string{
		"_tag": "IntegrationAttemptNotFoundError", "integrationID": integrationID,
		"attemptID": attemptID, "message": kind + " attempt not found: " + attemptID,
	})
}

func (attempts *integrationAttempts) lookup(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		integrationID, attemptID, ok := integrationAttemptPath(w, r)
		if !ok {
			return
		}
		location, directory, ok := catalogLocation(w, r, attempts.routes.cwd)
		if !ok {
			return
		}
		if r.Method == http.MethodGet {
			if !attempts.routes.exists(w, r, directory, integrationID) {
				return
			}
		}

		attempts.mu.Lock()
		attempt := attempts.find(kind, directory, integrationID, attemptID)
		if r.Method == http.MethodDelete {
			if attempt != nil && attempt.status.Status == "pending" {
				attempts.discard(attemptID, attempt)
			}
			attempts.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if attempt == nil {
			attempts.mu.Unlock()
			writeAttemptNotFound(w, kind, integrationID, attemptID)
			return
		}
		status := attempt.status
		if status.Status == "pending" && attempt.progress != nil {
			status.Message = attempt.progress()
		}
		attempts.mu.Unlock()
		writeJSON(w, http.StatusOK, scopedCatalog{location, status})
	}
}

func (attempts *integrationAttempts) discard(id string, attempt *integrationAttempt) {
	delete(attempts.attempts, id)
	if attempt.retention != nil {
		attempt.retention.Stop()
	}
	attempt.cancel()
}

func (attempts *integrationAttempts) evict(directory string) {
	if attempts == nil {
		return
	}
	attempts.mu.Lock()
	defer attempts.mu.Unlock()
	for id, attempt := range attempts.attempts {
		if attempt.directory == directory {
			attempts.discard(id, attempt)
		}
	}
}

func (attempts *integrationAttempts) close(ctx context.Context) error {
	if attempts == nil {
		return nil
	}
	attempts.mu.Lock()
	attempts.closed = true
	for id, attempt := range attempts.attempts {
		attempts.discard(id, attempt)
	}
	attempts.mu.Unlock()
	done := make(chan struct{})
	go func() {
		attempts.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
