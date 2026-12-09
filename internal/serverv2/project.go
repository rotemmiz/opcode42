package serverv2

import (
	"net/http"

	"github.com/rotemmiz/opcode42/internal/project"
)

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
