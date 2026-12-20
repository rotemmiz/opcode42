package serverv2

import "encoding/json"

// Keep the order of validated tool arguments. A compacted context includes a
// textual rendering of the stored arguments, where their order is visible.
func retainImportedToolInput(projected map[string]any, wire []byte) error {
	var request map[string]json.RawMessage
	if err := json.Unmarshal(wire, &request); err != nil {
		return err
	}
	var messages []json.RawMessage
	if err := json.Unmarshal(request["messages"], &messages); err != nil {
		return err
	}
	for i, raw := range projected["messages"].([]any) {
		message := raw.(map[string]any)
		if message["type"] != "assistant" {
			continue
		}
		var original map[string]json.RawMessage
		if err := json.Unmarshal(messages[i], &original); err != nil {
			return err
		}
		var parts []map[string]json.RawMessage
		if err := json.Unmarshal(original["content"], &parts); err != nil {
			return err
		}
		for j, raw := range message["content"].([]any) {
			part := raw.(map[string]any)
			if part["type"] != "tool" {
				continue
			}
			var state map[string]json.RawMessage
			if err := json.Unmarshal(parts[j]["state"], &state); err != nil {
				return err
			}
			part["state"].(map[string]any)["input"] = state["input"]
		}
	}
	return nil
}

// normalizeImportedMessage mirrors packages/schema/src/session-legacy.ts at the
// pinned v2.4.5 revision. Transcripts written before v2.1 carry older names for native data.
func normalizeImportedMessage(value any) {
	message, ok := value.(map[string]any)
	if !ok {
		return
	}
	switch message["type"] {
	case "assistant":
		renameImportedField(message, "providerState", "native")
		content, _ := message["content"].([]any)
		for _, value := range content {
			part, ok := value.(map[string]any)
			if !ok {
				continue
			}
			switch part["type"] {
			case "text", "reasoning":
				renameImportedField(part, "state", "native")
			case "tool":
				renameImportedField(part, "providerState", "native")
				result, _ := part["providerResultState"].(map[string]any)
				delete(part, "providerResultState")
				if result != nil {
					native, _ := part["native"].(map[string]any)
					if native == nil {
						native = make(map[string]any)
					}
					for key, value := range result {
						native[key] = value
					}
					part["native"] = native
				}
			}
		}
	case "compaction":
		renameImportedField(message, "providerState", "native")
		normalizeImportedCompaction(message)
	}
}

func renameImportedField(record map[string]any, from, to string) {
	if value, present := record[from]; present {
		delete(record, from)
		if _, exists := record[to]; !exists {
			record[to] = value
		}
	}
}

func normalizeImportedCompaction(message map[string]any) {
	recent, _ := message["recent"].(string)
	delete(message, "recent")
	if recent != "" {
		metadata, _ := message["metadata"].(map[string]any)
		if metadata == nil {
			metadata = make(map[string]any)
		}
		if _, exists := metadata["recent"]; !exists {
			metadata["recent"] = recent
		}
		message["metadata"] = metadata
	}

	context, _ := message["providerContext"].(map[string]any)
	delete(message, "providerContext")
	if context != nil {
		native := make(map[string]any)
		if messages, exists := context["messages"]; exists {
			native["messages"] = messages
			window, _ := messages.([]any)
			normalizeImportedWindow(window)
		}
		message["native"] = native
	}
}

func normalizeImportedWindow(messages []any) {
	for _, value := range messages {
		message, _ := value.(map[string]any)
		content, _ := message["content"].([]any)
		for _, value := range content {
			part, _ := value.(map[string]any)
			data, hasData := part["data"].(string)
			_, hasMedia := part["media"]
			if part["type"] != "media" || hasMedia || !hasData {
				continue
			}
			source := map[string]any{"type": "base64", "data": data}
			if mediaType, present := part["mediaType"]; present {
				source["mediaType"] = mediaType
			}
			delete(part, "data")
			delete(part, "mediaType")
			part["media"] = map[string]any{"source": source}
		}
	}
}
