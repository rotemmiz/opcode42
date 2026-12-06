//go:build bench && (darwin || linux)

package bench

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const pilotBurstPrefix = "ses_pilot_burst_"

type pilotBurstWorkload struct {
	Sessions int `json:"sessions"`
	PageSize int `json:"snapshot_page_size"`
	QuietMS  int `json:"quiet_ms"`
}

func (w pilotBurstWorkload) validate() error {
	if w.Sessions < 4 || w.Sessions > 128 || w.PageSize < 1 || w.PageSize >= w.Sessions/2 ||
		w.QuietMS < 50 || w.QuietMS > 2000 {
		return fmt.Errorf("invalid burst workload: %+v", w)
	}
	return nil
}

type burstEvent struct {
	ID    string `json:"id"`
	SSEID string `json:"sse_id,omitempty"`
	Type  string `json:"type"`
	Data  struct {
		Session string `json:"sessionID,omitempty"`
		Title   string `json:"title,omitempty"`
		Stream  string `json:"stream,omitempty"`
	} `json:"data"`
	ReadMS  float64 `json:"read_ms"`
	DelayMS float64 `json:"request_to_delivery_ms"`
}

type burstMutation struct {
	pilotRequest
	SessionID string `json:"session_id"`
	Type      string `json:"expected_event_type"`
	Title     string `json:"expected_title,omitempty"`
}

type burstSnapshotPage struct {
	Rows      []pilotSession `json:"rows"`
	Cursor    bool           `json:"has_next_cursor"`
	ElapsedMS float64        `json:"elapsed_ms"`
}

type pilotBurstRun struct {
	WitnessHello    burstEvent          `json:"witness_connected"`
	BeforeHello     burstEvent          `json:"recovering_reader_initial_connected"`
	AfterHello      burstEvent          `json:"recovering_reader_new_connected"`
	ResumeHeader    string              `json:"last_event_id_sent"`
	ResumeIDSource  string              `json:"last_event_id_source"`
	FeedIDFrames    int                 `json:"witness_frames_with_sse_id"`
	ExpectedGap     int                 `json:"expected_events_during_disconnect"`
	GapOnReconnect  int                 `json:"gap_events_replayed"`
	DisconnectMS    float64             `json:"controlled_disconnect_ms"`
	ResubscribeMS   float64             `json:"reconnect_started_ms"`
	ReconcileMS     float64             `json:"reconciliation_ms"`
	BeforeState     map[string]string   `json:"initial_client_state"`
	ReconciledState map[string]string   `json:"rest_reconciled_state"`
	FinalState      map[string]string   `json:"client_state_after_live_event"`
	InitialEvents   []burstEvent        `json:"recovering_reader_before_gap"`
	RecoveredEvents []burstEvent        `json:"recovering_reader_after_reconnect"`
	WitnessEvents   []burstEvent        `json:"witness_events"`
	Mutations       []burstMutation     `json:"mutations"`
	SnapshotPages   []burstSnapshotPage `json:"snapshot_pages"`
	DeletedChecked  int                 `json:"deleted_detail_404_checks"`
	Active          phaseResult         `json:"disconnected_burst_active"`
}

type burstReader struct {
	hello  burstEvent
	events <-chan burstEvent
	done   <-chan error
	cancel context.CancelFunc
}

func readBurstFrame(scanner *bufio.Scanner, origin time.Time) (burstEvent, error) {
	var data strings.Builder
	id := ""
	for scanner.Scan() {
		line := scanner.Text()
		if value, ok := strings.CutPrefix(line, "data:"); ok {
			data.WriteString(strings.TrimPrefix(value, " "))
			data.WriteByte('\n')
			if data.Len() > 1<<20 {
				return burstEvent{}, fmt.Errorf("oversized SSE frame")
			}
		}
		if value, ok := strings.CutPrefix(line, "id:"); ok {
			id = strings.TrimPrefix(value, " ")
		}
		if line != "" {
			continue
		}
		if data.Len() == 0 {
			id = ""
			continue
		}
		var event burstEvent
		if err := json.Unmarshal([]byte(data.String()), &event); err != nil {
			return event, err
		}
		if event.ID == "" || event.Type == "" {
			return event, fmt.Errorf("missing V2 SSE event identity")
		}
		event.SSEID, event.ReadMS = id, milliseconds(time.Since(origin))
		return event, nil
	}
	if err := scanner.Err(); err != nil {
		return burstEvent{}, err
	}
	return burstEvent{}, io.EOF
}

func (c pilotClient) connectBurstReader(ctx context.Context, origin time.Time, last string, capacity int) (burstReader, error) {
	ctx, cancel := context.WithCancel(ctx)
	request, err := c.request(ctx, http.MethodGet, "/api/event", nil)
	if err != nil {
		cancel()
		return burstReader{}, err
	}
	request.Header.Set("Accept", "text/event-stream")
	if last != "" {
		request.Header.Set("Last-Event-ID", last)
	}
	response, err := c.client.Do(request)
	if err != nil {
		cancel()
		return burstReader{}, err
	}
	fail := func(err error) (burstReader, error) {
		cancel()
		_ = response.Body.Close()
		return burstReader{}, err
	}
	media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || media != "text/event-stream" {
		return fail(fmt.Errorf("burst SSE returned HTTP %d (%s)", response.StatusCode, media))
	}
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 8192), 1<<20)
	hello, err := readBurstFrame(scanner, origin)
	if err != nil {
		return fail(err)
	}
	if hello.Type != "server.connected" || hello.Data.Stream == "" {
		return fail(fmt.Errorf("invalid burst SSE handshake: %+v", hello))
	}
	events, done := make(chan burstEvent, capacity), make(chan error, 1)
	go func() {
		defer func() { _ = response.Body.Close() }()
		for {
			event, err := readBurstFrame(scanner, origin)
			if err != nil {
				done <- err
				return
			}
			if strings.HasPrefix(event.Data.Session, pilotBurstPrefix) {
				select {
				case events <- event:
				case <-ctx.Done():
					done <- ctx.Err()
					return
				}
			}
		}
	}()
	return burstReader{hello: hello, events: events, done: done, cancel: cancel}, nil
}

func (r burstReader) take(ctx context.Context) (burstEvent, error) {
	select {
	case event := <-r.events:
		return event, nil
	default:
	}
	select {
	case event := <-r.events:
		return event, nil
	case err := <-r.done:
		return burstEvent{}, fmt.Errorf("burst SSE disconnected: %w", err)
	case <-ctx.Done():
		return burstEvent{}, ctx.Err()
	}
}

func (r burstReader) silent(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case event := <-r.events:
		return fmt.Errorf("unexpected scoped event during quiet interval: %+v", event)
	case err := <-r.done:
		return fmt.Errorf("burst SSE disconnected during quiet interval: %w", err)
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *pilotBurstRun) mutate(ctx context.Context, c pilotClient, origin time.Time, operation, session, title string) error {
	path := "/api/session/" + session
	row := burstMutation{SessionID: session, Title: title}
	row.Operation, row.StartMS = operation, milliseconds(time.Since(origin))
	var err error
	switch operation {
	case "create":
		row.Type = "session.created"
		var created pilotEnvelope[pilotSession]
		row.Status, err = c.call(ctx, http.MethodPost, "/api/session", c.sessionBody(session, title), &created, 200)
		if err == nil && created.Data != (pilotSession{ID: session, Title: title}) {
			err = fmt.Errorf("unexpected burst session %+v", created.Data)
		}
	case "rename":
		row.Type = "session.renamed"
		row.Status, err = c.call(ctx, http.MethodPatch, path, map[string]string{"title": title}, nil, 204)
	case "delete":
		row.Type = "session.deleted"
		row.Status, err = c.call(ctx, http.MethodDelete, path, nil, nil, 204)
	default:
		return fmt.Errorf("unknown burst operation %q", operation)
	}
	row.EndMS = milliseconds(time.Since(origin))
	r.Mutations = append(r.Mutations, row)
	return err
}

func verifyBurstEvent(event *burstEvent, expected burstMutation) error {
	if event.Type != expected.Type || event.Data.Session != expected.SessionID || event.Data.Title != expected.Title {
		return fmt.Errorf("unexpected burst event %+v for %+v", *event, expected)
	}
	event.DelayMS = event.ReadMS - expected.StartMS
	if event.DelayMS < 0 {
		return fmt.Errorf("burst event arrived before its request: %+v", *event)
	}
	return nil
}

func (c pilotClient) reconcileBurst(ctx context.Context, pageSize int, expected map[string]string) ([]burstSnapshotPage, map[string]string, error) {
	query := url.Values{
		"search": {"pilot burst "}, "directory": {c.dir}, "order": {"desc"}, "limit": {strconv.Itoa(pageSize)},
	}
	observed := make(map[string]string)
	var pages []burstSnapshotPage
	for {
		start := time.Now()
		var page pilotPage
		_, err := c.call(ctx, http.MethodGet, "/api/session?"+query.Encode(), nil, &page, 200)
		if err != nil {
			return pages, observed, err
		}
		pages = append(pages, burstSnapshotPage{
			Rows: page.Data, Cursor: page.Cursor.Next != "", ElapsedMS: milliseconds(time.Since(start)),
		})
		for _, row := range page.Data {
			if _, ok := observed[row.ID]; ok {
				return pages, observed, fmt.Errorf("duplicate burst row %s", row.ID)
			}
			observed[row.ID] = row.Title
		}
		if len(page.Data) > pageSize || len(observed) > len(expected) {
			return pages, observed, fmt.Errorf("burst snapshot exceeded its bounds")
		}
		if page.Cursor.Next == "" {
			break
		}
		if len(page.Data) == 0 || page.Cursor.Next == query.Get("cursor") {
			return pages, observed, fmt.Errorf("burst snapshot cursor failed to advance")
		}
		query = url.Values{"cursor": {page.Cursor.Next}, "limit": {strconv.Itoa(pageSize)}}
	}
	if !maps.Equal(expected, observed) {
		return pages, observed, fmt.Errorf("authoritative burst snapshot differs: want %v, got %v", expected, observed)
	}
	return pages, observed, nil
}

func drivePilotBurst(ctx context.Context, c pilotClient, sampler treeSampler, w pilotBurstWorkload,
	run *pilotBurstRun, every time.Duration,
) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	origin := time.Now()
	capacity := w.Sessions*3 + 16
	witness, err := c.connectBurstReader(ctx, origin, "", capacity)
	if err != nil {
		return err
	}
	defer witness.cancel()
	run.WitnessHello = witness.hello
	before, err := c.connectBurstReader(ctx, origin, "", capacity)
	if err != nil {
		return err
	}
	defer before.cancel()
	run.BeforeHello = before.hello

	anchor, original := pilotBurstPrefix+"anchor", "pilot burst anchor"
	if err := run.mutate(ctx, c, origin, "create", anchor, original); err != nil {
		return err
	}
	event, err := before.take(ctx)
	if err != nil {
		return err
	}
	if err := verifyBurstEvent(&event, run.Mutations[0]); err != nil {
		return err
	}
	run.InitialEvents = []burstEvent{event}
	run.ResumeHeader, run.ResumeIDSource = event.SSEID, "sse_id"
	if event.SSEID == "" {
		run.ResumeHeader, run.ResumeIDSource = event.ID, "json_envelope_id"
	}
	run.BeforeState = map[string]string{anchor: original}
	before.cancel()
	select {
	case <-before.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	run.DisconnectMS = milliseconds(time.Since(origin))
	deleted, expected := []string{anchor}, make(map[string]string)
	// Back-to-back writes with one producer, without artificial pacing. Keep
	// one live witness receiving the whole burst while the other is absent.
	run.Active, err = samplePhase(ctx, sampler, every, func(ctx context.Context) error {
		if err := run.mutate(ctx, c, origin, "delete", anchor, ""); err != nil {
			return err
		}
		for i := range w.Sessions {
			id := fmt.Sprintf("%s%04d", pilotBurstPrefix, i)
			old := fmt.Sprintf("pilot burst original %04d", i)
			title := fmt.Sprintf("pilot burst renamed %04d", i)
			if err := run.mutate(ctx, c, origin, "create", id, old); err != nil {
				return err
			}
			if err := run.mutate(ctx, c, origin, "rename", id, title); err != nil {
				return err
			}
			if i%2 != 0 {
				expected[id] = title
				continue
			}
			if err := run.mutate(ctx, c, origin, "delete", id, ""); err != nil {
				return err
			}
			deleted = append(deleted, id)
		}
		return nil
	})
	if err != nil {
		return err
	}
	run.ExpectedGap = len(run.Mutations) - 1
	run.ResubscribeMS = milliseconds(time.Since(origin))
	recovered, err := c.connectBurstReader(ctx, origin, run.ResumeHeader, capacity)
	if err != nil {
		return err
	}
	defer recovered.cancel()
	run.AfterHello = recovered.hello
	if run.BeforeHello.Data.Stream == run.AfterHello.Data.Stream {
		return fmt.Errorf("reconnected reader did not receive a new SSE stream identity")
	}
	reconcile := time.Now()
	run.SnapshotPages, run.ReconciledState, err = c.reconcileBurst(ctx, w.PageSize, expected)
	if err != nil {
		return err
	}
	for _, id := range deleted {
		if _, err := c.call(ctx, http.MethodGet, "/api/session/"+id, nil, nil, 404); err != nil {
			return err
		}
		run.DeletedChecked++
	}
	run.ReconcileMS = milliseconds(time.Since(reconcile))

	target := fmt.Sprintf("%s%04d", pilotBurstPrefix, 1)
	title := "pilot burst reconciled"
	if err := run.mutate(ctx, c, origin, "rename", target, title); err != nil {
		return err
	}
	last := run.Mutations[len(run.Mutations)-1]
	for {
		event, err := recovered.take(ctx)
		if err != nil {
			return err
		}
		run.RecoveredEvents = append(run.RecoveredEvents, event)
		if event.Type == last.Type && event.Data.Session == last.SessionID && event.Data.Title == last.Title {
			if err := verifyBurstEvent(&run.RecoveredEvents[len(run.RecoveredEvents)-1], last); err != nil {
				return err
			}
			break
		}
		replayed := false
		for _, mutation := range run.Mutations[1 : len(run.Mutations)-1] {
			if mutation.Type == event.Type && mutation.SessionID == event.Data.Session && mutation.Title == event.Data.Title {
				replayed = true
				break
			}
		}
		if !replayed {
			return fmt.Errorf("unexpected event on reconnected reader: %+v", event)
		}
		run.GapOnReconnect++
	}
	if run.GapOnReconnect != 0 {
		return fmt.Errorf("reconnected V2 global event reader replayed %d scoped events", run.GapOnReconnect)
	}
	if err := recovered.silent(ctx, time.Duration(w.QuietMS)*time.Millisecond); err != nil {
		return err
	}
	run.FinalState = maps.Clone(run.ReconciledState)
	resumed := run.RecoveredEvents[len(run.RecoveredEvents)-1]
	run.FinalState[resumed.Data.Session] = resumed.Data.Title
	var persisted pilotEnvelope[pilotSession]
	if _, err := c.call(ctx, http.MethodGet, "/api/session/"+target, nil, &persisted, 200); err != nil {
		return err
	}
	if persisted.Data != (pilotSession{ID: target, Title: run.FinalState[target]}) {
		return fmt.Errorf("resumed latest event disagrees with authoritative detail: %+v", persisted.Data)
	}
	seen := make(map[string]bool)
	for _, mutation := range run.Mutations {
		event, err := witness.take(ctx)
		if err != nil {
			return err
		}
		if err := verifyBurstEvent(&event, mutation); err != nil {
			return err
		}
		if seen[event.ID] {
			return fmt.Errorf("continuous witness got duplicate event ID %s", event.ID)
		}
		seen[event.ID] = true
		if event.SSEID != "" {
			run.FeedIDFrames++
		}
		run.WitnessEvents = append(run.WitnessEvents, event)
	}
	if run.WitnessEvents[0].ID != run.InitialEvents[0].ID ||
		run.WitnessEvents[len(run.WitnessEvents)-1].ID != run.RecoveredEvents[0].ID {
		return fmt.Errorf("the witness and recovering reader saw different shared events")
	}
	return witness.silent(ctx, time.Duration(w.QuietMS)*time.Millisecond)
}
