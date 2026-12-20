package openai

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

func TestRequestEncoding(t *testing.T) {
	input := strings.Repeat("Codex fixture. ", 90_000)
	for _, encoding := range []string{"gzip", "zstd"} {
		t.Run(encoding, func(t *testing.T) {
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Content-Encoding"); got != encoding {
					t.Errorf("Content-Encoding = %q, want %q", got, encoding)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				decoded, err := decodeFixtureRequest(body, encoding)
				var output map[string]string
				if err != nil || json.Unmarshal(decoded, &output) != nil || output["input"] != input {
					t.Error("encoded HTTP body did not round-trip")
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer endpoint.Close()
			client := New(Options{BaseURL: endpoint.URL, Encoding: encoding})
			resp, err := client.post(t.Context(), "/responses", "text/event-stream", &llm.Request{}, map[string]string{"input": input})
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("HTTP status = %d", resp.StatusCode)
			}
		})
	}
}

func decodeFixtureRequest(body []byte, encoding string) ([]byte, error) {
	if encoding == "zstd" {
		reader, err := zstd.NewReader(nil)
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		return reader.DecodeAll(body, nil)
	}
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	return io.ReadAll(reader)
}
