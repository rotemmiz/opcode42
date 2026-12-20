package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/rotemmiz/opcode42/internal/pluginbridge"
)

func TestCodeModeAPIStreamsAfterHeaderCallback(t *testing.T) {
	run, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	handlerDone := make(chan struct{})
	api := codeModeAPI{run: run, handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		_, _ = io.WriteString(w, "part")
		<-r.Context().Done()
	})}
	headers, cancelHeaders := context.WithCancel(run)
	response, err := api.open(headers, codeModeFetchRequest{Method: http.MethodGet, internalPath: "/api/test"}, t.TempDir())
	cancelHeaders()
	if err != nil {
		t.Fatal(err)
	}
	id := response.(codeModeAPIHeaders).ID
	input, err := json.Marshal(map[string]uint64{"id": id})
	if err != nil {
		t.Fatal(err)
	}
	call := pluginbridge.CodeModeCall{Name: "read", Input: input}
	if _, err := api.access(run, call); err != nil {
		t.Fatalf("response body did not survive the header callback: %v", err)
	}
	read, cancelRead := context.WithCancel(run)
	cancelRead()
	if _, err := api.access(read, call); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled read returned %v", err)
	}
	select {
	case <-handlerDone:
	case <-run.Done():
		t.Fatal("cancelled body read left the internal handler running")
	}
}
