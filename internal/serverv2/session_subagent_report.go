package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
)

type subagentResult struct {
	state string
	body  string
}

func subagentReply(content []assistantSpan) string {
	var texts []string
	for _, part := range content {
		if part.Type == "text" && part.Text != nil && *part.Text != "" {
			texts = append(texts, *part.Text)
		}
	}
	if len(texts) == 0 {
		return "Subagent completed without a text response."
	}
	return strings.Join(texts, "\n\n")
}

func (turn promptExecution) subagentResult(cause error) *subagentResult {
	if turn.row.ParentID == "" || turn.claimID == "" {
		return nil
	}
	switch {
	case errors.Is(cause, context.Canceled):
		return &subagentResult{state: "cancelled", body: "Subagent cancelled"}
	case cause != nil:
		return &subagentResult{state: "error", body: cause.Error()}
	case turn.lastAssistant != nil:
		return &subagentResult{state: "completed", body: *turn.lastAssistant}
	default:
		return nil
	}
}

// parentNotice runs under the session mutation lock, before terminal state is committed.
func (turn promptExecution) parentNotice(ctx context.Context, now int64, result *subagentResult) (*session.V2ParentNotice, *jobInfo, error) {
	if turn.row.ParentID == "" || turn.claimID == "" {
		return nil, nil, nil
	}
	runtime := turn.runtime
	sessions := runtime.writer.sessions
	job, err := sessions.V2SubagentJob(ctx, turn.row.ID)
	if err != nil {
		return nil, nil, err
	}
	if job == nil && (result == nil || strings.HasPrefix(turn.row.ID, "ses_aut_")) {
		return nil, nil, nil
	}
	notice := &session.V2ParentNotice{ClaimID: turn.claimID}
	var update *jobInfo
	if job != nil {
		notice.JobReceipt = job.ReceiptID
		switch {
		case job.CancelledAt != nil:
			result = &subagentResult{state: "cancelled", body: "Subagent cancelled"}
		default:
			if result == nil {
				result = &subagentResult{state: "completed", body: subagentReply(nil)}
			}
			update = new(subagentJobInfo(*job))
			update.Status, update.Time.Completed = result.state, &now
		}
	}
	child, err := sessions.GetV2(ctx, turn.row.ID)
	if err != nil || child.ParentID == "" || (job == nil && codeModeWorker(child) != nil) {
		return notice, update, err
	}
	parent, err := sessions.GetV2(ctx, child.ParentID)
	if errors.Is(err, session.ErrNotFound) {
		return notice, update, nil
	}
	if err != nil {
		return nil, nil, err
	}
	inactive, err := runtime.inactiveSubagentParent(ctx, parent)
	if inactive || err != nil {
		return notice, update, err
	}
	agent, description, receipt := subagentAgent(child), subagentDescription(child), id.Ascending(id.Message)
	if job != nil {
		if job.ParentID != parent.ID {
			return notice, update, nil
		}
		agent, description, receipt = job.Agent, job.Description, job.ReceiptID
	}
	state, body := result.state, result.body
	lines, err := runtime.activeSubagentWork(ctx, child.ID)
	if err != nil {
		return nil, nil, err
	}
	if len(lines) != 0 {
		if state == "completed" {
			state = "running"
		}
		body += "\n\nBackground work still running:\n" + strings.Join(lines, "\n")
	}
	text := fmt.Sprintf("<background-result kind=\"subagent\" sessionID=\"%s\" state=\"%s\" description=\"%s\">\n%s\n</background-result>",
		child.ID, state, description, body)
	payload, err := json.Marshal(map[string]any{
		"text": text, "description": description,
		"metadata": map[string]string{"source": "subagent", "childID": child.ID, "agent": agent, "state": result.state},
	})
	if err != nil {
		return nil, nil, err
	}
	notice.Parent, notice.Wake = parent, parent.Native == nil || len(parent.Native.Revert) == 0
	notice.Item = session.InboxItem{
		ID: receipt, SessionID: parent.ID, Type: "synthetic", Delivery: inboxSteer,
		Time: session.InboxTime{Created: now}, Payload: payload,
	}
	return notice, update, nil
}

func subagentAgent(row session.ReadRow) string {
	if row.HasAgent {
		return row.Agent
	}
	return "subagent"
}

func subagentDescription(row session.ReadRow) string {
	if row.Native != nil && row.Native.TitlePresent || row.Title != "" {
		return row.Title
	}
	return "Subagent"
}

func (runtime *promptRuntime) inactiveSubagentParent(ctx context.Context, row session.ReadRow) (bool, error) {
	seen := make(map[string]bool)
	for !seen[row.ID] {
		seen[row.ID] = true
		if closedCodeModeWorker(row) {
			return true, nil
		}
		if row.ParentID == "" {
			break
		}
		parent, err := runtime.writer.sessions.GetV2(ctx, row.ParentID)
		if errors.Is(err, session.ErrNotFound) {
			break
		}
		if err != nil {
			return false, err
		}
		row = parent
	}
	return false, nil
}

func (runtime *promptRuntime) activeSubagentWork(ctx context.Context, owner string) ([]string, error) {
	jobs, err := runtime.sessionJobsLocked(ctx, jobFilter{sessionID: owner, status: "running", descendants: true})
	if err != nil {
		return nil, err
	}
	var lines []string
	listed := make(map[string]bool)
	for _, job := range jobs {
		if job.Kind == "subagent" {
			listed[job.ChildSessionID] = true
			lines = append(lines, subagentWorkLine(*job.Agent, job.ChildSessionID, *job.Description))
			continue
		}
		location := ""
		if job.SessionID != owner {
			location = ", in " + job.SessionID
		}
		lines = append(lines, fmt.Sprintf("- shell (%s%s): %s", job.ShellID, location, strings.Join(strings.Fields(job.Command), " ")))
	}
	active := runtime.activeSessions()
	slices.Sort(active)
	parents := make(map[string]string)
	for _, childID := range active {
		if childID == owner || listed[childID] {
			continue
		}
		within, err := runtime.jobSessionDescends(ctx, childID, owner, parents)
		if err != nil {
			return nil, err
		}
		if !within {
			continue
		}
		child, err := runtime.writer.sessions.GetV2(ctx, childID)
		if errors.Is(err, session.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		job, err := runtime.writer.sessions.V2SubagentJob(ctx, childID)
		if err != nil {
			return nil, err
		}
		if job != nil && job.CancelledAt != nil {
			continue
		}
		lines = append(lines, subagentWorkLine(subagentAgent(child), childID, subagentDescription(child)))
	}
	return lines, nil
}

func subagentWorkLine(agent, childID, description string) string {
	return fmt.Sprintf("- subagent (%s, sessionID: %s): %s", agent, childID, strings.Join(strings.Fields(description), " "))
}
