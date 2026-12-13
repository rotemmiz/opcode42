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
)

type pluginRoutes struct {
	host   *pluginbridge.V2Host
	cwd    string
	inbox  promptInbox
	events *eventFeed
	config *configRoutes
	codecs sync.Map
}

func (routes *pluginRoutes) list(w http.ResponseWriter, r *http.Request) {
	location, directory, ok := routes.location(w, r)
	if !ok {
		return
	}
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
		Prompt:             routes.inbox.pluginPrompt,
		IntegrationChanged: func() { routes.events.publishVolatile("integration.updated", directory, struct{}{}) },
		Ready: func() {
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
		ReadReferences: func() any {
			return scopedCatalog{sessionLocation{Directory: directory}, routes.config.currentReferences(directory)}
		},
		ReferencesChanged: routes.config.changed,
	}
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
				routes.callRPC(w, r, plugin, key, metadata, values["input"])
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
	projected, err := decodeSessionWriteValue(sessionWriteSchemas()["prompt"], input, "")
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
