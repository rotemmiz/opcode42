package serverv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/rotemmiz/opcode42/internal/pluginbridge"
)

type codeModeFetchRequest struct {
	URL            string      `json:"url"`
	Target         string      `json:"target"`
	Method         string      `json:"method"`
	RedirectedFrom string      `json:"redirectedFrom"`
	Headers        http.Header `json:"headers"`
	Body           []byte      `json:"body"`
	internalPath   string
	mutating       bool
}

// authorizeCodeModeFetch approves one native fetch hop in the worker. The
// worker only receives the decision; it never receives the daemon's credentials.
func (tools *promptTools) authorizeCodeModeFetch(ctx context.Context, turn promptExecution, messageID, agent string,
	call pluginbridge.CodeModeCall,
) (codeModeFetchRequest, error) {
	var request codeModeFetchRequest
	if err := json.Unmarshal(call.Input, &request); err != nil {
		return request, err
	}
	target, err := url.Parse(request.Target)
	if err != nil || target.Scheme == "" || target.User != nil {
		return request, shellToolFault("Invalid fetch target")
	}
	input := permissionInput{
		Action: "webfetch", Resources: []string{request.URL}, Agent: &agent,
		Metadata: map[string]any{"method": request.Method, "url": request.URL},
		Source:   &permissionSource{Type: "tool", ID: call.Key, MessageID: messageID},
	}
	if target.Scheme == "opencode" {
		request.internalPath, err = tools.authorizeCodeModeAPI(ctx, turn, request, target, input)
		if err != nil {
			return request, err
		}
		if turn.automation == nil {
			return request, shellToolFault("opencode:// URLs are off. In a local or dev build, enable them with OPENCODE_FLAGS=opencode_api or \"experimental\": { \"opencode_api\": true }.")
		}
		request.mutating = request.Method != http.MethodGet && request.Method != http.MethodHead
		return request, nil
	}
	if target.Scheme != "http" && target.Scheme != "https" && target.Scheme != "data" {
		return request, shellToolFault("fetch cannot use %s URLs.", target.Scheme)
	}
	// A rule can name either the spelling the script used or the normalized
	// destination that Fetch will really contact.
	if request.URL != request.Target {
		input.Resources = append(input.Resources, request.Target)
	}
	if request.RedirectedFrom != "" {
		input.Metadata["redirectedFrom"] = request.RedirectedFrom
	} else {
		input.Save = new(codeModeFetchSite(request.URL))
	}
	if err := tools.checkCodeModeFetchPermission(ctx, turn, input, request.RedirectedFrom != ""); err != nil {
		return request, err
	}
	request.mutating = request.Method != http.MethodGet && request.Method != http.MethodHead && target.Scheme != "data"
	return request, nil
}

func (tools *promptTools) checkCodeModeFetchPermission(ctx context.Context, turn promptExecution, input permissionInput, redirect bool) error {
	var decision permissionDecision
	var err error
	if redirect && turn.automation == nil {
		owner, lookupErr := tools.permissions.session(ctx, turn.row.ID)
		if lookupErr != nil {
			return lookupErr
		}
		decision, _, _, err = tools.permissions.evaluate(ctx, owner, input)
		if err == nil && decision.Effect != permissionDeny {
			return nil
		}
	} else {
		decision, err = tools.permissions.authorize(ctx, turn.row.ID, input)
	}
	if err != nil || decision.Effect == permissionAllow {
		return err
	}
	if decision.Declined && decision.Message != "" {
		return shellToolFault("The user rejected fetching %s: %s", input.Metadata["url"], decision.Message)
	}
	return shellToolFault("%s", automationCodeDenied(input.Action, decision))
}

func (tools *promptTools) authorizeCodeModeAPI(ctx context.Context, turn promptExecution, request codeModeFetchRequest,
	target *url.URL, input permissionInput,
) (string, error) {
	path := target.EscapedPath()
	if !strings.HasPrefix(request.URL, "opencode:///") || target.Host != "" || !strings.HasPrefix(path, "/api/") {
		return "", shellToolFault("Invalid opencode URI %q: use opencode:///api/..., for example \"opencode:///api/session\".", request.URL)
	}
	const current = "/api/session/current"
	if path == current || strings.HasPrefix(path, current+"/") {
		path = "/api/session/" + url.PathEscape(turn.row.ID) + strings.TrimPrefix(path, current)
	}
	if target.RawQuery != "" {
		path += "?" + target.RawQuery
	}
	input.Action = "shell"
	input.Resources = []string{"opencode api " + strings.ToLower(request.Method) + " " + path}
	input.Save = new([]string{"opencode *"})
	return path, tools.checkCodeModeFetchPermission(ctx, turn, input, false)
}

var codeModeFetchOrigin = regexp.MustCompile(`(?i)^https?://[^/\\?#@\s*]+`)

func codeModeFetchSite(raw string) []string {
	if origin := codeModeFetchOrigin.FindString(raw); origin != "" &&
		(len(origin) == len(raw) || strings.ContainsRune("/\\?#", rune(raw[len(origin)]))) {
		return []string{origin, origin + "/*"}
	}
	if strings.ContainsAny(raw, "*?") {
		return nil
	}
	return []string{raw}
}
