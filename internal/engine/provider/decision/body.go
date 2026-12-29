package decision

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
)

func encodeKeyedQuestions(questions []question, google bool) (map[string]any, error) {
	encoded := make(map[string]any, len(questions))
	for _, question := range questions {
		entry := map[string]any{"type": question.Type, "instructions": question.Instructions}
		switch question.Type {
		case "predicate":
			entry["type"] = "noul"
			if question.Criteria != nil {
				criteria := make(map[string]string, len(question.Criteria))
				for key, value := range question.Criteria {
					if google {
						key += "_description"
					}
					criteria[key] = value
				}
				entry["criteria"] = criteria
			}
		case "choice":
			choices := make(map[string]*string, len(question.Choices))
			for _, choice := range question.Choices {
				key := fmt.Sprint(choice.Value)
				if _, duplicate := choices[key]; duplicate {
					return nil, InvalidInput(fmt.Sprintf("Decision choice options are sent as string keys; %q has a boolean and a string with the same text", question.Name))
				}
				choices[key] = choice.Description
			}
			entry["criteria"] = choices
		case "score":
			levels := make([]string, len(question.Levels))
			for index, level := range question.Levels {
				levels[index] = level.Label
				if level.Description != nil {
					levels[index] += ": " + *level.Description
				}
			}
			entry["criteria"] = levels
		}
		encoded[question.Name] = entry
	}
	return encoded, nil
}

func (client Client) systemOneBody(input Input) (map[string]any, error) {
	questions, err := encodeKeyedQuestions(input.Questions, false)
	if err != nil {
		return nil, err
	}
	body := copyBody(client.Body)
	body["questions"] = questions
	state := make([]any, 0, len(input.Parts))
	assets := map[string]any{}
	media := false
	for _, part := range input.Parts {
		if part.Type != "file" {
			state = append(state, part.plain())
			continue
		}
		media = true
		switch client.MediaInput {
		case "root":
			field := ""
			switch part.kind() {
			case "image":
				field = "images"
			case "audio":
				field = "audio"
			case "video":
				field = "videos"
			default:
				return nil, unsupportedMedia(part, "images, audio and video")
			}
			prior, _ := body[field].([]string)
			body[field] = append(prior, part.dataURL())
		case "state":
			state = append(state, part.chatMedia())
		case "state.messages":
			// Rebuilt as content below after examining the whole input.
			if part.kind() != "image" && part.kind() != "audio" && part.kind() != "video" {
				return nil, unsupportedMedia(part, "images, audio and video")
			}
		default:
			if part.kind() != "image" {
				return nil, unsupportedMedia(part, "images")
			}
			key := fmt.Sprintf("<image-%d>", len(assets)+1)
			state = append(state, key)
			assets[key] = map[string]string{"type": "image", "format": strings.TrimPrefix(strings.ToLower(part.MIME), "image/"),
				"data_base64": part.Data}
		}
	}
	if len(assets) > 0 {
		body["assets"] = assets
	}
	body["state"] = state
	switch {
	case media && client.MediaInput == "state.messages":
		content := make([]any, 0, len(input.Parts))
		for _, part := range input.Parts {
			if part.Type == "file" {
				content = append(content, part.chatMedia())
			} else {
				content = append(content, map[string]string{"type": "text", "text": part.text()})
			}
		}
		body["state"] = map[string]any{"messages": userMessage(content)}
	case len(state) == 1 && (!media || client.MediaInput == "root"):
		body["state"] = state[0]
	}
	return body, nil
}

func (client Client) googleBody(input Input) (map[string]any, error) {
	questions, err := encodeKeyedQuestions(input.Questions, true)
	if err != nil {
		return nil, err
	}
	content := make([]any, 0, len(input.Parts))
	previousText := false
	for _, part := range input.Parts {
		if part.Type != "file" {
			text := part.text()
			if previousText {
				text = "\n" + text
			}
			content = append(content, map[string]string{"type": "text", "text": text})
			previousText = true
			continue
		}
		previousText = false
		kind := part.kind()
		switch {
		case kind == "image", kind == "audio", kind == "video":
		case strings.EqualFold(part.MIME, "application/pdf"):
			kind = "document"
		default:
			return nil, InvalidInput("Google Decisions takes images, audio, video and PDFs; got " + part.MIME)
		}
		block := map[string]string{"type": kind, "mime_type": strings.ToLower(part.MIME), "data": part.Data}
		if client.Resolution != "" && (kind == "image" || kind == "video" && client.Resolution != "ultra_high") {
			block["resolution"] = client.Resolution
		}
		content = append(content, block)
	}
	body := copyBody(client.Body)
	body["model"], body["input"], body["questions"] = client.Model, content, questions
	return body, nil
}

func (client Client) openAIBody(input Input) (map[string]any, error) {
	content := make([]any, 0, len(input.Parts))
	for _, part := range input.Parts {
		switch {
		case part.Type == "file":
			if part.kind() != "image" {
				return nil, InvalidInput("OpenAI Decisions takes images only; got " + part.kind() + " media")
			}
			content = append(content, map[string]string{"type": "input_image", "image_url": part.dataURL()})
		case part.Type == "json" && objectList(part.Value):
			content = append(content, map[string]any{"type": "input_json", "data": part.Value})
		default:
			content = append(content, map[string]string{"type": "input_text", "text": part.text()})
		}
	}
	questions := make([]any, 0, len(input.Questions))
	for _, question := range input.Questions {
		if question.Type != "predicate" {
			questions = append(questions, question)
			continue
		}
		meanings := make([]string, 0, 2)
		if value, ok := question.Criteria["true"]; ok {
			meanings = append(meanings, "True means: "+value)
		}
		if value, ok := question.Criteria["false"]; ok {
			meanings = append(meanings, "False means: "+value)
		}
		if len(meanings) > 0 {
			question.Instructions += "\n\n" + strings.Join(meanings, "\n")
		}
		questions = append(questions, map[string]string{"name": question.Name, "type": question.Type, "instructions": question.Instructions})
	}
	body := copyBody(client.Body)
	body["model"], body["input"], body["questions"] = client.Model, userMessage(content), questions
	return body, nil
}

func copyBody(source map[string]any) map[string]any {
	result := make(map[string]any, len(source)+4)
	maps.Copy(result, source)
	return result
}

func userMessage(content []any) []map[string]any {
	return []map[string]any{{"role": "user", "content": content}}
}

func objectList(value json.RawMessage) bool {
	if len(value) == 0 {
		return false
	}
	if value[0] == '{' {
		return true
	}
	var list []json.RawMessage
	if value[0] != '[' || json.Unmarshal(value, &list) != nil {
		return false
	}
	for _, item := range list {
		if len(item) == 0 || item[0] != '{' {
			return false
		}
	}
	return true
}

func unsupportedMedia(part requestPart, accepted string) error {
	return InvalidInput("System One takes " + accepted + " here; got " + part.MIME)
}

func (part requestPart) plain() any {
	if part.Type == "json" {
		return part.Value
	}
	return part.Text
}

func (part requestPart) text() string {
	if part.Type == "json" {
		return string(part.Value)
	}
	return part.Text
}

func (part requestPart) kind() string {
	mime := strings.ToLower(part.MIME)
	kind, _, slash := strings.Cut(mime, "/")
	if slash && (kind == "image" || kind == "audio" || kind == "video") {
		return kind
	}
	if mime == "application/pdf" || strings.HasPrefix(mime, "text/") {
		return "document"
	}
	return "other"
}

func (part requestPart) dataURL() string {
	return "data:" + strings.ToLower(part.MIME) + ";base64," + part.Data
}

func (part requestPart) chatMedia() map[string]any {
	switch part.kind() {
	case "image", "video":
		kind := part.kind() + "_url"
		return map[string]any{"type": kind, kind: map[string]string{"url": part.dataURL()}}
	case "audio":
		format := strings.TrimPrefix(strings.ToLower(part.MIME), "audio/")
		switch format {
		case "x-wav", "wave", "vnd.wave":
			format = "wav"
		case "x-m4a", "x-aiff", "x-flac":
			format = strings.TrimPrefix(format, "x-")
		}
		return map[string]any{"type": "input_audio", "input_audio": map[string]string{"data": part.Data, "format": format}}
	default:
		file := map[string]string{"file_data": part.dataURL()}
		if part.Name != nil {
			file["filename"] = *part.Name
		}
		return map[string]any{"type": "file", "file": file}
	}
}
