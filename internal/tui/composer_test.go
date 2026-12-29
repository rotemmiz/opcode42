package tui

import (
	"testing"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func TestSubmit_EmptyIsNoop(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	defer m.Close()
	m.conn = Connected
	m.input.SetValue("   ")
	next, cmd := m.submit()
	if cmd != nil || next.(Model).nativePrompt != nil {
		t.Fatal("empty submit must not start a prompt attempt")
	}
}

func TestNativeModelCatalogUsesDefaultUnlessFlagged(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	defer m.Close()
	model := &openv2.CatalogModel{Model: openv2.Model{ProviderID: "anthropic", ID: "claude-x"}}
	next, _ := m.Update(nativeModelsMsg{client: m.native, fallback: model})
	if mm := next.(Model); mm.model.Provider != "anthropic" || mm.model.Model != "claude-x" {
		t.Fatalf("config did not resolve model: %+v", mm.model)
	}
	m2 := NewV2(Config{URL: "http://x", Provider: "flagp", Model: "flagm"})
	defer m2.Close()
	next2, _ := m2.Update(nativeModelsMsg{client: m2.native, fallback: model})
	if next2.(Model).model.Provider != "flagp" {
		t.Fatal("model flags should take precedence over the V2 catalog default")
	}
}
