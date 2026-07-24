package tui

import (
	"strings"
	"testing"
)

// TestIngestHistory_PopulatesTokensFromLastMessage (plan 08e §E5) asserts that
// ingestHistory backfills the session's aggregated Tokens from the last
// assistant message's tokens when the session row carries none yet. Without
// this, session.Tokens stay empty until a new turn's session.updated SSE.
func TestIngestHistory_PopulatesTokensFromLastMessage(t *testing.T) {
	s := newStore()
	s.sessions = []Session{{ID: "ses_1", Title: "Draft"}} // Tokens zero — the switch case

	// Build a history: user, assistant w/ tokens, assistant w/ newer tokens.
	// The newest assistant message's tokens must win (mirrors opencode's
	// findLast(role == assistant && tokens.output > 0)).
	var older AssistantTokensBuilder
	older.Input, older.Output = 500, 100
	var newer AssistantTokensBuilder
	newer.Input, newer.Output = 1200, 34
	newer.Cache.Read, newer.Cache.Write = 200, 0

	s = s.ingestHistory("ses_1", []wireWithParts{
		{Info: Message{ID: "msg_u1", SessionID: "ses_1", Role: "user"}, Parts: nil},
		{Info: Message{ID: "msg_a1", SessionID: "ses_1", Role: "assistant", Tokens: older.MessageTokens()}, Parts: nil},
		{Info: Message{ID: "msg_a2", SessionID: "ses_1", Role: "assistant", Tokens: newer.MessageTokens()}, Parts: nil},
	})

	got := s.sessionByID("ses_1")
	if got == nil {
		t.Fatal("session dropped from store")
	}
	if got.Tokens.Input != 1200 || got.Tokens.Output != 34 {
		t.Fatalf("backfilled tokens = in=%d out=%d, want in=1200 out=34 (newer assistant)", got.Tokens.Input, got.Tokens.Output)
	}
	if got.Tokens.Cache.Read != 200 || got.Tokens.Cache.Write != 0 {
		t.Fatalf("backfilled cache = read=%d write=%d, want read=200 write=0", got.Tokens.Cache.Read, got.Tokens.Cache.Write)
	}
	if got.Tokens.Total() != (1200 + 34 + 200 + 0) {
		t.Fatalf("backfilled total = %d, want 1434", got.Tokens.Total())
	}
}

// TestIngestHistory_KeepsSessionTokensWhenAlreadySet (plan 08e §E5) asserts the
// backfill is conditional: when the session row already carries tokens (e.g.
// session.updated arrived first), ingestHistory must NOT overwrite them with
// the last message's tokens — the SSE path is authoritative while a turn runs.
func TestIngestHistory_KeepsSessionTokensWhenAlreadySet(t *testing.T) {
	s := newStore()
	existing := Session{ID: "ses_1", Title: "Live"}
	existing.Tokens.Input, existing.Tokens.Output = 9999, 9999
	s.sessions = []Session{existing}

	var newer AssistantTokensBuilder
	newer.Input, newer.Output = 100, 50
	s = s.ingestHistory("ses_1", []wireWithParts{
		{Info: Message{ID: "msg_a1", SessionID: "ses_1", Role: "assistant", Tokens: newer.MessageTokens()}, Parts: nil},
	})

	got := s.sessionByID("ses_1")
	if got.Tokens.Input != 9999 || got.Tokens.Output != 9999 {
		t.Fatalf("backfill overwrote live tokens: got in=%d out=%d, want 9999/9999", got.Tokens.Input, got.Tokens.Output)
	}
}

// TestIngestHistory_LeavesZeroWhenNoAssistant (plan 08e §E5) asserts the
// backfill is a no-op for a draft session (user-only or no messages): the
// session's Tokens stay zero so CONTEXT shows 0 tokens / 0% used.
func TestIngestHistory_LeavesZeroWhenNoAssistant(t *testing.T) {
	s := newStore()
	s.sessions = []Session{{ID: "ses_1", Title: "Draft"}}
	s = s.ingestHistory("ses_1", []wireWithParts{
		{Info: Message{ID: "msg_u1", SessionID: "ses_1", Role: "user"}, Parts: nil},
	})
	got := s.sessionByID("ses_1")
	if got.Tokens.Total() != 0 {
		t.Fatalf("draft session tokens = %d, want 0", got.Tokens.Total())
	}
}

// TestSidebar_DraftShowsZeroContext (plan 08e §E5 / opencode sidebar
// context.tsx) asserts a session with no assistant tokens renders the same
// three lines as opencode: "0 tokens", "0% used", "$0.00 spent".
func TestSidebar_DraftShowsZeroContext(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1", Provider: "anthropic", Model: "claude-sonnet-4"})
	m.width, m.height = 120, 24
	m.store.sessions = []Session{{ID: "ses_1", Title: "Draft"}}
	m.choices = []modelChoice{
		{Provider: "anthropic", Model: "claude-sonnet-4", ContextLimit: 200000},
	}

	plain := stripANSI(m.sidebarView())
	for _, want := range []string{"0 tokens", "0% used", "$0.00 spent"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("draft sidebar missing %q in:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "—") {
		t.Fatalf("draft sidebar should not show the em-dash placeholder, got:\n%s", plain)
	}
}

// TestSidebar_ContextIgnoresSessionAggregate (opencode sidebar/context.tsx)
// asserts CONTEXT uses the last assistant message total, not session.Tokens
// (which can accumulate into absurd multi-million "in" counts).
func TestSidebar_ContextIgnoresSessionAggregate(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1", Provider: "anthropic", Model: "claude-sonnet-4"})
	m.width, m.height = 120, 24
	ss := Session{ID: "ses_1", Title: "Live"}
	ss.Tokens.Input = 15_000_000 // bogus session aggregate — must not appear
	ss.Cost = 0
	m.store.sessions = []Session{ss}
	m.choices = []modelChoice{
		{Provider: "anthropic", Model: "claude-sonnet-4", ContextLimit: 200000},
	}
	var tok AssistantTokensBuilder
	tok.Input, tok.Output = 88000, 21
	m.store.messages["ses_1"] = []Message{{
		ID: "msg_a1", SessionID: "ses_1", Role: "assistant",
		ProviderID: "anthropic", ModelID: "claude-sonnet-4",
		Tokens: tok.MessageTokens(),
	}}

	plain := stripANSI(m.sidebarView())
	if strings.Contains(plain, "15,000,000") {
		t.Fatalf("CONTEXT used session aggregate instead of last assistant tokens:\n%s", plain)
	}
	for _, want := range []string{"88,021 tokens", "44% used", "$0.00 spent"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("sidebar missing %q in:\n%s", want, plain)
		}
	}
}

// TestSidebar_PercentUsesDefaultLimitWhenModelMissing covers "% used" when
// tokens exist but the model isn't in the providers cache — falls back to
// defaultContextLimit (same as usageChip).
func TestSidebar_PercentUsesDefaultLimitWhenModelMissing(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1", Provider: "anthropic", Model: "claude-sonnet-4"})
	m.width, m.height = 120, 24
	m.store.sessions = []Session{{ID: "ses_1", Title: "Live"}}
	// Empty choices → defaultContextLimit denominator.
	var tok AssistantTokensBuilder
	tok.Input, tok.Output = 64000, 0 // output must be > 0 for last-assistant pick
	tok.Output = 1
	m.store.messages["ses_1"] = []Message{{
		ID: "msg_a1", SessionID: "ses_1", Role: "assistant",
		Tokens: tok.MessageTokens(),
	}}

	plain := stripANSI(m.sidebarView())
	// 64001 / 128000 ≈ 50%
	if !strings.Contains(plain, "64,001 tokens") || !strings.Contains(plain, "50% used") {
		t.Fatalf("expected default-limit percent, got:\n%s", plain)
	}
}

// TestProvidersCache_PersistsAcrossSessionSwitch (plan 08e §E5) asserts that
// the providers catalog (m.choices) is NOT re-fetched on session switch.
// loadProvidersCmd fires only on connectedMsg (once per connection); the
// cache survives a session switch with no re-fetch, so the context gauge can
// resolve the limit synchronously. The test simulates a switch by issuing a
// messagesLoadedMsg (the post-switch event) and asserting m.choices is
// unchanged. (messagesLoadedMsg does emit loadChildrenCmd — that's a different
// concern; the test only checks the providers cache is preserved.)
func TestProvidersCache_PersistsAcrossSessionSwitch(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1", Provider: "anthropic", Model: "claude-sonnet-4"})
	m.width, m.height = 120, 24
	m.choices = []modelChoice{
		{Provider: "anthropic", Model: "claude-sonnet-4", ContextLimit: 200000},
	}
	m.store.sessions = []Session{{ID: "ses_1", Title: "S1"}, {ID: "ses_2", Title: "S2"}}

	// Simulate the post-switch event: messagesLoadedMsg for the new session.
	// The handler may emit a loadChildrenCmd (it does); the assertion is only
	// that m.choices is unchanged — i.e. no loadProvidersCmd was fired.
	m2, _ := step(t, m, messagesLoadedMsg{sessionID: "ses_2", items: nil})
	if len(m2.choices) != 1 || m2.choices[0].ContextLimit != 200000 {
		t.Fatalf("providers cache changed across session switch: %+v", m2.choices)
	}
}

// TestContextLimitForActiveModel (plan 08e §E5) covers the resolver helper
// directly: returns the cached limit when the active model is in the cache,
// zero when the cache is empty or the active model isn't in it.
func TestContextLimitForActiveModel(t *testing.T) {
	m := New(Config{URL: "http://x", Provider: "anthropic", Model: "claude-sonnet-4"})
	m.choices = []modelChoice{
		{Provider: "openai", Model: "gpt-4o", ContextLimit: 128000},
		{Provider: "anthropic", Model: "claude-sonnet-4", ContextLimit: 200000},
	}
	if got := m.contextLimitForActiveModel(); got != 200000 {
		t.Fatalf("contextLimitForActiveModel = %d, want 200000", got)
	}

	// Active model not in cache → 0 (caller falls back to defaultContextLimit).
	m2 := New(Config{URL: "http://x", Provider: "anthropic", Model: "claude-haiku-3"})
	m2.choices = m.choices
	if got := m2.contextLimitForActiveModel(); got != 0 {
		t.Fatalf("contextLimitForActiveModel for unknown model = %d, want 0", got)
	}

	// No model resolved (promptModel not ok) → 0.
	m3 := New(Config{URL: "http://x"})
	if got := m3.contextLimitForActiveModel(); got != 0 {
		t.Fatalf("contextLimitForActiveModel with no active model = %d, want 0", got)
	}
}

// AssistantTokensBuilder is a small test helper that builds a MessageTokens
// value for assistant messages in ingestHistory tests. Keeps the test data
// declarative and the field names close to the wire shape.
type AssistantTokensBuilder struct {
	Input, Output, Reasoning float64
	Cache                    struct {
		Read, Write float64
	}
}

// MessageTokens returns the built MessageTokens value.
func (b AssistantTokensBuilder) MessageTokens() MessageTokens {
	t := MessageTokens{Input: b.Input, Output: b.Output, Reasoning: b.Reasoning}
	t.Cache.Read = b.Cache.Read
	t.Cache.Write = b.Cache.Write
	return t
}
