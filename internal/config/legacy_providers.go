package config

// Project V1 provider fields into the inputs shared by the V2 catalog and
// request resolver. The user's file and native providers remain untouched.
func migrateV1Providers(document map[string]any) {
	providers, _ := document["provider"].(map[string]any)
	for _, raw := range providers {
		provider, _ := raw.(map[string]any)
		options, _ := provider["options"].(map[string]any)
		if body, ok := options["body"].(map[string]any); ok {
			if _, exists := provider["body"]; !exists {
				provider["body"] = body
			}
			delete(options, "body")
		}
		models, _ := provider["models"].(map[string]any)
		for _, raw := range models {
			model, _ := raw.(map[string]any)
			tools, hasTools := model["tool_call"].(bool)
			modalities, _ := model["modalities"].(map[string]any)
			if !hasTools && modalities == nil {
				continue
			}
			capabilities, _ := model["capabilities"].(map[string]any)
			if capabilities == nil {
				capabilities = make(map[string]any)
			}
			if _, exists := capabilities["tools"]; hasTools && !exists {
				capabilities["tools"] = tools
			}
			for _, field := range []string{"input", "output"} {
				if _, exists := capabilities[field]; exists {
					continue
				}
				if values, ok := modalities[field].([]any); ok {
					capabilities[field] = values
				}
			}
			model["capabilities"] = capabilities
		}
	}
}
