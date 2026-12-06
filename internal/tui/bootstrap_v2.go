package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

const v2HistoryPageSize = 20

// nativeStartup is the first view of an authenticated workspace. The session
// picker can fetch the next page separately while history is loaded for it.
type nativeStartup struct {
	server       openv2.ServerInfo
	location     openv2.Location
	sessions     []Session
	nextSessions string
	selected     *Session
}

func readNativeStartup(ctx context.Context, client *openv2.Client, cfg Config) (nativeStartup, error) {
	var startup nativeStartup
	info, err := client.Info(ctx)
	if err != nil {
		return startup, err
	}
	location, page, err := readNativeWorkspace(ctx, client, cfg.Directory)
	if err != nil {
		return startup, err
	}
	startup.server, startup.location = info, location
	startup.nextSessions = page.Cursor.Next
	for _, row := range page.Data {
		startup.sessions = append(startup.sessions, nativeSession(row))
	}
	selected := cfg.SessionID
	if selected == "" && cfg.Continue && len(startup.sessions) > 0 {
		selected = startup.sessions[0].ID
	}
	if selected == "" {
		return startup, nil
	}
	row, err := client.Session(ctx, selected)
	if err != nil {
		return startup, err
	}
	if cfg.Fork {
		row, err = client.Fork(ctx, row.ID, "")
		if err != nil {
			return startup, err
		}
	}
	session := nativeSession(row)
	startup.selected = &session
	return startup, nil
}

func readNativeWorkspace(ctx context.Context, client *openv2.Client, directory string) (openv2.Location, openv2.Page[openv2.Session], error) {
	location, err := client.Location(ctx, directory)
	var page openv2.Page[openv2.Session]
	if err != nil {
		return location, page, err
	}
	if location.Directory == "" || location.Project.ID == "" {
		return location, page, errors.New("invalid V2 workspace location")
	}
	archive := false
	filter := openv2.SessionFilter{Directory: location.Directory, Project: location.Project.ID, Limit: 50, RootOnly: true, Archived: &archive}
	page, err = client.Sessions(ctx, filter)
	return location, page, err
}

func nativeSession(row openv2.Session) Session {
	result := Session{
		ID: row.ID, ParentID: row.ParentID, Title: row.Title,
		Directory: row.Location.Directory, Cost: row.Cost,
		native: nativeSessionState{agent: row.Agent, updated: row.Time.Updated},
	}
	if row.Model != nil {
		result.native.model = promptModel{Provider: row.Model.ProviderID, Model: row.Model.ID, Variant: row.Model.Variant}
	}
	if row.Revert != nil {
		result.native.revert = row.Revert.MessageID
	}
	result.Tokens.Input = int(row.Tokens.Input)
	result.Tokens.Output = int(row.Tokens.Output)
	result.Tokens.Cache.Read = int(row.Tokens.Cache.Read)
	result.Tokens.Cache.Write = int(row.Tokens.Cache.Write)
	return result
}

// readNativeHistory gets one page of a session transcript. Pagination order
// comes from the server's opaque cursor. Rendering uses durable message IDs.
func readNativeHistory(ctx context.Context, client *openv2.Client, session, cursor string) ([]wireWithParts, string, error) {
	filter := openv2.MessageFilter{Limit: v2HistoryPageSize, Cursor: cursor}
	page, err := client.Messages(ctx, session, filter)
	for errors.Is(err, openv2.ErrResponseTooLarge) && filter.Limit > 1 {
		// The release honors a smaller limit with the same cursor position.
		filter.Limit /= 2
		page, err = client.Messages(ctx, session, filter)
	}
	if err != nil {
		return nil, "", err
	}
	items := make([]wireWithParts, 0, len(page.Data))
	for _, row := range page.Data {
		if row.Type == "user" || row.Type == "assistant" || row.Type == "shell" {
			items = append(items, nativeMessage(session, row))
		}
	}
	next := page.Cursor.Next
	if len(page.Data) == 0 || next == cursor {
		next = ""
	}
	return items, next, nil
}

func nativeContentID(message string, ordinal int) string {
	return fmt.Sprintf("%s:content:%010d", message, ordinal)
}

func nativeMessage(sessionID string, row openv2.Message) wireWithParts {
	message := Message{ID: row.ID, SessionID: sessionID, Role: row.Type, Agent: row.Agent, Created: row.Time.Created}
	if row.Model != nil {
		if row.Type == "user" {
			message.Model = &MessageModel{ProviderID: row.Model.ProviderID, ModelID: row.Model.ID, Variant: row.Model.Variant}
		} else {
			message.ProviderID, message.ModelID, message.Variant = row.Model.ProviderID, row.Model.ID, row.Model.Variant
		}
	}
	if row.Error != nil {
		message.Error = &MsgError{Name: row.Error.Type}
		message.Error.Data.Message = row.Error.Message
	}
	message.Tokens = MessageTokens(row.Tokens)
	time := PartTime{Start: int64(row.Time.Created)}
	if row.Time.Completed != nil {
		time.End = int64(*row.Time.Completed)
	}
	part := func(index int, kind, text string) Part {
		return Part{
			ID:        fmt.Sprintf("%s:content:%010d", row.ID, index),
			MessageID: row.ID, SessionID: sessionID, Type: kind, Text: text, Time: time,
		}
	}
	item := wireWithParts{Info: message}
	if row.Type == "shell" {
		shell := part(0, "tool", "")
		shell.Tool, shell.State = "shell", nativeShellToolState(row)
		item.Parts = append(item.Parts, shell)
		return item
	}
	if row.Type == "user" {
		if row.Text != "" {
			item.Parts = append(item.Parts, part(0, "text", row.Text))
		}
		for index, file := range row.Files {
			attachment := part(index+1, "file", "")
			attachment.Mime, attachment.Filename = file.MIME, file.Name
			attachment.URL = "data:" + file.MIME + ";base64," + file.Data
			item.Parts = append(item.Parts, attachment)
		}
		return item
	}
	for index, content := range row.Content {
		entry := part(index, content.Type, content.Text)
		switch content.Type {
		case "text", "reasoning":
		case "tool":
			entry.Tool, entry.CallID = content.Name, content.ID
			entry.State = nativeToolState(content.State)
		default:
			continue
		}
		item.Parts = append(item.Parts, entry)
	}
	return item
}

func nativeShellToolState(row openv2.Message) json.RawMessage {
	input, _ := json.Marshal(toolInput{Command: row.Command})
	state := toolState{Status: "completed", Input: input}
	switch row.Status {
	case "running":
		state.Status = "running"
	case "timeout":
		state.Status, state.Error = "error", "Shell command timed out"
	case "killed":
		state.Status, state.Error = "error", "Shell command was interrupted"
	case "exited":
		if code := strings.Trim(string(row.Exit), "\""); code != "" && code != "0" {
			state.Status, state.Error = "error", "Shell exited with status "+code
		}
	}
	if row.Output != nil {
		state.Output = row.Output.Output
		if row.Output.Truncated {
			state.Output = strings.TrimRight(state.Output, "\n") + "\n… earlier output truncated"
		}
	}
	data, _ := json.Marshal(state)
	return data
}

func nativeToolState(state *openv2.ToolState) json.RawMessage {
	if state == nil {
		return nil
	}
	result := toolState{Status: state.Status, Input: state.Input, Metadata: state.Metadata}
	if state.Error != nil {
		result.Error = state.Error.Message
	}
	result.Output = nativeToolText(state.Content)
	encoded, _ := json.Marshal(result) // RawMessage fields came from valid JSON.
	return encoded
}

func nativeToolText(content []json.RawMessage) string {
	var lines []string
	for _, raw := range content {
		var item struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &item) == nil && item.Type == "text" {
			lines = append(lines, item.Text)
		}
	}
	return strings.Join(lines, "\n")
}
