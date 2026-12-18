package serverv2

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/auth"
	"github.com/rotemmiz/opcode42/internal/config"
)

const (
	machineFileReadPath   = "/api/experimental/machine/file/read"
	machineFileTicketPath = "/api/experimental/machine/file/ticket"
)

var (
	machineNamePattern   = regexp.MustCompile(`^[a-z][a-z0-9-]{1,62}$`)
	machineWorkspaceID   = regexp.MustCompile(`^wrk_[A-Za-z0-9_-]+$`)
	machineFileDrivePath = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
	machineQueryEscapes  = strings.NewReplacer("~", "%7E", "%2A", "*")
)

func validMachineName(name string) bool {
	return name != "local" && machineNamePattern.MatchString(name)
}

// A syntactically valid ticket path need not name a reachable machine or file.
func machineFilePath(text string) bool {
	owner, path, qualified := strings.Cut(text, ":")
	if !qualified || strings.ContainsRune(text, 0) || strings.HasPrefix(path, "//") {
		return false
	}
	if strings.HasPrefix(path, "/") || strings.HasPrefix(path, "~") {
		return validMachineName(owner) || machineWorkspaceID.MatchString(owner)
	}
	return validMachineName(owner) && (strings.HasPrefix(path, `\`) || machineFileDrivePath.MatchString(path))
}

func machineConfigEntries() ([]config.Entry, error) {
	return config.LoadEntries("")
}

func requireMachines(w http.ResponseWriter) bool {
	entries, err := machineConfigEntries()
	if err == nil && experimentalFlag(entries, "machines") {
		return true
	}
	writeJSON(w, http.StatusForbidden, apiError{"ForbiddenError", "Machines are disabled; enable experimental.machines"})
	return false
}

type machineFileTicket struct {
	URL     string `json:"url"`
	Expires int64  `json:"expires,omitempty"`
}

func parseMachineFileQuery(w http.ResponseWriter, r *http.Request) (string, bool) {
	text, reason := queryString(r.URL.RawQuery, "path")
	if reason == "" && text == nil {
		reason = "Missing key"
	}
	if reason != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "path", reason))
		return "", false
	}
	return *text, true
}

func validMachineFileQuery(w http.ResponseWriter, text string) bool {
	if !requireMachines(w) {
		return false
	}
	if machineFilePath(text) {
		return true
	}
	writeGenerationInputError(w, "path", "Not a machine path: "+quoteJSONString(text)+". Write <machine>:/… or <machine>:~/…")
	return false
}

func machineFileTicketHandler(authConfig auth.Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		path, ok := parseMachineFileQuery(w, r)
		if !ok || !validMachineFileQuery(w, path) {
			return
		}
		// URLSearchParams uses the HTML form encoding for tilde and asterisk.
		result := machineFileTicket{URL: machineFileReadPath + "?path=" + machineQueryEscapes.Replace(url.QueryEscape(path))}
		if token, expires := authConfig.IssueV2MachineFileTicket(path, time.Now()); token != "" {
			result.URL += "&ticket=" + token
			result.Expires = expires
		}
		writeJSON(w, http.StatusOK, dataResponse[machineFileTicket]{result})
	}
}
