package serverv2

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

type jobInfo struct {
	Kind           string        `json:"kind"`
	ID             string        `json:"id"`
	SessionID      string        `json:"sessionID"`
	Status         string        `json:"status"`
	Title          string        `json:"title"`
	Time           v2shell.Times `json:"time"`
	ShellID        string        `json:"shellID,omitempty"`
	Command        string        `json:"command,omitempty"`
	Path           string        `json:"path,omitempty"`
	Model          string        `json:"model,omitempty"`
	ChildSessionID string        `json:"childSessionID,omitempty"`
	Agent          *string       `json:"agent,omitempty"`
	Description    *string       `json:"description,omitempty"`
}

func (job *toolShellJob) info() jobInfo {
	shell := job.process.Info()
	info := jobInfo{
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

func (runtime *promptRuntime) publishJob(info jobInfo, directory string) {
	runtime.writer.events.publishVolatile("experimental.job.updated", directory, struct {
		Info jobInfo `json:"info"`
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
	items, err := runtime.sessionJobs(r.Context(), filter)
	switch {
	case errors.Is(err, session.ErrNotFound):
		writeSessionNotFound(w, filter.sessionID)
	case err != nil:
		writeUnexpected(w, r, err)
	default:
		writeJSON(w, http.StatusOK, dataResponse[[]jobInfo]{items})
	}
}

func subagentJobInfo(job session.V2SubagentJob) jobInfo {
	info := jobInfo{
		Kind: "subagent", ID: job.ChildID, SessionID: job.ParentID, ChildSessionID: job.ChildID,
		Title: job.Description, Agent: &job.Agent, Description: &job.Description, Status: "running",
		Time: v2shell.Times{Started: job.Started},
	}
	if job.CancelledAt != nil {
		info.Status, info.Time.Completed = "cancelled", job.CancelledAt
	}
	return info
}

func (runtime *promptRuntime) sessionJobs(ctx context.Context, filter jobFilter) ([]jobInfo, error) {
	defer runtime.writer.lockMutations()()
	return runtime.sessionJobsLocked(ctx, filter)
}

func (runtime *promptRuntime) sessionJobsLocked(ctx context.Context, filter jobFilter) ([]jobInfo, error) {
	if filter.sessionID != "" {
		if _, err := runtime.writer.sessions.GetV2(ctx, filter.sessionID); err != nil {
			return nil, err
		}
	}
	items := []jobInfo{}
	parents := make(map[string]string)
	collect := func(info jobInfo) error {
		if filter.status != "" && info.Status != filter.status {
			return nil
		}
		if filter.sessionID != "" && filter.sessionID != info.SessionID {
			if !filter.descendants {
				return nil
			}
			within, err := runtime.jobSessionDescends(ctx, info.SessionID, filter.sessionID, parents)
			if err != nil || !within {
				return err
			}
		}
		items = append(items, info)
		return nil
	}
	if filter.kind == "" || filter.kind == "shell" {
		for _, job := range runtime.shellJobs {
			if job.backgrounded {
				if err := collect(job.info()); err != nil {
					return nil, err
				}
			}
		}
	}
	if filter.kind == "" || filter.kind == "subagent" {
		jobs, err := runtime.writer.sessions.ListV2SubagentJobs(ctx)
		if err != nil {
			return nil, err
		}
		for _, job := range jobs {
			if err := collect(subagentJobInfo(job)); err != nil {
				return nil, err
			}
		}
	}
	if tools := runtime.tools; tools != nil && tools.videos != nil && (filter.kind == "" || filter.kind == "video") {
		jobs, err := tools.videos.sessionJobs(ctx)
		if err != nil {
			return nil, err
		}
		for _, job := range jobs {
			if err := collect(job); err != nil {
				return nil, err
			}
		}
	}
	if tools := runtime.tools; tools != nil && tools.images != nil && (filter.kind == "" || filter.kind == "image") {
		jobs, err := tools.images.jobs(ctx)
		if err != nil {
			return nil, err
		}
		for _, job := range jobs {
			if err := collect(job.info); err != nil {
				return nil, err
			}
		}
	}
	if runtime.codeModeJobs != nil && (filter.kind == "" || filter.kind == "codemode") {
		jobs, err := runtime.codeModeJobs.list(ctx, "backgrounded = 1")
		if err != nil {
			return nil, err
		}
		for _, job := range jobs {
			if err := collect(job.info); err != nil {
				return nil, err
			}
		}
	}
	slices.SortStableFunc(items, func(a, b jobInfo) int {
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
	if validSessionID(id) {
		tracked, err := runtime.markSubagentCancelled(r.Context(), id)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		if tracked && !runtime.stopPrompt(id, false, true) {
			runtime.wake(id)
		}
	}

	if runtime.tools != nil && runtime.tools.videos != nil && videoID.MatchString(id) {
		if err := runtime.tools.videos.cancelSessionVideo(r.Context(), id); err != nil {
			writeUnexpected(w, r, err)
			return
		}
	}
	if runtime.tools != nil && runtime.tools.images != nil && strings.HasPrefix(id, "image_") {
		if err := runtime.tools.images.cancel(r.Context(), id); err != nil {
			writeUnexpected(w, r, err)
			return
		}
	}
	if runtime.codeModeJobs != nil && strings.HasPrefix(id, "cm_") {
		if err := runtime.codeModeJobs.cancel(r.Context(), id); err != nil {
			writeUnexpected(w, r, err)
			return
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

// markSubagentCancelled persists the stop before publishing it or interrupting the worker.
func (runtime *promptRuntime) markSubagentCancelled(ctx context.Context, childID string) (bool, error) {
	job, err := runtime.writer.sessions.CancelV2SubagentJob(ctx, childID, time.Now().UnixMilli())
	if err != nil || job == nil {
		return false, err
	}
	runtime.publishJob(subagentJobInfo(*job), "")
	return true, nil
}
