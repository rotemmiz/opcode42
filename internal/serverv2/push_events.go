package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/rotemmiz/opcode42/internal/push"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

var pushEventTypes = eventFilter{
	"form.created": {}, "form.replied": {}, "form.cancelled": {},
	"permission.asked": {}, "permission.replied": {},
	"session.step.started": {}, "session.execution.succeeded": {}, "session.execution.failed": {},
	"session.execution.interrupted": {}, "session.inbox.enqueued": {},
	"session.viewed": {}, "session.archived": {}, "session.deleted": {},
}

type pushRuntime struct {
	pushRoutes
	prompts *promptRuntime
	cancel  context.CancelFunc
	done    chan struct{}
	stepped map[string]bool
	asking  map[string]map[string]bool
}

type pushEvent struct {
	ID      string          `json:"id"`
	Created int64           `json:"created"`
	Type    string          `json:"type"`
	Data    json.RawMessage `json:"data"`
}

func (runtime *pushRuntime) start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	runtime.cancel, runtime.done = cancel, make(chan struct{})
	runtime.stepped, runtime.asking = make(map[string]bool), make(map[string]map[string]bool)
	sub := runtime.events.subscribe(pushEventTypes)
	go runtime.run(ctx, sub)
}

func (runtime *pushRuntime) close(ctx context.Context) error {
	if runtime == nil {
		return nil
	}
	runtime.cancel()
	select {
	case <-runtime.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (runtime *pushRuntime) run(ctx context.Context, sub *eventSubscriber) {
	defer close(runtime.done)
	defer func() { runtime.events.unsubscribe(sub) }()
	sender := push.NewV2Sender(runtime.store)
	defer sender.Close()
	var workers errgroup.Group
	workers.SetLimit(8)
	defer func() { _ = workers.Wait() }()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.done:
			sub = runtime.events.subscribe(pushEventTypes)
		case frame := <-sub.frames:
			runtime.events.consume(sub, frame)
			var event pushEvent
			if err := json.Unmarshal(bytes.TrimSpace(bytes.TrimPrefix(frame, []byte("data: "))), &event); err != nil {
				slog.Error("decode V2 push event", "error", err)
				continue
			}
			deliveries, err := runtime.handle(ctx, sender, event)
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, session.ErrNotFound) {
				slog.Warn("prepare V2 notification", "event", event.Type, "error", err)
			}
			for _, delivery := range deliveries {
				workers.Go(func() error {
					removed, err := sender.Deliver(ctx, delivery)
					if removed {
						runtime.events.publishVolatile(pushUpdated, "", struct{}{})
					}
					if err != nil && !errors.Is(err, context.Canceled) {
						slog.Warn("send V2 notification", "error", err)
					}
					return nil
				})
			}
		}
	}
}

func (runtime *pushRuntime) handle(ctx context.Context, sender *push.V2Sender, event pushEvent) ([]push.V2Delivery, error) {
	var fields struct {
		SessionID string            `json:"sessionID"`
		RequestID string            `json:"requestID"`
		ID        string            `json:"id"`
		Idle      float64           `json:"idle"`
		Item      session.InboxItem `json:"item"`
		Error     *promptFault      `json:"error"`
	}
	if err := json.Unmarshal(event.Data, &fields); err != nil {
		return nil, err
	}
	sid := fields.SessionID
	switch event.Type {
	case "session.step.started":
		runtime.stepped[sid] = true
	case "session.execution.succeeded", "session.execution.failed", "session.execution.interrupted":
		ran := runtime.stepped[sid]
		delete(runtime.stepped, sid)
		ids := make([]string, 0, len(runtime.asking[sid]))
		for id := range runtime.asking[sid] {
			ids = append(ids, id)
		}
		delete(runtime.asking, sid)
		clears, err := sender.Clear(ctx, ids, "", event.Created)
		if err != nil || event.Type == "session.execution.interrupted" || (!ran && event.Type == "session.execution.succeeded") {
			return clears, err
		}
		wanted, err := runtime.store.HasDevices(ctx)
		if err != nil || !wanted {
			return clears, err
		}
		deliveries, err := runtime.finished(ctx, sender, event, sid, ran, fields.Error)
		return append(clears, deliveries...), err
	case "session.viewed":
		if float64(event.Created)-fields.Idle >= 5000 {
			return sender.Clear(ctx, []string{sid}, "", event.Created)
		}
	case "session.inbox.enqueued":
		if fields.Item.Type == "user" {
			return sender.Clear(ctx, []string{sid}, "", event.Created)
		}
	case "session.archived", "session.deleted":
		if event.Type == "session.deleted" {
			delete(runtime.stepped, sid)
			delete(runtime.asking, sid)
			changed, err := runtime.store.ForgetSession(ctx, sid)
			if err != nil {
				return nil, err
			}
			if changed {
				runtime.events.publishVolatile(pushUpdated, "", struct{}{})
			}
		}
		return sender.Clear(ctx, nil, sid, event.Created)
	case "permission.replied":
		delete(runtime.asking[sid], fields.RequestID)
		return sender.Clear(ctx, []string{fields.RequestID}, "", event.Created)
	case "form.replied", "form.cancelled":
		return sender.Clear(ctx, []string{fields.ID}, "", event.Created)
	case "permission.asked", "form.created":
		wanted, err := runtime.store.HasDevices(ctx)
		if err != nil || !wanted {
			return nil, err
		}
		if event.Type == "permission.asked" {
			return runtime.permission(ctx, sender, event)
		}
		return runtime.question(ctx, sender, event)
	}
	return nil, nil
}

func (runtime *pushRuntime) prepare(ctx context.Context, sender *push.V2Sender, owner session.ReadRow, note push.V2Notification) ([]push.V2Delivery, error) {
	note.SessionID, note.Directory = owner.ID, &owner.Directory
	note.Title = owner.Title
	if note.Title == "" {
		note.Title = "OpenCode"
	}
	return sender.Prepare(ctx, note)
}

func (runtime *pushRuntime) root(ctx context.Context, id string) (session.ReadRow, error) {
	seen := make(map[string]bool)
	for !seen[id] {
		seen[id] = true
		row, err := runtime.sessions.GetV2(ctx, id)
		if err != nil || row.ParentID == "" {
			return row, err
		}
		id = row.ParentID
	}
	return session.ReadRow{}, errors.New("cycle in session ancestry")
}

func (runtime *pushRuntime) permission(ctx context.Context, sender *push.V2Sender, event pushEvent) ([]push.V2Delivery, error) {
	var input permissionRequest
	if err := json.Unmarshal(event.Data, &input); err != nil {
		return nil, err
	}
	owner, err := runtime.root(ctx, input.SessionID)
	if err != nil {
		return nil, err
	}
	if runtime.asking[input.SessionID] == nil {
		runtime.asking[input.SessionID] = make(map[string]bool)
	}
	runtime.asking[input.SessionID][input.ID] = true
	data := map[string]any{"requestID": input.ID, "replySessionID": input.SessionID, "action": input.Action,
		"resources": input.Resources, "decisions": []string{"once", "reject"}}
	if input.Save != nil && len(*input.Save) > 0 {
		data["save"], data["decisions"] = *input.Save, []string{"once", "always", "reject"}
	}
	if input.Message != "" {
		data["message"] = input.Message
	}
	if input.Source != nil {
		data["source"] = input.Source
	}
	return runtime.prepare(ctx, sender, owner, push.V2Notification{ID: input.ID, Type: "permission",
		Time: event.Created, Body: "Needs permission: " + input.Action, Data: data, Attention: true})
}

func (runtime *pushRuntime) question(ctx context.Context, sender *push.V2Sender, event pushEvent) ([]push.V2Delivery, error) {
	var input struct {
		Form formInfo `json:"form"`
	}
	if err := json.Unmarshal(event.Data, &input); err != nil {
		return nil, err
	}
	form := input.Form
	var metadata struct {
		Kind string            `json:"kind"`
		Tool *permissionSource `json:"tool"`
	}
	if json.Unmarshal(form.Metadata, &metadata) != nil || metadata.Kind != "question" ||
		!validSessionID(form.SessionID) || len(form.Fields) == 0 {
		return nil, nil
	}
	owner, err := runtime.root(ctx, form.SessionID)
	if err != nil {
		return nil, err
	}
	field := form.Fields[0]
	data := map[string]any{"formID": form.ID, "replySessionID": form.SessionID, "kind": metadata.Kind, "fieldCount": len(form.Fields)}
	if metadata.Tool != nil && metadata.Tool.MessageID != "" && metadata.Tool.ID != "" {
		metadata.Tool.Type = "tool"
		data["source"] = metadata.Tool
	}
	first := map[string]any{"key": field.Key, "type": field.Type}
	body := form.Title
	if field.Title != nil && *field.Title != "" {
		first["title"], body = *field.Title, *field.Title
	}
	if field.Description != nil && *field.Description != "" {
		first["description"], body = *field.Description, *field.Description
	}
	if field.Type == "string" || field.Type == "multiselect" {
		if len(form.Fields) == 1 {
			data["inlineReply"] = true
		}
		if field.Custom != nil && *field.Custom {
			first["custom"] = true
		}
		if field.Options != nil && len(*field.Options) != 0 {
			options := make([]map[string]any, 0, len(*field.Options))
			for _, option := range *field.Options {
				choice := map[string]any{"label": option.Label}
				if option.Value != option.Label {
					choice["value"] = option.Value
				}
				if option.Description != nil && *option.Description != "" {
					choice["description"] = *option.Description
				}
				options = append(options, choice)
			}
			first["options"] = options
		}
	}
	data["fields"] = []map[string]any{first}
	return runtime.prepare(ctx, sender, owner, push.V2Notification{ID: form.ID, Type: "form",
		Time: event.Created, Body: body, Data: data, Attention: true})
}

func (runtime *pushRuntime) finished(ctx context.Context, sender *push.V2Sender, event pushEvent,
	sid string, ran bool, failure *promptFault,
) ([]push.V2Delivery, error) {
	owner, err := runtime.sessions.GetV2(ctx, sid)
	if err != nil || owner.ParentID != "" {
		return nil, err
	}
	jobs, err := runtime.prompts.sessionJobs(ctx, jobFilter{sessionID: sid, status: "running", descendants: true})
	if err != nil {
		return nil, err
	}
	background := make(map[string]int)
	for _, job := range jobs {
		if event.Type == "session.execution.succeeded" && job.Kind == "subagent" && job.SessionID == sid {
			return nil, nil
		}
		background[job.Kind]++
	}
	body, outcome := "Finished", "succeeded"
	if event.Type == "session.execution.failed" {
		body, outcome = "Failed", "failed"
	}
	data := map[string]any{"outcome": outcome, "idleMessageID": messageIDForEvent(event.ID)}
	if len(background) != 0 {
		data["background"] = background
	}
	if failure != nil {
		report := map[string]any{"type": failure.Type}
		if failure.Message != "" {
			report["message"] = failure.Message
		}
		if failure.Status != 0 {
			report["status"] = failure.Status
		}
		data["error"] = report
	}
	if ran {
		records, err := runtime.prompts.history.List(ctx, sid, transcript.Filter{Type: "assistant", Order: "desc", Limit: 1})
		if err != nil {
			return nil, err
		}
		if len(records) != 0 {
			var assistant assistantTurnRecord
			data["messageID"] = records[0].ID
			if json.Unmarshal(records[0].Native, &assistant) == nil {
				var lines []string
				for _, part := range assistant.Content {
					if part.Type == "text" && part.Text != nil {
						lines = append(lines, *part.Text)
					}
				}
				if text := []rune(strings.TrimSpace(strings.Join(lines, "\n"))); len(text) != 0 {
					data["text"] = string(text[max(0, len(text)-500):])
				}
			}
		}
	}
	return runtime.prepare(ctx, sender, owner, push.V2Notification{ID: sid, Type: "turn",
		Time: event.Created, Body: body, Data: data})
}
