package imagegen

import (
	"fmt"
	"net/url"
	"strings"
)

func (client Client) request(input Input) (imageRequest, error) {
	switch client.Protocol {
	case Google:
		return client.googleRequest(input)
	case MiniMax:
		return client.miniMaxRequest(input)
	case Alibaba, WorkersAI, ZAI:
		return client.specialRequest(input)
	default:
		return client.openAIRequest(input)
	}
}

func (client Client) openAIRequest(input Input) (imageRequest, error) {
	fields := map[string]any{"model": client.Model, "prompt": input.Prompt}
	if input.Count != nil {
		fields["n"] = *input.Count
	}
	path := "/images/generations"
	if len(input.Images) != 0 && client.Protocol != OpenRouter {
		path = "/images/edits"
	}
	if client.Protocol == XAI {
		copyFields(fields, aspectAndTier(input, true), nil)
		fields["response_format"] = "b64_json"
		references := make([]map[string]string, 0, len(input.Images))
		for _, image := range input.Images {
			references = append(references, map[string]string{"type": "image_url", "url": image.dataURL()})
		}
		switch len(references) {
		case 0:
		case 1:
			fields["image"] = references[0]
		default:
			fields["images"] = references
		}
		copyFields(fields, client.Native, map[string]string{"responseFormat": "response_format"})
		copyFields(fields, client.Body, nil)
		return imageRequest{path: path, fields: fields}, nil
	}
	if client.Protocol == Meta {
		if input.Aspect != "" {
			if client.Native["size"] != nil {
				return imageRequest{}, InvalidInput("Meta native.size replaces aspect; set one or the other")
			}
			hint := Input{Aspect: input.Aspect}.fit(sizeLimits{multiple: 16})
			fields["size"] = hint.dimensions("x")
		}
		addReferences(fields, input.Images, "images")
		copyFields(fields, client.Native, map[string]string{"outputFormat": "output_format", "responseFormat": "response_format",
			"reasoningStrength": "reasoning_strength", "toolEnablement": "tool_enablement"})
		copyFields(fields, client.Body, nil)
		return imageRequest{path: path, fields: fields}, nil
	}

	if client.Native["size"] != nil && input.shaped() {
		return imageRequest{}, InvalidInput("OpenAI native.size replaces aspect and resolution; set one or the other")
	}
	if client.Native["mask"] != nil && len(input.Images) == 0 {
		return imageRequest{}, InvalidInput("An OpenAI image mask requires at least one input image")
	}
	switch {
	case client.Protocol == OpenRouter:
		copyFields(fields, aspectAndTier(input, false), nil)
	case client.Protocol == Vercel && (strings.HasPrefix(client.Model, "spacexai/") || strings.HasPrefix(client.Model, "xai/")):
		if input.shaped() {
			fields["providerOptions"] = map[string]any{"xai": aspectAndTier(input, true)}
		}
	case input.shaped():
		fields["size"] = openAISize(input, client.Model)
	}
	copyFields(fields, client.Native, map[string]string{"outputFormat": "output_format", "outputCompression": "output_compression"})
	delete(fields, "partialImages")
	delete(fields, "mask")
	var parts []upload
	if client.Protocol == OpenRouter {
		if client.Native["mask"] != nil {
			return imageRequest{}, InvalidInput("openrouter image edits take no mask")
		}
		addReferences(fields, input.Images, "input_references")
	} else if len(input.Images) > 0 {
		if client.JSONEdits {
			addReferences(fields, input.Images, "images")
		} else {
			parts = make([]upload, 0, len(input.Images))
			for index, image := range input.Images {
				parts = append(parts, upload{field: "image[]", name: fmt.Sprintf("image-%d", index), file: image})
			}
		}
	}
	copyFields(fields, client.Body, nil)
	if parts != nil {
		for _, field := range []string{"image", "image[]", "images", "mask"} {
			delete(fields, field)
		}
		fields["model"], fields["prompt"] = client.Model, input.Prompt
	}
	return imageRequest{path: path, fields: fields, forms: parts}, nil
}

func addReferences(fields map[string]any, images []InputFile, field string) {
	if len(images) == 0 {
		return
	}
	items := make([]map[string]any, 0, len(images))
	for _, image := range images {
		value := any(image.dataURL())
		if field == "input_references" {
			value = map[string]string{"url": image.dataURL()}
		}
		item := map[string]any{"image_url": value}
		if field == "input_references" {
			item["type"] = "image_url"
		}
		items = append(items, item)
	}
	fields[field] = items
}

func aspectAndTier(input Input, xai bool) map[string]any {
	fields := map[string]any{}
	if input.Aspect != "" {
		fields["aspect_ratio"] = input.Aspect
	}
	if input.Resolution == "" {
		return fields
	}
	if xai {
		fields["resolution"] = "1k"
		if tier(input.Resolution) >= 1.5 {
			fields["resolution"] = "2k"
		}
		return fields
	}
	resolution := strings.ToUpper(input.Resolution)
	switch resolution {
	case "0.5K":
		resolution = "512"
	case "0.75K":
		resolution = "768"
	}
	switch resolution {
	case "512", "768", "1K", "1.5K", "2K", "4K":
		fields["resolution"] = resolution
	}
	return fields
}

func (client Client) googleRequest(input Input) (imageRequest, error) {
	if input.Count != nil && *input.Count > 1 {
		return imageRequest{}, tooManyImages("Google Images", *input.Count)
	}
	parts := []map[string]any{{"text": input.Prompt}}
	for _, source := range input.Images {
		parts = append(parts, map[string]any{"inlineData": map[string]string{"mimeType": strings.ToLower(source.MIME), "data": source.Data}})
	}
	config := map[string]any{"responseModalities": []string{"IMAGE"}}
	shape := map[string]string{}
	if input.Aspect != "" {
		shape["aspectRatio"] = input.Aspect
	}
	if input.Resolution != "" {
		resolution := strings.ToUpper(input.Resolution)
		if resolution == "0.5K" {
			resolution = "512"
		}
		shape["imageSize"] = resolution
	}
	if len(shape) != 0 {
		config["imageConfig"] = shape
	}
	thinking := map[string]any{}
	for _, key := range []string{"thinkingLevel", "includeThoughts"} {
		if value := client.Native[key]; value != nil {
			thinking[key] = value
		}
	}
	if len(thinking) != 0 {
		config["thinkingConfig"] = thinking
	}
	copyFields(config, client.Native, nil)
	delete(config, "thinkingLevel")
	delete(config, "includeThoughts")
	fields := map[string]any{
		"contents":         []map[string]any{{"role": "user", "parts": parts}},
		"generationConfig": config,
	}
	copyFields(fields, client.Body, nil)
	return imageRequest{path: "/models/" + url.PathEscape(client.Model) + ":generateContent", fields: fields}, nil
}
