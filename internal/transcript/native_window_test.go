package transcript

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

func TestNativeWindowKeepsToolAttachments(t *testing.T) {
	const raw = `[{"role":"tool","content":[{"type":"tool-result","id":"call_read","name":"read","result":{"type":"content","value":[{"type":"text","text":"PDF read successfully"},{"type":"file","uri":"data:application/pdf;base64,JVBERg==","mime":"application/pdf","name":"notes.pdf"}]}}]}]`
	messages, err := DecodeModelMessages([]byte(raw), "")
	if err != nil {
		t.Fatal(err)
	}
	want := llm.ContentPart{Kind: llm.ContentToolResult, ToolCallID: "call_read", ToolName: "read", Output: "PDF read successfully",
		ToolFiles: []llm.ContentPart{{Kind: llm.ContentFile, MediaType: "application/pdf", URL: "data:application/pdf;base64,JVBERg==", Filename: "notes.pdf"}}}
	if got := messages[0].Content[0]; !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded tool content = %+v, want %+v", got, want)
	}
	encoded, err := EncodeModelMessages(messages, nil)
	if err != nil {
		t.Fatal(err)
	}
	var before, after any
	if err := json.Unmarshal([]byte(raw), &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &after); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("tool content changed during round trip: %s", encoded)
	}
}
