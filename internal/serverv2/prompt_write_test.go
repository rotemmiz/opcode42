package serverv2

import (
	"os"
	"strings"
	"testing"
)

func TestInstallWritePreservesChangesMadeDuringApproval(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	for _, existing := range []string{"edit", "create"} {
		if existing == "edit" {
			if err := root.WriteFile(existing, []byte("original"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		before, err := readWritePreimage(root, existing)
		if err != nil {
			t.Fatal(err)
		}
		if err := root.WriteFile(existing, []byte("user edit"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := installFile(root, existing, strings.NewReader("model write"), before, true, nil); err == nil || !strings.Contains(err.Error(), "changed before approval") {
			t.Fatalf("%s: expected a changed file error, got %v", existing, err)
		}
		data, err := root.ReadFile(existing)
		if err != nil || string(data) != "user edit" {
			t.Fatalf("%s: user edit was lost: %q, %v", existing, data, err)
		}
	}
}
