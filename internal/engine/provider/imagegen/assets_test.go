package imagegen

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/rotemmiz/opcode42/internal/engine/provider/openai"
)

func TestImageDownloadRejectsRedirectToAnotherLocalOrigin(t *testing.T) {
	var otherCalls atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		otherCalls.Add(1)
	}))
	t.Cleanup(other.Close)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("provider authorization was forwarded to a download")
		}
		http.Redirect(w, r, other.URL+"/private", http.StatusFound)
	}))
	t.Cleanup(origin.Close)
	client := Client{HTTP: openai.New(openai.Options{BaseURL: origin.URL, APIKey: "fixture-key"})}
	_, err := client.Materialize(context.Background(), Generation{files: []imageAsset{{url: origin.URL + "/image"}}})
	if err == nil || otherCalls.Load() != 0 {
		t.Fatalf("expected redirect to fail before any request to the other origin, err=%v calls=%d", err, otherCalls.Load())
	}
}
