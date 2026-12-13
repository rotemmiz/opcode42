package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

type foregroundToolShell struct {
	owner        session.ReadRow
	process      *v2shell.Process
	stopWait     context.CancelFunc
	backgrounded bool
}

func (runtime *promptRuntime) background(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	writeMutationResult(w, r, sessionID, runtime.backgroundShells(ctx, sessionID))
}

func (runtime *promptRuntime) backgroundShells(ctx context.Context, sessionID string) error {
	defer runtime.writer.lockMutations()()
	row, err := runtime.writer.sessions.GetV2(ctx, sessionID)
	if err != nil {
		return err
	}
	type blockingShell struct {
		wait *foregroundToolShell
		info v2shell.Info
	}
	var blocking []blockingShell
	for wait := range runtime.foregroundShells {
		if wait.owner.ID != sessionID || wait.owner.Slug != row.Slug || wait.owner.Time.Created != row.Time.Created {
			continue
		}
		if info := wait.process.Info(); info.Status == v2shell.Running {
			blocking = append(blocking, blockingShell{wait, info})
		}
	}
	if len(blocking) == 0 {
		return nil
	}
	slices.SortFunc(blocking, func(a, b blockingShell) int { return strings.Compare(a.info.ID, b.info.ID) })
	note := []string{"User requested that active blocking work be moved to the background.", "", "Backgrounded work:"}
	for _, shell := range blocking {
		note = append(note, "- shell: "+shell.info.Command)
	}
	note = append(note, "", "The backgrounded work is still unfinished. Move on to other work if you can. If there is nothing else useful to do, finish your response. Do not wait, sleep, poll, or report the backgrounded work as complete until a later completion notification is added to the conversation.")
	payload, err := json.Marshal(map[string]string{"text": strings.Join(note, "\n")})
	if err != nil {
		return err
	}
	inbox := promptInbox{writer: runtime.writer, wake: runtime.wake}
	item := session.InboxItem{ID: id.Ascending(id.Message), SessionID: sessionID, Type: "synthetic", Delivery: inboxSteer, Payload: payload}
	if _, err := inbox.persistSyntheticLocked(ctx, row, item, true); err != nil {
		return err
	}
	for _, shell := range blocking {
		wait := shell.wait
		delete(runtime.foregroundShells, wait)
		wait.backgrounded = true
		runtime.watchToolShell(wait.owner, wait.process)
		wait.stopWait()
	}
	return nil
}

func (runtime *promptRuntime) finishShellObservation(wait *foregroundToolShell, timedOut bool) bool {
	defer runtime.writer.lockMutations()()
	delete(runtime.foregroundShells, wait)
	if wait.backgrounded {
		return true
	}
	if timedOut {
		runtime.watchToolShell(wait.owner, wait.process)
	}
	return timedOut
}

func (runtime *promptRuntime) watchToolShell(owner session.ReadRow, process *v2shell.Process) {
	ctx, cancel := context.WithTimeout(runtime.parent, 2*time.Second)
	if err := process.Background(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn("retain background shell for handoff", "session", owner.ID, "shell", process.Info().ID, "error", err)
	}
	cancel()
	done := make(chan struct{})
	runtime.mu.Lock()
	runtime.workers[done] = struct{}{}
	runtime.mu.Unlock()
	go func() {
		defer func() {
			runtime.mu.Lock()
			delete(runtime.workers, done)
			close(done)
			runtime.mu.Unlock()
		}()
		if err := runtime.completeToolShell(owner, process); err != nil && !errors.Is(err, session.ErrNotFound) && !errors.Is(err, context.Canceled) {
			slog.Error("record background shell result", "session", owner.ID, "shell", process.Info().ID, "error", err)
		}
	}()
}

func (runtime *promptRuntime) completeToolShell(owner session.ReadRow, process *v2shell.Process) error {
	info, err := process.Wait(runtime.parent)
	if err != nil {
		return err
	}
	var text string
	var truncated bool
	if info.Status != v2shell.Killed {
		text, truncated, err = process.CaptureOutput(shellToolOutputLimit, shellNotificationLines)
		if err != nil {
			text, truncated = "Shell command output is no longer available.", false
		}
	}
	payload, err := shellNotification(info, text, truncated, info.ID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(runtime.parent, 5*time.Second)
	defer cancel()
	defer runtime.writer.lockMutations()()
	row, err := runtime.writer.sessions.GetV2(ctx, owner.ID)
	if err != nil {
		return err
	}
	if row.Slug != owner.Slug || row.Time.Created != owner.Time.Created {
		return session.ErrNotFound
	}
	inbox := promptInbox{writer: runtime.writer, wake: runtime.wake}
	notificationID := process.NotificationID()
	if notificationID == "" {
		notificationID = id.Ascending(id.Message)
	}
	item := session.InboxItem{ID: notificationID, SessionID: row.ID, Type: "synthetic", Delivery: inboxSteer, Payload: payload}
	_, err = inbox.persistSyntheticLocked(ctx, row, item, true)
	return err
}
