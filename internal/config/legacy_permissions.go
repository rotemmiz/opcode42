package config

import "github.com/tailscale/hujson"

// Permission objects must be read in document order because the last matching
// rule wins. Native rules follow the migrated tool flags and permission rules.
func migrateV1Permissions(document hujson.Value, info map[string]any) {
	if _, hasTools := info["tools"]; !hasTools && info["permission"] == nil {
		return
	}
	rules, _ := legacyPermissionRules(document.Value, false)
	if native, ok := info["permissions"].([]any); ok {
		info["permissions"] = append(rules, native...)
	} else if len(rules) > 0 && info["permissions"] == nil {
		info["permissions"] = rules
	}
}

func legacyPermissionRules(document hujson.ValueTrimmed, agent bool) ([]any, bool) {
	type rule struct {
		action string
		value  hujson.ValueTrimmed
	}
	var entries []rule
	positions := map[string]int{}
	add := func(action string, value hujson.ValueTrimmed) {
		// V1 agents overlay explicit rules on tools at their original position.
		if index, exists := positions[action]; agent && exists {
			entries[index].value = value
			return
		}
		positions[action] = len(entries)
		entries = append(entries, rule{action, value})
	}
	var tools, permission hujson.ValueTrimmed
	for _, member := range configObjectMembers(document) {
		switch member.Name.Value.(hujson.Literal).String() {
		case "tools":
			tools = member.Value.Value
		case "permission":
			permission = member.Value.Value
		}
	}
	valid := true
	if _, ok := tools.(*hujson.Object); tools != nil && !ok {
		valid = false
	}
	for _, member := range configObjectMembers(tools) {
		action := member.Name.Value.(hujson.Literal).String()
		if agent && (action == "write" || action == "patch") {
			action = "edit"
		}
		switch member.Value.Value.Kind() {
		case 't':
			add(action, hujson.String("allow"))
		case 'f':
			add(action, hujson.String("deny"))
		default:
			valid = false
		}
	}
	switch permission := permission.(type) {
	case hujson.Literal:
		add("*", permission)
	case *hujson.Object:
		for _, member := range configObjectMembers(permission) {
			add(member.Name.Value.(hujson.Literal).String(), member.Value.Value)
		}
	case nil:
	default:
		valid = false
	}
	var rules []any
	appendRule := func(action, resource string, value hujson.ValueTrimmed) {
		literal, _ := value.(hujson.Literal)
		effect := literal.String()
		if effect == "allow" || effect == "deny" || effect == "ask" {
			rules = append(rules, map[string]any{
				"action": migrateV1Action(action), "resource": resource, "effect": effect,
			})
		} else {
			valid = false
		}
	}
	for _, entry := range entries {
		if resources, ok := entry.value.(*hujson.Object); ok {
			for _, resource := range configObjectMembers(resources) {
				appendRule(entry.action, resource.Name.Value.(hujson.Literal).String(), resource.Value.Value)
			}
		} else {
			appendRule(entry.action, "*", entry.value)
		}
	}
	return rules, valid
}

func migrateV1Action(action string) string {
	switch action {
	case "bash":
		return "shell"
	case "task":
		return "subagent"
	case "write", "patch", "apply_patch":
		return "edit"
	case "experimental_image_generate":
		return "generate_image"
	case "experimental_video_generate":
		return "generate_video"
	default:
		return action
	}
}
