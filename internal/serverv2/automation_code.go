package serverv2

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/pluginbridge"
	"github.com/rotemmiz/opcode42/internal/session"
)

const automationCodeTimeout = 30 * time.Second

func (service *automationRuntime) automationCodeHost() *pluginbridge.V2Host {
	if service.prompts == nil || service.prompts.plugins == nil {
		return nil
	}
	host := service.prompts.plugins.host
	if host == nil || !host.HasCodeModeWorker() {
		return nil
	}
	return host
}

func (service *automationRuntime) authorizeAutomationCode(ctx context.Context, row automationRow, owner session.ReadRow) error {
	if owner.ID == "" {
		return automationInvalid("A code action needs a session")
	}
	host := service.automationCodeHost()
	if host == nil {
		return automationInvalid("The Code Mode runtime is unavailable")
	}
	scanCtx, cancel := context.WithTimeout(ctx, automationCodeTimeout)
	defer cancel()
	scan, err := scanAutomationCode(scanCtx, host, row.Action.Code)
	if err != nil {
		return err
	}
	selected, err := service.automationTools(scanCtx, row, scan)
	if err != nil {
		return err
	}
	if selected.unavailable != "" {
		return automationInvalid("Unknown Code Mode tool: " + selected.unavailable)
	}
	return service.authorizeAutomationTools(ctx, owner, selected.actions)
}

func automationCodeDenied(action string, decision permissionDecision) string {
	if decision.Effect == permissionAsk {
		return "Permission " + action + " needs approval, and nobody is present to give it"
	}
	if decision.Message != "" {
		return decision.Message
	}
	return "Permission denied: " + action
}

func (service *automationRuntime) runAutomationCode(ctx context.Context, row *automationRow, settings map[string]any, now int64, manual bool) error {
	const ownerDescription = "The session that authorized this automation's tools"
	if row.CodeInFlight {
		return service.interruptAutomationCode(ctx, row, now)
	}
	owner, err := service.session(ctx, row.SessionID)
	var missing automationSessionMissing
	if errors.As(err, &missing) {
		return service.pauseFailed(ctx, row, now, ownerDescription+" no longer exists")
	}
	if err != nil {
		return err
	}
	if owner.ProjectID != row.ProjectID {
		return service.pauseFailed(ctx, row, now, ownerDescription+" moved to another project")
	}
	host := service.automationCodeHost()
	if host == nil {
		return service.failAutomationCode(ctx, row, manual, "The Code Mode runtime is unavailable")
	}
	runCtx, cancel := context.WithTimeout(ctx, automationCodeTimeout)
	defer cancel()
	scan, err := scanAutomationCode(runCtx, host, row.Action.Code)
	if err != nil {
		return service.failAutomationCode(ctx, row, manual, err.Error())
	}
	selected, err := service.automationTools(runCtx, *row, scan)
	if err != nil {
		return err
	}
	if selected.unavailable != "" {
		row.LastOutcome, row.LastOutput = "skipped", new("skipped: "+selected.unavailable+" unavailable")
		row.retry, row.Time.Updated = nil, now
		if !manual {
			row.advance(time.Now().UnixMilli())
		}
		return service.save(ctx, *row)
	}
	if (len(selected.actions) > 1) && owner.Directory != row.Directory {
		return service.pauseFailed(ctx, row, now, ownerDescription+" moved to another location")
	}
	for _, action := range selected.actions {
		decision, _, required, err := service.permissions.evaluate(runCtx, owner, permissionInput{Action: action, Resources: []string{"*"}})
		if err != nil {
			return err
		}
		if decision.Effect == permissionDeny || required {
			return service.failAutomationCode(ctx, row, manual, automationCodeDenied(action, decision))
		}
	}

	input := map[string]any{"state": row.State, "now": now, "runs": row.RunCount, "args": row.Action.Args}
	program := pluginbridge.CodeModeProgram{
		Code: row.Action.Code, MaxOutputBytes: 32 * 1024, Fetch: true,
		Bindings: map[string]any{"input": input, "state": row.State, "now": now, "runs": row.RunCount, "args": row.Action.Args},
	}
	if selected.full {
		program.WorkingDirectory, program.FileAccess, program.MachinePaths = row.Directory, true, selected.machinePaths
	}
	runCtx = context.WithValue(runCtx, automationPermissionKey{}, automationPermission{owner, selected.actions})
	report, err := host.RunCodeMode(runCtx, program, selected.definitions, service.automationToolRunner(runCtx, *row, owner, now, selected))
	cancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return service.failAutomationCode(ctx, row, manual, "Timed out after 30000ms")
	}
	if err != nil {
		return service.failAutomationCode(ctx, row, manual, err.Error())
	}
	logs := strings.Join(report.Logs, "\n")
	if !report.OK {
		return service.failAutomationCode(ctx, row, manual, codeOutput(report.Error.Message, logs))
	}
	result, err := decodeAutomationCodeResult(report.Value)
	if err != nil {
		return service.failAutomationCode(ctx, row, manual, codeOutput("An automation must return nothing or { state?, done?, send? }: "+err.Error(), logs))
	}
	if result.Prompt == "" {
		row.settleCode(now, manual, result, report.Logs)
		return service.save(ctx, *row)
	}
	return service.deliverAutomationCode(ctx, row, owner, settings, now, manual, result, report.Logs)
}

func (service *automationRuntime) failAutomationCode(ctx context.Context, row *automationRow, manual bool, reason string) error {
	row.LastOutcome, row.LastOutput = "failed", new(boundedAutomationOutput(reason))
	row.retry, row.Time.Updated = nil, time.Now().UnixMilli()
	if !manual {
		row.advance(row.Time.Updated)
	}
	return service.save(ctx, *row)
}

func (row *automationRow) settleCode(now int64, manual bool, result automationCodeResult, output []string) {
	row.LastOutcome, row.LastOutput = "fired", nil
	if len(output) > 0 {
		row.LastOutput = new(boundedAutomationOutput(strings.Join(output, "\n")))
	}
	if !manual && row.NextDueAt != nil && now-*row.NextDueAt >= automationLate {
		row.LastOutcome = "late"
	}
	row.admit(now, true)
	row.Time.Updated = time.Now().UnixMilli()
	if !manual {
		row.advance(row.Time.Updated)
	}
	if result.Done {
		row.Status, row.NextDueAt = "done", nil
	}
	if result.State != nil {
		row.State = result.State
		if string(result.State) == "null" {
			row.State = nil
		}
	}
}

type automationCodeResult struct {
	State    json.RawMessage
	Done     bool
	Prompt   string
	Subagent string
}

func decodeAutomationCodeResult(value json.RawMessage) (automationCodeResult, error) {
	data, err := codeResultFields(value, "state", "done", "send")
	if err != nil {
		return automationCodeResult{}, err
	}
	done := string(data["done"])
	if done != "" && done != "true" && done != "false" {
		return automationCodeResult{}, errors.New("done must be a boolean")
	}
	result := automationCodeResult{State: data["state"], Done: done == "true"}
	rawSend := data["send"]
	if rawSend == nil {
		return result, nil
	}
	send, err := codeResultFields(rawSend, "prompt", "to")
	if err != nil {
		return result, err
	}
	if json.Unmarshal(send["prompt"], &result.Prompt) != nil || strings.TrimSpace(result.Prompt) == "" {
		return result, errors.New("send.prompt must contain text")
	}
	if rawTarget := send["to"]; rawTarget != nil {
		to, err := codeResultFields(rawTarget, "subagent")
		if err != nil {
			return result, err
		}
		if json.Unmarshal(to["subagent"], &result.Subagent) != nil || strings.TrimSpace(result.Subagent) == "" {
			return result, errors.New("send.to.subagent must contain text")
		}
	}
	return result, nil
}

func codeResultFields(raw json.RawMessage, allowed ...string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for key := range fields {
		if !slices.Contains(allowed, key) {
			return nil, fmt.Errorf("unexpected field %q", key)
		}
	}
	return fields, nil
}

func (service *automationRuntime) deliverAutomationCode(ctx context.Context, row *automationRow, owner session.ReadRow,
	settings map[string]any, now int64, manual bool, result automationCodeResult, logs []string,
) error {
	target := owner
	if result.Subagent != "" {
		targetRow := *row
		targetRow.Action.To = &automationTarget{Subagent: result.Subagent}
		var err error
		target, err = service.promptTarget(ctx, targetRow, settings)
		if err != nil {
			var fault automationFault
			if errors.As(err, &fault) && fault.status == http.StatusBadRequest {
				return service.pauseFailed(ctx, row, now, fault.message)
			}
			return service.failAutomationCode(ctx, row, manual, codeOutput(err.Error(), strings.Join(logs, "\n")))
		}
	}
	defer service.inbox.writer.lockMutations()()
	for _, original := range []session.ReadRow{owner, target} {
		current, err := service.session(ctx, original.ID)
		var missing automationSessionMissing
		if errors.As(err, &missing) ||
			err == nil && (current.ProjectID != row.ProjectID || current.Directory != original.Directory ||
				current.Slug != original.Slug || current.Time.Created != original.Time.Created) {
			return service.pauseFailed(ctx, row, now, "The automation target changed before delivery")
		}
		if err != nil {
			return err
		}
		if owner.ID == target.ID {
			break
		}
	}
	item, _, err := row.automationPrompt(target.ID, result.Prompt, now, manual)
	if err != nil {
		return err
	}
	delivery := "Prompted " + target.ID
	if result.Subagent != "" {
		delivery = "Started subagent " + target.ID
	}
	settled := *row
	settled.settleCode(now, manual, result, append([]string{delivery}, logs...))
	receipt, changed, seq, err := service.inbox.writer.sessions.EnqueueV2WithUpdate(
		service.inbox.writer.mediaContext(ctx, target.Directory), item,
		func(tx *sql.Tx) error { return saveAutomation(ctx, settled, tx.ExecContext) },
	)
	if err != nil {
		return fmt.Errorf("deliver automation prompt: %w", err)
	}
	*row = settled
	if changed {
		service.inbox.publishAdmission(target.Directory, receipt, seq)
	}
	service.inbox.wake(target.ID)
	return nil
}

func codeOutput(first, logs string) string {
	if logs == "" {
		return first
	}
	return first + "\n" + logs
}
