package pluginbridge

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/rotemmiz/opcode42/internal/storage"
)

func TestV2PluginStorageScanPagination(t *testing.T) {
	ctx := t.Context()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	const pluginID = "plugin-a"
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	const insert = `INSERT INTO v2_plugin_storage (plugin_id, key, value) VALUES (?, ?, ?)`
	for _, key := range []string{"", "A", "a", "a%", "a_", "ab", "ä", "💡"} {
		if _, err := tx.ExecContext(ctx, insert, pluginID, key, `{"x":1}`); err != nil {
			t.Fatal(err)
		}
	}
	for index := range 1010 {
		if _, err := tx.ExecContext(ctx, insert, pluginID, fmt.Sprintf("p:%04d", index), `true`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, insert, "plugin-b", "a%other", `null`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	host := &V2Host{db: db}
	for _, test := range []struct {
		name, options     string
		count             int
		first, last, next string
		hasNext           bool
	}{
		{"default", `{"prefix":"p:"}`, 100, "p:0000", "p:0099", "p:0099", true},
		{"maximum", `{"prefix":"p:","limit":9999}`, 1000, "p:0000", "p:0999", "p:0999", true},
		{"minimum", `{"prefix":"p:","limit":-2}`, 1, "p:0000", "p:0000", "p:0000", true},
		{"fraction", `{"prefix":"p:","limit":2.9}`, 2, "p:0000", "p:0001", "p:0001", true},
		{"continue", `{"prefix":"a","after":"a","limit":2}`, 2, "a%", "a_", "a_", true},
		{"last exactly full", `{"prefix":"p:","after":"p:1008","limit":1}`, 1, "p:1009", "p:1009", "", false},
		{"past end", `{"prefix":"a","after":"z"}`, 0, "", "", "", false},
		{"omitted prefix", `{}`, 0, "", "", "", false},
		{"empty prefix and next", `{"prefix":"","limit":1}`, 1, "", "", "", true},
		{"empty after", `{"prefix":"","after":"","limit":1}`, 1, "A", "A", "A", true},
		{"literal prefix and plugin scope", `{"prefix":"a%"}`, 1, "a%", "a%", "", false},
		{"unicode prefix", `{"prefix":"💡"}`, 1, "💡", "💡", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			page, err := host.scanStorage(ctx, pluginID, json.RawMessage(test.options))
			if err != nil || len(page.Entries) != test.count {
				t.Fatalf("scan returned %d entries, %v; want %d", len(page.Entries), err, test.count)
			}
			if (page.Next != nil) != test.hasNext || page.Next != nil && *page.Next != test.next {
				t.Errorf("next = %v; want %q (present = %t)", page.Next, test.next, test.hasNext)
			}
			if test.count > 0 {
				first, last := page.Entries[0], page.Entries[test.count-1]
				if first.Key != test.first || last.Key != test.last || !json.Valid(first.Value) {
					t.Errorf("bounds = %q, %q; want %q, %q", first.Key, last.Key, test.first, test.last)
				}
			}
		})
	}

	for _, test := range []struct{ options, want string }{
		{`{"prefix":"a","after":"z"}`, `{"entries":[]}`},
		{`{"prefix":"","limit":1}`, `{"entries":[{"key":"","value":{"x":1}}],"next":""}`},
	} {
		page, err := host.scanStorage(ctx, pluginID, json.RawMessage(test.options))
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(page)
		if err != nil || string(body) != test.want {
			t.Errorf("serialized scan = %s, %v; want %s", body, err, test.want)
		}
	}
}
