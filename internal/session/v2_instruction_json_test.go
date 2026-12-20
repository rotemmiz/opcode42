package session

import (
	"encoding/json"
	"testing"
)

func TestV2InstructionJSONEncoding(t *testing.T) {
	for _, test := range []struct {
		name, raw, compact, canonical string
	}{
		{"object ordering", `{"z":"π","10":"ten","2":"two","01":"leading zero","a":[null,false]}`,
			`{"2":"two","10":"ten","z":"π","01":"leading zero","a":[null,false]}`,
			`{"01":"leading zero","10":"ten","2":"two","a":[null,false],"z":"π"}`},
		{"index boundary", `{"4294967295":1,"4294967294":2,"0":3,"00":4}`,
			`{"0":3,"4294967294":2,"4294967295":1,"00":4}`,
			`{"0":3,"00":4,"4294967294":2,"4294967295":1}`},
		{"numeric normalization", ` [9007199254740995, -0, 1e-7, 1e-6, 1e21, 1e20, 1e-400] `,
			`[9007199254740996,0,1e-7,0.000001,1e+21,100000000000000000000,0]`,
			`[9007199254740996,0,1e-7,0.000001,1e+21,100000000000000000000,0]`},
		{"nested and duplicate properties", `{"z":{"z":1e400,"a":1,"\u007a":2},"a":3}`,
			`{"z":{"z":2,"a":1},"a":3}`,
			`{"a":3,"z":{"a":1,"z":2}}`},
		{"string escapes and UTF-16 ordering", `{"\ue000":"\u000A\u0000","\ud83d\ude00":"<\/>\u2028","\ud800":"\ud800"}`,
			`{"` + "\ue000" + `":"\n\u0000","😀":"</>` + "\u2028" + `","\ud800":"\ud800"}`,
			`{"\ud800":"\ud800","😀":"</>` + "\u2028" + `","` + "\ue000" + `":"\n\u0000"}`},
		{"non-finite member", `{"nested":[1e400]}`, "", ""},
		{"trailing JSON", `null null`, "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, encoding := range []struct {
				name   string
				encode func(json.RawMessage) (json.RawMessage, error)
				want   string
			}{
				{"compact", CompactV2InstructionJSON, test.compact},
				{"canonical", canonicalV2InstructionJSON, test.canonical},
			} {
				actual, err := encoding.encode(json.RawMessage(test.raw))
				if test.compact == "" {
					if err == nil {
						t.Errorf("%s accepted %q", encoding.name, actual)
					}
				} else if err != nil || string(actual) != encoding.want {
					t.Errorf("%s encoding = %s, %v; want %s", encoding.name, actual, err, encoding.want)
				}
			}
		})
	}
}
