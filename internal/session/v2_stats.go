package session

import (
	"cmp"
	"context"
	"database/sql"
	"math"
	"slices"
	"time"
)

// V2StatsQuery selects a half-open time range over the local transcript.
type V2StatsQuery struct {
	From     *float64
	To       float64
	Project  *string
	TimeZone *time.Location
	Tools    string
}

// V2Stats reports activity and usage from one database snapshot.
type V2Stats struct {
	Range      v2StatsRange   `json:"range"`
	Sessions   int            `json:"sessions"`
	Subagents  int            `json:"subagents"`
	Prompts    int            `json:"prompts"`
	Steps      int            `json:"steps"`
	Tokens     Tokens         `json:"tokens"`
	Cost       float64        `json:"cost"`
	Tools      v2StatsTools   `json:"tools"`
	ActiveDays int            `json:"activeDays"`
	Streak     int            `json:"streak"`
	Activity   []v2StatsDay   `json:"activity"`
	Models     []v2StatsModel `json:"models"`
}

type v2StatsRange struct {
	From float64 `json:"from"`
	To   float64 `json:"to"`
}

type v2StatsDay struct {
	Date  string `json:"date"`
	Steps int    `json:"steps"`
}

type v2StatsModel struct {
	Model  V2ModelRef `json:"model"`
	Steps  int        `json:"steps"`
	Tokens Tokens     `json:"tokens"`
	Cost   float64    `json:"cost"`
}

type v2StatsTools struct {
	Mode   string         `json:"mode"`
	Totals *v2ToolTotals  `json:"totals,omitempty"`
	Usage  *[]v2ToolStats `json:"usage,omitempty"`
}

type v2ToolTotals struct {
	Calls      int `json:"calls"`
	Succeeded  int `json:"succeeded"`
	Failed     int `json:"failed"`
	Unfinished int `json:"unfinished"`
}

type v2ToolStats struct {
	Name string `json:"name"`
	v2ToolTotals
	DurationP50 *float64 `json:"durationP50,omitempty"`
	durations   []float64
}

// StatsV2 counts source turns once, excluding history inherited by a fork.
func (s *Store) StatsV2(ctx context.Context, query V2StatsQuery) (V2Stats, error) {
	if query.TimeZone == nil {
		query.TimeZone = time.UTC
	}
	if query.Tools == "" {
		query.Tools = "summary"
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return V2Stats{}, err
	}
	defer func() { _ = tx.Rollback() }()

	result := V2Stats{
		Range: v2StatsRange{From: query.To, To: query.To},
		Tools: v2StatsTools{Mode: query.Tools}, Activity: []v2StatsDay{}, Models: []v2StatsModel{},
	}
	if query.From != nil {
		result.Range.From = *query.From
	}
	if err := result.readMessages(ctx, tx, query); err != nil {
		return V2Stats{}, err
	}
	if query.Tools != "none" {
		if err := result.Tools.readCalls(ctx, tx, query); err != nil {
			return V2Stats{}, err
		}
	}
	result.Range.From = math.Trunc(result.Range.From)
	result.Range.To = math.Trunc(result.Range.To)
	return result, tx.Commit()
}

func (stats *V2Stats) readMessages(ctx context.Context, tx *sql.Tx, query V2StatsQuery) error {
	rows, err := tx.QueryContext(ctx, v2StatsMessageQuery, query.Project, query.To, query.From)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	sessions, subagents := map[string]struct{}{}, map[string]struct{}{}
	type modelKey struct{ provider, id, variant string }
	models := map[modelKey]int{}
	days := map[time.Time]int{}
	for rows.Next() {
		var sessionID, kind, provider, modelID, variant string
		var subagent bool
		var created, cost float64
		var tokens Tokens
		if err := rows.Scan(&sessionID, &subagent, &kind, &created, &provider, &modelID, &variant,
			&tokens.Input, &tokens.Output, &tokens.Reasoning, &tokens.Cache.Read, &tokens.Cache.Write, &cost); err != nil {
			return err
		}
		if query.From == nil {
			stats.Range.From = min(stats.Range.From, created)
		}
		if subagent {
			subagents[sessionID] = struct{}{}
		} else {
			sessions[sessionID] = struct{}{}
		}
		if kind == "user" {
			if !subagent {
				stats.Prompts++
			}
			continue
		}
		stats.Steps++
		stats.Tokens.Add(tokens)
		stats.Cost += cost
		year, month, day := time.UnixMilli(int64(created)).In(query.TimeZone).Date()
		days[time.Date(year, month, day, 0, 0, 0, 0, time.UTC)]++
		if provider == "" || modelID == "" {
			continue
		}
		key := modelKey{provider, modelID, variant}
		at, found := models[key]
		if !found {
			at = len(stats.Models)
			models[key] = at
			model := V2ModelRef{ProviderID: provider, ID: modelID}
			if variant != "" {
				model.Variant = &variant
			}
			stats.Models = append(stats.Models, v2StatsModel{Model: model})
		}
		stats.Models[at].Steps++
		stats.Models[at].Tokens.Add(tokens)
		stats.Models[at].Cost += cost
	}
	stats.Sessions, stats.Subagents = len(sessions), len(subagents)
	stats.addActivity(days)
	slices.SortStableFunc(stats.Models, func(a, b v2StatsModel) int {
		return cmp.Compare(statsTokenTotal(b.Tokens), statsTokenTotal(a.Tokens))
	})
	return rows.Err()
}

func statsTokenTotal(tokens Tokens) float64 {
	return tokens.Input + tokens.Output + tokens.Reasoning + tokens.Cache.Read + tokens.Cache.Write
}

func (stats *V2Stats) addActivity(days map[time.Time]int) {
	dates := make([]time.Time, 0, len(days))
	for date := range days {
		dates = append(dates, date)
	}
	slices.SortFunc(dates, time.Time.Compare)
	var last time.Time
	streak := 0
	for _, date := range dates {
		if date.Sub(last) != 24*time.Hour {
			streak = 0
		}
		streak++
		stats.Streak = max(stats.Streak, streak)
		stats.Activity = append(stats.Activity, v2StatsDay{Date: date.Format(time.DateOnly), Steps: days[date]})
		last = date
	}
	stats.ActiveDays = len(dates)
}

func (tools *v2StatsTools) readCalls(ctx context.Context, tx *sql.Tx, query V2StatsQuery) error {
	detail := tools.Mode == "detail"
	rows, err := tx.QueryContext(ctx, v2StatsToolQuery, query.Project, query.To, query.From, detail)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	tools.Totals = new(v2ToolTotals)
	var usage []v2ToolStats
	index := map[string]int{}
	for rows.Next() {
		var name, status string
		var duration sql.NullFloat64
		if err := rows.Scan(&name, &status, &duration); err != nil {
			return err
		}
		tools.Totals.record(status)
		if !detail || name == "" {
			continue
		}
		at, found := index[name]
		if !found {
			at = len(usage)
			index[name] = at
			usage = append(usage, v2ToolStats{Name: name})
		}
		tool := &usage[at]
		tool.record(status)
		if duration.Valid {
			tool.durations = append(tool.durations, duration.Float64)
		}
	}
	if detail {
		if usage == nil {
			usage = []v2ToolStats{}
		}
		for i := range usage {
			tool := &usage[i]
			tool.DurationP50 = statsMedian(tool.durations)
			tool.durations = nil
		}
		slices.SortStableFunc(usage, func(a, b v2ToolStats) int { return cmp.Compare(b.Calls, a.Calls) })
		tools.Usage = &usage
	}
	return rows.Err()
}

func (totals *v2ToolTotals) record(status string) {
	totals.Calls++
	switch status {
	case "completed":
		totals.Succeeded++
	case "error":
		totals.Failed++
	default:
		totals.Unfinished++
	}
}

func statsMedian(values []float64) *float64 {
	if len(values) == 0 {
		return nil
	}
	slices.Sort(values)
	mid := len(values) / 2
	if len(values)%2 == 0 {
		return new((values[mid-1] + values[mid]) / 2)
	}
	return new(values[mid])
}
