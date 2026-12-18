package tui

import (
	"encoding/json"
	"sort"
)

// Session is a session list entry.
type Session struct {
	ID        string        `json:"id"`
	ParentID  string        `json:"parentID,omitempty"` // set on sub-agent child sessions
	Title     string        `json:"title"`
	Directory string        `json:"directory"`
	Cost      float64       `json:"cost"`
	Tokens    SessionTokens `json:"tokens"`
	Share     *SessionShare `json:"share,omitempty"`
	native    nativeSessionState
}

// SessionShare carries a published share link (session.share.url).
type SessionShare struct {
	URL string `json:"url"`
}

// SessionTokens is the running token accounting carried on a session.
type SessionTokens struct {
	Input  int `json:"input"`
	Output int `json:"output"`
	Cache  struct {
		Read  int `json:"read"`
		Write int `json:"write"`
	} `json:"cache"`
}

// Total is all tokens attributed to the session (prompt + completion + cache).
func (t SessionTokens) Total() int { return t.Input + t.Output + t.Cache.Read + t.Cache.Write }

// Message is one turn (user/assistant) in a session.
type Message struct {
	ID        string    `json:"id"`
	SessionID string    `json:"sessionID"`
	Role      string    `json:"role"`
	Created   float64   `json:"-"` // native V2 creation time, independent of caller-chosen IDs
	Error     *MsgError `json:"error,omitempty"`
	// Agent is the user/assistant agent name (wire `agent`). Used to restore
	// Build/Plan (etc.) when opening a session — opencode prompt/index.tsx:317-325.
	Agent string `json:"agent,omitempty"`
	// Model is the user-message nested model block ({providerID,modelID,variant}).
	// Assistant messages carry providerID/modelID/variant at the top level instead.
	Model *MessageModel `json:"model,omitempty"`
	// ProviderID / ModelID / Variant are assistant-message top-level fields
	// (openapi AssistantMessage); ignored for display prefs (user Model wins).
	ProviderID string `json:"providerID,omitempty"`
	ModelID    string `json:"modelID,omitempty"`
	Variant    string `json:"variant,omitempty"`
	// Tokens is the assistant message's cumulative token usage (wire field
	// `tokens`). User messages carry no tokens — the field stays zero. The
	// sidebar's context gauge reads the last assistant message's tokens to
	// populate on session switch before a new turn arrives (plan 08e §E5).
	Tokens MessageTokens `json:"tokens,omitempty"`
}

// MessageModel is the user-message model block (openapi UserMessage.model).
type MessageModel struct {
	ProviderID string `json:"providerID"`
	ModelID    string `json:"modelID"`
	Variant    string `json:"variant,omitempty"`
}

// MessageTokens mirrors the assistant message's token accounting block
// (openapi AssistantMessage.tokens). Total is the sum of all directions and
// matches the Session.Tokens aggregate shape so the gauge can read either.
type MessageTokens struct {
	Input     float64 `json:"input"`
	Output    float64 `json:"output"`
	Reasoning float64 `json:"reasoning"`
	Cache     struct {
		Read  float64 `json:"read"`
		Write float64 `json:"write"`
	} `json:"cache"`
}

// Total is all token directions summed (matches SessionTokens.Total).
func (t MessageTokens) Total() float64 {
	return t.Input + t.Output + t.Reasoning + t.Cache.Read + t.Cache.Write
}

// MsgError is an assistant turn's error (NamedError shape {name, data:{message}}).
type MsgError struct {
	Name string `json:"name"`
	Data struct {
		Message string `json:"message"`
	} `json:"data"`
}

// text returns the human-facing error string.
func (e *MsgError) text() string {
	if e.Data.Message != "" {
		return e.Data.Message
	}
	return e.Name
}

// Part is one piece of a message's content. Type discriminates; only the
// relevant fields are populated. State (tool) is kept raw for the renderer.
type Part struct {
	ID        string          `json:"id"`
	MessageID string          `json:"messageID"`
	SessionID string          `json:"sessionID"`
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Tool      string          `json:"tool,omitempty"`
	CallID    string          `json:"callID,omitempty"`
	State     json.RawMessage `json:"state,omitempty"`

	// Time is the part's start/end timestamps (wire field `time`,
	// openapi.json ReasoningPart/TextPart.time). Populated from
	// message.part.updated events. End is 0 while the part is still
	// streaming; the renderer uses End != 0 as the "isDone" signal
	// (plan 17 §D4 — matching opencode's ReasoningPart isDone,
	// tui/routes/session/index.tsx:1585).
	Time PartTime `json:"time,omitempty"`

	// File-part fields (type == "file"; plan 08e §E2). Mime is the file's
	// content type (e.g. "image/png"). URL carries the bytes for inline
	// images as a "data:<mime>;base64,<payload>" URL (the shape opencode's
	// pasteAttachment emits — packages/tui/src/component/prompt/index.tsx:1246
	// and image/image.ts:148). Filename is the optional display name.
	Mime     string `json:"mime,omitempty"`
	URL      string `json:"url,omitempty"`
	Filename string `json:"filename,omitempty"`
}

// PartTime carries the part's start/end timestamps (ms since epoch). Start is
// required by the wire schema; End is set by the daemon when the part
// finalizes. While End == 0 the part is still streaming.
type PartTime struct {
	Start int64 `json:"start"`
	End   int64 `json:"end,omitempty"`
}

// Done reports whether the part has finalized (the daemon set Time.End).
// Used by the reasoning renderer to switch from the streaming spinner header
// to the static "Thought · <duration>" header (plan 17 §D4).
func (t PartTime) Done() bool { return t.End != 0 }

// Duration returns End - Start in milliseconds, clamped at zero. Returns 0
// when the part is still streaming (End == 0) — callers should gate on Done()
// before formatting the duration for display.
func (t PartTime) Duration() int64 {
	if t.End == 0 || t.End < t.Start {
		return 0
	}
	return t.End - t.Start
}

// Permission is a pending permission request (permission.asked) awaiting a reply.
type Permission struct {
	ID         string          `json:"id"`
	SessionID  string          `json:"sessionID"`
	Permission string          `json:"permission"` // the action (e.g. "bash", "edit")
	Metadata   json.RawMessage `json:"metadata"`   // tool-specific detail (command, path, diff…)
	Tool       json.RawMessage `json:"tool"`
	// Patterns is the set of patterns the request would touch (the
	// permission.asked payload's `patterns` field, e.g. ["src/**.go"]).
	// Used by permissionInfo for the title/detail lines.
	Patterns []string `json:"patterns"`
	// Always is the set of patterns an "always" reply would persist as
	// session grants (the permission.asked payload's `always` field). A
	// single "*" means "allow this permission entirely" (the one-liner
	// confirmation, permission.shared.ts:127-129). The "always"
	// confirmation stage (plan 17 §B3) lists these as the patterns that
	// will be allowed until OpenCode is restarted.
	Always []string `json:"always"`
}

// store holds the mirrored, sorted view-state.
type store struct {
	sessions    []Session            // sorted by id
	messages    map[string][]Message // sessionID -> chronological order
	parts       map[string][]Part    // messageID -> sorted by id
	permissions []Permission         // pending permission requests (FIFO)

	// version invalidates the render caches when a store update changes content.
	// Pure scrolling leaves it stable.
	version int
}

func newStore() store {
	return store{
		messages: map[string][]Message{},
		parts:    map[string][]Part{},
	}
}

func mergeMessages(existing []Message, incoming ...Message) []Message {
	byID := make(map[string]Message, len(existing)+len(incoming))
	for _, item := range existing {
		byID[item.ID] = item
	}
	for _, item := range incoming {
		byID[item.ID] = item
	}
	merged := make([]Message, 0, len(byID))
	for _, item := range byID {
		merged = append(merged, item)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].Created != merged[j].Created {
			return merged[i].Created < merged[j].Created
		}
		return merged[i].ID < merged[j].ID
	})
	return merged
}

// upsertByID inserts or replaces an entry in an ID-sorted slice.
func upsertByID[T any](items []T, v T, id func(T) string) []T {
	key := id(v)
	i := sort.Search(len(items), func(i int) bool { return id(items[i]) >= key })
	if i < len(items) && id(items[i]) == key {
		items[i] = v
		return items
	}
	items = append(items, v)
	copy(items[i+1:], items[i:])
	items[i] = v
	return items
}

func upsertSession(items []Session, v Session) []Session {
	return upsertByID(items, v, func(s Session) string { return s.ID })
}

// removeByID drops the first element whose id matches key, preserving order.
func removeByID[T any](items []T, key string, id func(T) string) []T {
	for i := range items {
		if id(items[i]) == key {
			return append(items[:i], items[i+1:]...)
		}
	}
	return items
}

func removeSession(items []Session, id string) []Session {
	for i := range items {
		if items[i].ID == id {
			return append(items[:i], items[i+1:]...)
		}
	}
	return items
}

func decode(raw json.RawMessage, dst any) bool {
	return len(raw) > 0 && json.Unmarshal(raw, dst) == nil
}
