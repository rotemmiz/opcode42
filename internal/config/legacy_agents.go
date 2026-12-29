package config

import (
	"encoding/hex"
	"maps"
	"slices"
	"strings"

	"github.com/tailscale/hujson"
)

func migrateV1Agents(document hujson.ValueTrimmed, info map[string]any) {
	legacy, _ := info["agent"].(map[string]any)
	modes, _ := info["mode"].(map[string]any)
	smallModel := legacyModelSelection(info["small_model"], nil)
	if legacy == nil && modes == nil && smallModel == nil {
		return
	}
	var agentTree, modeTree hujson.ValueTrimmed
	for _, member := range configObjectMembers(document) {
		switch member.Name.Value.(hujson.Literal).String() {
		case "agent":
			agentTree = member.Value.Value
		case "mode":
			modeTree = member.Value.Value
		}
	}
	converted := make(map[string]any)
	load := func(entries map[string]any, tree hujson.ValueTrimmed, primary bool) {
		for _, member := range configObjectMembers(tree) {
			name := member.Name.Value.(hujson.Literal).String()
			entry, ok := entries[name].(map[string]any)
			if !ok {
				continue
			}
			if agent := legacyAgent(entry, member.Value.Value); agent != nil {
				if primary {
					agent["mode"] = "primary"
				}
				converted[name] = agent
			}
		}
	}
	load(legacy, agentTree, false)
	if smallModel != nil {
		title, _ := converted["title"].(map[string]any)
		if title == nil {
			title = make(map[string]any)
			converted["title"] = title
		}
		if _, exists := title["model"]; !exists {
			title["model"] = smallModel
		}
	}
	load(modes, modeTree, true)
	native, _ := info["agents"].(map[string]any)
	for name, value := range native {
		if agent, ok := value.(map[string]any); ok {
			converted[name] = agent
		}
	}
	info["agents"] = converted
	delete(info, "agent")
	delete(info, "mode")
	delete(info, "small_model")
}

func legacyAgent(entry map[string]any, tree hujson.ValueTrimmed) map[string]any {
	permissions, valid := legacyPermissionRules(tree, true)
	if !valid {
		return nil
	}
	result := make(map[string]any)
	options, hasOptions := entry["options"].(map[string]any)
	if _, exists := entry["options"]; exists && !hasOptions {
		return nil
	}
	body := make(map[string]any)
	maps.Copy(body, options)
	if model := legacyModelSelection(entry["model"], entry["variant"]); model != nil {
		result["model"] = model
	}
	if len(permissions) > 0 {
		result["permissions"] = permissions
	}
	for field, value := range entry {
		switch field {
		case "description", "prompt", "mode", "color", "model", "variant":
			text, ok := value.(string)
			if !ok {
				return nil
			}
			switch field {
			case "prompt":
				result["system"] = text
			case "color":
				if slices.Contains([]string{"primary", "secondary", "accent", "success", "warning", "error", "info"}, text) {
					text = "#aaaaaa"
				}
				if _, err := hex.DecodeString(strings.TrimPrefix(text, "#")); err != nil || !strings.HasPrefix(text, "#") || len(text) != 7 {
					return nil
				}
				result["color"] = text
			case "mode":
				if text != "subagent" && text != "primary" && text != "all" {
					return nil
				}
				result["mode"] = text
			case "description":
				result[field] = text
			}
		case "disable", "hidden":
			flag, ok := value.(bool)
			if !ok {
				return nil
			}
			if field == "disable" {
				field = "disabled"
			}
			result[field] = flag
		case "steps", "maxSteps":
			steps, ok := positiveConfigInt(value)
			if !ok {
				return nil
			}
			if _, hasSteps := entry["steps"]; field == "steps" || !hasSteps {
				result["steps"] = steps
			}
		case "temperature", "top_p":
			if _, ok := value.(float64); !ok {
				return nil
			}
			body[field] = value
		case "name", "options", "permission", "tools":
		default:
			body[field] = value
		}
	}
	if len(body) > 0 {
		result["request"] = map[string]any{"body": body}
	}
	return result
}

func legacyModelSelection(raw, fallback any) map[string]any {
	model, _ := raw.(string)
	provider, name, _ := strings.Cut(model, "/")
	name, variant, present := strings.Cut(name, "#")
	if provider == "" || name == "" {
		return nil
	}
	if !present {
		variant, _ = fallback.(string)
	}
	result := map[string]any{"providerID": provider, "model": name}
	if variant != "" && !strings.Contains(variant, "#") {
		result["variant"] = variant
	}
	return result
}
