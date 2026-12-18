package serverv2

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/rotemmiz/opcode42/internal/pty"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/v2provider"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

const (
	automationMaxSleep = 30 * time.Second
	automationLate     = int64(time.Minute / time.Millisecond)
)

func (service *automationRuntime) start(parent context.Context) {
	service.ctx, service.cancel = context.WithCancel(parent)
	service.changed, service.done = make(chan struct{}, 1), make(chan struct{})
	go service.loop()
}

func (service *automationRuntime) close(ctx context.Context) error {
	if service == nil {
		return nil
	}
	service.cancel()
	select {
	case <-service.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (service *automationRuntime) signal() {
	select {
	case service.changed <- struct{}{}:
	default:
	}
}

func (service *automationRuntime) loop() {
	defer close(service.done)
	defer func() {
		// Stop admitting workers before waiting for their completion.
		service.workersMu.Lock()
		service.stopped = true
		service.workersMu.Unlock()
		service.workers.Wait()
	}()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-service.changed:
		case <-timer.C:
		case <-service.ctx.Done():
			return
		}
		if service.ctx.Err() != nil {
			return
		}
		wait, err := service.tick(service.ctx)
		if err != nil && service.ctx.Err() == nil {
			slog.Warn("Automation scheduler could not check timers", "error", err)
		}
		timer.Reset(wait)
	}
}

func (service *automationRuntime) tick(ctx context.Context) (time.Duration, error) {
	for range 16 {
		var key string
		var due int64
		err := service.db.QueryRowContext(ctx, `
			SELECT id, wake_at FROM automation_v2
			WHERE wake_at IS NOT NULL ORDER BY wake_at, id LIMIT 1`).Scan(&key, &due)
		if errors.Is(err, sql.ErrNoRows) {
			return automationMaxSleep, nil
		}
		if err != nil {
			return automationMaxSleep, err
		}
		if wait := time.Until(time.UnixMilli(due)); wait > 0 {
			return min(automationMaxSleep, wait), nil
		}
		if err := service.runDue(ctx, key); err != nil {
			return time.Second, err
		}
	}
	return 0, nil
}

func (service *automationRuntime) runDue(ctx context.Context, key string) error {
	unlock, err := service.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	row, err := service.read(ctx, key)
	var fault automationFault
	if errors.As(err, &fault) && fault.status == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	if row.CodeInFlight {
		return service.interruptAutomationCode(ctx, &row, now)
	}
	if row.Status != "active" || row.NextDueAt == nil || *row.NextDueAt > now || row.retry != nil && *row.retry > now {
		return nil
	}
	if row.Expires != nil && now > *row.Expires && now-*row.NextDueAt >= automationLate {
		row.Time.Updated = now
		row.Status, row.NextDueAt, row.retry, row.LastOutcome = "done", nil, nil, "expired"
		return service.save(ctx, row)
	}
	settings, err := service.readSettings(row.Directory)
	switch {
	case errors.Is(err, automationDisabled):
		retry := now + int64(time.Hour/time.Millisecond)
		row.LastOutcome, row.retry, row.Time.Updated = "disabled", &retry, now
		return service.save(ctx, row)
	case errors.Is(err, os.ErrNotExist):
		return service.pauseFailed(ctx, &row, now, "Directory no longer exists: "+row.Directory)
	case err != nil:
		return service.runFailed(ctx, &row, now, err, false)
	}
	_, err = service.run(ctx, row, settings, now, false)
	return err
}

func (service *automationRuntime) resolveAction(ctx context.Context, row *automationRow, owner session.ReadRow, settings map[string]any) error {
	switch row.Action.Type {
	case "shell":
		if row.SessionID == "" {
			return automationInvalid("A shell action needs a session")
		}
		if service.shells == nil {
			return automationInvalid("The shell service is unavailable")
		}
		cwd, err := filepath.EvalSymlinks(row.Directory)
		if err != nil {
			return err
		}
		preferred, _ := settings["shell"].(string)
		program := pty.ResolveNativeShell(preferred, false)
		resources, _, external, err := deriveShellPermissions(row.Action.Command, row.Directory, cwd, program)
		if err != nil {
			return automationInvalid(err.Error())
		}
		if len(external) != 0 {
			if err := service.unattended(ctx, owner, "external_directory", external); err != nil {
				return err
			}
		}
		if len(resources) == 0 {
			resources = []string{row.Action.Command}
		}
		if err := service.unattended(ctx, owner, "shell", resources); err != nil {
			return err
		}
		row.shell, row.cwd = program, cwd
		return nil
	case "prompt":
		if row.Action.To == nil {
			if owner.ID == "" {
				return automationInvalid("A prompt action needs `to` when there is no session")
			}
			row.Action.To = &automationTarget{Session: owner.ID}
		}
		target := row.Action.To
		if target.Session != "" {
			session, err := service.session(ctx, target.Session)
			if err != nil {
				return err
			}
			if session.ProjectID != row.ProjectID {
				return automationInvalid("Session " + target.Session + " is in another project")
			}
			return nil
		}
		if owner.ID == "" {
			return automationInvalid("A prompt to a subagent needs a session to be its parent")
		}
		_, err := service.subagent(ctx, owner, target.Subagent, settings)
		return err
	case "code":
		return service.authorizeAutomationCode(ctx, *row, owner)
	}
	return automationInvalid("Unsupported automation action")
}

func (service *automationRuntime) unattended(ctx context.Context, owner session.ReadRow, action string, resources []string) error {
	decision, _, _, err := service.permissions.evaluate(ctx, owner, permissionInput{Action: action, Resources: resources})
	if err != nil {
		return err
	}
	if decision.Effect == permissionAllow {
		return nil
	}
	message := decision.Message
	if message == "" {
		message = "Permission denied: " + action
		if decision.Effect == permissionAsk {
			message = "Permission " + action + " needs approval, and nobody is present to give it"
		}
	}
	return automationFault{http.StatusForbidden, message, ""}
}

func (service *automationRuntime) subagent(ctx context.Context, owner session.ReadRow, name string, settings map[string]any) (*writeModel, error) {
	if err := service.prompts.checkSubagentDepth(ctx, owner, settings); err != nil {
		return nil, automationInvalid(err.Error())
	}
	profile, entry, err := v2provider.SelectAgent(owner.Directory, name, settings)
	if err != nil {
		return nil, automationInvalid("Unknown agent: " + name)
	}
	mode, _ := entry["mode"].(string)
	if mode == "primary" || mode == "" && profile.Mode == "primary" {
		return nil, automationInvalid("Agent " + name + " cannot run as a subagent")
	}
	if err := service.unattended(ctx, owner, "subagent", []string{name}); err != nil {
		return nil, err
	}
	if model := v2provider.AgentModel(profile, entry); model != nil {
		ref := &writeModel{ProviderID: model["providerID"], ID: model["id"]}
		if variant := model["variant"]; variant != "" {
			ref.Variant = &variant
		}
		return ref, nil
	}
	if !owner.HasModel {
		return nil, nil
	}
	ref := &writeModel{ProviderID: owner.ProviderID, ID: owner.ModelID}
	if owner.Native != nil {
		ref.Variant = owner.Native.Variant
	}
	return ref, nil
}

func (row *automationRow) admit(now int64, manual bool) {
	row.RunCount++
	row.LastRunAt, row.retry, row.Time.Updated = &now, nil, now
	if !manual {
		row.advance(now)
	}
}

func (row *automationRow) advance(now int64) {
	row.NextDueAt = row.following(now)
	if row.finished(row.NextDueAt) {
		row.Status, row.NextDueAt = "done", nil
	}
}

func (service *automationRuntime) run(ctx context.Context, row automationRow, settings map[string]any, now int64, manual bool) (automationRow, error) {
	if settings == nil {
		err := service.pauseFailed(ctx, &row, now, "Directory no longer exists: "+row.Directory)
		return row, err
	}
	switch row.Action.Type {
	case "shell":
		err := service.runShell(ctx, &row, now, manual)
		return row, err
	case "code":
		err := service.runAutomationCode(ctx, &row, settings, now, manual)
		return row, err
	}
	err := service.runPrompt(ctx, &row, settings, now, manual)
	if err == nil {
		return row, nil
	}
	var fault automationFault
	if errors.As(err, &fault) && fault.status == http.StatusBadRequest {
		err = service.pauseFailed(ctx, &row, now, fault.message)
	} else {
		err = service.runFailed(ctx, &row, now, err, manual)
	}
	return row, err
}

func (service *automationRuntime) pauseFailed(ctx context.Context, row *automationRow, now int64, message string) error {
	row.Status, row.retry, row.Time.Updated = "paused", nil, now
	row.LastOutcome, row.LastOutput = "failed", &message
	return service.save(ctx, *row)
}

func (service *automationRuntime) runFailed(ctx context.Context, row *automationRow, now int64, failure error, manual bool) error {
	message := boundedAutomationOutput(failure.Error())
	row.Time.Updated, row.LastOutcome, row.LastOutput = now, "failed", &message
	if !manual {
		retry := now + int64(5*time.Minute/time.Millisecond)
		row.retry = &retry
	}
	return service.save(ctx, *row)
}

func (service *automationRuntime) runShell(ctx context.Context, row *automationRow, now int64, manual bool) error {
	defer service.inbox.writer.lockMutations()()
	owner, err := service.session(ctx, row.SessionID)
	var missing automationSessionMissing
	if errors.As(err, &missing) {
		return service.pauseFailed(ctx, row, now, "The session that authorized this command no longer exists")
	}
	if err != nil {
		return err
	}
	if owner.ProjectID != row.ProjectID || owner.Directory != row.Directory {
		return service.pauseFailed(ctx, row, now, "The session that authorized this command moved to another location")
	}
	cwd, err := filepath.EvalSymlinks(row.Directory)
	if err != nil || cwd != row.cwd {
		return service.pauseFailed(ctx, row, now, "The authorized working directory changed: "+row.Directory)
	}
	if service.shells == nil || row.shell == "" {
		return service.pauseFailed(ctx, row, now, "The shell service is unavailable")
	}
	service.workersMu.Lock()
	defer service.workersMu.Unlock()
	if service.stopped || service.ctx.Err() != nil {
		return context.Canceled
	}
	// Claim a shell run before launching it. An interrupted launch cannot
	// duplicate that run's external side effects when another listener starts.
	row.admit(now, manual)
	if err := service.save(ctx, *row); err != nil {
		return err
	}
	process, err := service.shells.Start(service.ctx, v2shell.StartOptions{
		Location: row.Directory, Cwd: cwd, Command: row.Action.Command, Shell: row.shell,
		SessionID: owner.ID, Metadata: map[string]any{"sessionID": owner.ID},
	}, func(info v2shell.Info) {
		service.inbox.writer.events.publishVolatile("shell.created", row.Directory, map[string]any{"info": info})
	})
	if err != nil {
		return service.runFailed(service.ctx, row, now, errors.New(shellSpawnMessage(row.Action.Command, row.shell, err)), true)
	}
	key, run := row.ID, row.RunCount
	service.workers.Go(func() { service.finishShell(process, key, run) })
	return nil
}

func (service *automationRuntime) finishShell(process *v2shell.Process, key string, run int) {
	info, err := process.Wait(service.ctx)
	if err != nil {
		process.Stop()
		return
	}
	page, err := process.ReadOutput(0, 32*1024)
	output := page.Output
	outcome, exit := "failed", "unknown"
	if info.Exit != nil {
		exit = strconv.Itoa(*info.Exit)
		if *info.Exit == 0 && err == nil {
			outcome = "fired"
		}
	}
	if err != nil {
		output = err.Error()
	}
	message := boundedAutomationOutput("Exit code: " + exit + "\n" + output)
	ctx := service.ctx
	unlock, err := service.lock(ctx)
	if err != nil {
		return
	}
	defer unlock()
	row, err := service.read(ctx, key)
	if err == nil && row.RunCount == run && row.Status != "paused" {
		row.LastOutcome, row.LastOutput, row.Time.Updated = outcome, &message, time.Now().UnixMilli()
		if err := service.save(ctx, row); err != nil && ctx.Err() == nil {
			slog.Warn("Could not record automation shell result", "id", key, "error", err)
		}
	}
}

func (service *automationRuntime) runPrompt(ctx context.Context, row *automationRow, settings map[string]any, now int64, manual bool) error {
	target, err := service.promptTarget(ctx, *row, settings)
	if err != nil {
		return err
	}
	defer service.inbox.writer.lockMutations()()
	target, err = service.session(ctx, target.ID)
	if err != nil {
		return err
	}
	if target.ProjectID != row.ProjectID {
		return automationInvalid("Target session " + target.ID + " moved to another project")
	}
	// Coalesce an unchanged timer prompt already waiting in the same inbox.
	if row.Action.To.Session != "" && row.RunCount > 0 {
		waiting, err := service.inbox.writer.sessions.ListInboxV2(ctx, target.ID)
		if err != nil {
			return err
		}
		for _, item := range waiting {
			if item.ID == row.messageID(row.RunCount) {
				row.LastOutcome, row.retry, row.Time.Updated = "skipped", nil, now
				if !manual {
					row.advance(now)
				}
				if err := service.save(ctx, *row); err != nil {
					return err
				}
				service.inbox.wake(target.ID)
				return nil
			}
		}
	}
	item, late, err := row.automationPrompt(target.ID, row.Action.Prompt, now, manual)
	if err != nil {
		return err
	}
	// The ID is stable if the listener stops between these two writes.
	receipt, err := service.inbox.enqueue(ctx, target.Directory, item)
	if err != nil {
		return err
	}
	now = receipt.Time.Created
	row.admit(now, true)
	if !manual {
		row.advance(time.Now().UnixMilli())
	}
	output := "Prompted " + target.ID
	if row.Action.To.Subagent != "" {
		output = "Started subagent " + target.ID
	}
	row.LastOutcome, row.LastOutput = "fired", &output
	if late {
		row.LastOutcome = "late"
	}
	if err := service.save(ctx, *row); err != nil {
		return err
	}
	service.inbox.wake(target.ID)
	return nil
}

func (row automationRow) automationPrompt(target, text string, now int64, manual bool) (session.InboxItem, bool, error) {
	due := now
	if !manual && row.NextDueAt != nil {
		due = *row.NextDueAt
	}
	run := row.RunCount + 1
	messageID := row.messageID(run)
	if row.Action.Type == "code" {
		messageID += "_send"
	}
	late := now-due >= automationLate
	payload, err := json.Marshal(map[string]any{
		"text": text, "metadata": map[string]any{"automation": map[string]any{
			"id": row.ID, "name": row.Name, "run": run, "dueAt": due, "late": late,
		}},
	})
	return session.InboxItem{
		ID: messageID, SessionID: target, Delivery: inboxSteer, Type: "user",
		Payload: payload, Time: session.InboxTime{Created: now},
	}, late, err
}

func (row automationRow) messageID(run int) string { return fmt.Sprintf("msg_%s_%d", row.ID, run) }

func (service *automationRuntime) promptTarget(ctx context.Context, row automationRow, settings map[string]any) (session.ReadRow, error) {
	to := row.Action.To
	if to == nil {
		return session.ReadRow{}, automationInvalid("The automation has no prompt target")
	}
	if to.Session != "" {
		target, err := service.session(ctx, to.Session)
		var missing automationSessionMissing
		if errors.As(err, &missing) {
			return target, automationInvalid("Target session " + to.Session + " no longer exists")
		}
		if err == nil && target.ProjectID != row.ProjectID {
			return target, automationInvalid("Target session " + to.Session + " moved to another project")
		}
		return target, err
	}
	owner, err := service.session(ctx, row.SessionID)
	var missing automationSessionMissing
	if errors.As(err, &missing) {
		return owner, automationInvalid("The session that created this automation no longer exists")
	}
	if err != nil {
		return owner, err
	}
	if owner.ProjectID != row.ProjectID || owner.Directory != row.Directory {
		return owner, automationInvalid("The session that created this automation moved to another location")
	}
	model, err := service.subagent(ctx, owner, to.Subagent, settings)
	if err != nil {
		return session.ReadRow{}, err
	}
	childID := fmt.Sprintf("ses_%s_%d", row.ID, row.RunCount+1)
	child, err := service.inbox.writer.createSession(ctx, createPayload{
		ID: &childID, ParentID: &owner.ID, Title: &row.Name, Agent: &to.Subagent, Model: model,
	})
	if err == nil && (child.ParentID != owner.ID || child.Agent != to.Subagent ||
		child.ProjectID != row.ProjectID || child.Directory != owner.Directory) {
		return session.ReadRow{}, automationInvalid("Run child " + childID + " has a different parent, agent, project or location")
	}
	return child, err
}

func boundedAutomationOutput(value string) string {
	const maxBytes = 32 * 1024
	if len(value) <= maxBytes {
		return value
	}
	end := maxBytes - len("…")
	for !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end] + "…"
}
