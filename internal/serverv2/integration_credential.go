package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/credential"
	nativeoauth "github.com/rotemmiz/opcode42/internal/oauth"
	"github.com/rotemmiz/opcode42/internal/opencodeconsole"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

type oauthCredentials struct {
	integrations integrationRoutes
	lifetime     context.Context
	refreshes    singleflight.Group
	capabilities consoleCapabilities
}

type oauthCredentialInfo struct {
	Type, MethodID string
	Expires        int64
}

const oauthCallbackTimeout = 30 * time.Second

var errOAuthRefreshRejected = errors.New("OAuth refresh callback did not produce a credential")

func (oauth *oauthCredentials) resolve(ctx context.Context, directory string, entry credential.Entry) (json.RawMessage, error) {
	key := strconv.Quote(entry.IntegrationID) + ":" + entry.ID
	result := oauth.refreshes.DoChan(key, func() (any, error) {
		ctx, cancel := context.WithTimeout(oauth.lifetime, oauthCallbackTimeout)
		defer cancel()
		return oauth.refresh(ctx, directory, entry)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case refreshed := <-result:
		value, _ := refreshed.Val.(json.RawMessage)
		return value, refreshed.Err
	}
}

func (oauth *oauthCredentials) refresh(ctx context.Context, directory string, entry credential.Entry) (json.RawMessage, error) {
	store := oauth.integrations.credentials.store
	unlock, err := store.LockRefresh(ctx, entry.ID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	current, info, err := oauth.read(ctx, entry)
	if err != nil || current == nil {
		return nil, err
	}
	if !credential.OAuthExpiring(info.Expires, time.Now()) {
		return current.Value, nil
	}
	next, err := oauth.call(ctx, directory, *current, info.MethodID, "integration.oauth.refresh")
	if err != nil {
		return nil, err
	}
	if next == nil {
		return current.Value, nil
	}
	if !validOAuthCredential(next) {
		return nil, errOAuthRefreshRejected
	}
	applied, err := store.ReplaceValue(ctx, *current, next)
	if err != nil {
		return nil, err
	}
	if applied {
		return next, nil
	}
	current, _, err = oauth.read(ctx, entry)
	if err != nil || current == nil {
		return nil, err
	}
	return current.Value, nil
}

func (oauth *oauthCredentials) read(ctx context.Context, previous credential.Entry) (*credential.Entry, oauthCredentialInfo, error) {
	entry, err := oauth.integrations.credentials.store.Get(ctx, previous.ID)
	var info oauthCredentialInfo
	if err != nil || entry == nil || entry.IntegrationID != previous.IntegrationID {
		return nil, info, err
	}
	err = json.Unmarshal(entry.Value, &info)
	if err != nil || info.Type != "oauth" {
		return nil, info, err
	}
	return entry, info, nil
}

func (oauth *oauthCredentials) revoke(ctx context.Context, entry credential.Entry) {
	var info oauthCredentialInfo
	if err := json.Unmarshal(entry.Value, &info); err != nil || info.Type != "oauth" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, oauthCallbackTimeout)
	defer cancel()
	_, err := oauth.call(ctx, config.GlobalConfigDir(), entry, info.MethodID, "integration.oauth.revoke")
	if err != nil {
		slog.WarnContext(ctx, "Remote sign-out did not complete", "integration", entry.IntegrationID)
	}
}

func (oauth *oauthCredentials) call(ctx context.Context, directory string, entry credential.Entry, methodID, operation string) (json.RawMessage, error) {
	documents, err := oauth.integrations.config.v2Loader().Documents(directory)
	if err != nil {
		return nil, err
	}
	registry, err := oauth.integrations.registry(ctx, directory, documents)
	if err != nil {
		return nil, err
	}
	integration := registry.entries[entry.IntegrationID]
	if !slices.ContainsFunc(integration.Methods, func(method v2provider.IntegrationMethod) bool {
		return method.Type == "oauth" && method.ID == methodID
	}) {
		return nil, nil
	}
	for _, worker := range slices.Backward(registry.workers) {
		if !worker.EditsIntegrations() {
			continue
		}
		raw, err := worker.Call(ctx, operation, struct {
			IntegrationID string          `json:"integrationID"`
			Value         json.RawMessage `json:"value"`
		}{entry.IntegrationID, entry.Value})
		if err != nil {
			return nil, errors.New("OAuth credential callback did not complete")
		}
		var outcome *struct {
			Value    json.RawMessage `json:"value"`
			Rejected bool            `json:"rejected"`
		}
		if err := json.Unmarshal(raw, &outcome); err != nil {
			return nil, errors.New("invalid OAuth credential callback result")
		}
		if outcome != nil {
			if outcome.Rejected {
				return nil, errOAuthRefreshRejected
			}
			return outcome.Value, nil
		}
	}
	if operation == "integration.oauth.refresh" && entry.IntegrationID == "openai" && nativeoauth.IsCodexMethod(methodID) {
		return nativeoauth.RefreshCodex(ctx, entry.Value)
	}
	if operation == "integration.oauth.refresh" && entry.IntegrationID == "opencode" && methodID == opencodeconsole.DeviceMethod {
		return opencodeconsole.Refresh(ctx, entry.Value)
	}
	return nil, nil
}
