package session

import (
	"encoding/json"
	"testing"

	"github.com/rotemmiz/opcode42/internal/engine/message"
)

func TestStatsV2ReadsLegacyToolsAndIgnoresSessionTotals(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t)
	seedV2WriteTestProjects(t, store)
	row := v2WriteTestRow("ses_stats")
	if _, err := store.CreateV2(ctx, row); err != nil {
		t.Fatal(err)
	}
	legacy := message.NewStore(store.db)
	assistant := &message.AssistantMessage{
		ID: "msg_legacy_stats", SessionID: row.ID, Role: message.RoleAssistant,
		ProviderID: "legacy", ModelID: "model", Cost: 0.25, Tokens: message.TokenCounts{Input: 7},
	}
	assistant.Time.Created = 200
	if err := legacy.PutMessage(ctx, message.Info{Assistant: assistant}); err != nil {
		t.Fatal(err)
	}
	if err := legacy.PutPart(ctx, &message.ToolPart{
		PartBase: message.PartBase{ID: "prt_legacy_stats", SessionID: row.ID, MessageID: assistant.ID},
		Type:     "tool", Tool: "shell", CallID: "call_stats", State: json.RawMessage(`{"status":"completed","time":{"start":203,"end":210}}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitV2TurnEvent(ctx, row.ID, V2TurnChange{Tokens: &Tokens{Input: 999}, Cost: 2}); err != nil {
		t.Fatal(err)
	}
	before, err := store.StatsV2(ctx, V2StatsQuery{To: 500, Tools: "detail"})
	if err != nil {
		t.Fatal(err)
	}
	if before.Range.From != 200 || before.Sessions != 1 || before.Steps != 1 ||
		before.Tokens.Input != 7 || before.Cost != 0.25 || len(before.Models) != 1 || before.Models[0].Model.ProviderID != "legacy" {
		t.Fatalf("unexpected legacy statistics: %+v", before)
	}
	tools := *before.Tools.Usage
	if len(tools) != 1 || tools[0].Name != "shell" || tools[0].Succeeded != 1 ||
		tools[0].DurationP50 == nil || *tools[0].DurationP50 != 7 {
		t.Fatalf("unexpected legacy tool statistics: %+v", tools)
	}
}
