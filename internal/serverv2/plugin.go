package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"

	"github.com/rotemmiz/opcode42/internal/pluginbridge"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

type pluginRoutes struct {
	host        *pluginbridge.V2Host
	browser     *browserTunnel
	cwd         string
	inbox       promptInbox
	events      *eventFeed
	config      *configRoutes
	permissions *permissionRuntime
	codecs      sync.Map
}

func (routes *pluginRoutes) list(w http.ResponseWriter, r *http.Request) {
	location, directory, ok := routes.location(w, r)
	if ok {
		routes.writeCatalog(w, location, directory)
	}
}

func (routes *pluginRoutes) writeCatalog(w http.ResponseWriter, location sessionLocation, directory string) {
	items := []any{}
	if routes.host != nil {
		items = routes.host.Catalog(directory)
	}
	writeJSON(w, http.StatusOK, scopedCatalog{location, items})
}

func (routes *pluginRoutes) location(w http.ResponseWriter, r *http.Request) (sessionLocation, string, bool) {
	if !validLocationQuery(w, r) {
		return sessionLocation{}, "", false
	}
	return nativeWorkspaceLocation(w, r, routes.cwd)
}

func (routes *pluginRoutes) start(directory string, scope *configLocation) error {
	if routes == nil || routes.host == nil {
		return nil
	}
	return routes.host.Start(directory, scope.pluginEntries, routes.callbacks(directory))
}

func (routes *pluginRoutes) load(ctx context.Context, directory string) ([]*pluginbridge.V2Plugin, error) {
	if routes == nil || routes.host == nil {
		return nil, nil
	}
	scope, err := routes.config.location(directory)
	if err != nil {
		return nil, err
	}
	return routes.host.Load(ctx, directory, scope.pluginEntries, routes.callbacks(directory))
}

func (routes *pluginRoutes) readiness(directory string) <-chan struct{} {
	if routes == nil || routes.host == nil {
		return nil
	}
	return routes.host.Readiness(directory)
}

func (routes *pluginRoutes) snapshot(directory string) ([]*pluginbridge.V2Plugin, <-chan struct{}, bool) {
	if routes == nil || routes.host == nil {
		return nil, nil, true
	}
	return routes.host.Snapshot(directory)
}

func (routes *pluginRoutes) callbacks(directory string) pluginbridge.V2PluginCallbacks {
	return pluginbridge.V2PluginCallbacks{
		Prompt:          routes.inbox.pluginPrompt,
		Session:         routes.inbox.writer.effectSession,
		SubscribeEvents: routes.events.subscribePlugin,
		AssertPermission: func(ctx context.Context, raw json.RawMessage) (any, error) {
			return routes.permissions.assertPlugin(ctx, directory, raw)
		},
		LocationInfo: func(ctx context.Context) any {
			return locationInfo{Directory: directory, Project: resolveLiveLocationProject(ctx, worktree.Resolve(directory))}
		},
		EmitRPC: func(kind string, data json.RawMessage) {
			routes.events.publishVolatile(kind, directory, data)
		},
		IntegrationChanged: func() { routes.events.publishVolatile("integration.updated", directory, struct{}{}) },
		ArtifactChanged:    func() { routes.events.publishVolatile("artifact.updated", directory, struct{}{}) },
		WebSearchChanged:   func() { routes.events.publishVolatile("websearch.updated", directory, struct{}{}) },
		Ready: func() {
			routes.config.trackReadyPlugins(directory)
			routes.events.publishVolatile("plugin.updated", directory, struct{}{})
			routes.config.changed()
		},
		ReadSkills: func() (any, error) {
			skills, err := routes.config.skills(directory)
			if err != nil {
				return nil, err
			}
			return scopedCatalog{sessionLocation{Directory: directory}, skills.rows}, nil
		},
		SkillsChanged: func() { routes.config.refreshSkillSnapshot(directory) },
		AgentsChanged: func() error { return routes.config.refreshAgentSnapshot(directory, true) },
		ReadReferences: func() any {
			return scopedCatalog{sessionLocation{Directory: directory}, routes.config.currentReferences(directory)}
		},
		ReferencesChanged: routes.config.changed,
	}
}

// The loaded plugin uses the same session operations as stock's in-process host.
func (writer sessionWriter) effectSession(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	input, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("expected a session operation object")
	}
	sessionID, _ := input["sessionID"].(string)
	if !strings.HasPrefix(sessionID, "ses") {
		return nil, invalidRequest("Params", "sessionID", invalidSessionID)
	}
	if method == "session.get" {
		row, err := writer.sessions.GetV2(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		return nativeSession(row), nil
	}
	value, err = decodeSessionWriteValue(sessionWriteSchema("update"), input, "")
	if err != nil {
		return nil, err
	}
	var patch session.V2Patch
	if invalid := decodeSessionWritePayload(value.(map[string]any), &patch); invalid != nil {
		return nil, invalid
	}
	return nil, writer.applyMutation(func() ([]session.V2MutationEvent, error) {
		return writer.sessions.UpdateV2(ctx, sessionID, patch)
	})
}

func (routes *pluginRoutes) rpc(w http.ResponseWriter, r *http.Request) {
	_, directory, ok := routes.location(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	rpcID, idErr := url.PathUnescape(chi.URLParam(r, "rpcID"))
	method, methodErr := url.PathUnescape(chi.URLParam(r, "method"))
	if idErr != nil || methodErr != nil || !utf8.ValidString(rpcID) || !utf8.ValidString(method) {
		notFound(w, r)
		return
	}
	body, err := jsonschema.UnmarshalJSON(r.Body)
	if err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, invalidSessionPayload("", "Expected a valid JSON body"))
		return
	}
	values, ok := body.(map[string]any)
	if !ok {
		writeJSON(w, http.StatusBadRequest, invalidSessionPayload("", "Expected Rpc.Input"))
		return
	}
	prefix := "rpc." + strconv.Itoa(len(rpcID)) + "." + rpcID + "."
	key := prefix + method
	available := false
	if routes.host != nil {
		for _, plugin := range routes.host.Current(directory) {
			methods := plugin.Methods()
			if metadata, found := methods[key]; found {
				var mode struct {
					Effect bool `json:"effect"`
				}
				if json.Unmarshal(metadata, &mode) == nil && mode.Effect {
					routes.callEffectRPC(w, r, plugin, key, values)
				} else {
					routes.callRPC(w, r, plugin, key, metadata, values["input"])
				}
				return
			}
			for name := range methods {
				available = available || strings.HasPrefix(name, prefix)
			}
		}
	}
	if available {
		writeRPCError(w, http.StatusBadRequest, "rpc.method_not_found", "Unknown RPC method: "+rpcID+"."+method)
	} else {
		writeRPCError(w, http.StatusBadRequest, "rpc.unavailable", "RPC is unavailable: "+rpcID)
	}
}

func (routes *pluginRoutes) callEffectRPC(w http.ResponseWriter, r *http.Request, plugin *pluginbridge.V2Plugin, method string, payload map[string]any) {
	// A retiring location must be able to cancel a long-lived handler.
	releaseLocation(r.Context())
	reply, err := plugin.CallEffectRPC(r.Context(), method, payload)
	var result struct {
		Output json.RawMessage `json:"output"`
		Error  *struct {
			Type    string          `json:"type"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data,omitempty"`
		} `json:"error"`
	}
	if err != nil || json.Unmarshal(reply, &result) != nil {
		writeRPCError(w, http.StatusInternalServerError, "rpc.internal", "RPC call failed")
		return
	}
	if result.Error != nil {
		if result.Error.Type == "rpc.internal" || result.Error.Type == "rpc.invalid_output" {
			writeRPCError(w, http.StatusInternalServerError, result.Error.Type, result.Error.Message)
			return
		}
		writeJSON(w, http.StatusBadRequest, struct {
			Tag     string          `json:"_tag"`
			Type    string          `json:"type"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data,omitempty"`
		}{"RpcError", result.Error.Type, result.Error.Message, result.Error.Data})
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Output json.RawMessage `json:"output,omitempty"`
	}{Output: result.Output})
}

type rpcCodecs struct{ input, output *jsonschema.Schema }

func (routes *pluginRoutes) callRPC(w http.ResponseWriter, r *http.Request, plugin *pluginbridge.V2Plugin, method string, meta json.RawMessage, input any) {
	codecs, err := routes.rpcCodecs(meta)
	if err != nil {
		writeRPCError(w, http.StatusInternalServerError, "rpc.internal", "RPC call failed")
		return
	}
	if reason := rpcValidationMessage(codecs.input, input); reason != "" {
		writeRPCError(w, http.StatusBadRequest, "rpc.invalid_input", reason)
		return
	}
	output, err := plugin.Call(r.Context(), method, input)
	if err != nil {
		writeRPCError(w, http.StatusInternalServerError, "rpc.internal", "RPC call failed")
		return
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(output))
	if err != nil {
		writeRPCError(w, http.StatusInternalServerError, "rpc.invalid_output", "Expected JSON value")
		return
	}
	if reason := rpcValidationMessage(codecs.output, value); reason != "" {
		writeRPCError(w, http.StatusInternalServerError, "rpc.invalid_output", reason)
		return
	}
	writeJSON(w, http.StatusOK, map[string]json.RawMessage{"output": output})
}

func (routes *pluginRoutes) rpcCodecs(meta json.RawMessage) (rpcCodecs, error) {
	key := string(meta)
	if cached, ok := routes.codecs.Load(key); ok {
		return cached.(rpcCodecs), nil
	}
	var definition struct{ Input, Output any }
	if err := json.Unmarshal(meta, &definition); err != nil {
		return rpcCodecs{}, err
	}
	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(jsonschema.SchemeURLLoader{})
	const schemaURL = "urn:opcode42:plugin-rpc"
	if err := compiler.AddResource(schemaURL+":input", definition.Input); err != nil {
		return rpcCodecs{}, err
	}
	if err := compiler.AddResource(schemaURL+":output", definition.Output); err != nil {
		return rpcCodecs{}, err
	}
	input, err := compiler.Compile(schemaURL + ":input")
	if err != nil {
		return rpcCodecs{}, err
	}
	output, err := compiler.Compile(schemaURL + ":output")
	if err != nil {
		return rpcCodecs{}, err
	}
	result := rpcCodecs{input, output}
	routes.codecs.Store(key, result)
	return result, nil
}

func rpcValidationMessage(schema *jsonschema.Schema, value any) string {
	err := schema.Validate(value)
	if err == nil {
		return ""
	}
	var leaf *jsonschema.ValidationError
	if !errors.As(err, &leaf) {
		return "Expected a valid value"
	}
	for len(leaf.Causes) > 0 {
		leaf = leaf.Causes[0]
	}
	path := ""
	for _, part := range leaf.InstanceLocation {
		path = writePropertyPath(path, part)
	}
	reason := "Expected a valid value"
	switch issue := leaf.ErrorKind.(type) {
	case *kind.AdditionalProperties:
		slices.Sort(issue.Properties)
		reason, path = "Expected never", writePropertyPath(path, issue.Properties[0])
	case *kind.Required:
		slices.Sort(issue.Missing)
		reason, path = "Missing key", writePropertyPath(path, issue.Missing[0])
	case *kind.Type:
		reason = "Expected " + strings.Join(issue.Want, " | ")
	}
	return invalidSessionPayload(path, reason).Message
}

func writeRPCError(w http.ResponseWriter, status int, kind, message string) {
	tag := "RpcError"
	if status == http.StatusInternalServerError {
		tag = "RpcInternalError"
	}
	writeJSON(w, status, map[string]string{"_tag": tag, "type": kind, "message": message})
}

type pluginCommandOwner struct {
	ID      string `json:"id"`
	Slug    string `json:"slug"`
	Created int64  `json:"created"`
}

type pluginPromptContextKey struct{}

func (inbox promptInbox) pluginPrompt(ctx context.Context, directory string, raw, rawOwner json.RawMessage) (any, error) {
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	input, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("expected a session prompt object")
	}
	sessionID, _ := input["sessionID"].(string)
	var owner pluginCommandOwner
	if len(rawOwner) > 0 {
		if err := json.Unmarshal(rawOwner, &owner); err != nil {
			return nil, err
		}
	}
	projected, err := decodeSessionWriteValue(sessionWriteSchema("prompt"), input, "")
	if err != nil {
		return nil, err
	}
	input = projected.(map[string]any)
	item, resume := prepareInboxInput(sessionID, "user", input)
	if invalid := inbox.preparePayload(context.WithValue(ctx, pluginPromptContextKey{}, true), directory, input); invalid != nil {
		return nil, errors.New(invalid.Message)
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	defer inbox.writer.lockMutations()()
	row, err := inbox.writer.sessions.GetV2(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	ownerDirectory := row.Directory
	if ownerDirectory == "" {
		ownerDirectory = inbox.writer.cwd
	}
	if normalizeRequestedDirectory(ownerDirectory) != directory ||
		(owner.ID == sessionID && (owner.Slug != row.Slug || owner.Created != row.Time.Created)) {
		return nil, session.ErrNotFound
	}
	item.Payload, item.Time.Created = payload, time.Now().UnixMilli()
	receipt, err := inbox.enqueue(ctx, directory, item)
	if err != nil {
		return nil, err
	}
	if resume && inbox.wake != nil {
		inbox.wake(sessionID)
	}
	return receipt, nil
}
