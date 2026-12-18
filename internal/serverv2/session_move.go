package serverv2

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
)

func (runtime *promptRuntime) move(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	payload, ok := readV2Payload(w, r, "sessionMove")
	if !ok {
		return
	}
	ctx := r.Context()
	writer := runtime.writer
	source, err := writer.sessions.GetV2(ctx, sessionID)
	if err != nil {
		writeMutationResult(w, r, sessionID, err)
		return
	}
	name := filepath.FromSlash(strings.TrimSpace(payload["directory"].(string)))
	if name == "~" || strings.HasPrefix(name, "~"+string(filepath.Separator)) {
		if home, err := os.UserHomeDir(); err == nil {
			name = home + name[1:]
		}
	}
	directory := resolveLocationPath(resolveLocationPath(writer.cwd, source.Directory), name)
	if info, err := os.Stat(directory); err != nil {
		writeMoveDestinationError(w, "Directory does not exist: "+directory)
		return
	} else if !info.IsDir() {
		writeMoveDestinationError(w, "Not a directory: "+directory)
		return
	}
	if _, err := writer.config.v2Loader().Load(directory); err != nil {
		writeMoveDestinationError(w, "Directory is unavailable: "+directory)
		return
	}
	holdLocation(ctx, directory)
	target, project, err := writer.sessionAt(ctx, sessionID, source.ParentID, directory, nil, nil)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	move := session.V2Move{Location: sessionLocation{Directory: directory}, ProjectID: target.ProjectID, Subpath: target.Path}
	delivery, _ := payload["delivery"].(string)
	if delivery == "" {
		delivery = inboxSteer
	}
	defer writer.lockMutations()()
	updated, err := writer.projects.Discover(ctx, project)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if updated != nil {
		writer.events.publishVolatile("project.updated", directory, *updated)
	}
	writeMutationResult(w, r, sessionID, runtime.moveTree(ctx, source, move, delivery))
}

func writeMoveDestinationError(w http.ResponseWriter, message string) {
	writeJSON(w, http.StatusBadRequest, apiError{Tag: "InvalidRequestError", Message: message})
}

func workingDirectoryNotice(directory string) string {
	return "The working directory has been changed to " + directory + "."
}

// moveTree runs under the session mutation lock. Children that have moved
// independently keep their workspace. Each active child owns its own handoff.
func (runtime *promptRuntime) moveTree(ctx context.Context, source session.ReadRow, move session.V2Move, delivery string) error {
	writer := runtime.writer
	latest, err := writer.sessions.GetV2(ctx, source.ID)
	if err != nil {
		return err
	}
	if latest.Slug != source.Slug || latest.Time.Created != source.Time.Created {
		return session.ErrNotFound
	}
	if runtime.activeSession(source.ID) || latest.Directory != source.Directory {
		payload, err := json.Marshal(move)
		if err != nil {
			return err
		}
		item := session.InboxItem{ID: id.Ascending(id.Message), SessionID: source.ID, Type: "move", Delivery: delivery,
			Time: session.InboxTime{Created: time.Now().UnixMilli()}, Payload: payload}
		if _, err := (promptInbox{writer: writer}).enqueue(ctx, "", item); err != nil {
			return err
		}
		runtime.wake(source.ID)
	} else {
		events, err := writer.sessions.ApplyV2Move(ctx, source.ID, move, "", "")
		if err != nil {
			return err
		}
		runtime.closeModelSocket(source.ID)
		writer.publishMutations(events)
	}
	children, err := writer.sessions.ListV2(ctx, session.ReadFilter{ParentID: source.ID, Directory: &source.Directory, Limit: math.MaxInt})
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := runtime.moveTree(ctx, child, move, delivery); err != nil {
			slog.WarnContext(ctx, "V2 move did not reach child", "session", child.ID, "error", err)
		}
	}
	return nil
}
