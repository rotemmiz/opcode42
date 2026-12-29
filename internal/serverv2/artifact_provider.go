package serverv2

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"runtime"
	"slices"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/filelock"
	"github.com/rotemmiz/opcode42/internal/opencodeconsole"
	"github.com/rotemmiz/opcode42/internal/pluginbridge"
)

type artifactProvider struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Capabilities []string `json:"capabilities"`
	Default      bool     `json:"default"`

	publish func(context.Context, artifactInfo, string, map[string]string) (string, *string, error)
	read    func(context.Context, string, string) (map[string]string, error)
	remove  func(context.Context, string, string) error
}

func (routes *artifactRoutes) consoleArtifact(ctx context.Context, scope artifactScope) *opencodeconsole.Credential {
	if routes.console == nil {
		return nil
	}
	permission, err := loadPermissionConfig(config.EntryDocuments(scope.entries))
	if err != nil || permissionRuleEffect(permission.policies, "integration.connect", "opencode") == permissionDeny {
		return nil
	}
	value, capabilities := routes.console.consoleCapabilities(ctx, scope.directory)
	if capabilities.Artifacts {
		return value
	}
	return nil
}

func (routes *artifactRoutes) artifactProviders(ctx context.Context, scope artifactScope) ([]artifactProvider, error) {
	local := artifactProvider{ID: "local", Name: "Local", Capabilities: []string{"static"}, Default: true}
	providers := []artifactProvider{local}
	selection := ""
	if console := routes.consoleArtifact(ctx, scope); console != nil {
		selection = "console"
		providers = append(providers, artifactProvider{
			ID: selection, Name: "OpenCode Console", Capabilities: []string{"static"},
			publish: func(ctx context.Context, info artifactInfo, slug string, files map[string]string) (string, *string, error) {
				replace := slug != ""
				if !replace {
					slug = opencodeconsole.ArtifactSlug(info.Title, info.ID)
				}
				url, err := console.PublishArtifact(ctx, slug, info.Title, files, replace)
				return slug, &url, err
			},
			read: func(ctx context.Context, _, slug string) (map[string]string, error) {
				return console.ReadArtifact(ctx, slug)
			},
			remove: func(ctx context.Context, _, slug string) error { return console.DeleteArtifact(ctx, slug) },
		})
	}
	workers, err := routes.plugins.load(ctx, scope.directory)
	if err != nil {
		return nil, err
	}
	for _, worker := range workers {
		if !worker.EditsArtifacts() {
			continue
		}
		providers, selection, err = applyArtifactProviders(ctx, worker, providers, selection)
		if err != nil {
			return nil, err
		}
	}
	if !slices.ContainsFunc(providers, func(provider artifactProvider) bool { return provider.ID == selection }) {
		selection = local.ID
	}
	for index := range providers {
		providers[index].Default = providers[index].ID == selection
	}
	order := collate.New(language.English)
	slices.SortStableFunc(providers, func(a, b artifactProvider) int {
		if a.Default != b.Default {
			if a.Default {
				return -1
			}
			return 1
		}
		return order.CompareString(a.Name, b.Name)
	})
	return providers, nil
}

func (routes *artifactRoutes) artifactProvider(w http.ResponseWriter, r *http.Request, scope artifactScope,
	requested string, required bool,
) (*artifactProvider, bool) {
	providers, err := routes.artifactProviders(r.Context(), scope)
	if err != nil {
		writeUnexpected(w, r, err)
		return nil, false
	}
	for _, provider := range providers {
		if provider.ID == requested || (requested == "" && provider.Default) {
			return &provider, true
		}
	}
	if required {
		writeArtifactProviderMissing(w, requested)
		return nil, false
	}
	return nil, true
}

func applyArtifactProviders(ctx context.Context, worker *pluginbridge.V2Plugin, current []artifactProvider,
	selection string,
) ([]artifactProvider, string, error) {
	raw, err := worker.Call(ctx, "artifact.apply", struct {
		Providers []artifactProvider `json:"providers"`
		Selection string             `json:"selection,omitempty"`
	}{current, selection})
	if err != nil {
		return nil, "", err
	}
	var result struct {
		Providers []artifactProvider
		Owned     []string
		Selection string
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, "", err
	}
	for index, provider := range result.Providers {
		if slices.Contains(result.Owned, provider.ID) {
			result.Providers[index] = pluginArtifactProvider(worker, provider)
			continue
		}
		if source := slices.IndexFunc(current, func(item artifactProvider) bool { return item.ID == provider.ID }); source >= 0 {
			result.Providers[index] = current[source]
		}
	}
	return result.Providers, result.Selection, nil
}

func pluginArtifactProvider(worker *pluginbridge.V2Plugin, provider artifactProvider) artifactProvider {
	call := func(ctx context.Context, op, id string, input any, output any) error {
		raw, err := worker.Call(ctx, "artifact.call", map[string]any{
			"providerID": provider.ID, "operation": op, "id": id, "input": input,
		})
		if err != nil || output == nil {
			return err
		}
		return json.Unmarshal(raw, output)
	}
	provider.publish = func(ctx context.Context, info artifactInfo, key string, files map[string]string) (string, *string, error) {
		op := "create"
		if key != "" {
			op = "update"
		}
		var response struct{ URL *string }
		err := call(ctx, op, info.ID, struct {
			ID        string            `json:"id"`
			Title     string            `json:"title"`
			Entry     string            `json:"entry"`
			Files     map[string]string `json:"files"`
			SessionID *string           `json:"sessionID,omitempty"`
		}{info.ID, info.Title, info.Entry, files, info.SessionID}, &response)
		return info.ID, response.URL, err
	}
	provider.read = func(ctx context.Context, id, _ string) (map[string]string, error) {
		var files map[string]string
		err := call(ctx, "read", id, nil, &files)
		return files, err
	}
	provider.remove = func(ctx context.Context, id, _ string) error {
		return call(ctx, "delete", id, nil, nil)
	}
	return provider
}

// Remote replacement changes a publication before updating its local metadata.
// Serialize these writes across listeners using the same SQLite database.
func (routes *artifactRoutes) lockRemote(ctx context.Context) (func(), error) {
	var database string
	if err := routes.db.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&database); err != nil {
		return nil, err
	}
	if database == "" || runtime.GOOS == "windows" {
		routes.remoteMu.Lock()
		return routes.remoteMu.Unlock, nil
	}
	file, err := os.OpenFile(database+".artifact-write", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	closeFile := func() { _ = file.Close() }
	if err := filelock.Acquire(ctx, file); err != nil {
		closeFile()
		return nil, err
	}
	return closeFile, nil
}

func writeArtifactProviderError(w http.ResponseWriter, provider string, err error) {
	writeServiceUnavailable(w, provider, "Artifact provider "+provider+" failed: "+err.Error())
}
