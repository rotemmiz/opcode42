package serverv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

func (inbox promptInbox) command(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	value, ok := readV2Payload(w, r, "command")
	if !ok {
		return
	}
	row, directory, ok := inbox.location(w, r, sessionID)
	if !ok {
		return
	}
	name := value["name"].(string)
	if handled, err := inbox.pluginCommand(r.Context(), worktree.Resolve(directory), row, name, value); handled || err != nil {
		if err != nil {
			writeCommandError(w, name, "Plugin command execution failed")
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
		return
	}
	commands, err := loadV2Commands(directory)
	if err != nil {
		writeCommandError(w, name, "Unable to load the workspace commands")
		return
	}
	index := slices.IndexFunc(commands, func(cmd v2Command) bool { return cmd.Name == name })
	if index < 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"_tag": "CommandNotFoundError", "command": name, "message": "Command not found: " + name,
		})
		return
	}
	definition := commands[index]
	if definition.Source != "command" || definition.Subtask || commandShellExpansion.MatchString(definition.Template) {
		writeCommandError(w, name, "This command requires a native command runtime that is unavailable")
		return
	}
	model, ok := commandModel(definition.Model)
	if !ok {
		writeCommandError(w, name, "Invalid command model reference")
		return
	}
	delivery, _ := value["delivery"].(string)
	if delivery == "" {
		delivery = inboxSteer
	}
	args := value["text"].(string)
	delete(value, "name")
	delete(value, "delivery")
	value["text"] = expandCommand(definition.Template, args)
	files, _ := value["files"].([]any)
	for _, raw := range files {
		file := raw.(map[string]any)
		if file["name"] != nil {
			continue
		}
		if uri, err := url.Parse(file["uri"].(string)); err == nil && uri.Scheme == "file" {
			file["name"] = filepath.Base(uri.Path)
		}
	}
	if invalid := prepareInboxPayload(directory, value); invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	payload, err := json.Marshal(value)
	if err != nil {
		writeCommandError(w, name, "Unable to prepare the command input")
		return
	}
	item := session.InboxItem{ID: id.Ascending(id.Message), SessionID: sessionID, Type: "user", Delivery: delivery,
		Payload: payload, Time: session.InboxTime{Created: time.Now().UnixMilli()}}
	if err := inbox.enqueueCommand(r.Context(), row, directory, definition.Agent, model, item); err != nil {
		writeInboxError(w, r, sessionID, item.ID, err)
		return
	}
	if inbox.wake != nil {
		inbox.wake(sessionID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (inbox promptInbox) pluginCommand(ctx context.Context, directory string, row session.ReadRow, name string, value map[string]any) (bool, error) {
	routes := inbox.plugins
	if routes == nil || routes.host == nil {
		return false, nil
	}
	plugins, err := routes.host.Load(ctx, directory, inbox.pluginPrompt, routes.changed(directory))
	if err != nil {
		return false, err
	}
	method := "command." + name
	for _, plugin := range slices.Backward(plugins) {
		if _, ok := plugin.Methods()[method]; !ok {
			continue
		}
		delivery, _ := value["delivery"].(string)
		if delivery == "" {
			delivery = inboxSteer
		}
		prompt := map[string]any{"text": value["text"]}
		for _, field := range []string{"files", "agents", "skills"} {
			if part, ok := value[field]; ok {
				prompt[field] = part
			}
		}
		_, err := plugin.Call(ctx, method, map[string]any{
			"invocation": map[string]any{"sessionID": row.ID, "prompt": prompt, "delivery": delivery},
			"owner":      pluginCommandOwner{row.ID, row.Slug, row.Time.Created},
		})
		return true, err
	}
	return false, nil
}

func (inbox promptInbox) enqueueCommand(ctx context.Context, initial session.ReadRow, directory, agent string, model *session.V2ModelRef, item session.InboxItem) error {
	defer inbox.writer.lockMutations()()
	// Command config and attachments were prepared outside the commit lock.
	row, err := inbox.writer.sessions.GetV2(ctx, item.SessionID)
	if err != nil {
		return err
	}
	if row.Slug != initial.Slug || row.Directory != initial.Directory || row.Time.Created != initial.Time.Created {
		return session.ErrNotFound
	}
	events, seq, err := inbox.writer.sessions.EnqueueV2Command(ctx, item, agent, model)
	if err == nil {
		inbox.writer.publishMutations(events)
		inbox.publishAdmission(directory, item, seq)
	}
	return err
}

func writeCommandError(w http.ResponseWriter, name, message string) {
	writeJSON(w, http.StatusInternalServerError, map[string]string{
		"_tag": "CommandExecutionError", "command": name, "message": message,
	})
}

var commandShellExpansion = regexp.MustCompile("!`[^`]*`")
var commandSlots = regexp.MustCompile(`\$ARGUMENTS|\$[0-9]+`)
var commandArguments = regexp.MustCompile(`"[^"\n]*"|'[^'\n]*'|\S+`)

func expandCommand(template, arguments string) string {
	if !commandSlots.MatchString(template) {
		return strings.TrimSpace(template + "\n\n" + arguments)
	}
	parts := commandArguments.FindAllString(arguments, -1)
	return strings.TrimSpace(commandSlots.ReplaceAllStringFunc(template, func(slot string) string {
		if slot == "$ARGUMENTS" {
			return arguments
		}
		index, err := strconv.Atoi(slot[1:])
		if err != nil || index < 1 || index > len(parts) {
			return ""
		}
		part := parts[index-1]
		if len(part) >= 2 && (part[0] == '"' || part[0] == '\'') && part[0] == part[len(part)-1] {
			part = part[1 : len(part)-1]
		}
		return part
	}))
}

func commandModel(ref string) (*session.V2ModelRef, bool) {
	if ref == "" {
		return nil, true
	}
	provider, model, _ := strings.Cut(ref, "/")
	model, variant, hasVariant := strings.Cut(model, "#")
	if provider == "" || model == "" {
		return nil, false
	}
	selection := &session.V2ModelRef{ProviderID: provider, ID: model}
	if hasVariant {
		selection.Variant = &variant
	}
	return selection, true
}
