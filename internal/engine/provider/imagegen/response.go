package imagegen

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

type imageItem struct {
	Base64 string `json:"b64_json"`
	URL    string `json:"url"`
	MIME   string `json:"mime_type"`
}

func (client Client) decode(raw []byte, contentType string, sent map[string]any) (Generation, error) {
	switch client.Protocol {
	case Google:
		return decodeGoogle(raw)
	case Alibaba, MiniMax, WorkersAI:
		return client.decodeNative(raw, contentType)
	}
	label, status := "OpenAI Images", http.StatusOK
	switch client.Protocol {
	case XAI:
		label, status = "xAI Images", http.StatusOK
	case ZAI:
		label, status = "Z.ai Images", http.StatusOK
	case Meta:
		label, status = "Meta Images", http.StatusOK
	}
	var reply struct {
		Data          []imageItem       `json:"data"`
		Format        string            `json:"output_format"`
		Size          *string           `json:"size"`
		Quality       *string           `json:"quality"`
		Background    *string           `json:"background"`
		Usage         map[string]any    `json:"usage"`
		Created       *int64            `json:"created"`
		ID            *string           `json:"id"`
		RequestID     *string           `json:"request_id"`
		ContentFilter []json.RawMessage `json:"content_filter"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil || reply.Data == nil {
		return Generation{}, providerOutputError(label+" returned an invalid response", status)
	}
	if len(reply.Data) == 0 {
		return Generation{}, providerOutputError(label+" returned no images", status)
	}
	format := reply.Format
	if client.Protocol == Meta && format == "" {
		format, _ = sent["output_format"].(string)
		if format == "" {
			format = "webp"
		}
	}
	result := Generation{files: make([]imageAsset, 0, len(reply.Data))}
	for index, item := range reply.Data {
		mime := item.MIME
		if mime == "" && format != "" {
			mime = "image/" + format
		}
		file, err := decodeItem(item, mime, fmt.Sprintf("%s result %d", label, index), status)
		if err != nil {
			return Generation{}, err
		}
		result.files = append(result.files, file)
	}
	metadata := map[string]any{}
	switch client.Protocol {
	case XAI:
		if reply.Usage != nil {
			result.native = map[string]map[string]any{"xai": {"usage": reply.Usage}}
		}
		return result, nil
	case ZAI:
		put(metadata, "created", reply.Created)
		put(metadata, "id", reply.ID)
		put(metadata, "requestID", reply.RequestID)
		if reply.ContentFilter != nil {
			metadata["contentFilter"] = reply.ContentFilter
		}
	case Meta:
		metadata["outputFormat"] = format
	default:
		if format != "" {
			metadata["outputFormat"] = format
		}
		put(metadata, "size", reply.Size)
		put(metadata, "quality", reply.Quality)
		put(metadata, "background", reply.Background)
	}
	if client.Protocol != ZAI {
		result.tokens = readTokens(reply.Usage, "input_tokens", "output_tokens")
	}
	result.native = map[string]map[string]any{client.MetadataKey: metadata}
	return result, nil
}

func put[T any](target map[string]any, key string, value *T) {
	if value != nil {
		target[key] = *value
	}
}

func decodeItem(item imageItem, mime, label string, status int) (imageAsset, error) {
	if item.Base64 != "" {
		data, err := fromBase64(item.Base64)
		if err != nil {
			return imageAsset{}, providerOutputError(label+" contains invalid base64 data", status)
		}
		return imageAsset{data: data, mime: mime}, nil
	}
	if strings.HasPrefix(item.URL, "data:") {
		media, content, found := strings.Cut(strings.TrimPrefix(item.URL, "data:"), ",")
		data, err := url.PathUnescape(content)
		if found && err == nil {
			if media, encoded := strings.CutSuffix(media, ";base64"); encoded {
				if raw, err := fromBase64(data); err == nil {
					return imageAsset{data: raw, mime: media}, nil
				}
			} else {
				return imageAsset{data: []byte(data), mime: media}, nil
			}
		}
		return imageAsset{}, providerOutputError(label+" has an invalid data URL", status)
	}
	if item.URL != "" {
		return imageAsset{url: item.URL, mime: mime}, nil
	}
	return imageAsset{}, providerOutputError(label+" has neither image data nor a URL", status)
}

func decodeGoogle(raw []byte) (Generation, error) {
	const label = "Google Images"
	var reply struct {
		Candidates []struct {
			Index         *int            `json:"index"`
			Finish        *string         `json:"finishReason"`
			FinishMessage *string         `json:"finishMessage"`
			Safety        json.RawMessage `json:"safetyRatings"`
			Citations     json.RawMessage `json:"citationMetadata"`
			Grounding     json.RawMessage `json:"groundingMetadata"`
			Content       struct {
				Parts []struct {
					Text      *string `json:"text"`
					Thought   *bool   `json:"thought"`
					Signature *string `json:"thoughtSignature"`
					Inline    *struct {
						MIME string `json:"mimeType"`
						Data string `json:"data"`
					} `json:"inlineData"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
		Usage    map[string]any  `json:"usageMetadata"`
		Version  *string         `json:"modelVersion"`
		ID       *string         `json:"responseId"`
		Feedback json.RawMessage `json:"promptFeedback"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return Generation{}, providerOutputError(label+" returned an invalid response", http.StatusOK)
	}
	result := Generation{}
	candidates := make([]map[string]any, 0, len(reply.Candidates))
	finishes := make([]string, 0, len(reply.Candidates))
	for index, candidate := range reply.Candidates {
		metadata := map[string]any{"index": index}
		put(metadata, "index", candidate.Index)
		put(metadata, "finishReason", candidate.Finish)
		put(metadata, "finishMessage", candidate.FinishMessage)
		for key, raw := range map[string]json.RawMessage{
			"safetyRatings": candidate.Safety, "citationMetadata": candidate.Citations, "groundingMetadata": candidate.Grounding,
		} {
			if raw != nil {
				metadata[key] = raw
			}
		}
		if candidate.Finish != nil {
			finishes = append(finishes, *candidate.Finish)
		}
		parts := make([]map[string]any, 0, len(candidate.Content.Parts))
		for partIndex, part := range candidate.Content.Parts {
			fields := map[string]any{"type": "text"}
			put(fields, "thought", part.Thought)
			put(fields, "thoughtSignature", part.Signature)
			if part.Inline == nil {
				put(fields, "text", part.Text)
			} else {
				fields["type"], fields["mediaType"] = "inlineData", part.Inline.MIME
				if part.Thought == nil || !*part.Thought {
					asset, err := decodeItem(imageItem{Base64: part.Inline.Data}, part.Inline.MIME,
						fmt.Sprintf("%s candidate %d part %d", label, index, partIndex), http.StatusOK)
					if err != nil {
						return Generation{}, err
					}
					result.files = append(result.files, asset)
				}
			}
			parts = append(parts, fields)
		}
		metadata["parts"] = parts
		candidates = append(candidates, metadata)
	}
	if len(result.files) == 0 {
		suffix := ""
		if len(finishes) > 0 {
			suffix = " (finish reasons: " + strings.Join(finishes, ", ") + ")"
		}
		for _, finish := range finishes {
			switch finish {
			case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "MODEL_ARMOR", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION", "LANGUAGE":
				return Generation{}, mediaOutputError(label+" withheld its images"+suffix, "content_filter")
			}
		}
		return Generation{}, providerOutputError(label+" returned no final images"+suffix+"; inspect body for prompt feedback and candidate details", http.StatusOK)
	}
	metadata := map[string]any{"candidates": candidates}
	put(metadata, "modelVersion", reply.Version)
	put(metadata, "responseId", reply.ID)
	if reply.Feedback != nil {
		metadata["promptFeedback"] = reply.Feedback
	}
	result.native = map[string]map[string]any{"google": metadata}
	result.tokens = readTokens(reply.Usage, "promptTokenCount", "candidatesTokenCount")
	if output, found := result.tokens["output"]; found {
		thought, _ := number(reply.Usage, "thoughtsTokenCount")
		result.tokens["output"] = output + thought
	}
	return result, nil
}

func (client Client) decodeNative(raw []byte, contentType string) (Generation, error) {
	switch client.Protocol {
	case WorkersAI:
		if !strings.HasPrefix(contentType, "application/json") {
			return Generation{files: []imageAsset{{data: raw}}}, nil
		}
		var envelope struct {
			Result *struct {
				Image *string        `json:"image"`
				Usage map[string]any `json:"usage"`
			} `json:"result"`
		}
		if json.Unmarshal(raw, &envelope) != nil || envelope.Result == nil {
			return Generation{}, providerOutputError("Cloudflare Workers AI returned an invalid response", http.StatusOK)
		}
		if envelope.Result.Image == nil {
			return Generation{}, providerOutputError("Cloudflare Workers AI returned no image", http.StatusOK)
		}
		asset, err := decodeItem(imageItem{Base64: *envelope.Result.Image}, "", "Cloudflare Workers AI result", http.StatusOK)
		result := Generation{files: []imageAsset{asset}}
		if envelope.Result.Usage != nil {
			result.native = map[string]map[string]any{"cloudflare-workers-ai": {"usage": envelope.Result.Usage}}
		}
		return result, err
	case Alibaba:
		var reply struct {
			Output *struct {
				Choices []struct {
					Message struct {
						Content []struct {
							Image *string `json:"image"`
						} `json:"content"`
					} `json:"message"`
				} `json:"choices"`
			} `json:"output"`
			Usage map[string]any `json:"usage"`
			ID    *string        `json:"request_id"`
		}
		if json.Unmarshal(raw, &reply) != nil || reply.Output == nil {
			return Generation{}, providerOutputError("Alibaba Images returned an invalid response", http.StatusOK)
		}
		var result Generation
		for _, choice := range reply.Output.Choices {
			for _, part := range choice.Message.Content {
				if part.Image != nil {
					result.files = append(result.files, imageAsset{url: *part.Image})
				}
			}
		}
		if len(result.files) == 0 {
			return Generation{}, providerOutputError("Alibaba Images returned no images", http.StatusOK)
		}
		metadata := map[string]any{}
		put(metadata, "requestID", reply.ID)
		if reply.Usage != nil {
			metadata["usage"] = reply.Usage
		}
		result.native = map[string]map[string]any{"alibaba": metadata}
		return result, nil
	default:
		return decodeMiniMax(raw)
	}
}

func mediaOutputError(message, code string) error {
	return llm.ProviderHTTPError{Message: message, Status: http.StatusOK, Code: code, NoRetry: true}
}

func decodeMiniMax(raw []byte) (Generation, error) {
	var reply struct {
		ID   *string `json:"id"`
		Data struct {
			Base64 []string `json:"image_base64"`
			URLs   []string `json:"image_urls"`
		} `json:"data"`
		Metadata struct {
			Success any `json:"success_count"`
			Failed  any `json:"failed_count"`
		} `json:"metadata"`
		Status struct {
			Code    int     `json:"status_code"`
			Message *string `json:"status_msg"`
		} `json:"base_resp"`
	}
	if json.Unmarshal(raw, &reply) != nil {
		return Generation{}, providerOutputError("MiniMax Images returned an invalid response", http.StatusOK)
	}
	if status := reply.Status; status.Code != 0 {
		message := "unknown error"
		if status.Message != nil {
			message = *status.Message
		}
		code := map[int]string{1002: "rate_limit", 1004: "authentication_error", 1008: "insufficient_quota",
			1026: "content_filter", 2013: "invalid_request_error", 2049: "authentication_error"}[status.Code]
		return Generation{}, mediaOutputError(fmt.Sprintf("MiniMax Images failed (%d): %s", status.Code, message), code)
	}
	result := Generation{}
	for index, data := range reply.Data.Base64 {
		asset, err := decodeItem(imageItem{Base64: data}, "", fmt.Sprintf("MiniMax Images result %d", index), http.StatusOK)
		if err != nil {
			return Generation{}, err
		}
		result.files = append(result.files, asset)
	}
	for _, address := range reply.Data.URLs {
		result.files = append(result.files, imageAsset{url: address})
	}
	if len(result.files) == 0 {
		if failed, _ := strconv.Atoi(fmt.Sprint(reply.Metadata.Failed)); failed > 0 {
			return Generation{}, mediaOutputError(fmt.Sprintf("MiniMax Images blocked %d image(s) for content safety", failed), "content_filter")
		}
		return Generation{}, providerOutputError("MiniMax Images returned no images", http.StatusOK)
	}
	metadata := map[string]any{}
	put(metadata, "id", reply.ID)
	copyFields(metadata, map[string]any{"successCount": reply.Metadata.Success, "failedCount": reply.Metadata.Failed}, nil)
	result.native = map[string]map[string]any{"minimax": metadata}
	return result, nil
}
