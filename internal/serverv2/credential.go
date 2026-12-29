package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"

	"github.com/rotemmiz/opcode42/internal/credential"
)

type credentialRoutes struct {
	config  *configRoutes
	sources *wellKnownSources
	store   *credential.Store
	events  *eventFeed
	revoke  func(context.Context, credential.Entry)
	mu      sync.Mutex
}

func (routes *credentialRoutes) list(w http.ResponseWriter, r *http.Request) {
	entries, err := routes.store.List(r.Context())
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, dataResponse[[]credential.Entry]{Data: entries})
}

func (routes *credentialRoutes) create(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		ID            *string         `json:"id"`
		IntegrationID string          `json:"integrationID"`
		Label         *string         `json:"label"`
		Value         json.RawMessage `json:"value"`
		Activate      *bool           `json:"activate"`
	}
	if !decodeMutation(w, r, "credentialCreate", &payload) {
		return
	}
	documents, err := routes.config.v2Loader().Documents("")
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	permissions, err := loadPermissionConfig(documents)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if permissionRuleEffect(permissions.policies, "integration.connect", payload.IntegrationID) == permissionDeny {
		writeIntegrationPolicyDenied(w, payload.IntegrationID)
		return
	}
	entry := credential.Entry{IntegrationID: payload.IntegrationID, Label: "default", Value: payload.Value}
	if payload.ID == nil {
		entry.ID = credential.NewID()
	} else {
		entry.ID = *payload.ID
	}
	if payload.Label != nil {
		entry.Label = *payload.Label
	}
	routes.mu.Lock()
	defer routes.mu.Unlock()
	created, change, err := routes.store.Create(r.Context(), entry, payload.Activate == nil || *payload.Activate)
	switch {
	case errors.Is(err, credential.ErrExists):
		writeJSON(w, http.StatusConflict, struct {
			apiError
			Resource string `json:"resource"`
		}{apiError{Tag: "ConflictError", Message: "Credential already exists: " + entry.ID}, entry.ID})
	case err != nil:
		writeUnexpected(w, r, err)
	default:
		routes.publish(change)
		w.Header().Set("Cache-Control", "private, no-store")
		writeJSON(w, http.StatusOK, dataResponse[credential.Entry]{Data: created})
	}
}

func (routes *credentialRoutes) rename(w http.ResponseWriter, r *http.Request) {
	id, valid := catalogPathID(w, r, "credentialID")
	if !valid {
		return
	}
	var payload struct {
		Label string `json:"label"`
	}
	if !decodeMutation(w, r, "credentialUpdate", &payload) {
		return
	}
	routes.mu.Lock()
	defer routes.mu.Unlock()
	change, err := routes.store.Rename(r.Context(), id, payload.Label)
	routes.finish(w, r, change, err)
}

func (routes *credentialRoutes) remove(w http.ResponseWriter, r *http.Request) {
	id, valid := catalogPathID(w, r, "credentialID")
	if !valid {
		return
	}
	if routes.revoke != nil {
		entry, err := routes.store.Get(r.Context(), id)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		if entry != nil {
			routes.revoke(r.Context(), *entry)
		}
	}
	routes.mu.Lock()
	defer routes.mu.Unlock()
	change, err := routes.store.Remove(r.Context(), id)
	routes.finish(w, r, change, err)
}

func (routes *credentialRoutes) action(apply func(context.Context, string) (credential.Change, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, valid := catalogPathID(w, r, "credentialID")
		if !valid {
			return
		}
		routes.mu.Lock()
		defer routes.mu.Unlock()
		change, err := apply(r.Context(), id)
		routes.finish(w, r, change, err)
	}
}

func (routes *credentialRoutes) finish(w http.ResponseWriter, r *http.Request, change credential.Change, err error) {
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	routes.publish(change)
	w.WriteHeader(http.StatusNoContent)
}

func (routes *credentialRoutes) publish(change credential.Change) {
	type event struct {
		IntegrationID string  `json:"integrationID"`
		CredentialID  *string `json:"credentialID"`
	}
	if change.UpdatedID != nil {
		routes.events.publishVolatile("credential.updated", "", event{change.IntegrationID, change.UpdatedID})
	}
	if change.Switched {
		routes.events.publishVolatile("credential.switched", "", event{change.IntegrationID, change.SelectedID})
		if routes.sources != nil {
			routes.sources.credentialChanged(change.IntegrationID)
		}
	}
}
