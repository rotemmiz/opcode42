package v2

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
)

type formTestTransport func(*http.Request) (*http.Response, error)

func (transport formTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestFormsDecodeSpecialNumericBoundsAndPreserveOtherForms(t *testing.T) {
	const directory = "/workspace/with space + λ"
	const response = `{
		"location":{"directory":"/workspace/with space + λ"},
		"data":[
			{
				"id":"frm_special","sessionID":"ses_special","title":"Special bounds",
				"fields":[
					{"key":"amount","type":"number","minimum":"-Infinity","maximum":"Infinity","default":1.25},
					{"key":"count","type":"integer","minimum":"NaN","maximum":0}
				]
			},
			{
				"id":"frm_ordinary","sessionID":"ses_ordinary","title":"Ordinary bounds",
				"fields":[
					{"key":"rate","type":"number","minimum":-2.5,"maximum":7.25,"required":true},
					{"key":"uncapped","type":"integer","maximum":null}
				]
			}
		]
	}`
	transport := formTestTransport(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet || request.URL.Path != "/proxy/api/form" ||
			request.URL.Query().Get("location[directory]") != directory {
			t.Fatalf("unexpected request: %s %s", request.Method, request.URL)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(response)),
		}, nil
	})
	client, err := New("http://example.invalid/proxy", Options{HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	forms, err := client.Forms(t.Context(), directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(forms) != 2 || forms[0].ID != "frm_special" || forms[0].SessionID != "ses_special" ||
		forms[1].ID != "frm_ordinary" || forms[1].SessionID != "ses_ordinary" {
		t.Fatalf("unexpected forms: %+v", forms)
	}
	if len(forms[0].Fields) != 2 || len(forms[1].Fields) != 2 {
		t.Fatalf("unexpected field counts: %+v", forms)
	}
	amount, count := forms[0].Fields[0], forms[0].Fields[1]
	if amount.Key != "amount" || amount.Minimum == nil || !math.IsInf(*amount.Minimum, -1) ||
		amount.Maximum == nil || !math.IsInf(*amount.Maximum, 1) || string(amount.Default) != "1.25" {
		t.Fatalf("unexpected amount field: %+v", amount)
	}
	if count.Key != "count" || count.Minimum == nil || !math.IsNaN(*count.Minimum) ||
		count.Maximum == nil || *count.Maximum != 0 {
		t.Fatalf("unexpected count field: %+v", count)
	}
	rate, uncapped := forms[1].Fields[0], forms[1].Fields[1]
	if rate.Minimum == nil || *rate.Minimum != -2.5 || rate.Maximum == nil || *rate.Maximum != 7.25 ||
		!rate.Required || uncapped.Minimum != nil || uncapped.Maximum != nil {
		t.Fatalf("unexpected ordinary fields: %+v", forms[1].Fields)
	}
}

func TestFormNumericBoundsRejectUnrecognizedStrings(t *testing.T) {
	for _, bound := range []string{`"3"`, `"inf"`, `true`} {
		var field FormField
		if err := json.Unmarshal([]byte(`{"type":"number","minimum":`+bound+`}`), &field); err == nil {
			t.Errorf("decoded invalid bound %s", bound)
		}
	}
}
