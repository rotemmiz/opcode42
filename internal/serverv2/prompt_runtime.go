package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/transcript"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

// PromptResolver selects a model and its streaming provider for a V2 session.
type PromptResolver interface {
	Resolve(context.Context, string, string, string, string, string) (v2provider.Selection, error)
}

type promptRuntime struct {
	writer       sessionWriter
	history      *transcript.Store
	resolver     PromptResolver
	tools        *promptTools
	plugins      *pluginRoutes
	snapshotDir  string
	temporaryDir string
	parent       context.Context

	mu        sync.Mutex
	runs      map[string]*promptRun
	workers   map[<-chan struct{}]struct{}
	summaries map[string]*backgroundSummary
	sockets   map[string]sessionModelSocket
	// The session mutation lock covers the tool-shell job lifecycle.
	shellJobs    map[string]*toolShellJob
	codeModeJobs *codeModeJobs
	jobWake      chan struct{}
}

var errPromptStopped = errors.New("prompt stopped by caller")

type promptRun struct {
	cancel   context.CancelCauseFunc
	done     chan struct{}
	next     promptWake
	active   bool
	started  bool
	span     livePromptSpan
	recovery *session.V2ExecutionClaim
}

type promptWake uint8

const (
	wakeNone promptWake = iota
	wakeSteer
	wakeControls
	wakeAll
	wakeSkill
)

type livePromptSpan struct {
	messageID string
	index     int
	text      strings.Builder
}

type livePromptText struct {
	messageID string
	index     int
	text      string
}

func newPromptRuntime(parent context.Context, writer sessionWriter, history *transcript.Store, resolver PromptResolver) *promptRuntime {
	if parent == nil {
		parent = context.Background()
	}
	return &promptRuntime{
		writer: writer, history: history, resolver: resolver, parent: parent, runs: make(map[string]*promptRun),
		workers: make(map[<-chan struct{}]struct{}), summaries: make(map[string]*backgroundSummary),
		shellJobs: make(map[string]*toolShellJob),
		jobWake:   make(chan struct{}, 1),
	}
}

func (runtime *promptRuntime) wake(sessionID string) {
	runtime.schedule(sessionID, wakeAll)
}

func (runtime *promptRuntime) wakeSkill(sessionID string) {
	runtime.schedule(sessionID, wakeSkill)
}

func (runtime *promptRuntime) schedule(sessionID string, mode promptWake) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.parent.Err() != nil {
		return
	}
	if existing := runtime.runs[sessionID]; existing != nil {
		existing.next = max(existing.next, mode)
		return
	}
	runtime.startLocked(sessionID, mode, nil)
}

func (runtime *promptRuntime) startLocked(sessionID string, mode promptWake, recovery *session.V2ExecutionClaim) {
	ctx, cancel := context.WithCancelCause(runtime.parent)
	run := &promptRun{cancel: cancel, done: make(chan struct{}), active: true, recovery: recovery}
	runtime.runs[sessionID] = run
	runtime.workers[run.done] = struct{}{}
	go runtime.worker(ctx, sessionID, run, mode)
}

func (runtime *promptRuntime) worker(ctx context.Context, sessionID string, run *promptRun, mode promptWake) {
	defer func() {
		runtime.mu.Lock()
		delete(runtime.workers, run.done)
		close(run.done)
		runtime.mu.Unlock()
	}()
	defer run.cancel(nil)
	for {
		if err := runtime.execute(ctx, sessionID, run, mode); err != nil && !errors.Is(err, session.ErrNotFound) &&
			!errors.Is(err, context.Canceled) {
			slog.ErrorContext(ctx, "V2 prompt execution failed", "session", sessionID, "error", err)
		}
		runtime.mu.Lock()
		if runtime.runs[sessionID] != run {
			runtime.mu.Unlock()
			return
		}
		if run.next != wakeNone && runtime.parent.Err() == nil {
			mode = run.next
			if ctx.Err() != nil {
				runtime.startLocked(sessionID, mode, nil)
				runtime.mu.Unlock()
				return
			}
			run.next, run.active = wakeNone, true
			runtime.mu.Unlock()
			continue
		}
		delete(runtime.runs, sessionID)
		runtime.mu.Unlock()
		return
	}
}

// Called while the session mutation lock still covers the committed delete.
func (runtime *promptRuntime) removeSession(sessionID string) {
	if runtime.codeModeJobs != nil {
		runtime.codeModeJobs.removeSession(sessionID)
	}
	for id, job := range runtime.shellJobs {
		if job.owner.ID == sessionID {
			delete(runtime.shellJobs, id)
		}
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if socket, ok := runtime.sockets[sessionID]; ok {
		socket.owner.Close()
		delete(runtime.sockets, sessionID)
	}
	if run := runtime.runs[sessionID]; run != nil {
		delete(runtime.runs, sessionID)
		run.cancel(errPromptStopped)
	}
	if summary := runtime.summaries[sessionID]; summary != nil {
		delete(runtime.summaries, sessionID)
		summary.cancel()
	}
}

func (runtime *promptRuntime) activeSession(sessionID string) bool {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	run := runtime.runs[sessionID]
	return run != nil && run.active
}

func (runtime *promptRuntime) activeSessions() []string {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	sessions := make([]string, 0, len(runtime.runs))
	for id, run := range runtime.runs {
		if run.active {
			sessions = append(sessions, id)
		}
	}
	return sessions
}

func (runtime *promptRuntime) liveText(sessionID string) livePromptText {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if run := runtime.runs[sessionID]; run != nil {
		return livePromptText{messageID: run.span.messageID, index: run.span.index, text: run.span.text.String()}
	}
	return livePromptText{}
}

func (runtime *promptRuntime) wait(ctx context.Context) error {
	runtime.mu.Lock()
	done := make([]<-chan struct{}, 0, len(runtime.workers))
	for run := range runtime.workers {
		done = append(done, run)
	}
	runtime.mu.Unlock()
	for _, run := range done {
		select {
		case <-run:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (runtime *promptRuntime) waitSession(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if _, err := runtime.writer.sessions.GetV2(ctx, sessionID); err != nil {
		writeInboxError(w, r, sessionID, "", err)
		return
	}
	for {
		runtime.mu.Lock()
		run := runtime.runs[sessionID]
		runtime.mu.Unlock()
		if run == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		select {
		case <-run.done:
		case <-ctx.Done():
			return
		}
	}
}

func (runtime *promptRuntime) interrupt(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok {
		return
	}
	resume := false
	for value := range formValues(r.URL.RawQuery, "resume") {
		if value != "true" && value != "false" {
			writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "resume", `Expected "true" | "false"`))
			return
		}
		resume = value == "true"
		break
	}
	row, err := runtime.writer.sessions.GetV2(r.Context(), sessionID)
	if err != nil {
		writeInboxError(w, r, sessionID, "", err)
		return
	}
	unlock := runtime.writer.lockMutations()
	if err := runtime.writer.sessions.RetireV2InboxWakes(r.Context(), sessionID); err != nil {
		unlock()
		writeUnexpected(w, r, err)
		return
	}
	var tracked bool
	if row.ParentID != "" {
		tracked, err = runtime.markSubagentCancelled(r.Context(), sessionID)
		if err != nil {
			unlock()
			writeUnexpected(w, r, err)
			return
		}
	}
	interrupted := runtime.stopPrompt(sessionID, resume, tracked)
	unlock()
	if !interrupted {
		if tracked {
			runtime.wake(sessionID)
		} else if resume {
			runtime.schedule(sessionID, wakeControls)
		}
	}

	writeJSON(w, http.StatusOK, struct {
		Interrupted bool `json:"interrupted"`
	}{interrupted})
}

func (runtime *promptRuntime) stopPrompt(sessionID string, resume, tracked bool) bool {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	active := runtime.runs[sessionID]
	if active == nil || !active.active {
		return false
	}
	// A tracked child stopped before execution starts still has to settle
	// its durable job. It observes the stop before calling the model.
	active.next = wakeNone
	if resume {
		active.next = wakeControls
	}
	if active.started || !tracked {
		active.cancel(errPromptStopped)
	}
	return true
}

func (runtime *promptRuntime) execute(ctx context.Context, sessionID string, run *promptRun, mode promptWake) error {
	sessions := runtime.writer.sessions
	recovery := run.recovery
	run.recovery = nil
	startCtx := ctx
	if recovery != nil {
		// Bootstrap has already reserved the execution. Give it a start so
		// even a user interrupt during startup reaches normal finalization.
		var cancel context.CancelFunc
		startCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
	}
	row, err := sessions.GetV2(startCtx, sessionID)
	if err != nil {
		return err
	}
	turn := promptExecution{runtime: runtime, row: row, runState: run, recovering: recovery != nil}
	if turn.directory() == "" {
		return errors.New("prompt execution requires a resolved directory")
	}
	if recovery != nil && recovery.Attempts > maxExecutionRecoveryAttempts {
		turn.claimID = recovery.ID
		if err := turn.recoverUnfinished(startCtx, errExecutionRestart); err != nil {
			return err
		}
		return turn.finish(startCtx, promptFault{Type: "aborted", Message: "Execution was interrupted repeatedly and will not be resumed automatically."}, false)
	}
	pending, err := sessions.ListInboxV2(startCtx, sessionID)
	if err != nil {
		return err
	}
	var job *session.V2SubagentJob
	if row.ParentID != "" {
		job, err = sessions.V2SubagentJob(startCtx, row.ID)
		if err != nil {
			return err
		}
	}
	standalone := recovery != nil
	if mode == wakeSkill {
		standalone, err = runtime.history.HasUnansweredSkill(ctx, sessionID)
		if err != nil {
			return err
		}
	}
	if _, found := nextInboxItem(pending, mode); !found && !standalone && job == nil {
		return nil
	}
	claim, previous, err := runtime.claimForStart(startCtx, sessionID, recovery)
	if err != nil || claim == nil {
		return err
	}
	turn.claimID = claim.ID
	now := time.Now().UnixMilli()
	if err := turn.commit(startCtx, "session.execution.started", "", now, nil,
		session.V2TurnChange{Started: &now, Claim: claim, PreviousClaim: previous}); err != nil {
		if errors.Is(err, session.ErrV2ExecutionClaimChanged) {
			return nil
		}
		return err
	}
	runtime.mu.Lock()
	run.started = true
	runtime.mu.Unlock()
	if row.ParentID != "" {
		job, err = sessions.V2SubagentJob(startCtx, row.ID)
	}
	if err == nil {
		if job != nil && job.CancelledAt != nil {
			err = context.Canceled
		} else {
			err = turn.run(ctx, mode, standalone)
		}
	}
	if errors.Is(err, errShellHandoff) {
		return nil
	}
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	runtime.mu.Lock()
	run.active, run.started = false, false
	runtime.mu.Unlock()
	// Finalization must commit even if the HTTP client or daemon stopped the stream.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var recoveryErr error
	if turn.recovering && errors.Is(context.Cause(ctx), errPromptStopped) {
		recoveryErr = turn.recoverUnfinished(finishCtx, errExecutionRestart)
	}
	return errors.Join(err, recoveryErr, turn.finish(finishCtx, err, turn.shuttingDown(ctx)))
}

type promptExecution struct {
	runtime             *promptRuntime
	row                 session.ReadRow
	runState            *promptRun
	instructionBaseline session.V2InstructionBaseline
	referenceScope      *configLocation
	environment         string
	modelReady          bool
	claimID             string
	lastAssistant       *string
	recovering          bool
	codeRun             *codeModeRun
	codeModeFileChanged func(vcsFileDiff)
	snapshotTree        *snapshotIndexTree
	automation          context.Context
}

type promptModelSelector func(ctx context.Context, preflight bool) (v2provider.Selection, error)

func (turn promptExecution) directory() string {
	if turn.row.Directory != "" {
		return turn.row.Directory
	}
	return turn.runtime.writer.cwd
}

func (turn promptExecution) shuttingDown(ctx context.Context) bool {
	return ctx.Err() != nil && turn.runtime.parent.Err() != nil && !errors.Is(context.Cause(ctx), errPromptStopped)
}

func (turn *promptExecution) run(ctx context.Context, mode promptWake, standalone bool) error {
	if err := turn.recoverCompactions(ctx); err != nil {
		return err
	}
	cause := context.Canceled
	if turn.recovering {
		cause = errExecutionRestart
	}
	if err := turn.recoverUnfinished(ctx, cause); err != nil {
		return err
	}
	selectModel := turn.modelSelector()
	for ctx.Err() == nil {
		batchSize, err := turn.prepareStep(ctx, mode, selectModel)
		if err != nil {
			return err
		}
		if batchSize == 0 {
			if !standalone {
				return nil
			}
			if err := turn.observeContinuationInstructions(ctx); err != nil {
				return err
			}
		}
		standalone = false
		if err := turn.step(ctx, selectModel, max(1, batchSize)); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Reuse a preflight result for its first step. A plugin's request selection is
// resolved again on later steps, even when the session's preference is unchanged.
func (turn *promptExecution) modelSelector() promptModelSelector {
	type modelKey struct{ directory, agent, provider, model, variant string }
	var last modelKey
	var selection v2provider.Selection
	var prepared bool
	return func(ctx context.Context, preflight bool) (v2provider.Selection, error) {
		row, err := turn.runtime.writer.sessions.GetV2(ctx, turn.row.ID)
		if err != nil {
			return v2provider.Selection{}, err
		}
		key := modelKey{directory: turn.directory(), agent: row.Agent, provider: row.ProviderID, model: row.ModelID}
		if row.Native != nil && row.Native.Variant != nil {
			key.variant = *row.Native.Variant
		}
		if selection.Provider != nil && key == last && (!selection.RequestScoped || prepared) {
			prepared = preflight
			return selection, nil
		}
		selection, err = turn.runtime.resolveSessionModel(ctx, row, key.directory, "primary")
		last = key
		prepared = preflight && err == nil
		return selection, err
	}
}

type stepAdmission struct {
	batchSize  int
	compaction *compactionRecord
	needsModel bool
}

func (turn *promptExecution) prepareStep(ctx context.Context, mode promptWake, selectModel promptModelSelector) (int, error) {
	for ctx.Err() == nil {
		next, err := turn.deliverStep(ctx, mode)
		if err != nil {
			return 0, err
		}
		switch {
		case next.compaction != nil:
			if _, err := turn.executeCompaction(ctx, *next.compaction, nil, 0); err != nil {
				return 0, err
			}
		case next.needsModel:
			// Preflight before consuming prompts, outside the mutation lock.
			if _, err := selectModel(ctx, true); err != nil {
				return 0, err
			}
			if err := turn.loadReferenceScope(ctx); err != nil {
				return 0, err
			}
			turn.modelReady = true
		default:
			return next.batchSize, nil
		}
	}
	return 0, ctx.Err()
}

func (turn *promptExecution) deliverStep(ctx context.Context, mode promptWake) (stepAdmission, error) {
	writer := turn.runtime.writer
	defer writer.lockMutations()()
	if !turn.current() {
		return stepAdmission{}, session.ErrNotFound
	}
	for {
		items, err := writer.sessions.ListInboxV2(ctx, turn.row.ID)
		if err != nil {
			return stepAdmission{}, err
		}
		item, found := nextInboxItem(items, mode)
		if !found {
			return stepAdmission{}, nil
		}
		switch item.Type {
		case "move":
			if err := turn.deliverMove(ctx, item); err != nil {
				return stepAdmission{}, err
			}
			continue
		case "compaction":
			record, err := turn.startCompaction(ctx, item)
			return stepAdmission{compaction: record}, err
		}
		if !turn.modelReady || !turn.referenceScopeCurrent() {
			return stepAdmission{needsModel: true}, nil
		}
		if err := turn.observeInstructions(ctx); err != nil {
			return stepAdmission{}, err
		}
		if err := turn.deliverPrompt(ctx, item); err != nil {
			return stepAdmission{}, err
		}
		batchSize := 1
		if item.Delivery == inboxSteer {
			for _, next := range items {
				if next.Delivery != inboxSteer || next.ID == item.ID {
					continue
				}
				if next.Type == "move" || next.Type == "compaction" {
					break
				}
				if err := turn.deliverPrompt(ctx, next); err != nil {
					return stepAdmission{}, err
				}
				batchSize++
			}
		}
		return stepAdmission{batchSize: batchSize}, nil
	}
}

func (turn *promptExecution) deliverMove(ctx context.Context, item session.InboxItem) error {
	var move session.V2Move
	if err := json.Unmarshal(item.Payload, &move); err != nil {
		return err
	}
	writer := turn.runtime.writer
	events, err := writer.sessions.ApplyV2Move(ctx, turn.row.ID, move, item.ID, turn.directory())
	if err != nil {
		return err
	}
	turn.runtime.closeModelSocket(turn.row.ID)
	writer.publishMutations(events)
	turn.row.Directory = move.Location.Directory
	turn.row.ProjectID = move.ProjectID
	turn.row.Path = move.Subpath
	turn.environment = ""
	turn.referenceScope = nil
	turn.modelReady = false
	return nil
}

func (turn *promptExecution) deliverPrompt(ctx context.Context, item session.InboxItem) error {
	writer := turn.runtime.writer
	var record map[string]any
	if err := json.Unmarshal(item.Payload, &record); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	record["id"], record["type"], record["time"] = item.ID, item.Type, session.InboxTime{Created: now}
	native, err := json.Marshal(record)
	if err != nil {
		return err
	}
	delivered, seq, err := writer.sessions.DeliverInboxV2(writer.mediaContext(ctx, turn.directory()), turn.row.ID, item.ID, native)
	if err != nil || !delivered {
		return err
	}
	writer.events.publishSession("session.inbox.delivered", seq, 1, turn.directory(),
		inboxEventData{SessionID: turn.row.ID, InboxID: item.ID}, turn.row.ID, now)
	return nil
}

func nextInboxItem(items []session.InboxItem, mode promptWake) (session.InboxItem, bool) {
	var first session.InboxItem
	for _, item := range items {
		if item.Delivery != inboxSteer {
			continue
		}
		if first.ID == "" {
			first = item
		}
		// Compact ahead of steered prompts in the current location.
		if item.Type == "compaction" {
			return item, true
		}
		if item.Type == "move" {
			break
		}
	}
	if first.ID != "" {
		return first, true
	}
	if len(items) > 0 {
		head := items[0]
		if mode >= wakeAll || mode >= wakeControls && (head.Type == "move" || head.Type == "compaction") {
			return head, true
		}
	}
	return session.InboxItem{}, false
}

// current is checked under the shared session mutation lock so a worker
// removed with its session cannot write into a recreated session of the same ID.
func (turn promptExecution) current() bool {
	if turn.automation != nil {
		if turn.automation.Err() != nil {
			return false
		}
		current, err := turn.runtime.writer.sessions.GetV2(turn.automation, turn.row.ID)
		return err == nil && sameSessionOwner(current, turn.row)
	}
	if turn.codeRun != nil {
		return turn.runtime.codeModeJobs.current(turn.codeRun)
	}
	turn.runtime.mu.Lock()
	defer turn.runtime.mu.Unlock()
	return turn.runtime.runs[turn.row.ID] == turn.runState
}

func (turn promptExecution) emitDelta(messageID string, index int, kind, text string) error {
	writer := turn.runtime.writer
	defer writer.lockMutations()()
	if !turn.current() {
		return session.ErrNotFound
	}
	turn.runtime.mu.Lock()
	span := &turn.runState.span
	if span.messageID != messageID || span.index != index {
		*span = livePromptSpan{messageID: messageID, index: index}
	}
	span.text.WriteString(text)
	turn.runtime.mu.Unlock()
	writer.events.publishVolatile("session."+kind+".delta", turn.directory(), map[string]any{
		"sessionID": turn.row.ID, "assistantMessageID": messageID, "ordinal": index, "delta": text,
	})
	return nil
}

func (turn promptExecution) commit(ctx context.Context, kind, directory string, created int64, fields map[string]any, change session.V2TurnChange) error {
	return turn.commitVersion(ctx, kind, 1, directory, created, fields, change)
}

func (turn promptExecution) commitVersion(ctx context.Context, kind string, version int, directory string, created int64, fields map[string]any, change session.V2TurnChange) error {
	return turn.commitEvent(ctx, wireEvent{Type: kind, Created: created}, version, directory, fields, change)
}

func (turn promptExecution) commitEvent(ctx context.Context, event wireEvent, version int, directory string, fields map[string]any, change session.V2TurnChange) error {
	return turn.commitEventAndReport(ctx, event, version, directory, fields, change, nil)
}

func (turn promptExecution) commitEventAndReport(ctx context.Context, event wireEvent, version int, directory string,
	fields map[string]any, change session.V2TurnChange, report *subagentResult,
) error {
	writer := turn.runtime.writer
	defer writer.lockMutations()()
	if !turn.current() {
		return session.ErrNotFound
	}
	if change.Started != nil && turn.row.Native != nil && len(turn.row.Native.Revert) != 0 {
		events, err := writer.sessions.CommitV2Revert(ctx, turn.row.ID)
		if err != nil {
			return err
		}
		if len(events) != 0 {
			// Committing a staged revert clears the previous execution's claim.
			change.PreviousClaim = ""
		}
		writer.publishMutations(events)
	}
	var notice *session.V2ParentNotice
	var update *jobInfo
	var err error
	if change.Completed != nil {
		notice, update, err = turn.parentNotice(ctx, event.Created, report)
		if err != nil {
			return err
		}
	}
	var seq, noticeSeq int64
	ctx = writer.mediaContext(ctx, turn.directory())
	if notice != nil {
		seq, noticeSeq, err = writer.sessions.CommitV2TurnAndNotify(ctx, turn.row.ID, change, *notice)
	} else {
		seq, err = writer.sessions.CommitV2TurnEvent(ctx, turn.row.ID, change)
	}
	if err != nil {
		return err
	}
	if fields == nil {
		fields = make(map[string]any, 1)
	}
	fields["sessionID"] = turn.row.ID
	event.Data = fields
	writer.events.publishDurable(event, turn.row.ID, seq, version, directory)
	if update != nil {
		turn.runtime.publishJob(*update, "")
	}
	if noticeSeq != 0 {
		inbox := promptInbox{writer: writer, wake: turn.runtime.wake}
		inbox.publishAdmission(inbox.sessionDirectory(notice.Parent), notice.Item, noticeSeq)
		if notice.Wake {
			inbox.resumeSynthetic(notice.Parent)
		}
	}
	return nil
}

func (turn promptExecution) finish(ctx context.Context, cause error, shuttingDown bool) error {
	now := time.Now().UnixMilli()
	kind, outcome := "session.execution.succeeded", "succeeded"
	fields := make(map[string]any)
	if cause != nil {
		if errors.Is(cause, context.Canceled) {
			kind, outcome = "session.execution.interrupted", "interrupted"
			if shuttingDown {
				// A shutdown records the interruption without ending the durable execution.
				return turn.commit(ctx, kind, "", now, map[string]any{"reason": "shutdown"}, session.V2TurnChange{})
			}
			fields["reason"] = "user"
		} else {
			kind, outcome = "session.execution.failed", "failed"
			fields["error"] = promptFailure(cause)
		}
	}
	event := wireEvent{ID: id.Ascending(id.Event), Type: kind, Created: now}
	idle := map[string]any{"id": messageIDForEvent(event.ID), "type": "idle", "time": session.InboxTime{Created: now}, "outcome": outcome}
	if fault, ok := fields["error"]; ok {
		idle["error"] = fault
	}
	record, err := json.Marshal(idle)
	if err != nil {
		return fmt.Errorf("encode V2 idle record: %w", err)
	}
	return turn.commitEventAndReport(ctx, event, 1, "", fields, session.V2TurnChange{
		Append: []json.RawMessage{record}, Completed: &now, Outcome: outcome,
	}, turn.subagentResult(cause))
}

func messageIDForEvent(eventID string) string {
	return "msg_" + strings.TrimPrefix(eventID, "evt_")
}
