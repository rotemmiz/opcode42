package serverv2

import (
	"strings"
	"testing"
)

func TestReadTextPage(t *testing.T) {
	const text = "\ufeffalpha\r\n\r\nlast\n"
	for _, test := range []struct {
		name          string
		offset, limit int
		want          string
		more          bool
	}{
		{"first page", 1, 2, "Read file example, lines 1-2\n1: alpha\n2: \n[Output truncated. Continue reading with offset: 3]", true},
		{"last line", 3, 1, "Read file example, lines 3-3\n3: last", false},
		{"past end", 9, 2, "Read file example, lines 3-3 (offset 9 is past the end; the file has 3 lines)\n3: last", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got, more := readTextPage("example", text, test.offset, test.limit); got != test.want || more != test.more {
				t.Fatalf("readTextPage() = %q, %t; want %q, %t", got, more, test.want, test.more)
			}
		})
	}

	long := strings.Repeat("λ", readLineChars+1)
	got, more := readTextPage("example", strings.Repeat(long+"\n", 30), 1, readPageLines)
	if !more || !strings.Contains(got, "Continue reading with offset: 13") || strings.Count(got, "line truncated") != 12 {
		t.Fatal("readTextPage did not keep its byte budget or continuation offset")
	}
}
