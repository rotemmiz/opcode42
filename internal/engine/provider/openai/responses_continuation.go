package openai

import (
	"crypto/sha256"
	"encoding/json"
)

type responsesCreate struct {
	responsesRequest
	Type               string `json:"type"`
	PreviousResponseID string `json:"previous_response_id,omitempty"`
}

type responsesContinuation struct {
	id         string
	parameters [32]byte
	prefix     [32]byte
	length     int
}

func (prior responsesContinuation) continueRequest(create responsesCreate) responsesCreate {
	if prior.id == "" || len(create.Input) <= prior.length {
		return create
	}
	if parameterDigest(create.responsesRequest) == prior.parameters && inputDigest(create.Input[:prior.length], nil) == prior.prefix {
		create.PreviousResponseID = prior.id
		create.Input = create.Input[prior.length:]
	}
	return create
}

func makeResponsesContinuation(id string, body responsesRequest, output []map[string]any) responsesContinuation {
	if len(output) == 0 {
		return responsesContinuation{}
	}
	for _, item := range output {
		if item == nil {
			return responsesContinuation{}
		}
	}
	return responsesContinuation{
		id: id, parameters: parameterDigest(body), prefix: inputDigest(body.Input, output), length: len(body.Input) + len(output),
	}
}

func parameterDigest(req responsesRequest) [32]byte {
	req.Input = nil
	raw, _ := json.Marshal(req)
	return sha256.Sum256(raw)
}

// Keep a digest of the prior turn's input and output. The transcript remains
// the source of truth and provides a full request whenever history diverges.
func inputDigest(input, output []map[string]any) [32]byte {
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	for _, items := range [][]map[string]any{input, output} {
		for _, item := range items {
			_ = encoder.Encode(comparableResponseItem(item))
		}
	}
	var digest [32]byte
	hash.Sum(digest[:0])
	return digest
}

func comparableResponseItem(item map[string]any) map[string]any {
	switch item["type"] {
	case "message":
		if item["role"] != "assistant" {
			return item
		}
		result := map[string]any{"role": "assistant", "content": comparableAssistantContent(item["content"])}
		if phase, ok := item["phase"]; ok {
			result["phase"] = phase
		}
		return result
	case "function_call":
		arguments := item["arguments"]
		if text, ok := arguments.(string); ok {
			var value any
			if json.Unmarshal([]byte(text), &value) == nil {
				arguments = value
			}
		}
		return map[string]any{"type": "function_call", "call_id": item["call_id"], "name": item["name"], "arguments": arguments}
	case "reasoning":
		return map[string]any{"type": "reasoning", "summary": item["summary"], "encrypted_content": item["encrypted_content"]}
	default:
		return item
	}
}

func comparableAssistantContent(content any) any {
	parts, ok := content.([]any)
	if !ok {
		return content
	}
	out := make([]any, len(parts))
	for i, value := range parts {
		if part, ok := value.(map[string]any); ok && part["type"] == "output_text" {
			value = map[string]any{"type": "output_text", "text": part["text"]}
		}
		out[i] = value
	}
	return out
}

func socketOutputItem(raw []byte) map[string]any {
	var event struct {
		Item map[string]any `json:"item"`
	}
	_ = json.Unmarshal(raw, &event)
	return event.Item
}

func socketOutput(raw []byte, done []map[string]any) []map[string]any {
	var event struct {
		Response struct {
			Output []map[string]any `json:"output"`
		} `json:"response"`
	}
	_ = json.Unmarshal(raw, &event)
	if len(event.Response.Output) == 0 {
		return done
	}
	for i, item := range event.Response.Output {
		id, ok := item["id"].(string)
		if item["type"] != "reasoning" || !ok {
			continue
		}
		for _, emitted := range done {
			if emitted["type"] == "reasoning" && emitted["id"] == id {
				event.Response.Output[i] = emitted
				break
			}
		}
	}
	return event.Response.Output
}

func (frame responsesFrame) retryRejectedResponse(incremental bool) bool {
	err := &frame.responsesError
	if frame.Error != nil {
		err = frame.Error
	}
	if frame.Response.Error != nil {
		err = frame.Response.Error
	}
	switch err.Code {
	case "previous_response_not_found":
		return incremental
	case "websocket_connection_limit_reached":
		return true
	case "":
		return incremental && err.Type == "invalid_request_error"
	default:
		return false
	}
}
