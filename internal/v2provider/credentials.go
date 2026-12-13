package v2provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/rotemmiz/opcode42/internal/credstore"
	"github.com/rotemmiz/opcode42/internal/engine/catalog"
	"github.com/rotemmiz/opcode42/internal/engine/provider/credresolve"
	"github.com/rotemmiz/opcode42/internal/oauth"
)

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

func (r *Resolver) requestCredential(ctx context.Context, providerID, canonical string, provider catalog.Provider,
	entry map[string]any,
) (credresolve.Credential, error) {
	integration := providerIntegrationID(providerID, entry)
	if r.credentials != nil {
		raw, err := r.credentials.Active(ctx, integration)
		if err != nil {
			return credresolve.Credential{}, err
		}
		if raw != nil {
			var value struct {
				Type, Key, Access string
				Expires           int64
			}
			if err := json.Unmarshal(raw, &value); err != nil {
				return credresolve.Credential{}, err
			}
			switch value.Type {
			case "key":
				return credresolve.Credential{APIKey: value.Key}, nil
			case "oauth":
				if value.Expires != 0 && value.Expires <= time.Now().UnixMilli() {
					return credresolve.Credential{}, oauth.ErrNeedsReauth
				}
				return credresolve.Credential{APIKey: value.Access, OAuth: true}, nil
			case "external":
				return credresolve.Credential{}, fmt.Errorf("external credential for integration %q requires its connector", integration)
			default:
				return credresolve.Credential{}, fmt.Errorf("unknown credential type for integration %q", integration)
			}
		}
		if value := firstEnv(integrationEnvironment(integration, entry, provider.Env)); value != "" {
			return credresolve.Credential{APIKey: value}, nil
		}
	}
	settings, options := object(entry["settings"]), object(entry["options"])
	var legacyEnv string
	if r.credentials == nil {
		legacyEnv = firstNonempty(firstEnv(stringList(entry["env"])), firstEnv(provider.Env), firstEnv(builtinEnv(canonical)))
	}
	apiKey := firstNonempty(text(settings["apiKey"]), text(options["apiKey"]), storedAPIKey(r.legacyCredentials(), providerID),
		legacyEnv, os.Getenv("OPCODE_PROVIDER_API_KEY"))
	return credresolve.Resolve(ctx, r.oauth, providerID, apiKey)
}
