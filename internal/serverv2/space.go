package serverv2

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const (
	spacePath       = "/api/experimental/space"
	spacePageKeys   = 500
	spaceValueBytes = 1 << 20
)

type spaceRoutes struct {
	db     *sql.DB
	events *eventFeed
	// Order commit, catch-up enrollment and fan-out for this listener.
	mu      sync.Mutex
	deletes map[string]int
}

type spaceChange struct {
	Space string  `json:"space"`
	Key   string  `json:"key"`
	Value *string `json:"value"`
}

type spaceRef struct {
	Space  string `json:"space"`
	Cursor string `json:"cursor"`
}

type spaceHead struct {
	Space    string `json:"space"`
	Revision int64  `json:"revision"`
	Cursor   string `json:"cursor"`
}

type spaceEntry struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type spacePage struct {
	spaceHead
	Type    string       `json:"type"`
	Epoch   string       `json:"epoch"`
	Entries []spaceEntry `json:"entries"`
	Deleted *[]string    `json:"deleted,omitempty"`
	Next    string       `json:"next,omitempty"`
}

func newSpaceRoutes(ctx context.Context, db *sql.DB, events *eventFeed) (*spaceRoutes, error) {
	_, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO space_meta_v2 (space, epoch) VALUES ('', ?)`, uuid.NewString())
	if err != nil {
		return nil, err
	}
	return &spaceRoutes{db: db, events: events, deletes: make(map[string]int)}, nil
}

func (routes *spaceRoutes) register(mux chi.Router) {
	mux.Post(spacePath+"/write", routes.write)
	mux.Post(spacePath+"/sync", routes.sync)
	mux.Post(spacePath+"/reset", routes.reset)
	mux.Post(spacePath+"/subscribe", routes.subscribe)
	mux.Post(spacePath+"/unsubscribe", routes.unsubscribe)
}

func (routes *spaceRoutes) write(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Changes []spaceChange `json:"changes"`
	}
	if !decodeMutation(w, r, "spaceWrite", &input) {
		return
	}
	bytes := 0
	for _, change := range input.Changes {
		if change.Value != nil {
			bytes += len(*change.Value)
		}
	}
	if bytes > spaceValueBytes {
		writeInvalidField(w, "Values exceed 1 MiB of UTF-8 in total", "changes", "")
		return
	}
	heads, err := routes.commit(r.Context(), input.Changes)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Spaces []spaceHead `json:"spaces"`
	}{Spaces: heads})
}

func (routes *spaceRoutes) sync(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Spaces []spaceRef `json:"spaces"`
	}
	if !decodeMutation(w, r, "spaceSync", &input) || !uniqueSpaceRefs(w, input.Spaces) {
		return
	}
	pages, err := routes.pages(r.Context(), input.Spaces)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Pages []spacePage `json:"pages"`
	}{Pages: pages})
}

func (routes *spaceRoutes) reset(w http.ResponseWriter, r *http.Request) {
	routes.mu.Lock()
	_, err := routes.db.ExecContext(r.Context(), `UPDATE space_meta_v2 SET epoch = ? WHERE space = ''`, uuid.NewString())
	routes.mu.Unlock()
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func uniqueSpaceRefs(w http.ResponseWriter, refs []spaceRef) bool {
	names := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		if _, duplicate := names[ref.Space]; duplicate {
			writeInvalidField(w, "Each space may appear only once", "spaces", "")
			return false
		}
		names[ref.Space] = struct{}{}
	}
	return true
}

type spacePosition struct {
	revision int64
	head     *int64
}

func parseSpaceCursor(epoch, cursor string) (spacePosition, bool) {
	suffix, ok := strings.CutPrefix(cursor, epoch+".")
	if !ok {
		return spacePosition{}, false
	}
	revision, head, continuation := strings.Cut(suffix, ".")
	value, err := strconv.ParseUint(revision, 10, 53)
	if err != nil {
		return spacePosition{}, false
	}
	position := spacePosition{revision: int64(value)}
	if continuation {
		value, err = strconv.ParseUint(head, 10, 53)
		if err != nil {
			return spacePosition{}, false
		}
		bound := int64(value)
		position.head = &bound
	}
	return position, true
}

func spaceCursor(epoch string, revision int64) string {
	return epoch + "." + strconv.FormatInt(revision, 10)
}
