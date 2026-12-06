//go:build bench && (darwin || linux)

package bench

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"
)

const pilotHistoryMaxBody = 8 << 20

type pilotHistoryWorkload struct {
	PageSize int                `json:"page_size"`
	MaxPages int                `json:"max_pages"`
	Passes   int                `json:"passes"`
	Tiers    []pilotHistoryTier `json:"tiers"`
}

type pilotHistoryTier struct {
	Name           string `json:"name"`
	Sessions       int    `json:"sessions"`
	Pairs          int    `json:"message_pairs"`
	UserBytes      int    `json:"user_bytes"`
	AssistantBytes int    `json:"assistant_bytes"`
	ToolBytes      int    `json:"tool_bytes"`
	ToolEvery      int    `json:"tool_every_pairs"`
}

func (h pilotHistoryWorkload) validate(seeds int) error {
	if h.PageSize < 1 || h.PageSize > 50 || h.MaxPages < 1 || h.MaxPages > 10 ||
		h.Passes < 1 || h.Passes > 5 || seeds > 32 || len(h.Tiers) == 0 {
		return fmt.Errorf("invalid bounded history workload: %+v", h)
	}
	names := map[string]bool{}
	sessions, textBytes := 0, 0
	for _, tier := range h.Tiers {
		if tier.Name == "" || names[tier.Name] || tier.Sessions < 1 || tier.Sessions > seeds ||
			tier.Pairs < 1 || tier.Pairs > 128 || tier.UserBytes < 128 || tier.UserBytes > 4096 ||
			tier.AssistantBytes < 128 || tier.AssistantBytes > 8192 || tier.ToolBytes < 128 || tier.ToolBytes > 16384 ||
			tier.ToolEvery < 1 || tier.ToolEvery > tier.Pairs {
			return fmt.Errorf("invalid history tier: %+v", tier)
		}
		names[tier.Name] = true
		sessions += tier.Sessions
		textBytes += tier.Sessions * (tier.Pairs*(tier.UserBytes+tier.AssistantBytes) +
			(1+(tier.Pairs-1)/tier.ToolEvery)*tier.ToolBytes)
	}
	if sessions != seeds || textBytes > 16<<20 {
		return fmt.Errorf("history tier distribution or corpus size is out of bounds: %d sessions, %d text bytes", sessions, textBytes)
	}
	return nil
}

type pilotTranscriptMessage struct {
	ID      string                `json:"id"`
	Type    string                `json:"type"`
	Text    string                `json:"text,omitempty"`
	Content []pilotTranscriptPart `json:"content,omitempty"`
}

type pilotTranscriptPart struct {
	Type  string           `json:"type"`
	Text  string           `json:"text,omitempty"`
	ID    string           `json:"id,omitempty"`
	Name  string           `json:"name,omitempty"`
	State *pilotToolResult `json:"state,omitempty"`
}

type pilotToolResult struct {
	Status  string                `json:"status"`
	Input   map[string]string     `json:"input"`
	Content []pilotTranscriptPart `json:"content"`
}

type pilotHistorySeed struct {
	ID             string `json:"session_id"`
	Tier           string `json:"tier"`
	Messages       int    `json:"messages"`
	CompletedTools int    `json:"completed_tools"`
	TextBytes      int    `json:"text_bytes"`
	ImportBytes    int    `json:"import_request_body_bytes"`
	CorpusSHA256   string `json:"corpus_sha256"`
}

type pilotHistoryCorpus struct {
	seed  pilotHistorySeed
	rows  []pilotTranscriptMessage
	times []int64
}

type pilotHistoryPage struct {
	Index      int     `json:"page"`
	Status     int     `json:"status"`
	HasNext    bool    `json:"has_next_cursor"`
	Messages   int     `json:"messages"`
	BodyBytes  int     `json:"body_bytes"`
	FirstID    string  `json:"first_message_id,omitempty"`
	LastID     string  `json:"last_message_id,omitempty"`
	StartMS    float64 `json:"start_ms"`
	BodyEndMS  float64 `json:"body_end_ms"`
	VerifiedMS float64 `json:"verified_end_ms"`
}

type pilotHistoryJob struct {
	Pass    int                `json:"pass"`
	Session string             `json:"session_id"`
	Tier    string             `json:"tier"`
	Pages   []pilotHistoryPage `json:"pages"`
	Error   string             `json:"error,omitempty"`
}

type pilotHistoryRun struct {
	Seeds          []pilotHistorySeed `json:"seeds"`
	Jobs           []pilotHistoryJob  `json:"jobs"`
	CompletedJobs  int                `json:"completed_jobs"`
	CompletedPages int                `json:"completed_pages"`
	Messages       int                `json:"messages"`
	BodyBytes      int                `json:"body_bytes"`
	Active         phaseResult        `json:"active"`
	Audit          pilotHistoryAudit  `json:"untimed_corpus_audit"`
}

type pilotHistoryAudit struct {
	Sessions  int `json:"sessions"`
	Pages     int `json:"pages"`
	Messages  int `json:"messages"`
	BodyBytes int `json:"body_bytes"`
}

func pilotSizedText(n int, start, line string) string {
	return (start + strings.Repeat(line, n/len(line)+1))[:n]
}

func newPilotHistoryCorpus(index int, tier pilotHistoryTier) pilotHistoryCorpus {
	id, _ := pilotSeed(index)
	corpus := pilotHistoryCorpus{seed: pilotHistorySeed{ID: id, Tier: tier.Name}}
	for i := range tier.Pairs {
		path := fmt.Sprintf("internal/fixture/component_%02d.go", i%21)
		user := pilotSizedText(tier.UserBytes, fmt.Sprintf("Review %s, case %03d.\n", path, i),
			"Preserve caller behavior, inspect error branches, and record a regression case.\n")
		reply := pilotSizedText(tier.AssistantBytes, fmt.Sprintf("Review result for %s, case %03d.\n", path, i),
			"Keep existing request ordering. Check cancellation before commit, verify input boundaries, and include a reproducible test.\n")
		content := []pilotTranscriptPart{{Type: "text", Text: reply}}
		corpus.seed.TextBytes += len(user) + len(reply)
		if i%tier.ToolEvery == 0 {
			output := pilotSizedText(tier.ToolBytes, fmt.Sprintf("%s\n001 package fixture\n", path),
				"042    if err := ctx.Err(); err != nil { return nil, err }\n")
			content = append([]pilotTranscriptPart{{
				Type: "tool", ID: fmt.Sprintf("call_pilot_%04d_%04d", index, i), Name: "read",
				State: &pilotToolResult{
					Status: "completed", Input: map[string]string{"filePath": path},
					Content: []pilotTranscriptPart{{Type: "text", Text: output}},
				},
			}}, content...)
			corpus.seed.TextBytes += len(output)
			corpus.seed.CompletedTools++
		}
		corpus.rows = append(corpus.rows,
			pilotTranscriptMessage{ID: fmt.Sprintf("msg_pilot_%04d_%04d", index, 2*i), Type: "user", Text: user},
			pilotTranscriptMessage{ID: fmt.Sprintf("msg_pilot_%04d_%04d", index, 2*i+1), Type: "assistant", Content: content},
		)
		start := int64(1730000000000 + index*1000000 + i*1000)
		corpus.times = append(corpus.times, start, start+500)
	}
	corpus.seed.Messages = len(corpus.rows)
	return corpus
}

func (c pilotClient) seedPilotHistories(ctx context.Context, h pilotHistoryWorkload) ([]pilotHistoryCorpus, error) {
	var location struct {
		Directory string `json:"directory"`
		Project   struct {
			ID string `json:"id"`
		} `json:"project"`
	}
	scope := url.Values{"location[directory]": {c.dir}}
	if _, err := c.call(ctx, http.MethodGet, "/api/location?"+scope.Encode(), nil, &location, 200); err != nil {
		return nil, err
	}
	if location.Project.ID == "" || location.Directory != c.dir {
		return nil, fmt.Errorf("invalid seed location %+v", location)
	}
	var corpora []pilotHistoryCorpus
	for _, tier := range h.Tiers {
		for range tier.Sessions {
			corpus := newPilotHistoryCorpus(len(corpora), tier)
			if err := c.importPilotHistory(ctx, location.Project.ID, len(corpora), &corpus); err != nil {
				return nil, err
			}
			corpora = append(corpora, corpus)
		}
	}
	return corpora, nil
}

func (c pilotClient) importPilotHistory(ctx context.Context, projectID string, index int, corpus *pilotHistoryCorpus) error {
	id, title := pilotSeed(index)
	model := map[string]string{"providerID": "fixture", "id": "scripted"}
	usage := map[string]any{"input": 0, "output": 0, "reasoning": 0, "cache": map[string]int{"read": 0, "write": 0}}
	rows := make([]map[string]any, 0, len(corpus.rows))
	for i, row := range corpus.rows {
		created := corpus.times[i]
		message := map[string]any{"id": row.ID, "type": row.Type, "time": map[string]int64{"created": created}}
		if row.Type == "user" {
			message["text"] = row.Text
		} else {
			message["agent"], message["model"], message["finish"] = "build", model, "stop"
			message["cost"], message["tokens"] = 0, usage
			message["time"] = map[string]int64{"created": created, "completed": created + 350}
			parts := make([]any, 0, len(row.Content))
			for _, content := range row.Content {
				if content.Type != "tool" {
					parts = append(parts, content)
					continue
				}
				parts = append(parts, struct {
					pilotTranscriptPart
					Time map[string]int64 `json:"time"`
				}{content, map[string]int64{"created": created, "ran": created + 10, "completed": created + 150}})
			}
			message["content"] = parts
		}
		rows = append(rows, message)
	}
	rawRows, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	payload := map[string]any{
		"info": map[string]any{
			"id": id, "title": title, "projectID": projectID, "location": map[string]string{"directory": c.dir},
			"cost": 0, "tokens": usage, "agent": "build", "model": model,
			"time": map[string]int64{"created": corpus.times[0], "updated": corpus.times[len(corpus.times)-1] + 350},
		},
		"messages": json.RawMessage(rawRows),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	corpus.seed.ImportBytes = len(body)
	corpus.seed.CorpusSHA256 = fmt.Sprintf("%x", sha256.Sum256(rawRows))
	var response pilotEnvelope[pilotSession]
	if _, err := c.call(ctx, http.MethodPost, "/api/experimental/session/import", json.RawMessage(body), &response, 200); err != nil {
		return fmt.Errorf("import %s: %w", id, err)
	}
	if response.Data != (pilotSession{id, title}) {
		return fmt.Errorf("unexpected imported seed %+v", response.Data)
	}
	return nil
}

func (c pilotClient) readPilotHistoryPage(ctx context.Context, origin time.Time, endpoint string, index int,
	expected []pilotTranscriptMessage,
) (page pilotHistoryPage, cursor string, err error) {
	page.Index, page.StartMS = index, milliseconds(time.Since(origin))
	defer func() { page.VerifiedMS = milliseconds(time.Since(origin)) }()
	request, err := c.request(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return page, "", err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Accept-Encoding", "identity")
	response, err := c.client.Do(request)
	if err != nil {
		return page, "", err
	}
	defer func() { _ = response.Body.Close() }()
	page.Status = response.StatusCode
	media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	encoding := response.Header.Get("Content-Encoding")
	if page.Status != http.StatusOK || media != "application/json" || encoding != "" && encoding != "identity" {
		return page, "", fmt.Errorf("history returned HTTP %d (%q, encoding %q)", page.Status, media, encoding)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, pilotHistoryMaxBody+1))
	page.BodyBytes, page.BodyEndMS = len(body), milliseconds(time.Since(origin))
	if err != nil {
		return page, "", err
	}
	if len(body) > pilotHistoryMaxBody {
		return page, "", fmt.Errorf("history page exceeds the response bound")
	}
	var result struct {
		Data   []pilotTranscriptMessage `json:"data"`
		Cursor struct {
			Next string `json:"next"`
		} `json:"cursor"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return page, "", err
	}
	page.Messages, page.HasNext = len(result.Data), result.Cursor.Next != ""
	if len(result.Data) != 0 {
		page.FirstID, page.LastID = result.Data[0].ID, result.Data[len(result.Data)-1].ID
	}
	if len(result.Data) != len(expected) {
		return page, "", fmt.Errorf("history returned %d messages, want %d", len(result.Data), len(expected))
	}
	for i, actual := range result.Data {
		want := expected[len(expected)-1-i]
		if !reflect.DeepEqual(actual, want) {
			return page, "", fmt.Errorf("history row %d differs from fixture: got %s, want %s", i, actual.ID, want.ID)
		}
	}
	return page, result.Cursor.Next, nil
}

func (c pilotClient) readPilotHistoryJob(ctx context.Context, origin time.Time, corpus pilotHistoryCorpus,
	pageSize, maxPages int, full bool,
) ([]pilotHistoryPage, error) {
	endpoint := "/api/session/" + corpus.seed.ID + "/message"
	limit := strconv.Itoa(pageSize)
	query := url.Values{"limit": {limit}, "order": {"desc"}}
	var pages []pilotHistoryPage
	for end, index := len(corpus.rows), 1; index <= maxPages; index++ {
		start := max(0, end-pageSize)
		page, next, err := c.readPilotHistoryPage(ctx, origin, endpoint+"?"+query.Encode(), index, corpus.rows[start:end])
		pages = append(pages, page)
		if err != nil {
			return pages, fmt.Errorf("%s page %d: %w", corpus.seed.ID, index, err)
		}
		if next == "" && start > 0 || next != "" && next == query.Get("cursor") {
			return pages, fmt.Errorf("%s page %d: invalid next history cursor", corpus.seed.ID, index)
		}
		if start == 0 && (!full || next == "" || end == 0) {
			break
		}
		// V2 message cursors retain order, but page size is a request option.
		query, end = url.Values{"limit": {limit}, "cursor": {next}}, start
	}
	return pages, nil
}

func drivePilotHistory(ctx context.Context, c pilotClient, sampler treeSampler, h pilotHistoryWorkload,
	corpora []pilotHistoryCorpus, run *pilotHistoryRun, every time.Duration,
) error {
	var workErr error
	phase, err := samplePhase(ctx, sampler, every, func(ctx context.Context) error {
		origin := time.Now()
		for pass := 1; pass <= h.Passes; pass++ {
			for _, corpus := range corpora {
				pages, err := c.readPilotHistoryJob(ctx, origin, corpus, h.PageSize, h.MaxPages, false)
				job := pilotHistoryJob{Pass: pass, Session: corpus.seed.ID, Tier: corpus.seed.Tier, Pages: pages}
				if err != nil {
					workErr = err
					job.Error = err.Error()
					run.Jobs = append(run.Jobs, job)
					return nil
				}
				for _, page := range pages {
					run.CompletedPages++
					run.BodyBytes += page.BodyBytes
					run.Messages += page.Messages
				}
				run.CompletedJobs++
				run.Jobs = append(run.Jobs, job)
			}
		}
		return nil
	})
	run.Active = phase
	if err != nil {
		return err
	}
	return workErr
}

func auditPilotHistories(ctx context.Context, c pilotClient, size int, corpora []pilotHistoryCorpus, audit *pilotHistoryAudit) error {
	origin := time.Now()
	for _, corpus := range corpora {
		// Include one additional request if upstream returns a next cursor
		// from the last nonempty page, so unexpected rows cannot pass the audit.
		budget := (len(corpus.rows)+size-1)/size + 1
		pages, err := c.readPilotHistoryJob(ctx, origin, corpus, size, budget, true)
		if err != nil {
			return err
		}
		audit.Sessions++
		for _, page := range pages {
			audit.Pages++
			audit.Messages += page.Messages
			audit.BodyBytes += page.BodyBytes
		}
	}
	return nil
}
