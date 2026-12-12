package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

type sessionRevert struct {
	MessageID string        `json:"messageID"`
	Snapshot  string        `json:"snapshot,omitempty"`
	Files     []vcsFileDiff `json:"files"`
}

type revertRoutes struct {
	writer  sessionWriter
	history *transcript.Store
	prompts *promptRuntime
	state   string
}

func (routes revertRoutes) stage(w http.ResponseWriter, r *http.Request) {
	var request struct {
		MessageID string
		Files     *bool
	}
	sessionID, ok := sessionPathID(w, r)
	if !ok || !decodeMutation(w, r, "revertStage", &request) {
		return
	}
	defer routes.writer.lockMutations()()
	row, previous, ok := routes.readIdle(w, r, sessionID)
	if !ok {
		return
	}
	ctx := r.Context()
	entries, err := routes.history.WorkspaceTimeline(ctx, sessionID)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	index := slices.IndexFunc(entries, func(entry transcript.WorkspaceEntry) bool { return entry.ID == request.MessageID })
	if index < 0 {
		writeMessageNotFound(w, sessionID, request.MessageID)
		return
	}
	selected := snapshotRestore{}
	if request.Files == nil || *request.Files {
		selected, err = turnRestoreFiles(entries[index+1:])
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
	}
	plan := previous.originalFiles()
	if len(plan)+len(selected) != 0 && lastIndexType(entries, "location-switched") > index {
		writeDiffBoundError(w, "messageID", "Cannot restore files across a session location change")
		return
	}
	previousPaths := maps.Clone(plan)
	maps.Copy(plan, selected)
	checkout := routes.checkout(ctx, row)
	before, err := captureRevert(ctx, checkout, plan)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	staged := sessionRevert{MessageID: request.MessageID, Snapshot: previous.Snapshot, Files: []vcsFileDiff{}}
	if staged.Snapshot == "" {
		staged.Snapshot = before
	}
	if err := checkout.verifyRestoreImage(ctx, before, previous.Snapshot, plan, previousPaths); err != nil {
		writeUnexpected(w, r, err)
		return
	}
	err = checkout.withRestore(ctx, before, plan, func() error {
		if len(selected) != 0 {
			after, err := checkout.capture(ctx)
			if err != nil {
				return err
			}
			if err := checkout.verifyRestoreImage(ctx, after, "", plan, nil); err != nil {
				return err
			}
			paths := slices.Sorted(maps.Keys(selected))
			staged.Files, err = checkout.diff(ctx, staged.Snapshot, after, vcsFullContext, paths...)
			if err != nil {
				return err
			}
		}
		data, err := json.Marshal(staged)
		if err != nil {
			return err
		}
		events, err := routes.writer.sessions.SetV2Revert(ctx, sessionID, data)
		if err == nil {
			routes.publish(events, row.Directory)
		}
		return err
	})
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[sessionRevert]{Data: staged})
}

func (routes revertRoutes) clear(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok {
		return
	}
	defer routes.writer.lockMutations()()
	row, staged, ok := routes.readIdle(w, r, sessionID)
	if !ok {
		return
	}
	ctx := r.Context()
	plan := staged.originalFiles()
	checkout := routes.checkout(ctx, row)
	before := ""
	var err error
	if len(plan) != 0 {
		before, err = captureRevert(ctx, checkout, plan)
		if err == nil {
			err = checkout.verifyRestoreImage(ctx, before, "", plan, nil)
		}
	}
	if err == nil {
		err = checkout.withRestore(ctx, before, plan, func() error {
			events, err := routes.writer.sessions.SetV2Revert(ctx, sessionID, nil)
			if err == nil {
				routes.publish(events, row.Directory)
			}
			return err
		})
	}
	writeMutationResult(w, r, sessionID, err)
}

func (routes revertRoutes) commit(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok {
		return
	}
	defer routes.writer.lockMutations()()
	_, staged, ok := routes.readIdle(w, r, sessionID)
	if !ok {
		return
	}
	events, err := routes.writer.sessions.CommitV2Revert(r.Context(), sessionID)
	if errors.Is(err, session.ErrV2RevertBoundaryNotFound) {
		writeMessageNotFound(w, sessionID, staged.MessageID)
		return
	}
	if err == nil {
		routes.writer.publishMutations(events)
	}
	writeMutationResult(w, r, sessionID, err)
}

func (routes revertRoutes) publish(events []session.V2MutationEvent, directory string) {
	for i := range events {
		events[i].Directory = directory
	}
	routes.writer.publishMutations(events)
}

func (routes revertRoutes) readIdle(w http.ResponseWriter, r *http.Request, id string) (row session.ReadRow, staged sessionRevert, ok bool) {
	row, err := routes.writer.sessions.GetV2(r.Context(), id)
	switch {
	case errors.Is(err, session.ErrNotFound):
		writeSessionNotFound(w, id)
		return row, staged, false
	case err != nil:
		writeUnexpected(w, r, err)
		return row, staged, false
	case routes.prompts.activeSession(id):
		writeJSON(w, http.StatusConflict, struct {
			apiError
			SessionID string `json:"sessionID"`
		}{apiError{Tag: "SessionBusyError", Message: "Session is busy: " + id}, id})
		return row, staged, false
	}
	if row.Native != nil && len(row.Native.Revert) != 0 {
		if err := json.Unmarshal(row.Native.Revert, &staged); err != nil {
			writeUnexpected(w, r, err)
			return row, staged, false
		}
	}
	return row, staged, true
}

func (routes revertRoutes) checkout(ctx context.Context, row session.ReadRow) snapshotCheckout {
	directory := resolveLocationPath(routes.writer.cwd, row.Directory)
	cfg, err := config.LoadV2(directory)
	if err != nil || cfg["snapshots"] == false {
		return snapshotCheckout{}
	}
	return locateSnapshots(ctx, routes.state, directory)
}

func captureRevert(ctx context.Context, checkout snapshotCheckout, plan snapshotRestore) (string, error) {
	if checkout.repo != "" {
		return checkout.capture(ctx)
	}
	if len(plan) != 0 {
		return "", errors.New("workspace snapshots are unavailable")
	}
	return "", nil
}

func turnRestoreFiles(entries []transcript.WorkspaceEntry) (snapshotRestore, error) {
	plan := snapshotRestore{}
	for _, entry := range entries {
		if !isAssistant(entry) || len(entry.Snapshot) == 0 {
			continue
		}
		var snapshot assistantSnapshot
		if err := json.Unmarshal(entry.Snapshot, &snapshot); err != nil {
			return nil, err
		}
		if snapshot.Start == "" || snapshot.Files == nil {
			continue
		}
		for _, path := range *snapshot.Files {
			if _, known := plan[path]; !known {
				plan[path] = snapshot.Start
			}
		}
	}
	return plan, nil
}

func (staged sessionRevert) originalFiles() snapshotRestore {
	files := snapshotRestore{}
	if staged.Snapshot != "" {
		for _, change := range staged.Files {
			files[change.File] = staged.Snapshot
		}
	}
	return files
}

func (checkout snapshotCheckout) withRestore(ctx context.Context, before string, plan snapshotRestore, commit func() error) error {
	changed, err := checkout.restore(ctx, plan)
	if err == nil {
		err = commit()
	}
	if err == nil || !changed || before == "" {
		return err
	}
	rollback := snapshotRestore{}
	for path := range plan {
		rollback[path] = before
	}
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	_, rollbackErr := checkout.restore(rollbackCtx, rollback)
	return errors.Join(err, rollbackErr)
}
