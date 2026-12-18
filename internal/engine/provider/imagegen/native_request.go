package imagegen

import (
	"fmt"
	"strings"
)

func (client Client) specialRequest(input Input) (imageRequest, error) {
	switch client.Protocol {
	case ZAI:
		if len(input.Images) != 0 {
			return imageRequest{}, InvalidInput("Z.ai Images does not support images")
		}
		if input.Count != nil && *input.Count > 1 {
			return imageRequest{}, InvalidInput("Z.ai Images does not support n")
		}
		fields := map[string]any{"model": client.Model, "prompt": input.Prompt}
		if input.shaped() {
			limits := sizeLimits{multiple: 16, minEdge: 512, maxEdge: 2048, maxPixels: 1 << 21}
			if strings.HasPrefix(client.Model, "glm-image") {
				limits = sizeLimits{multiple: 32, minEdge: 1024, maxEdge: 2048, maxPixels: 1 << 22}
			}
			target, err := input.exact("Z.ai Images", limits)
			if err != nil {
				return imageRequest{}, err
			}
			fields["size"] = target.dimensions("x")
		}
		copyFields(fields, client.Native, map[string]string{"userID": "user_id"})
		copyFields(fields, client.Body, nil)
		return imageRequest{path: "/images/generations", fields: fields}, nil
	case Alibaba:
		content := make([]map[string]string, 0, len(input.Images)+1)
		for _, image := range input.Images {
			content = append(content, map[string]string{"image": image.dataURL()})
		}
		content = append(content, map[string]string{"text": input.Prompt})
		parameters := map[string]any{}
		if input.Count != nil {
			parameters["n"] = *input.Count
		}
		if input.shaped() {
			target, err := input.exact("Alibaba Images", sizeLimits{multiple: 16, minPixels: 512 * 512, maxPixels: 2048 * 2048})
			if err != nil {
				return imageRequest{}, err
			}
			parameters["size"] = target.dimensions("*")
		}
		copyFields(parameters, client.Native, map[string]string{"negativePrompt": "negative_prompt", "promptExtend": "prompt_extend",
			"thinkingMode": "thinking_mode", "enableSequential": "enable_sequential"})
		fields := map[string]any{"model": client.Model, "input": map[string]any{"messages": []map[string]any{
			{"role": "user", "content": content},
		}}}
		if len(parameters) > 0 {
			fields["parameters"] = parameters
		}
		copyFields(fields, client.Body, nil)
		return imageRequest{path: "/services/aigc/multimodal-generation/generation", fields: fields}, nil
	default:
		return client.workersRequest(input)
	}
}

func (client Client) workersRequest(input Input) (imageRequest, error) {
	const provider = "Cloudflare Workers AI"
	if input.Count != nil && *input.Count > 1 {
		return imageRequest{}, InvalidInput(provider + " generates one image per request; call it once per image")
	}
	fields := map[string]any{"prompt": input.Prompt}
	if input.shaped() {
		target, err := input.exact(provider, sizeLimits{multiple: 16, minEdge: 256, maxEdge: 2048})
		if err != nil {
			return imageRequest{}, err
		}
		fields["width"], fields["height"] = target.width, target.height
	}
	path := "/" + client.Model
	if !strings.HasPrefix(client.Model, "@cf/black-forest-labs/flux-2-") {
		if len(input.Images) > 1 {
			return imageRequest{}, InvalidInput(client.Model + " takes one input image as image_b64")
		}
		if len(input.Images) > 0 {
			fields["image_b64"] = input.Images[0].Data
		}
		copyFields(fields, client.Native, nil)
		copyFields(fields, client.Body, nil)
		return imageRequest{path: path, fields: fields}, nil
	}
	copyFields(fields, client.Native, nil)
	copyFields(fields, client.Body, nil)
	fields["prompt"] = input.Prompt
	parts := make([]upload, 0, len(input.Images))
	for index, image := range input.Images {
		parts = append(parts, upload{field: fmt.Sprintf("input_image_%d", index), name: fmt.Sprintf("image_%d", index), file: image})
	}
	return imageRequest{path: path, fields: fields, forms: parts}, nil
}

func (client Client) miniMaxRequest(input Input) (imageRequest, error) {
	if len(input.Images) > 1 {
		return imageRequest{}, InvalidInput("MiniMax Images takes one subject reference image")
	}
	fields := map[string]any{"model": client.Model, "prompt": input.Prompt, "response_format": "base64"}
	if input.Count != nil {
		fields["n"] = *input.Count
	}
	if input.shaped() {
		if client.Native["width"] != nil || client.Native["height"] != nil || client.Native["aspect_ratio"] != nil {
			return imageRequest{}, InvalidInput("MiniMax native aspect_ratio, width and height replace aspect and resolution; set one or the other")
		}
		presets := []struct {
			ratio string
			size  size
		}{
			{"1:1", size{1024, 1024}}, {"16:9", size{1280, 720}}, {"4:3", size{1152, 864}},
			{"3:2", size{1248, 832}}, {"2:3", size{832, 1248}}, {"3:4", size{864, 1152}}, {"9:16", size{720, 1280}},
		}
		if client.Model == "image-01" {
			presets = append(presets, struct {
				ratio string
				size  size
			}{"21:9", size{1344, 576}})
		}
		aspect := input.Aspect
		if aspect == "" {
			aspect = "1:1"
		}
		sizes := make([]size, 0, len(presets))
		for _, preset := range presets {
			sizes = append(sizes, preset.size)
			if preset.ratio == aspect && (input.Resolution == "" || tier(input.Resolution) == 1) {
				fields["aspect_ratio"] = aspect
			}
		}
		if _, preset := fields["aspect_ratio"]; !preset {
			if client.Model != "image-01" {
				target := input.nearest(sizes)
				closest := ""
				for _, option := range presets {
					if option.size == target {
						closest = option.ratio
					}
				}
				return imageRequest{}, InvalidInput(fmt.Sprintf("%s can't render %s; the closest size it takes is %s (%s). Change aspect or resolution, or set aspect_ratio in native",
					client.Model, input.description(), target.dimensions("x"), closest))
			}
			target, err := input.exact("MiniMax Images", sizeLimits{multiple: 8, minEdge: 512, maxEdge: 2048})
			if err != nil {
				return imageRequest{}, err
			}
			fields["width"], fields["height"] = target.width, target.height
		}
	}
	if len(input.Images) == 1 {
		fields["subject_reference"] = []map[string]string{{"type": "character", "image_file": input.Images[0].dataURL()}}
	}
	copyFields(fields, client.Native, map[string]string{"responseFormat": "response_format", "promptOptimizer": "prompt_optimizer"})
	copyFields(fields, client.Body, nil)
	return imageRequest{path: "/image_generation", fields: fields}, nil
}
