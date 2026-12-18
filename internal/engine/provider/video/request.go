package video

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Input is the stateless video request shared by the native provider formats.
type Input struct {
	Prompt     string  `json:"prompt"`
	Start      *File   `json:"start"`
	End        *File   `json:"end"`
	References []File  `json:"references"`
	Duration   *int    `json:"duration"`
	Aspect     *string `json:"aspect"`
	Resolution *string `json:"resolution"`
	Sound      *bool   `json:"sound"`
}

// File is one inline frame or reference supplied by a V2 client.
type File struct {
	Data string `json:"data"`
	MIME string `json:"mime"`
	URL  string `json:"-"`
}

func (file File) kind() string {
	kind, _, hasSubtype := strings.Cut(strings.ToLower(file.MIME), "/")
	if !hasSubtype {
		return "document"
	}
	switch kind {
	case "audio", "image", "video":
		return kind
	default:
		return "document"
	}
}

func (file File) reference() string {
	if file.URL != "" {
		return file.URL
	}
	return "data:" + strings.ToLower(file.MIME) + ";base64," + file.Data
}

func videoPart(file File, kind, role string) map[string]any {
	key := kind + "_url"
	value := map[string]any{"type": key, key: map[string]string{"url": file.reference()}}
	if role != "" {
		value["role"] = role
	}
	return value
}

// InvalidInput is a request the chosen video protocol cannot encode.
type InvalidInput string

func (err InvalidInput) Error() string { return string(err) }

func (client Client) request(input Input) (string, map[string]any, error) {
	spec := client.Protocol.spec()
	path := spec.start
	body := map[string]any{"model": client.Model}
	if input.Duration != nil {
		body["duration"] = *input.Duration
	}
	if input.Aspect != nil {
		body["aspect_ratio"] = *input.Aspect
	}
	if input.Resolution != nil {
		body["resolution"] = *input.Resolution
	}
	if input.Sound != nil {
		body["generate_audio"] = *input.Sound
	}
	var err error
	switch client.Protocol {
	case OpenRouter:
		err = openRouterRequest(body, input)
	case XAI:
		err = xaiRequest(body, input)
		switch client.Native["mode"] {
		case "edit":
			path = "/videos/edits"
		case "extend":
			path = "/videos/extensions"
		}
	case Seedance, MiniMax:
		taskRequest(body, input, client.Protocol == Seedance, client.Native["draft_task"])
	case Google:
		body, err = googleRequest(client.Model, input)
	}
	if err != nil {
		return "", nil, err
	}
	for key, value := range client.Native {
		if (client.Protocol == XAI && key == "mode") || (client.Protocol == Seedance && key == "draft_task") {
			continue
		}
		mergeField(body, key, value)
	}
	mergeBody(body, client.Body)
	return path, body, nil
}

var kResolution = regexp.MustCompile(`^[0-9]k$`)

func openRouterRequest(body map[string]any, input Input) error {
	body["prompt"] = input.Prompt
	var frames, references []map[string]any
	if input.Start != nil {
		part := videoPart(*input.Start, "image", "")
		part["frame_type"] = "first_frame"
		frames = append(frames, part)
	}
	if input.End != nil {
		part := videoPart(*input.End, "image", "")
		part["frame_type"] = "last_frame"
		frames = append(frames, part)
	}
	for _, file := range input.References {
		kind := file.kind()
		if kind == "document" {
			kind = "image"
		}
		if (kind == "audio" || kind == "video") && file.URL == "" {
			return InvalidInput("OpenRouter Video only takes reference " + kind + " as http(s) URLs")
		}
		references = append(references, videoPart(file, kind, ""))
	}
	if len(frames) != 0 {
		body["frame_images"] = frames
	}
	if len(references) != 0 {
		body["input_references"] = references
	}
	if body["aspect_ratio"] == "auto" {
		delete(body, "aspect_ratio")
	}
	if input.Resolution != nil && kResolution.MatchString(*input.Resolution) {
		body["resolution"] = strings.ToUpper(*input.Resolution)
	}
	return nil
}

func xaiRequest(body map[string]any, input Input) error {
	body["prompt"] = input.Prompt
	if input.Start != nil {
		body["image"] = map[string]string{"url": input.Start.reference()}
		if body["aspect_ratio"] == "auto" {
			delete(body, "aspect_ratio")
		}
	}
	if input.End != nil {
		body["last_frame"] = map[string]string{"url": input.End.reference()}
	}
	var images, audio []map[string]string
	for _, file := range input.References {
		part := map[string]string{"url": file.reference()}
		switch file.kind() {
		case "video":
			return InvalidInput("xAI Video has no reference video input")
		case "audio":
			audio = append(audio, part)
		default:
			images = append(images, part)
		}
	}
	if len(images) != 0 {
		body["reference_images"] = images
	}
	if len(audio) != 0 {
		body["reference_audios"] = audio
	}
	return nil
}

func taskRequest(body map[string]any, input Input, seedance bool, draft any) {
	content := make([]map[string]any, 0, len(input.References)+4)
	if !seedance || input.Prompt != "" {
		content = append(content, map[string]any{"type": "text", "text": input.Prompt})
	}
	if input.Start != nil {
		content = append(content, videoPart(*input.Start, "image", "first_frame"))
	}
	if input.End != nil {
		content = append(content, videoPart(*input.End, "image", "last_frame"))
	}
	for _, file := range input.References {
		kind := file.kind()
		if kind == "document" {
			kind = "image"
		}
		content = append(content, videoPart(file, kind, "reference_"+kind))
	}
	ratio := body["aspect_ratio"]
	if !seedance {
		delete(body, "generate_audio")
		if input.Resolution != nil {
			body["resolution"] = strings.ToUpper(*input.Resolution)
		}
		if len(content) == 1 && (ratio == nil || ratio == "auto") {
			ratio = "16:9"
		}
	} else if draft != nil {
		content = append(content, map[string]any{"type": "draft_task", "draft_task": draft})
	}
	if ratio == "auto" {
		ratio = "adaptive"
	}
	if ratio != nil {
		body["ratio"] = ratio
	}
	delete(body, "aspect_ratio")
	body["content"] = content
}

func googleRequest(model string, input Input) (map[string]any, error) {
	if input.End != nil && input.Start == nil {
		return nil, InvalidInput("Google Interactions Video reads a lone image as the start frame; send start too")
	}
	media := make([]map[string]any, 0, len(input.References)+3)
	files := make([]File, 0, len(input.References)+2)
	if input.Start != nil {
		files = append(files, *input.Start)
	}
	if input.End != nil {
		files = append(files, *input.End)
	}
	for _, file := range slices.Concat(files, input.References) {
		if file.kind() == "document" && !googleDocumentMIME(file.MIME) {
			return nil, InvalidInput("Google Interactions does not support " + file.MIME + " document input")
		}
		part := map[string]any{"type": file.kind(), "mime_type": strings.ToLower(file.MIME)}
		if file.URL == "" {
			part["data"] = file.Data
		} else if file.kind() == "video" {
			part["uri"] = file.URL
		} else {
			return nil, InvalidInput("Google Interactions requires inline " + file.kind() + " input")
		}
		media = append(media, part)
	}
	media = append(media, map[string]any{"type": "text", "text": input.Prompt})
	body := map[string]any{"model": model, "input": media, "background": true}
	format := map[string]any{}
	if input.Aspect != nil && *input.Aspect != "auto" {
		format["aspect_ratio"] = *input.Aspect
	}
	if input.Resolution != nil {
		format["resolution"] = strings.ToLower(*input.Resolution)
	}
	if input.Duration != nil {
		format["duration"] = fmt.Sprintf("%ds", *input.Duration)
	}
	if len(format) != 0 {
		format["type"] = "video"
		body["response_format"] = format
	}
	if (input.Start != nil) != (len(input.References) != 0) {
		task := "reference_to_video"
		if input.Start != nil {
			task = "image_to_video"
		}
		body["generation_config"] = map[string]any{"video_config": map[string]string{"task": task}}
	}
	return body, nil
}

func googleDocumentMIME(mime string) bool {
	switch strings.ToLower(mime) {
	case "application/pdf", "text/csv", "application/msword",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"application/vnd.oasis.opendocument.text", "application/rtf", "text/rtf",
		"application/vnd.ms-excel", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"application/vnd.oasis.opendocument.spreadsheet":
		return true
	default:
		return false
	}
}

func mergeField(body map[string]any, key string, value any) {
	before, ok := body[key].(map[string]any)
	if after, object := value.(map[string]any); ok && object {
		merged := maps.Clone(before)
		mergeBody(merged, after)
		body[key] = merged
		return
	}
	body[key] = value
}

func mergeBody(body, updates map[string]any) {
	for key, value := range updates {
		mergeField(body, key, value)
	}
}
