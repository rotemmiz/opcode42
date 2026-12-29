package tui

import (
	"testing"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func sampleModelCatalog() []openv2.CatalogModel {
	return []openv2.CatalogModel{
		{Model: openv2.Model{ProviderID: "openai", ID: "gpt-4o"}, Enabled: true},
		{Model: openv2.Model{ProviderID: "anthropic", ID: "claude-sonnet-4"}, Enabled: true},
		{Model: openv2.Model{ProviderID: "anthropic", ID: "claude-opus-4"}, Enabled: true},
		{Model: openv2.Model{ProviderID: "google", ID: "gemini-2.5-flash"}},
	}
}

func TestNativeModelChoices_FiltersEnabledAndSorts(t *testing.T) {
	got := nativeModelChoices(sampleModelCatalog())
	want := []string{
		"anthropic / claude-opus-4",
		"anthropic / claude-sonnet-4",
		"openai / gpt-4o",
	}
	if len(got) != len(want) {
		t.Fatalf("expected %d enabled choices, got %d: %+v", len(want), len(got), got)
	}
	for i, w := range want {
		if got[i].label() != w {
			t.Fatalf("choice %d: want %q got %q", i, w, got[i].label())
		}
	}
}

func TestModelSelIndex_FindsActive(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m.choices = nativeModelChoices(sampleModelCatalog())
	m.model = promptModel{Provider: "openai", Model: "gpt-4o"}
	if got := m.modelSelIndex(); got != 2 {
		t.Fatalf("active model should be index 2, got %d", got)
	}
	m.model = promptModel{Provider: "nope", Model: "nope"} // unknown -> 0
	if got := m.modelSelIndex(); got != 0 {
		t.Fatalf("unknown model should default to 0, got %d", got)
	}
}

func TestModelsModal_SelectSetsModel(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m.choices = nativeModelChoices(sampleModelCatalog())
	m.modal, m.modalSel = modalModels, 1 // anthropic / claude-sonnet-4
	m, _ = step(t, m, key("enter"))
	if m.modal != modalNone {
		t.Fatal("selecting a model should close the modal")
	}
	if m.model.Provider != "anthropic" || m.model.Model != "claude-sonnet-4" {
		t.Fatalf("model not switched: %+v", m.model)
	}
}

func TestPalette_SwitchModelOpensModelsModal(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m.serverVersion = "2.4.5"
	m, _ = step(t, m, key("ctrl+p"))
	m, _ = step(t, m, key("down")) // 1 Switch session
	m, _ = step(t, m, key("down")) // 2 Switch model
	if m.modalSel != 2 {
		t.Fatalf("expected selection 2 (Switch model), got %d", m.modalSel)
	}
	m, cmd := step(t, m, key("enter"))
	if m.modal != modalModels || cmd == nil {
		t.Fatalf("Switch model should open the models modal and load the catalog, modal=%v cmd=%v", m.modal, cmd != nil)
	}
}

func TestNativeModelsLoaded_RehighlightsActiveWhileModalOpen(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m.model = promptModel{Provider: "openai", Model: "gpt-4o"}
	m.modal, m.modalSel = modalModels, 0
	m, _ = step(t, m, nativeModelsMsg{client: m.native, location: m.promptDirectory(), models: sampleModelCatalog()})
	if m.modalSel != 2 {
		t.Fatalf("catalog load should re-highlight the active model (index 2), got %d", m.modalSel)
	}
}
