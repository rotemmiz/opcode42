package push

import (
	"encoding/json"
	"maps"
)

const v2MessageLimit = 2600

func marshalV2Notification(note V2Notification) ([]byte, error) {
	note.Version = 1
	if body := []rune(note.Body); len(body) > 200 {
		note.Body = string(body[:199]) + "…"
	}
	text, err := json.Marshal(note)
	if err != nil || len(text) <= v2MessageLimit {
		return text, err
	}
	original := note.Data
	note.Data = make(map[string]any, len(note.Data)+1)
	maps.Copy(note.Data, original)
	note.Data["truncated"] = true
	delete(note.Data, "inlineReply")
	fits := func() bool {
		text, err = json.Marshal(note)
		return err != nil || len(text) <= v2MessageLimit
	}
	if fits() {
		return text, err
	}
	delete(note.Data, "text")
	if fits() {
		return text, err
	}
	if fault, ok := note.Data["error"].(map[string]any); ok {
		fault = maps.Clone(fault)
		note.Data["error"] = fault
		shortenV2Field(fault, "message", len(text)-v2MessageLimit)
		if fits() {
			return text, err
		}
	}
	if resources, ok := note.Data["resources"].([]string); ok {
		list := make([]string, 0, len(resources))
		for i, resource := range resources {
			note.Data["resources"] = append(list, resource)
			if i+1 < len(resources) {
				note.Data["resourceCount"] = len(resources)
			} else {
				delete(note.Data, "resourceCount")
			}
			if !fits() {
				if short := shortenV2(resource, len(text)-v2MessageLimit); short != "" {
					list = append(list, short)
				} else {
					note.Data["resourceCount"] = len(resources)
				}
				break
			}
			list = append(list, resource)
		}
		note.Data["resources"] = list
		if fits() {
			return text, err
		}
	}
	if fields, ok := note.Data["fields"].([]map[string]any); ok && len(fields) > 0 {
		field := maps.Clone(fields[0])
		note.Data["fields"] = []map[string]any{field}
		if options, ok := field["options"].([]map[string]any); ok {
			trimmed := make([]map[string]any, 0, len(options))
			for _, option := range options {
				short := maps.Clone(option)
				delete(short, "description")
				trimmed = append(trimmed, short)
			}
			field["options"] = trimmed
		}
		if fits() {
			return text, err
		}
		shortenV2Field(field, "description", len(text)-v2MessageLimit)
		if fits() {
			return text, err
		}
	}
	limited := map[string]any{"truncated": true}
	for _, key := range []string{"requestID", "formID", "replySessionID", "kind", "fieldCount",
		"decisions", "outcome", "messageID", "idleMessageID", "background"} {
		if value, ok := note.Data[key]; ok {
			limited[key] = value
		}
	}
	note.Directory, note.Data = nil, limited
	return json.Marshal(note)
}

func shortenV2Field(value map[string]any, key string, over int) {
	if text, ok := value[key].(string); ok {
		if short := shortenV2(text, over); short != "" {
			value[key] = short
		} else {
			delete(value, key)
		}
	}
}

func shortenV2(text string, over int) string {
	chars := []rune(text)
	for over += len("…"); len(chars) > 0 && over > 0; chars = chars[:len(chars)-1] {
		encoded, _ := json.Marshal(string(chars[len(chars)-1]))
		over -= len(encoded) - 2
	}
	if len(chars) == 0 {
		return ""
	}
	return string(chars) + "…"
}
