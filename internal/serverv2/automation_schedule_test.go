package serverv2

import (
	"testing"
	"time"
)

func TestAutomationCronDoesNotRepeatFallBackHour(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		expression string
		now        string
		want       string
	}{
		{"*/10 * * * *", "2026-11-01T05:50:00Z", "2026-11-01T07:00:00Z"},
		{"30 1 * * *", "2026-11-01T05:31:00Z", "2026-11-02T06:30:00Z"},
	} {
		t.Run(tc.expression, func(t *testing.T) {
			schedule, err := parseAutomationCron(tc.expression)
			if err != nil {
				t.Fatal(err)
			}
			now, err := time.Parse(time.RFC3339, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			next := nextAutomationCron(schedule, now.In(zone))
			if next == nil {
				t.Fatal("no next due time")
			}
			if got := time.UnixMilli(*next).UTC().Format(time.RFC3339); got != tc.want {
				t.Fatalf("next due time %s, want %s", got, tc.want)
			}
		})
	}
}
