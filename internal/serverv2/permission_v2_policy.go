package serverv2

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/session"
)

type permissionEffect string

const (
	permissionAllow permissionEffect = "allow"
	permissionAsk   permissionEffect = "ask"
	permissionDeny  permissionEffect = "deny"
)

type permissionRule struct {
	Action   string           `json:"action"`
	Resource string           `json:"resource"`
	Effect   permissionEffect `json:"effect"`
}

var managedPermissionActions = []string{
	"provider.use", "tool.use", "experimental.tool.auto", "experimental.permission.save",
	"integration.connect", "integration.use", "mcp.use", "skill.use", "plugin.use", "websearch.use",
}

type configuredPermission struct {
	rules           []permissionRule
	configuredRules []permissionRule
	policies        []permissionRule
}

type permissionAgent struct {
	rules  []permissionRule
	mode   string
	hidden bool
}

type permissionConfig struct {
	agents           map[string]permissionAgent
	common, policies []permissionRule
	defaultAgent     string
}

func loadPermissionConfig(documents []map[string]any) (permissionConfig, error) {
	agents := builtinPermissionAgents()
	var common, policies []permissionRule
	var defaultAgent string
	for _, document := range documents {
		rules, err := documentPermissionRules(document, "permissions")
		if err != nil {
			return permissionConfig{}, err
		}
		common = append(common, rules...)
		if value, ok := document["default_agent"].(string); ok {
			defaultAgent = value
		}
		entries, _ := document["agents"].(map[string]any)
		for name, value := range entries {
			entry, ok := value.(map[string]any)
			if !ok {
				return permissionConfig{}, fmt.Errorf("invalid V2 agent configuration for %q", name)
			}
			if disabled, _ := entry["disabled"].(bool); disabled {
				delete(agents, name)
				continue
			}
			agent, exists := agents[name]
			if !exists {
				agent = permissionAgent{rules: defaultPermissionRules(), mode: "primary"}
			}
			if mode, ok := entry["mode"].(string); ok {
				agent.mode = mode
			}
			if hidden, ok := entry["hidden"].(bool); ok {
				agent.hidden = hidden
			}
			rules, err := documentPermissionRules(entry, "permissions")
			if err != nil {
				return permissionConfig{}, fmt.Errorf("agent %q: %w", name, err)
			}
			agent.rules = append(agent.rules, rules...)
			agents[name] = agent
		}
	}
	// Earlier managed policy documents win. Rules within a single document
	// are still last-match-wins.
	for i := len(documents) - 1; i >= 0; i-- {
		rules, err := documentPermissionRules(documents[i], "policies")
		if err != nil {
			return permissionConfig{}, err
		}
		policies = append(policies, rules...)
	}
	return permissionConfig{agents: agents, common: common, policies: policies, defaultAgent: defaultAgent}, nil
}

func (cfg permissionConfig) baseAgentRules(name string, configured bool) []permissionRule {
	if !configured {
		return []permissionRule{{"*", "*", permissionDeny}}
	}
	// Global rules go between an agent's built-in rules and its own overrides.
	defaultCount := len(builtinPermissionAgents()[name].rules)
	if defaultCount == 0 {
		defaultCount = len(defaultPermissionRules())
	}
	agent := cfg.agents[name]
	split := min(defaultCount, len(agent.rules))
	rules := append(slices.Clone(agent.rules[:split]), cfg.common...)
	rules = append(rules, agent.rules[split:]...)
	expandPermissionHome(rules)
	return rules
}

func appendBrowserVisibility(rules []permissionRule) []permissionRule {
	fallback := []permissionRule{{"browser", "*", permissionDeny}, {"skill", "browser", permissionDeny}}
	if len(rules) >= len(fallback) && slices.Equal(rules[len(rules)-len(fallback):], fallback) {
		return rules
	}
	return append(rules, fallback...)
}

func readConfiguredPermission(loader config.V2Loader, directory string, row session.ReadRow, requestedAgent *string,
	transforms func([]map[string]any) (*agentSnapshot, bool),
) (configuredPermission, error) {
	documents, err := loader.Documents(directory)
	if err != nil {
		return configuredPermission{}, err
	}
	cfg, err := loadPermissionConfig(documents)
	if err != nil {
		return configuredPermission{}, err
	}
	var snapshot *agentSnapshot
	if transforms != nil {
		var active bool
		snapshot, active = transforms(documents)
		if active && snapshot == nil {
			return configuredPermission{}, errAgentProjectionUnavailable
		}
	}
	return permissionForAgent(cfg, row, requestedAgent, snapshot)
}

func permissionForAgent(cfg permissionConfig, row session.ReadRow, requestedAgent *string, edited *agentSnapshot) (configuredPermission, error) {
	agents, defaultAgent := cfg.agents, cfg.defaultAgent
	if edited != nil {
		agents, defaultAgent = edited.agents, edited.defaultAgent
	}
	selected, configured := selectPermissionAgent(agents, defaultAgent, row, requestedAgent)
	_, inConfig := cfg.agents[selected]
	rules := cfg.baseAgentRules(selected, inConfig)
	if inConfig {
		rules = appendBrowserVisibility(rules)
	}
	var configuredRules []permissionRule
	if edited != nil {
		configuredRules = rules
		if configured {
			rules = slices.Clone(agents[selected].rules)
		} else {
			rules = cfg.baseAgentRules(selected, false)
		}
	}
	if row.Native != nil && len(row.Native.Permissions) != 0 {
		var sessionRules []permissionRule
		if err := json.Unmarshal(row.Native.Permissions, &sessionRules); err != nil {
			return configuredPermission{}, fmt.Errorf("read V2 session permission rules: %w", err)
		}
		rules = append(rules, sessionRules...)
		if edited != nil {
			configuredRules = append(configuredRules, sessionRules...)
		}
	}
	return configuredPermission{rules: rules, configuredRules: configuredRules, policies: cfg.policies}, nil
}

func selectPermissionAgent(agents map[string]permissionAgent, defaultAgent string, row session.ReadRow, requested *string) (string, bool) {
	if requested != nil {
		_, found := agents[*requested]
		return *requested, found
	}
	if row.HasAgent {
		_, found := agents[row.Agent]
		return row.Agent, found
	}
	names := append([]string{defaultAgent, "build"}, slices.Sorted(maps.Keys(agents))...)
	for _, name := range names {
		if agent, found := agents[name]; found && !agent.hidden && agent.mode != "subagent" {
			return name, true
		}
	}
	return "", false
}

func documentPermissionRules(document map[string]any, key string) ([]permissionRule, error) {
	value, set := document[key]
	if !set || value == nil {
		return nil, nil
	}
	list, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("expected array for V2 configuration %s", key)
	}
	out := make([]permissionRule, 0, len(list))
	for i, value := range list {
		item, _ := value.(map[string]any)
		action, actionOK := item["action"].(string)
		resource, resourceOK := item["resource"].(string)
		effect, _ := item["effect"].(string)
		typed := permissionEffect(effect)
		if !actionOK || !resourceOK || (typed != permissionAllow && typed != permissionAsk && typed != permissionDeny) {
			return nil, fmt.Errorf("invalid V2 configuration %s rule %d", key, i)
		}
		if key == "policies" && (typed == permissionAsk || !slices.Contains(managedPermissionActions, action)) {
			return nil, fmt.Errorf("invalid V2 configuration %s rule %d", key, i)
		}
		out = append(out, permissionRule{action, resource, typed})
	}
	return out, nil
}

func builtinPermissionAgents() map[string]permissionAgent {
	defaults := defaultPermissionRules()
	explore := []permissionRule{
		{"*", "*", permissionDeny},
		{"shell", "*", permissionAllow},
		{"grep", "*", permissionAllow},
		{"glob", "*", permissionAllow},
		{"webfetch", "*", permissionAllow},
		{"websearch", "*", permissionAllow},
		{"read", "*", permissionAllow},
	}
	explore = append(explore, defaults[1:]...)
	explore = append(explore, permissionRule{"subagent", "*", permissionDeny}, permissionRule{"external_directory", "*", permissionAllow})
	return map[string]permissionAgent{
		"build": {rules: append(defaultPermissionRules(), permissionRule{"question", "*", permissionAllow}), mode: "primary"},
		"general": {rules: append(defaultPermissionRules(), permissionRule{"question", "*", permissionDeny},
			permissionRule{"subagent", "*", permissionDeny}), mode: "subagent"},
		"explore":    {rules: explore, mode: "subagent"},
		"compaction": {rules: defaults, mode: "primary", hidden: true},
		"title":      {rules: append(defaultPermissionRules(), permissionRule{"*", "*", permissionDeny}), mode: "primary", hidden: true},
		"summary":    {rules: append(defaultPermissionRules(), permissionRule{"*", "*", permissionDeny}), mode: "primary", hidden: true},
	}
}

func defaultPermissionRules() []permissionRule {
	return []permissionRule{
		{"*", "*", permissionAllow},
		{"read", "*.env", permissionAsk},
		{"read", "*.env.*", permissionAsk},
		{"read", "*.env.example", permissionAllow},
	}
}

// scopedRules keeps resource rules that still apply after the last broad rule.
func (policy configuredPermission) scopedRules(action string) []permissionRule {
	var scoped []permissionRule
	for _, rule := range policy.rules {
		if !permissionMatches(action, rule.Action, runtime.GOOS == "windows") {
			continue
		}
		if rule.Resource != "" && strings.Trim(rule.Resource, "*") == "" {
			scoped = scoped[:0]
			continue
		}
		scoped = append(scoped, rule)
	}
	return scoped
}

func (policy configuredPermission) evaluate(input permissionInput, grants []session.V2SavedPermission) (permissionDecision, *[]string, bool) {
	return policy.evaluateBase(input, grants).settle()
}

type permissionEvaluation struct {
	decision permissionDecision
	save     *[]string
	required bool
}

func (result permissionEvaluation) settle() (permissionDecision, *[]string, bool) {
	if result.required && result.decision.Effect != permissionDeny {
		result.decision.Effect = permissionAsk
		return result.decision, nil, true
	}
	return result.decision, result.save, false
}

func (policy configuredPermission) evaluateBase(input permissionInput, grants []session.V2SavedPermission) permissionEvaluation {
	requiresApproval := false
	saveDenied := false
	effect := permissionAllow
	for _, resource := range input.Resources {
		if permissionRuleEffect(policy.rules, input.Action, resource) == permissionDeny ||
			permissionRuleEffect(policy.configuredRules, input.Action, resource) == permissionDeny {
			return permissionEvaluation{decision: permissionDecision{Effect: permissionDeny}}
		}
	}
	for _, resource := range input.Resources {
		if managedRuleEffect(policy.policies, "tool.use", input.Action, resource) == permissionDeny {
			return permissionEvaluation{decision: permissionDecision{Effect: permissionDeny, Message: "Blocked by configuration policy"}}
		}
		if managedRuleEffect(policy.policies, "experimental.tool.auto", input.Action, resource) == permissionDeny {
			requiresApproval = true
		}
		saveDenied = saveDenied || managedRuleEffect(policy.policies, "experimental.permission.save", input.Action, resource) == permissionDeny
	}
	if input.Save != nil {
		for _, resource := range *input.Save {
			saveDenied = saveDenied || managedRuleEffect(policy.policies, "experimental.permission.save", input.Action, resource) == permissionDeny
		}
	}
	if input.Action == "shell" {
		if _, opaque := input.Metadata["reason"].(string); opaque {
			requiresApproval = requiresApproval || opaquePermissionRestricted(policy.policies, "tool.use") ||
				opaquePermissionRestricted(policy.policies, "experimental.tool.auto")
		}
	}
	save := input.Save
	if saveDenied {
		save = nil
		grants = nil
	}
	for _, resource := range input.Resources {
		if permissionRuleEffect(policy.rules, input.Action, resource) == permissionAsk &&
			!permissionGrantApplies(grants, input.Action, resource) {
			effect = permissionAsk
			break
		}
	}
	return permissionEvaluation{decision: permissionDecision{Effect: effect}, save: save, required: requiresApproval}
}

func opaquePermissionRestricted(rules []permissionRule, action string) bool {
	for _, rule := range slices.Backward(rules) {
		if rule.Action != action {
			continue
		}
		if rule.Resource == "*" || rule.Resource == "shell:*" {
			return rule.Effect == permissionDeny
		}
		if rule.Effect == permissionDeny && strings.HasPrefix(rule.Resource, "shell:") {
			return true
		}
	}
	return false
}

func permissionGrantApplies(grants []session.V2SavedPermission, action, resource string) bool {
	for _, grant := range grants {
		if permissionMatches(action, grant.Action, runtime.GOOS == "windows") &&
			permissionMatches(resource, grant.Resource, permissionIgnoresCase(action, resource)) {
			return true
		}
	}
	return false
}

func permissionRuleEffect(rules []permissionRule, action, resource string) permissionEffect {
	for _, rule := range slices.Backward(rules) {
		if permissionMatches(action, rule.Action, runtime.GOOS == "windows") &&
			permissionMatches(resource, rule.Resource, permissionIgnoresCase(action, resource)) {
			return rule.Effect
		}
	}
	return permissionAsk
}

func managedRuleEffect(rules []permissionRule, policy, action, resource string) permissionEffect {
	for _, rule := range slices.Backward(rules) {
		if rule.Action == policy && permissionMatches(action+":"+resource, rule.Resource, permissionIgnoresCase(action, resource)) {
			return rule.Effect
		}
	}
	return permissionAllow
}

var permissionGlob = strings.NewReplacer(`\*`, ".*", `\?`, ".")

func permissionMatches(input, pattern string, ignoreCase bool) bool {
	if pattern == "*" {
		return true
	}
	input = strings.ReplaceAll(input, `\`, "/")
	pattern = strings.ReplaceAll(pattern, `\`, "/")
	if !strings.ContainsAny(pattern, "*?") {
		if ignoreCase {
			return strings.EqualFold(input, pattern)
		}
		return input == pattern
	}
	pattern = permissionGlob.Replace(regexp.QuoteMeta(pattern))
	if prefix, ok := strings.CutSuffix(pattern, " .*"); ok {
		pattern = prefix + "( .*)?"
	}
	flags := "(?s)"
	if ignoreCase {
		flags = "(?si)"
	}
	return regexp.MustCompile(flags + "^" + pattern + "$").MatchString(input)
}

var windowsPermissionPath = regexp.MustCompile(`^(?:[a-zA-Z]:[\\/]|//|\\\\)`)

func permissionIgnoresCase(action, resource string) bool {
	if action != "read" && action != "edit" && action != "external_directory" {
		return runtime.GOOS == "windows"
	}
	if windowsPermissionPath.MatchString(resource) {
		return true
	}
	if prefix, suffix, ok := strings.Cut(resource, ":"); ok && len(prefix) > 1 {
		if windowsPermissionPath.MatchString(suffix) {
			return true
		}
		if strings.HasPrefix(prefix, "wrk_") {
			return false
		}
	}
	return runtime.GOOS == "darwin" || runtime.GOOS == "windows"
}

func expandPermissionHome(rules []permissionRule) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	for i := range rules {
		rule := &rules[i]
		if rule.Action != "read" && rule.Action != "edit" && rule.Action != "external_directory" {
			continue
		}
		switch rule.Resource {
		case "~", "$HOME":
			rule.Resource = home
		default:
			for _, prefix := range []string{"~/", "$HOME/", `$HOME\`} {
				if suffix, ok := strings.CutPrefix(rule.Resource, prefix); ok {
					rule.Resource = filepath.Join(home, suffix)
					break
				}
			}
		}
	}
}
