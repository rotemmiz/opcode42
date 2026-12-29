package serverv2

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/push"
	"github.com/rotemmiz/opcode42/internal/session"
)

const pushPath = "/api/experimental/push"
const pushUpdated = "experimental.push.updated"
const devicePattern = `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`

var pushDeviceID = regexp.MustCompile(devicePattern)

type pushRoutes struct {
	store    *push.V2Store
	sessions *session.Store
	events   *eventFeed
}

func (routes pushRoutes) register(mux chi.Router) {
	device := pushPath + "/device/{deviceID}"
	mux.Get(pushPath, routes.get)
	mux.Put(device, routes.device)
	mux.Patch(device, routes.device)
	mux.Delete(device, routes.device)
	mux.Put(device+"/session/{sessionID}", routes.bell)
	mux.Delete(device+"/session/{sessionID}", routes.bell)
	mux.Put(pushPath+"/session/{sessionID}", routes.bell)
	mux.Delete(pushPath+"/session/{sessionID}", routes.bell)
	mux.Put(pushPath+"/settings", routes.settings)
}

func (routes pushRoutes) get(w http.ResponseWriter, r *http.Request) {
	info, err := routes.store.Info(r.Context())
	routes.write(w, r, "", info, false, err)
}

func (routes pushRoutes) device(w http.ResponseWriter, r *http.Request) {
	id, ok := pushDevicePathID(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	switch r.Method {
	case http.MethodPut:
		var input push.V2Registration
		if decodeMutation(w, r, "pushRegister", &input) {
			key, err := routes.store.Register(ctx, id, input)
			routes.write(w, r, id, map[string]string{"publicKey": key}, true, err)
		}
	case http.MethodPatch:
		var patch push.V2DevicePatch
		if decodeMutation(w, r, "pushDeviceUpdate", &patch) {
			device, err := routes.store.Update(ctx, id, patch)
			routes.write(w, r, id, device, true, err)
		}
	case http.MethodDelete:
		changed, err := routes.store.Remove(ctx, id)
		routes.write(w, r, id, nil, changed, err)
	}
}

func (routes pushRoutes) bell(w http.ResponseWriter, r *http.Request) {
	var device string
	if chi.URLParam(r, "deviceID") != "" {
		var ok bool
		device, ok = pushDevicePathID(w, r)
		if !ok {
			return
		}
	}
	id, ok := sessionPathID(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var bell *push.V2Bell
	if r.Method == http.MethodPut {
		bell = new(push.V2Bell)
		if !decodeMutation(w, r, "pushBell", bell) {
			return
		}
		row, err := routes.sessions.GetV2(ctx, id)
		if err != nil && !errors.Is(err, session.ErrNotFound) {
			writeUnexpected(w, r, err)
			return
		}
		if row.ParentID != "" {
			routes.write(w, r, device, nil, false, push.V2Invalid("Set the bell on the top-level session, not on a subagent"))
			return
		}
	}
	var changed bool
	var err error
	if device == "" {
		changed, err = routes.store.SessionBell(ctx, id, bell)
	} else {
		changed, err = routes.store.DeviceBell(ctx, device, id, bell)
	}
	var data any
	if bell != nil {
		data = *bell
	}
	routes.write(w, r, device, data, changed, err)
}

func (routes pushRoutes) settings(w http.ResponseWriter, r *http.Request) {
	var input push.V2Settings
	if decodeMutation(w, r, "pushSettings", &input) {
		data, err := routes.store.SetSettings(r.Context(), input)
		routes.write(w, r, "", data, true, err)
	}
}

func pushDevicePathID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, err := url.PathUnescape(chi.URLParam(r, "deviceID"))
	if err != nil || !utf8.ValidString(id) {
		notFound(w, r)
		return "", false
	}
	if !pushDeviceID.MatchString(id) {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Params", "deviceID", "Expected a string matching the RegExp "+devicePattern))
		return "", false
	}
	return id, true
}

func (routes pushRoutes) write(w http.ResponseWriter, r *http.Request, device string, data any, changed bool, err error) {
	var invalid push.V2Invalid
	switch {
	case errors.As(err, &invalid):
		writeJSON(w, http.StatusBadRequest, apiError{"InvalidRequestError", err.Error()})
	case errors.Is(err, push.ErrNotFound):
		writeJSON(w, http.StatusNotFound, struct {
			apiError
			DeviceID string `json:"deviceID"`
		}{apiError{"PushDeviceNotFoundError", "No phone registered with ID " + device + "."}, device})
	case err != nil:
		writeUnexpected(w, r, err)
	default:
		if changed {
			routes.events.publishVolatile(pushUpdated, "", struct{}{})
		}
		if data == nil {
			w.WriteHeader(http.StatusNoContent)
		} else {
			writeJSON(w, http.StatusOK, dataResponse[any]{Data: data})
		}
	}
}
