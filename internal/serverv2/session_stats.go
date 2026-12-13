package serverv2

import (
	"errors"
	"io/fs"
	"math"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Support IANA zones in minimal installations.

	"github.com/rotemmiz/opcode42/internal/session"
)

func sessionStatsHandler(store *session.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var from, to, zone, tools *string
		query := session.V2StatsQuery{To: float64(time.Now().UnixMilli()), TimeZone: time.UTC, Tools: "summary"}
		for _, field := range []struct {
			name   string
			target **string
		}{{"from", &from}, {"to", &to}, {"project", &query.Project}, {"timezone", &zone}, {"tools", &tools}} {
			value, reason := queryString(r.URL.RawQuery, field.name)
			if reason != "" {
				writeJSON(w, http.StatusBadRequest, invalidRequest("Query", field.name, reason))
				return
			}
			*field.target = value
		}
		if tools != nil {
			switch *tools {
			case "none", "summary", "detail":
				query.Tools = *tools
			default:
				writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "tools", `Expected "none" | "summary" | "detail"`))
				return
			}
		}
		start, startOK := parseStatsTime(from)
		end, endOK := parseStatsTime(to)
		if !startOK || !endOK {
			writeUnexpected(w, r, errors.New("invalid V2 session statistics timestamp"))
			return
		}
		query.From = start
		if end != nil {
			query.To = *end
		}
		if zone != nil {
			query.TimeZone = statsTimeZone(*zone)
			if query.TimeZone == nil {
				writeJSON(w, http.StatusBadRequest, apiError{"InvalidRequestError", "Invalid time zone: " + *zone})
				return
			}
		}
		if query.From != nil && *query.From >= query.To {
			writeJSON(w, http.StatusBadRequest, apiError{"InvalidRequestError", "Stats range must end after it starts"})
			return
		}
		result, err := store.StatsV2(r.Context(), query)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, dataResponse[session.V2Stats]{result})
	}
}

func parseStatsTime(value *string) (*float64, bool) {
	if value == nil {
		return nil, true
	}
	number, ok := parseSessionNumber(trimSessionNumber(*value))
	return &number, ok && math.Abs(number) <= maxEpochMillis
}

var statsZoneOffset = regexp.MustCompile(`^([+-])([0-9]{2})(?::?([0-9]{2}))?$`)

func statsTimeZone(name string) *time.Location {
	if strings.EqualFold(name, "UTC") {
		return time.UTC
	}
	if parts := statsZoneOffset.FindStringSubmatch(name); parts != nil {
		hours, _ := strconv.Atoi(parts[2])
		minutes, _ := strconv.Atoi(parts[3])
		if hours > 23 || minutes > 59 {
			return nil
		}
		offset := (hours*60 + minutes) * 60
		if parts[1] == "-" {
			offset = -offset
		}
		return time.FixedZone(name, offset)
	}
	if !fs.ValidPath(name) || name == "." || strings.EqualFold(name, "Local") {
		return nil
	}
	if location, err := time.LoadLocation(name); err == nil {
		return location
	}
	// Intl accepts IANA names case-insensitively. Resolve the spelling
	// against the host's zoneinfo directories before asking Go to load it.
	zones := os.DirFS("/usr/share/zoneinfo")
	path := "."
	for _, part := range strings.Split(name, "/") {
		entries, err := fs.ReadDir(zones, path)
		if err != nil {
			return nil
		}
		found := false
		for _, entry := range entries {
			if strings.EqualFold(part, entry.Name()) {
				path = strings.TrimPrefix(path+"/"+entry.Name(), "./")
				found = true
				break
			}
		}
		if !found {
			return nil
		}
	}
	location, _ := time.LoadLocation(path)
	return location
}
