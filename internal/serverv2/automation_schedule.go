package serverv2

import (
	"fmt"
	"math"
	"math/bits"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

var (
	automationDurationPattern = regexp.MustCompile(`^(-?\d+(?:\.\d+)?)\s+(nanos?|micros?|millis?|seconds?|minutes?|hours?|days?|weeks?)$`)
	automationRelative        = regexp.MustCompile(`(?i)^in\s+(.+)$`)
	automationCron            = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
	automationUnits           = map[string]float64{
		"nano": 1e-6, "micro": 1e-3, "milli": 1, "second": 1000,
		"minute": 60_000, "hour": 3_600_000, "day": 86_400_000, "week": 604_800_000,
	}
)

func automationDuration(raw string) (float64, bool) {
	match := automationDurationPattern.FindStringSubmatch(raw)
	if len(match) == 0 {
		return 0, false
	}
	value, err := strconv.ParseFloat(match[1], 64)
	ms := value * automationUnits[strings.TrimSuffix(match[2], "s")]
	return ms, err == nil && math.Abs(ms) <= 8.64e15
}

func automationTime(raw string, zone *time.Location, now int64) (int64, bool) {
	value := strings.TrimSpace(raw)
	if relative := automationRelative.FindStringSubmatch(value); len(relative) != 0 {
		delay, ok := automationDuration(relative[1])
		return now + int64(delay), ok && delay > 0
	}
	value = strings.Replace(value, "t", "T", 1)
	value = strings.Replace(value, "z", "Z", 1)
	for _, format := range []string{time.RFC3339Nano, "2006-01-02T15:04Z07:00", "2006-01-02T15:04:05Z0700",
		"2006-01-02T15:04Z0700", "2006-01-02T15:04:05", "2006-01-02T15:04", time.DateTime, time.DateOnly} {
		if parsed, err := time.ParseInLocation(format, value, zone); err == nil {
			return parsed.UnixMilli(), true
		}
	}
	return 0, false
}

func automationZone(configured string) (*time.Location, string, error) {
	if configured == "" {
		configured = os.Getenv("TZ")
		if configured == "" {
			if link, err := os.Readlink("/etc/localtime"); err == nil {
				_, configured, _ = strings.Cut(link, "zoneinfo/")
			}
		}
		if configured == "" {
			return time.Local, "UTC", nil
		}
	}
	zone, err := time.LoadLocation(configured)
	if err != nil || configured == "Local" {
		return nil, "", automationInvalid("Unknown time zone: " + configured)
	}
	return zone, configured, nil
}

func parseAutomationCron(expression string) (cron.Schedule, error) {
	fields := strings.Fields(expression)
	if len(fields) != 5 && len(fields) != 6 {
		return nil, automationInvalid("Invalid number of segments in cron expression")
	}
	schedule, err := automationCron.Parse(expression)
	if err != nil {
		return nil, automationInvalid("Invalid cron expression: " + expression)
	}
	// The parser represents a wildcard with an extra high bit.
	if spec, ok := schedule.(*cron.SpecSchedule); !ok || bits.OnesCount64(spec.Second) != 1 {
		return nil, automationInvalid("cron must run at most once a minute")
	}
	return schedule, nil
}

func nextAutomationCron(schedule cron.Schedule, after time.Time) *int64 {
	for candidate := schedule.Next(after); !candidate.IsZero(); candidate = schedule.Next(candidate) {
		start, _ := candidate.ZoneBounds()
		_, offset := candidate.Zone()
		_, earlierOffset := start.Add(-time.Second).Zone()
		// A repeated wall-clock slot belongs to its earlier occurrence.
		if start.IsZero() || earlierOffset <= offset ||
			!candidate.Before(start.Add(time.Duration(earlierOffset-offset)*time.Second)) {
			ms := candidate.UnixMilli()
			return &ms
		}
	}
	return nil
}

func firstAutomationDue(trigger *automationTrigger, kind string, zone *time.Location, now int64) (*int64, error) {
	var due int64
	switch trigger.Type {
	case "at":
		var ok bool
		if due, ok = automationTime(trigger.At, zone, now); !ok {
			return nil, automationInvalid("Invalid time: " + trigger.At)
		}
		if due <= now {
			return nil, automationInvalid("Time is in the past: " + trigger.At)
		}
		if automationRelative.MatchString(strings.TrimSpace(trigger.At)) {
			trigger.At = time.UnixMilli(due).UTC().Format("2006-01-02T15:04:05.000Z")
		}
	case "every":
		every, ok := automationDuration(trigger.Every)
		switch {
		case !ok:
			return nil, automationInvalid("Invalid duration: " + trigger.Every)
		case every <= 0:
			return nil, automationInvalid("Duration must be positive: " + trigger.Every)
		case kind == "code" && every < 15_000:
			return nil, automationInvalid("every must be at least 15 seconds")
		case kind != "code" && every < 60_000:
			return nil, automationInvalid("every must be at least 1 minute")
		}
		due = now + int64(every)
	case "cron":
		schedule, err := parseAutomationCron(trigger.Cron)
		if err != nil {
			return nil, err
		}
		next := nextAutomationCron(schedule, time.UnixMilli(now).In(zone))
		if next == nil {
			return nil, automationInvalid("cron never runs: " + trigger.Cron)
		}
		return next, nil
	default:
		return nil, fmt.Errorf("unsupported persisted trigger %q", trigger.Type)
	}
	return &due, nil
}

func (row automationInfo) following(now int64) *int64 {
	switch row.Trigger.Type {
	case "every":
		every, ok := automationDuration(row.Trigger.Every)
		if !ok || every < 1 || row.NextDueAt == nil {
			return nil
		}
		phase := *row.NextDueAt
		due := phase + int64((math.Floor(float64(now-phase)/every)+1)*every)
		return &due
	case "cron":
		zone, _, err := automationZone(row.TZ)
		if err == nil {
			if schedule, err := parseAutomationCron(row.Trigger.Cron); err == nil {
				return nextAutomationCron(schedule, time.UnixMilli(now).In(zone))
			}
		}
	}
	return nil
}

func (row automationInfo) finished(next *int64) bool {
	return next == nil || row.Expires != nil && *next > *row.Expires
}
