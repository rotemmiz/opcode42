package serverv2

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
)

type spaceEvent struct {
	Space    string  `json:"space"`
	Key      string  `json:"key"`
	Value    *string `json:"value,omitempty"`
	Revision int64   `json:"revision"`
}

func (event spaceEvent) wire(now int64) wireEvent {
	kind := "experimental.space.updated"
	if event.Value == nil {
		kind = "experimental.space.deleted"
	}
	return wireEvent{ID: id.Ascending(id.Event), Created: now, Type: kind, Data: event}
}

type spaceCatchup struct {
	space   string
	covered int64
	events  []wireEvent
}

func (routes *spaceRoutes) subscribe(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Stream string     `json:"stream"`
		Spaces []spaceRef `json:"spaces"`
	}
	if !decodeMutation(w, r, "spaceSubscribe", &input) || !uniqueSpaceRefs(w, input.Spaces) {
		return
	}
	routes.mu.Lock()
	defer routes.mu.Unlock()
	if !routes.events.hasStream(input.Stream) {
		spaceStreamMissing(w)
		return
	}
	catches, err := routes.catchups(r.Context(), input.Spaces)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if !routes.events.enrollSpaces(input.Stream, catches) {
		spaceStreamMissing(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (routes *spaceRoutes) unsubscribe(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Stream string   `json:"stream"`
		Spaces []string `json:"spaces"`
	}
	if !decodeMutation(w, r, "spaceUnsubscribe", &input) {
		return
	}
	refs := make([]spaceRef, len(input.Spaces))
	for i, space := range input.Spaces {
		refs[i].Space = space
	}
	if !uniqueSpaceRefs(w, refs) {
		return
	}
	if !routes.events.leaveSpaces(input.Stream, input.Spaces) {
		spaceStreamMissing(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func spaceStreamMissing(w http.ResponseWriter) {
	writeInvalidField(w, "No open event stream has this ID", "stream", "stream_not_found")
}

func (routes *spaceRoutes) catchups(ctx context.Context, refs []spaceRef) ([]spaceCatchup, error) {
	tx, err := routes.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	epoch, err := readSpaceEpoch(ctx, tx)
	if err != nil {
		return nil, err
	}
	result := make([]spaceCatchup, 0, len(refs))
	left := spacePageKeys
	for _, ref := range refs {
		catch, read, err := readSpaceCatchup(ctx, tx, epoch, ref, left)
		if err != nil {
			return nil, err
		}
		left = max(0, left-read)
		result = append(result, catch)
	}
	return result, tx.Commit()
}

func readSpaceCatchup(ctx context.Context, tx *sql.Tx, epoch string, ref spaceRef, limit int) (spaceCatchup, int, error) {
	now := time.Now().UnixMilli()
	resync := spaceCatchup{space: ref.Space, events: []wireEvent{{
		ID: id.Ascending(id.Event), Created: now, Type: "experimental.space.resync",
		Data: struct {
			Space string `json:"space"`
		}{Space: ref.Space},
	}}}
	position, valid := parseSpaceCursor(epoch, ref.Cursor)
	if !valid || position.head != nil || limit == 0 {
		return resync, 0, nil
	}
	head, floor, err := spaceBounds(ctx, tx, ref.Space)
	if err != nil {
		return spaceCatchup{}, 0, err
	}
	if position.revision < floor || position.revision > head {
		return resync, 0, nil
	}
	rows, err := selectSpaceRows(ctx, tx, ref.Space, position.revision, head, true, limit+1)
	if err != nil {
		return spaceCatchup{}, 0, err
	}
	if len(rows) > limit {
		return resync, len(rows), nil
	}
	catch := spaceCatchup{space: ref.Space, covered: position.revision, events: make([]wireEvent, 0, len(rows))}
	for _, row := range rows {
		update := spaceEvent{Space: ref.Space, Key: row.key, Revision: row.revision}
		if row.value.Valid {
			update.Value = &row.value.String
		}
		catch.events = append(catch.events, update.wire(now))
		catch.covered = row.revision
	}
	return catch, len(rows), nil
}

func (feed *eventFeed) hasStream(stream string) bool {
	feed.mu.Lock()
	defer feed.mu.Unlock()
	return feed.subscribers[stream] != nil
}

func (feed *eventFeed) enrollSpaces(stream string, catches []spaceCatchup) bool {
	feed.mu.Lock()
	defer feed.mu.Unlock()
	sub := feed.subscribers[stream]
	if sub == nil {
		return false
	}
	if sub.spaces == nil {
		sub.spaces = make(map[string]int64)
	}
	for _, catch := range catches {
		sub.spaces[catch.space] = catch.covered
		for _, event := range catch.events {
			if frame := spaceEventFrame(event); frame != nil && !feed.enqueue(sub, frame) {
				return true
			}
		}
	}
	return true
}

func (feed *eventFeed) leaveSpaces(stream string, spaces []string) bool {
	feed.mu.Lock()
	defer feed.mu.Unlock()
	sub := feed.subscribers[stream]
	if sub == nil {
		return false
	}
	for _, space := range spaces {
		delete(sub.spaces, space)
	}
	return true
}

func (feed *eventFeed) publishSpace(writes []spaceEvent) {
	feed.mu.Lock()
	defer feed.mu.Unlock()
	now := time.Now().UnixMilli()
	for _, write := range writes {
		var frame []byte
		for _, sub := range feed.subscribers {
			if covered, subscribed := sub.spaces[write.Space]; !subscribed || write.Revision <= covered {
				continue
			}
			// A space subscription is explicit and independent of global event filters.
			if frame == nil {
				frame = spaceEventFrame(write.wire(now))
			}
			if frame != nil {
				feed.enqueue(sub, frame)
			}
		}
	}
}

func spaceEventFrame(event wireEvent) []byte {
	frame, err := eventFrame(event)
	if err != nil {
		slog.Error("encode V2 space event", "type", event.Type, "error", err)
	}
	return frame
}
