package v2provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/rotemmiz/opcode42/internal/credential"
	"github.com/rotemmiz/opcode42/internal/credstore"
	"github.com/rotemmiz/opcode42/internal/engine/catalog"
	"github.com/rotemmiz/opcode42/internal/engine/provider/credresolve"
	"github.com/rotemmiz/opcode42/internal/oauth"
)

// OAuthRefresh updates a selected OAuth value, or returns nil if it was removed during refresh.
type OAuthRefresh func(context.Context, string, credential.Entry) (json.RawMessage, error)

// WithOAuthRefresh attaches native integration callbacks before serving model requests.
func (r *Resolver) WithOAuthRefresh(refresh OAuthRefresh) {
	r.refreshOAuth = refresh
}

type requestAuth struct {
	credresolve.Credential
	Codex *credential.OAuthConnection
}

func providerIntegrationID(providerID string, entry map[string]any) string {
	return firstNonempty(text(entry["integrationID"]), providerID)
}

func (r *Resolver) legacyCredentials() map[string]credstore.Record {
	if r.credentials == nil || os.Getenv("OPENCODE_AUTH_CONTENT") != "" {
		return credstore.Load()
	}
	return nil
}

func (r *Resolver) connectedCredentials(ctx context.Context) (map[string]bool, error) {
	active := make(map[string]bool)
	if r.credentials != nil {
		var err error
		active, err = r.credentials.ActiveIntegrations(ctx)
		if err != nil {
			return nil, err
		}
	}
	for id := range r.legacyCredentials() {
		active[id] = true
	}
	return active, nil
}

func (r *Resolver) requestCredential(ctx context.Context, directory, providerID, canonical string, provider catalog.Provider,
	entry map[string]any,
) (requestAuth, error) {
	integration := providerIntegrationID(providerID, entry)
	if r.credentials != nil {
		current, err := r.selectedCredential(ctx, directory, integration)
		if err != nil {
			return requestAuth{}, err
		}
		if current != nil {
			return *current, nil
		}
		if value := firstEnv(integrationEnvironment(integration, entry, provider.Env)); value != "" {
			return requestAuth{Credential: credresolve.Credential{APIKey: value}}, nil
		}
	}
	settings, options := object(entry["settings"]), object(entry["options"])
	var legacyEnv string
	if r.credentials == nil {
		legacyEnv = firstNonempty(firstEnv(stringList(entry["env"])), firstEnv(provider.Env), firstEnv(builtinEnv(canonical)))
	}
	apiKey := firstNonempty(text(settings["apiKey"]), text(options["apiKey"]), storedAPIKey(r.legacyCredentials(), providerID),
		legacyEnv, os.Getenv("OPCODE_PROVIDER_API_KEY"))
	auth, err := credresolve.Resolve(ctx, r.oauth, providerID, apiKey)
	return requestAuth{Credential: auth}, err
}

func (r *Resolver) selectedCredential(ctx context.Context, directory, integration string) (*requestAuth, error) {
	entry, err := r.credentials.Active(ctx, integration)
	if err != nil || entry == nil {
		return nil, err
	}
	type storedValue struct {
		Type, Key, Access, MethodID string
		Expires                     int64
		Metadata                    map[string]any
	}
	var value storedValue
	if err := json.Unmarshal(entry.Value, &value); err != nil {
		return nil, err
	}
	if value.Type == "oauth" && r.refreshOAuth != nil && credential.OAuthExpiring(value.Expires, time.Now()) {
		raw, err := r.refreshOAuth(ctx, directory, *entry)
		if err != nil || raw == nil {
			return nil, err
		}
		value = storedValue{}
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
	}
	switch value.Type {
	case "key":
		return &requestAuth{Credential: credresolve.Credential{APIKey: value.Key}}, nil
	case "oauth":
		auth := &requestAuth{Credential: credresolve.Credential{APIKey: value.Access, OAuth: true}}
		if integration == "openai" && oauth.IsCodexMethod(value.MethodID) {
			connection := &credential.OAuthConnection{MethodID: value.MethodID}
			if id, ok := value.Metadata["accountID"].(string); ok {
				connection.AccountID = &id
			}
			auth.Codex = connection
		}
		return auth, nil
	case "external":
		return nil, fmt.Errorf("external credential for integration %q requires its connector", integration)
	default:
		return nil, fmt.Errorf("unknown credential type for integration %q", integration)
	}
}
