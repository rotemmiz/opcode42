package serverv2

import (
	"bytes"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestPersistentPTYUpgradeTicketBoundary(t *testing.T) {
	for _, test := range []struct {
		method, path string
		authorized   bool
	}{
		{"GET", "/api/experimental/persistent-pty/pty_persistent_1/connect?ticket=only", true},
		{"GET", "/api/experimental/persistent-pty/pty_persistent_1/connect/?ticket=only", true},
		{"GET", "/api/experimental/persistent-pty/pty_persistent_1/connect?ticket=", false},
		{"GET", "/api/experimental/persistent-pty/pty_persistent_1/connect?ticket=one&t%69cket=two", false},
		{"GET", "/api/experimental/persistent-pty/pty_persistent_1/connect-token?ticket=only", false},
		{"GET", "/api/experimental/persistent-pty/pty_persistent_1/snapshot?ticket=only", false},
		{"GET", "/api/experimental/persistent-pty/pty_persistent_1/other/connect?ticket=only", false},
		{"GET", "/api/pty/pty_persistent_1/connect?ticket=only", false},
		{"POST", "/api/experimental/persistent-pty/pty_persistent_1/connect?ticket=only", false},
		{"HEAD", "/api/experimental/persistent-pty/pty_persistent_1/connect?ticket=only", false},
	} {
		request := httptest.NewRequest(test.method, test.path, nil)
		if got := isTicketedPersistentPTYConnect(request); got != test.authorized {
			t.Errorf("%s %s bypass = %v, expected %v", request.Method, request.RequestURI, got, test.authorized)
		}
	}
}

func TestPersistentPTYInputProtocol(t *testing.T) {
	terminalData := []byte{0x00, 0xf0, 0x9f, 0x92, 0x8c, 0xff}
	for _, test := range []struct {
		name   string
		frame  []byte
		framed bool
		op     string
		cols   int
		rows   int
		input  []byte
	}{
		{"raw keeps every byte", terminalData, false, "input", 80, 24, terminalData},
		{"framed input", append([]byte{1, 1, 35, 0, 20}, terminalData...), true, "input", 291, 20, terminalData},
		{"framed resize", []byte{0, 0, 96, 0, 36}, true, "control", 96, 36, nil},
		{"short", []byte{1, 1, 35, 0}, true, "", 0, 0, nil},
		{"zero dimension", []byte{1, 0, 96, 0, 0}, true, "", 0, 0, nil},
		{"unknown kind", []byte{2, 1, 35, 0, 20}, true, "", 0, 0, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			operation, cols, rows, input, ok := decodePersistentPTYInput(test.frame, test.framed, 80, 24)
			if ok != (test.op != "") || operation != test.op || cols != test.cols || rows != test.rows || !bytes.Equal(input, test.input) {
				t.Fatalf("input frame decoded as %q %d×%d %x %t", operation, cols, rows, input, ok)
			}
		})
	}
}

func TestPersistentPTYHelperFrameProjection(t *testing.T) {
	part := []byte{0xf0, 0x9f} // The rest of the Unicode character can arrive in the next frame.
	header := make([]byte, 17)
	binary.BigEndian.PutUint64(header[1:9], 14)
	binary.BigEndian.PutUint64(header[9:17], 16)
	out, exited, err := decodePersistentPTYFrame(append(header, part...))
	if err != nil || exited || !out.Binary || !bytes.Equal(out.Data, part) {
		t.Fatalf("binary projection = %#v, exited = %v, error = %v", out, exited, err)
	}
	if _, _, err := decodePersistentPTYFrame(header[:16]); err == nil {
		t.Fatal("accepted a short private output frame")
	}
	for _, test := range []struct {
		input, output string
		exited        bool
	}{
		{`{"type":"resized","rows":24,"cols":80,"generation":7,"checkpoint_base64":"abcd"}`, `{"type":"resized","rows":24,"cols":80,"generation":7,"checkpoint":"abcd"}`, false},
		{`{"type":"controller_changed","attachment_id":null,"generation":8}`, `{"type":"controller_changed","generation":8}`, false},
		{`{"type":"controller_changed","attachment_id":"new","generation":9}`, `{"type":"controller_changed","attachmentID":"new","generation":9}`, false},
		{`{"type":"foreground_process_changed","process":null}`, `{"type":"foreground_process_changed","process":null}`, false},
		{`{"type":"title_changed","title":"build"}`, `{"type":"title_changed","title":"build"}`, false},
		{`{"type":"exited","exit_code":7,"final_offset":100,"output_lines":20}`, `{"type":"exited","exitCode":7,"finalOffset":100}`, true},
		{`{"type":"exited","exit_code":null,"final_offset":100}`, `{"type":"exited","finalOffset":100}`, true},
	} {
		out, exited, err := decodePersistentPTYFrame([]byte(test.input))
		if err != nil || out.Binary || exited != test.exited {
			t.Fatalf("%s = %#v, exited = %v, error = %v", test.input, out, exited, err)
		}
		assertWriteJSON(t, out.Data, test.output)
	}
}

func TestPersistentPTYMalformedUpgradeConsumesTicket(t *testing.T) {
	routes := &persistentPTYRoutes{tickets: newNativePTYTickets()}
	issued, err := routes.tickets.issue(nativePTYTicketScope{ptyID: "pty_persistent_1"})
	if err != nil {
		t.Fatal(err)
	}
	mux := chi.NewRouter()
	mux.Get("/api/experimental/persistent-pty/{ptyID}/connect", routes.connect)
	for _, test := range []struct {
		id, origin string
		status     int
	}{
		{"pty_persistent_2", "", http.StatusForbidden},
		{"pty_persistent_1", "https://unconfigured.invalid", http.StatusForbidden},
		{"pty_persistent_1", "", http.StatusBadRequest},
		{"pty_persistent_1", "", http.StatusForbidden},
	} {
		request := httptest.NewRequest(http.MethodGet, "/api/experimental/persistent-pty/"+test.id+"/connect?cursor=-1&ticket="+issued.Ticket, nil)
		request.Header.Set("Origin", test.origin)
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != test.status || response.Body.Len() != 0 {
			t.Fatalf("id=%s origin=%q: status=%d, expected %d. Content: %q", test.id, test.origin, response.Code, test.status, response.Body)
		}
	}
}
