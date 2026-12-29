package tui

// wireWithParts groups a transcript message and its parts for the store.
type wireWithParts struct {
	Info  Message `json:"info"`
	Parts []Part  `json:"parts"`
}

// ingestHistory loads a session's persisted messages+parts into the store.
// When the session's aggregated Tokens are still zero (a freshly-switched
// session whose session.updated SSE hasn't reported tokens yet — the
// sidebar's context gauge would otherwise blank until a new turn arrives),
// it backfills the session's Tokens from the last assistant message's
// tokens. This mirrors opencode's sidebar context plugin, which reads the
// last assistant message's tokens directly (feature-plugins/sidebar/context.tsx).
// Plan 08e §E5.
func (s store) ingestHistory(sessionID string, items []wireWithParts) store {
	incoming := make([]Message, 0, len(items))
	for _, it := range items {
		incoming = append(incoming, it.Info)
		s.ingestHistoryParts(it)
	}
	s.messages[sessionID] = mergeMessages(s.messages[sessionID], incoming...)
	s.backfillHistoryTokens(sessionID)
	return s
}

func (s store) ingestHistoryParts(item wireWithParts) {
	for _, part := range item.Parts {
		mid := part.MessageID
		if mid == "" {
			mid = item.Info.ID
		}
		s.parts[mid] = upsertByID(s.parts[mid], part, func(part Part) string { return part.ID })
	}
}

func (s store) backfillHistoryTokens(sessionID string) {
	session := s.sessionByID(sessionID)
	if session == nil || session.Tokens.Total() != 0 {
		return
	}
	last := lastAssistantMessageTokens(s.messages[sessionID])
	if last != nil {
		session.Tokens.Input = int(last.Input)
		session.Tokens.Output = int(last.Output)
		session.Tokens.Cache.Read = int(last.Cache.Read)
		session.Tokens.Cache.Write = int(last.Cache.Write)
	}
}

// replaceHistory clears the session's messages/parts then ingests the wire
// payload. Clearing before a post-revert reload drops turns the daemon no
// longer returns.
func (s store) replaceHistory(sessionID string, items []wireWithParts) store {
	for _, msg := range s.messages[sessionID] {
		delete(s.parts, msg.ID)
	}
	s.messages[sessionID] = nil
	return s.ingestHistory(sessionID, items)
}

// sessionByID returns the session with the given id, or nil when absent.
func (s store) sessionByID(id string) *Session {
	for i := range s.sessions {
		if s.sessions[i].ID == id {
			return &s.sessions[i]
		}
	}
	return nil
}

// lastAssistantMessageTokens returns the tokens of the last assistant message
// in the slice that has a non-zero output count, mirroring opencode's
// sidebar context selector (findLast(role == assistant && tokens.output > 0)).
// Returns nil when no such message exists (draft / no completed turns).
func lastAssistantMessageTokens(msgs []Message) *MessageTokens {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := &msgs[i]
		if m.Role != "assistant" {
			continue
		}
		if m.Tokens.Output <= 0 {
			continue
		}
		return &m.Tokens
	}
	return nil
}
