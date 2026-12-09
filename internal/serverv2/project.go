package serverv2

import (
	"net/http"

	"github.com/rotemmiz/opcode42/internal/project"
)

type invalidRequestError struct {
	apiError
	Kind string `json:"kind"`
}

func projectListHandler(catalog *project.Catalog) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var archived string
		for value := range formValues(r.URL.RawQuery, "archived") {
			if archived != "" || (value != "true" && value != "false") {
				writeJSON(w, http.StatusBadRequest, invalidRequestError{
					apiError: apiError{
						Tag:     "InvalidRequestError",
						Message: "Expected \"true\" | \"false\"\n  at [\"archived\"]",
					},
					Kind: "Query",
				})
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
