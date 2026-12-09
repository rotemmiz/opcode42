package serverv2

import (
	"fmt"
	"strconv"
)

// DateTimeUtcFromMillis in the pinned Effect schema uses ECMAScript TimeClip.
// The bound applies before truncation. Both endpoints are valid.
const maxEpochMillis = 8640000000000000

func clipImportedTimes(payload map[string]any) error {
	info := payload["info"].(map[string]any)
	if err := clipImportedTimeBlock(info, `["info"]`); err != nil {
		return err
	}
	for i, value := range payload["messages"].([]any) {
		message := value.(map[string]any)
		path := `["messages"][` + strconv.Itoa(i) + "]"
		if err := clipImportedTimeBlock(message, path); err != nil {
			return err
		}
		if message["type"] != "assistant" {
			continue
		}
		for j, value := range message["content"].([]any) {
			part := value.(map[string]any)
			partPath := path + `["content"][` + strconv.Itoa(j) + "]"
			if err := clipImportedTimeBlock(part, partPath); err != nil {
				return err
			}
		}
		if retry, ok := message["retry"].(map[string]any); ok {
			if err := clipImportedTime(retry, "at", path+`["retry"]`); err != nil {
				return err
			}
		}
	}
	return nil
}

func clipImportedTimeBlock(record map[string]any, path string) error {
	// Schema projection has already stripped undeclared keys from time blocks.
	// Only call this on typed wire records so similarly named metadata stays opaque.
	if timestamps, ok := record["time"].(map[string]any); ok {
		for field := range timestamps {
			if err := clipImportedTime(timestamps, field, path+`["time"]`); err != nil {
				return err
			}
		}
	}
	return nil
}

func clipImportedTime(record map[string]any, field, path string) error {
	stamp := record[field].(float64)
	if stamp < -maxEpochMillis || stamp > maxEpochMillis {
		return fmt.Errorf("transcript timestamp at %s is outside the representable datetime range", writePropertyPath(path, field))
	}
	record[field] = float64(int64(stamp))
	return nil
}
