package serverv2

import (
	"net/http"
	"net/url"
	"sync"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/project"
)

func projectUpdateHandler(catalog *project.Catalog, events *eventFeed) http.HandlerFunc {
	var updates sync.Mutex
	return func(w http.ResponseWriter, r *http.Request) {
		projectID, err := url.PathUnescape(chi.URLParam(r, "projectID"))
		if err != nil || !utf8.ValidString(projectID) {
			notFound(w, r)
			return
		}
		var settings project.Settings
		if !decodeMutation(w, r, "projectUpdate", &settings) {
			return
		}
		updates.Lock()
		defer updates.Unlock()
		info, err := catalog.Update(r.Context(), projectID, settings)
		if err != nil {
			writeProjectLookupError(w, r, err)
			return
		}
		events.publishVolatile("project.updated", "", info)
		writeJSON(w, http.StatusOK, info)
	}
}

func projectListHandler(catalog *project.Catalog) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var archived string
		for value := range formValues(r.URL.RawQuery, "archived") {
			if archived != "" || (value != "true" && value != "false") {
				writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "archived", `Expected "true" | "false"`))
				return
			}
			archived = value
		}
		projects, err := catalog.List(r.Context(), archived == "true")
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, projects)
	}
}
