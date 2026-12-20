package config

import (
	"maps"
	"slices"
)

// migrateMCP converts legacy direct server entries before either the V2 API or
// the runtime reads the config. Source files remain suitable for V1 rollback.
func migrateMCP(document map[string]any) {
	group, _ := document["mcp"].(map[string]any)
	timeout := make(map[string]any)
	experimental, _ := document["experimental"].(map[string]any)
	if legacy, exists := experimental["mcp_timeout"]; exists {
		if value, ok := positiveConfigInt(legacy); ok {
			timeout["catalog"], timeout["execution"] = value, value
		}
		delete(experimental, "mcp_timeout")
		if len(experimental) == 0 {
			delete(document, "experimental")
		}
	}
	if group == nil && len(timeout) == 0 {
		return
	}
	servers := make(map[string]any)
	var native map[string]any
	for name, value := range group {
		server, _ := value.(map[string]any)
		kind, _ := server["type"].(string)
		switch {
		case kind == "local" || kind == "remote":
			if migrated := migrateMCPServer(server, kind); migrated != nil {
				servers[name] = migrated
			}
		case name == "timeout":
			maps.Copy(timeout, expandMCPTimeout(value))
		case name == "servers":
			native = server
		}
	}
	for name, value := range native {
		entry, _ := value.(map[string]any)
		if !validMCPServer(entry) {
			continue
		}
		if t, ok := positiveConfigInt(entry["timeout"]); ok {
			entry["timeout"] = expandMCPTimeout(t)
		}
		servers[name] = entry
	}
	normalized := make(map[string]any)
	if len(timeout) > 0 {
		normalized["timeout"] = timeout
	}
	if len(servers) > 0 {
		normalized["servers"] = servers
	}
	if len(normalized) > 0 || len(group) == 0 {
		document["mcp"] = normalized
	} else {
		delete(document, "mcp")
	}
}

func validMCPServer(server map[string]any) bool {
	switch server["type"] {
	case "local":
		command, ok := server["command"].([]any)
		return ok && !slices.ContainsFunc(command, func(item any) bool {
			_, valid := item.(string)
			return !valid
		})
	case "remote":
		_, ok := server["url"].(string)
		return ok
	default:
		return false
	}
}

func migrateMCPServer(server map[string]any, kind string) map[string]any {
	enabled, hasEnabled := server["enabled"].(bool)
	if _, present := server["enabled"]; (present && !hasEnabled) || !validMCPServer(server) {
		return nil
	}
	migrated := map[string]any{"type": kind}
	if kind == "local" {
		for _, key := range []string{"command", "cwd", "environment"} {
			if value, exists := server[key]; exists {
				migrated[key] = value
			}
		}
	} else {
		migrated["url"] = server["url"]
		if headers, exists := server["headers"]; exists {
			migrated["headers"] = headers
		}
		if oauth, ok := server["oauth"].(map[string]any); ok {
			settings := make(map[string]any)
			for old, current := range map[string]string{"clientId": "client_id", "clientSecret": "client_secret",
				"callbackPort": "callback_port", "redirectUri": "redirect_uri", "scope": "scope"} {
				if value, exists := oauth[old]; exists {
					settings[current] = value
				} else if value, exists := oauth[current]; exists {
					settings[current] = value
				}
			}
			migrated["oauth"] = settings
		} else if server["oauth"] == false {
			migrated["oauth"] = false
		}
	}
	if hasEnabled {
		migrated["disabled"] = !enabled
	}
	if codeMode, ok := server["codemode"].(bool); ok {
		migrated["codemode"] = codeMode
	}
	if value, ok := positiveConfigInt(server["timeout"]); ok {
		migrated["timeout"] = expandMCPTimeout(value)
	}
	return migrated
}

func expandMCPTimeout(value any) map[string]any {
	if duration, ok := positiveConfigInt(value); ok {
		return map[string]any{"startup": duration, "catalog": duration, "execution": duration}
	}
	entries, _ := value.(map[string]any)
	out := make(map[string]any)
	for _, phase := range []string{"startup", "catalog", "execution"} {
		if duration, ok := positiveConfigInt(entries[phase]); ok {
			out[phase] = duration
		}
	}
	return out
}
