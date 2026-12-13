package serverv2

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

type shellJobInfo struct {
	Kind      string        `json:"kind"`
	ID        string        `json:"id"`
	SessionID string        `json:"sessionID"`
	Status    string        `json:"status"`
	Title     string        `json:"title"`
	Time      v2shell.Times `json:"time"`
	ShellID   string        `json:"shellID"`
	Command   string        `json:"command"`
}

func (job *toolShellJob) info() shellJobInfo {
	shell := job.process.Info()
	info := shellJobInfo{
		Kind: "shell", ID: shell.ID, SessionID: job.owner.ID, Status: "running",
		Title: shell.Command, Time: shell.Time, ShellID: shell.ID, Command: shell.Command,
	}
	switch {
	case job.cancelledAt != 0:
		info.Status = "cancelled"
		at := job.cancelledAt
		info.Time.Completed = &at
	case shell.Status == v2shell.Killed && shell.LostReason == "":
		info.Status = "cancelled"
	case shell.Status != v2shell.Running:
		info.Status = "completed"
	}
	return info
}

func (runtime *promptRuntime) publishJob(info shellJobInfo, directory string) {
	runtime.writer.events.publishVolatile("experimental.job.updated", directory, struct {
		Info shellJobInfo `json:"info"`
	}{info})
}

type jobFilter struct {
	sessionID   string
	kind        string
	status      string
	descendants bool
}

func parseJobFilter(query string) (jobFilter, *invalidRequestError) {
	var filter jobFilter
	for _, field := range []struct {
		key, reason string
		set         func(string) bool
	}{
		{"sessionID", invalidSessionID, func(value string) bool {
			filter.sessionID = value
			return validSessionID(value)
		}},
		{"kind", "Expected Job.Kind", func(value string) bool {
			filter.kind = value
			return slices.Contains([]string{"shell", "subagent", "image", "video", "codemode"}, value)
		}},
		{"status", "Expected Job.Status", func(value string) bool {
			filter.status = value
			return slices.Contains([]string{"running", "completed", "error", "cancelled"}, value)
		}},
		{"descendants", `Expected "true" | "false"`, func(value string) bool {
			filter.descendants = value == "true"
			return value == "true" || value == "false"
		}},
	} {
		values := slices.Collect(formValues(query, field.key))
		if len(values) > 1 || (len(values) == 1 && !field.set(values[0])) {
			return filter, invalidRequest("Query", field.key, field.reason)
		}
	}
	return filter, nil
}

func (runtime *promptRuntime) listJobs(w http.ResponseWriter, r *http.Request) {
	filter, invalid := parseJobFilter(r.URL.RawQuery)
	if invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	items, err := runtime.listShellJobs(r.Context(), filter)
	switch {
	case errors.Is(err, session.ErrNotFound):
		writeSessionNotFound(w, filter.sessionID)
	case err != nil:
		writeUnexpected(w, r, err)
	default:
		writeJSON(w, http.StatusOK, dataResponse[[]shellJobInfo]{items})
	}
}

func (runtime *promptRuntime) listShellJobs(ctx context.Context, filter jobFilter) ([]shellJobInfo, error) {
	defer runtime.writer.lockMutations()()
	if filter.sessionID != "" {
		if _, err := runtime.writer.sessions.GetV2(ctx, filter.sessionID); err != nil {
			return nil, err
		}
	}
	items := []shellJobInfo{}
	if filter.kind != "" && filter.kind != "shell" {
		return items, nil
	}
	parents := make(map[string]string)
	for _, job := range runtime.shellJobs {
		if !job.backgrounded {
			continue
		}
		info := job.info()
		if filter.status != "" && info.Status != filter.status {
			continue
		}
		if filter.sessionID != "" && filter.sessionID != info.SessionID {
			if !filter.descendants {
				continue
			}
			within, err := runtime.jobSessionDescends(ctx, info.SessionID, filter.sessionID, parents)
			if err != nil {
				return nil, err
			}
			if !within {
				continue
			}
		}
		items = append(items, info)
	}
	slices.SortFunc(items, func(a, b shellJobInfo) int {
		return cmp.Or(cmp.Compare(a.Time.Started, b.Time.Started), cmp.Compare(a.ID, b.ID))
	})
	return items, nil
}

func (runtime *promptRuntime) jobSessionDescends(ctx context.Context, child, ancestor string, parents map[string]string) (bool, error) {
	seen := make(map[string]bool)
	for child != "" && !seen[child] {
		if child == ancestor {
			return true, nil
		}
		seen[child] = true
		if parent, ok := parents[child]; ok {
			child = parent
			continue
		}
		row, err := runtime.writer.sessions.GetV2(ctx, child)
		if errors.Is(err, session.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		parents[child] = row.ParentID
		child = row.ParentID
	}
	return false, nil
}

func (runtime *promptRuntime) cancelJob(w http.ResponseWriter, r *http.Request) {
	id, err := url.PathUnescape(chi.URLParam(r, "id"))
	if err != nil || !utf8.ValidString(id) {
		notFound(w, r)
		return
	}
	defer runtime.writer.lockMutations()()
	if job := runtime.shellJobs[id]; job != nil && job.process.Stop() {
		job.cancelledAt = time.Now().UnixMilli()
		runtime.publishJob(job.info(), "")
		if job.stopWait != nil {
			job.stopWait()
		}
		if job.backgrounded {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			defer cancel()
			if err := runtime.writer.sessions.CancelV2ShellJob(ctx, job.record(job.process.Info())); err != nil {
				writeUnexpected(w, r, err)
				return
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
