package serverv2

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/rotemmiz/opcode42/internal/credential"
	"github.com/rotemmiz/opcode42/internal/opencodeconsole"
)

func (oauth *oauthCredentials) usage(w http.ResponseWriter, r *http.Request) {
	if !validLocationQuery(w, r) {
		return
	}
	location, directory, ok := catalogLocation(w, r, oauth.integrations.cwd)
	if !ok {
		return
	}
	info, err := oauth.consoleUsage(r.Context(), directory)
	if err != nil {
		writeServiceUnavailable(w, "opencode", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, scopedCatalog{location, info})
}

func (oauth *oauthCredentials) consoleUsage(ctx context.Context, directory string) (*opencodeconsole.Usage, error) {
	value, err := oauth.consoleCredential(ctx, directory)
	if err != nil || value == nil {
		return nil, err
	}
	return value.Usage(ctx)
}

func (oauth *oauthCredentials) consoleCredential(ctx context.Context, directory string) (*opencodeconsole.Credential, error) {
	entry, err := oauth.integrations.credentials.store.Active(ctx, "opencode")
	if err != nil {
		return nil, err
	}
	if entry == nil {
		if key := os.Getenv("OPENCODE_API_KEY"); key != "" {
			return &opencodeconsole.Credential{Type: "key", Key: key}, nil
		}
		return nil, nil
	}
	return oauth.consoleCredentialValue(ctx, directory, *entry)
}

func (oauth *oauthCredentials) consoleCredentialValue(ctx context.Context, directory string,
	entry credential.Entry,
) (*opencodeconsole.Credential, error) {
	var value opencodeconsole.Credential
	if err := json.Unmarshal(entry.Value, &value); err != nil {
		return nil, err
	}
	if value.Type == "oauth" && credential.OAuthExpiring(value.Expires, time.Now()) {
		refreshed, err := oauth.resolve(ctx, directory, entry)
		if err != nil || refreshed == nil {
			return nil, err
		}
		value = opencodeconsole.Credential{}
		if err := json.Unmarshal(refreshed, &value); err != nil {
			return nil, err
		}
	}
	return &value, nil
}

type consoleCapabilities struct {
	sync.Mutex
	identity [sha256.Size]byte
	current  opencodeconsole.Capabilities
	expires  time.Time
}

func (oauth *oauthCredentials) consoleCapabilities(ctx context.Context, directory string) (*opencodeconsole.Credential, opencodeconsole.Capabilities) {
	value, err := oauth.consoleCredential(ctx, directory)
	if err != nil || value == nil || (value.Type != "key" && value.Type != "oauth") {
		return nil, opencodeconsole.Capabilities{}
	}
	capabilities, ok := oauth.cachedConsoleCapabilities(ctx, value)
	if !ok {
		return nil, capabilities
	}
	return value, capabilities
}

func (oauth *oauthCredentials) cachedConsoleCapabilities(ctx context.Context,
	value *opencodeconsole.Credential,
) (opencodeconsole.Capabilities, bool) {
	wire, err := json.Marshal(value)
	if err != nil {
		return opencodeconsole.Capabilities{}, false
	}
	identity := sha256.Sum256(wire)
	cache := &oauth.capabilities
	cache.Lock()
	defer cache.Unlock()
	if cache.identity != identity || time.Now().After(cache.expires) {
		if capabilities, err := value.Capabilities(ctx); err == nil {
			cache.identity, cache.current, cache.expires = identity, capabilities, time.Now().Add(5*time.Minute)
		}
	}
	if cache.identity == identity {
		return cache.current, true
	}
	return opencodeconsole.Capabilities{}, false
}
