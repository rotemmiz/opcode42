package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/resource"
	"github.com/rotemmiz/opcode42/internal/session"
)

var errClosedSkillSession = errors.New("session is closed")

func (inbox promptInbox) activateSkill(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := fieldSessionPathID(w, r)
	if !ok {
		return
	}
	row, directory, ok := inbox.location(w, r, sessionID)
	if !ok || !acceptJSON(w, r) {
		return
	}
	value, ok := readV2Payload(w, r, "sessionSkill")
	if !ok {
		return
	}
	if closedCodeModeWorker(row) {
		writeInboxConflict(w, sessionID, "Session is closed and read-only: "+sessionID)
		return
	}
	ctx := r.Context()
	routes := inbox.plugins.config
	catalog, err := routes.sessionSkills(ctx, directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	requested := value["id"].(string)
	skill, found := catalog.snapshot.skill(requested)
	if !found || !catalog.allows(requested) {
		writeSkillNotFound(w, requested)
		return
	}
	content, invalid := routes.skillInstructions(ctx, directory, skill, catalog.snapshot.mcp[requested])
	if invalid != nil {
		writeJSON(w, invalid.status, invalid)
		return
	}
	resume, supplied := value["resume"].(bool)
	if err := inbox.commitSkill(ctx, row, directory, skill, content, !supplied || resume); err != nil {
		if errors.Is(err, errClosedSkillSession) {
			writeInboxConflict(w, sessionID, "Session is closed and read-only: "+sessionID)
		} else {
			writeInboxError(w, r, sessionID, "", err)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (inbox promptInbox) commitSkill(ctx context.Context, row session.ReadRow, directory string, skill resource.V2Skill, content string, resume bool) error {
	writer := inbox.writer
	defer writer.lockMutations()()
	current, err := writer.sessions.GetV2(ctx, row.ID)
	if err != nil {
		return err
	}
	if current.Slug != row.Slug || current.Time.Created != row.Time.Created || current.Directory != row.Directory {
		return session.ErrNotFound
	}
	if closedCodeModeWorker(current) {
		return errClosedSkillSession
	}
	created, messageID := time.Now().UnixMilli(), id.Ascending(id.Message)
	record, err := json.Marshal(struct {
		ID    string            `json:"id"`
		Time  session.InboxTime `json:"time"`
		Type  string            `json:"type"`
		Skill string            `json:"skill"`
		Name  string            `json:"name"`
		Text  string            `json:"text"`
	}{messageID, session.InboxTime{Created: created}, "skill", skill.ID, skill.Name, content})
	if err != nil {
		return err
	}
	sequence, err := writer.sessions.CommitV2TurnEvent(ctx, row.ID, session.V2TurnChange{Append: []json.RawMessage{record}})
	if err != nil {
		return err
	}
	eventID := "evt_" + strings.TrimPrefix(messageID, "msg_")
	writer.events.publishSessionID(eventID, "session.skill.activated", sequence, 1, directory,
		map[string]string{"sessionID": row.ID, "id": skill.ID, "name": skill.Name, "text": content}, row.ID, created)
	if resume && inbox.wakeSkill != nil {
		inbox.wakeSkill(row.ID)
	}
	return nil
}

type codeModeSessionMarker struct {
	ChildID    string `json:"childID"`
	Structured *bool  `json:"structured"`
	Closed     bool   `json:"closed"`
}

func codeModeWorker(row session.ReadRow) *codeModeSessionMarker {
	if row.Native == nil || len(row.Native.Metadata) == 0 {
		return nil
	}
	var metadata struct {
		Agent codeModeSessionMarker `json:"codemodeAgent"`
	}
	if json.Unmarshal(row.Native.Metadata, &metadata) != nil || metadata.Agent.ChildID != row.ID || metadata.Agent.Structured == nil {
		return nil
	}
	return &metadata.Agent
}

func closedCodeModeWorker(row session.ReadRow) bool {
	worker := codeModeWorker(row)
	return worker != nil && worker.Closed
}
