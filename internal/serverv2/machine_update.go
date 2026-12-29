package serverv2

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

const recommendedMachineWorker = "0.2.0"

var machineWorkerVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

type machineUpdateResult struct {
	Machine          string `json:"machine"`
	Version          string `json:"version"`
	State            string `json:"state"`
	RunningProcesses *int   `json:"runningProcesses,omitempty"`
	ActiveForwards   *int   `json:"activeForwards,omitempty"`
}

func (machines *machineRuntime) update(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Version *string `json:"version"`
		Mode    string  `json:"mode"`
	}
	if !decodeMutation(w, r, "machineUpdate", &input) || !requireMachines(w) {
		return
	}
	name := chi.URLParam(r, "name")
	peer, exists := machines.lookupPeer(w, r, name)
	if !exists {
		return
	}
	version, mode := recommendedMachineWorker, input.Mode
	if input.Version != nil {
		version = *input.Version
	}
	if !machineWorkerVersion.MatchString(version) {
		writeMachineInvalid(w, "invalid_version", "version", quoteJSONString(version)+
			" is not a worker version. Use major.minor.patch, such as "+recommendedMachineWorker+".")
		return
	}
	if peer == nil || peer.ctx.Err() != nil {
		writeServiceUnavailable(w, name, name+" is offline; its worker updates once it reconnects and is asked again.")
		return
	}
	if peer.hello.Version == nil {
		writeMachineConflict(w, name, name+"'s worker did not update: worker predates remote updates; update opencode-worker on that machine manually once")
		return
	}
	if input.Version == nil && machineWorkerCurrent(*peer.hello.Version) {
		writeJSON(w, http.StatusOK, dataResponse[machineUpdateResult]{machineUpdateResult{
			Machine: name, Version: *peer.hello.Version, State: "up-to-date",
		}})
		return
	}
	if mode == "" {
		mode = "drain"
	}
	reply, err := peer.request(r.Context(), machineRequest{Type: "update", Version: version, Mode: mode}, 30*time.Second)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		writeServiceUnavailable(w, name, name+"'s worker did not answer the update within 30 seconds.")
	case err != nil || !validMachineUpdateReply(reply):
		writeServiceUnavailable(w, name, "Lost connection to "+name+"; the update may or may not have started.")
	case !reply.OK:
		detail := "refused"
		if reply.Message != nil {
			detail = *reply.Message
		} else if reply.Reason != nil {
			detail = *reply.Reason
		}
		writeMachineConflict(w, name, name+"'s worker did not update: "+detail)
	default:
		state := reply.State
		if state == "" {
			state = "downloading"
		}
		writeJSON(w, http.StatusOK, dataResponse[machineUpdateResult]{machineUpdateResult{
			Machine: name, Version: version, State: state, RunningProcesses: reply.RunningProcesses, ActiveForwards: reply.ActiveForwards,
		}})
	}
}

func validMachineUpdateReply(reply machineReply) bool {
	return slices.Contains([]string{"", "downloading", "draining", "restarting", "up-to-date"}, reply.State) &&
		(reply.RunningProcesses == nil || *reply.RunningProcesses >= 0) &&
		(reply.ActiveForwards == nil || *reply.ActiveForwards >= 0)
}

func machineWorkerCurrent(version string) bool {
	current, ok := machineWorkerVersionParts(version)
	minimum, _ := machineWorkerVersionParts(recommendedMachineWorker)
	return ok && slices.Compare(current[:], minimum[:]) >= 0
}

func machineWorkerVersionParts(version string) ([3]uint64, bool) {
	var parts [3]uint64
	if !machineWorkerVersion.MatchString(version) {
		return parts, false
	}
	for index, part := range strings.Split(version, ".") {
		value, err := strconv.ParseUint(part, 10, 53)
		if err != nil {
			return parts, false
		}
		parts[index] = value
	}
	return parts, true
}
