package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/rotemmiz/opcode42/internal/session"
)

func (runtime *promptRuntime) trackWorker() func() {
	done := make(chan struct{})
	runtime.mu.Lock()
	runtime.workers[done] = struct{}{}
	runtime.mu.Unlock()
	return func() {
		runtime.mu.Lock()
		defer runtime.mu.Unlock()
		delete(runtime.workers, done)
		close(done)
	}
}

func (runtime *promptRuntime) signalJobReconcile() {
	select {
	case runtime.jobWake <- struct{}{}:
	default:
	}
}

func (runtime *promptRuntime) startJobReconciliation() {
	if runtime.tools.images == nil && runtime.codeModeJobs == nil {
		return
	}
	stop := runtime.trackWorker()
	ctx := runtime.parent
	go func() {
		defer stop()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for ctx.Err() == nil {
			if images := runtime.tools.images; images != nil {
				if err := images.reconcile(ctx); err != nil && ctx.Err() == nil {
					slog.WarnContext(ctx, "reconcile session image jobs", "error", err)
				}
			}
			if code := runtime.codeModeJobs; code != nil {
				if err := code.reconcile(ctx); err != nil && ctx.Err() == nil {
					slog.WarnContext(ctx, "reconcile Code Mode jobs", "error", err)
				}
			}
			select {
			case <-ctx.Done():
			case <-ticker.C:
			case <-runtime.jobWake:
			}
		}
	}()
}

// Call under the session mutation lock after checking the job's durable row.
func (runtime *promptRuntime) deliverJobNotice(ctx context.Context, job jobInfo, receipt, description, source, body string) error {
	row, err := runtime.writer.sessions.GetV2(ctx, job.SessionID)
	if errors.Is(err, session.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	text := fmt.Sprintf("<background-result kind=\"%s\" id=\"%s\" state=\"%s\">\n%s\n</background-result>", job.Kind, job.ID, job.Status, body)
	metadata := map[string]string{"source": source, "jobID": job.ID, "state": job.Status}
	if job.Path != "" {
		metadata["path"] = job.Path
	}
	payload, err := json.Marshal(map[string]any{"description": description, "text": text, "metadata": metadata})
	if err != nil {
		return err
	}
	inbox := promptInbox{writer: runtime.writer, wake: runtime.wake}
	item := session.InboxItem{ID: receipt, SessionID: job.SessionID, Type: "synthetic", Delivery: inboxSteer, Payload: payload}
	_, err = inbox.persistSyntheticLocked(ctx, row, item, true)
	return err
}
