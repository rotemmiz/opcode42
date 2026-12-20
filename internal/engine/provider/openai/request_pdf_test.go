package openai

import (
	"encoding/json"
	"testing"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

func TestBuildRequestEncodesPDFAndImage(t *testing.T) {
	const pdf = "data:application/pdf;base64,JVBERg=="
	const image = "data:image/png;base64,iVBORw=="
	req := &llm.Request{Messages: []llm.ModelMessage{{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentFile, MediaType: "application/pdf", URL: pdf, Filename: "prompt.pdf"},
		{Kind: llm.ContentFile, MediaType: "image/png", URL: image},
	}}}}
	for _, tc := range []struct {
		name      string
		encodePDF bool
		wantPDF   string
	}{
		{name: "file part", encodePDF: true, wantPDF: `{"type":"file","file":{"filename":"prompt.pdf","file_data":"` + pdf + `"}}`},
		{name: "legacy part", wantPDF: `{"type":"image_url","image_url":{"url":"` + pdf + `"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := New(Options{EncodePDF: tc.encodePDF})
			wire, err := json.Marshal(client.buildRequest(req).Messages[0])
			if err != nil {
				t.Fatal(err)
			}
			want := `{"role":"user","content":[` + tc.wantPDF + `,{"type":"image_url","image_url":{"url":"` + image + `"}}]}`
			if string(wire) != want {
				t.Fatalf("message = %s, want %s", wire, want)
			}
		})
	}
}
