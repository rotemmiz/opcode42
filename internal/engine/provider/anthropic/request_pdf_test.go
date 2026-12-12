package anthropic

import (
	"encoding/json"
	"testing"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

func TestBuildRequestEncodesPDFAndImage(t *testing.T) {
	req := &llm.Request{Messages: []llm.ModelMessage{{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentFile, MediaType: "application/pdf", URL: "data:application/pdf;base64,JVBERg=="},
		{Kind: llm.ContentFile, MediaType: "image/png", URL: "data:image/png;base64,iVBORw=="},
	}}}}
	for _, tc := range []struct {
		name      string
		encodePDF bool
		blockType string
	}{
		{name: "document block", encodePDF: true, blockType: "document"},
		{name: "legacy block", blockType: "image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := New(Options{EncodePDF: tc.encodePDF})
			wire, err := json.Marshal(client.buildRequest(req).Messages[0].Content)
			if err != nil {
				t.Fatal(err)
			}
			want := `[{"type":"` + tc.blockType + `","source":{"type":"base64","media_type":"application/pdf","data":"JVBERg=="}},` +
				`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw=="}}]`
			if string(wire) != want {
				t.Fatalf("content = %s, want %s", wire, want)
			}
		})
	}
}
