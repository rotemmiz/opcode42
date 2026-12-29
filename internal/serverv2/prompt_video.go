package serverv2

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/engine/provider/video"
	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/media"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

const videoToolInputLimit = 100 * 1024 * 1024

var videoAspect = regexp.MustCompile(`^(?:auto|[0-9]+(?:\.[0-9]+)?:[0-9]+(?:\.[0-9]+)?)$`)

type videoToolInput struct {
	Prompt     string   `json:"prompt"`
	Start      string   `json:"start"`
	End        string   `json:"end"`
	References []string `json:"references"`
	Duration   *int     `json:"duration"`
	Aspect     *string  `json:"aspect"`
	Resolution *string  `json:"resolution"`
	Sound      *bool    `json:"sound"`
	Model      string   `json:"model"`
	Path       string   `json:"path"`
}

func videoToolDefinition() llm.ToolDefinition {
	fields := map[string]any{}
	for _, key := range []string{"prompt", "start", "end", "aspect", "resolution", "model", "path"} {
		fields[key] = map[string]any{"type": "string"}
	}
	fields["references"] = map[string]any{"type": "array", "minItems": 1, "items": map[string]string{"type": "string"}}
	fields["duration"] = map[string]any{"type": "integer", "minimum": 1}
	fields["sound"] = map[string]string{"type": "boolean"}
	return llm.ToolDefinition{
		Name: videoToolName,
		Description: "Generate a video from a prompt, with optional start and end images or reference media. " +
			"Use this only when the user asks for a video. The result is saved in the background and reported to the session.",
		InputSchema: map[string]any{"type": "object", "properties": fields, "required": []string{"prompt"}, "additionalProperties": false},
	}
}

func (tools *promptTools) generateVideo(ctx context.Context, turn promptExecution, messageID, agent string, span *assistantSpan) (
	[]json.RawMessage, map[string]any, error,
) {
	var input videoToolInput
	if err := json.Unmarshal(span.State.Input, &input); err != nil || input.Prompt == "" {
		return nil, nil, shellToolFault("A video prompt is required")
	}
	if input.Duration != nil && *input.Duration <= 0 {
		return nil, nil, shellToolFault("Video duration must be a positive number of seconds")
	}
	if input.Aspect != nil && !videoAspect.MatchString(*input.Aspect) {
		return nil, nil, shellToolFault("Invalid aspect %q. Use \"width:height\", such as \"16:9\", or \"auto\".", *input.Aspect)
	}

	row := turn.row
	directory := worktree.Resolve(resolveLocationPath(turn.runtime.writer.cwd, turn.directory()))
	models, preferred, err := tools.videos.provider.SessionVideoModels(ctx, directory)
	if err != nil {
		return nil, nil, err
	}
	model, err := selectVideoModel(models, preferred, row.ProviderID, input.Model)
	if err != nil {
		return nil, nil, err
	}
	ref := model.ProviderID + "/" + model.ID
	root := worktree.Root(directory)
	if root == string(filepath.Separator) {
		root = directory
	}
	attachment := &videoAttachment{
		Title: input.Prompt, ReceiptID: id.Ascending(id.Message), ProjectRoot: root,
		SessionSlug: row.Slug, SessionStart: row.Time.Created, Agent: agent,
		Permission: permissionSource{Type: "tool", MessageID: messageID, ID: span.ID},
	}
	var output toolFileTarget
	if input.Path != "" {
		attachment.Requested = resolveLocationPath(directory, input.Path)
		output, err = resolveToolFile(directory, root, attachment.Requested)
		if err != nil {
			return nil, nil, err
		}
		attachment.Path = output.resolved
	}
	var metadata map[string]any
	_ = json.Unmarshal(span.State.Input, &metadata)
	metadata["model"] = ref
	save := []string{"*"}
	if err := tools.authorizeWrite(ctx, row.ID, permissionInput{
		Action: videoToolName, Resources: []string{ref}, Save: &save, Metadata: metadata,
		Source: &attachment.Permission, Agent: &agent,
	}); err != nil {
		return nil, nil, err
	}
	if output.resolved != "" {
		sibling, err := resolveToolFile(directory, root, siblingVideoPath(attachment.Requested, 1))
		if err != nil {
			return nil, nil, err
		}
		scopes := slices.Clone(output.external)
		for _, scope := range sibling.external {
			if !slices.Contains(scopes, scope) {
				scopes = append(scopes, scope)
			}
		}
		if err := tools.authorizeExternalFiles(ctx, row.ID, scopes, &attachment.Permission, &agent); err != nil {
			return nil, nil, err
		}
		save := output.resources
		if err := tools.authorizeWrite(ctx, row.ID, permissionInput{
			Action: "edit", Resources: save, Save: &save, Source: &attachment.Permission, Agent: &agent,
		}); err != nil {
			return nil, nil, err
		}
	}
	request, err := tools.videoInput(ctx, row.ID, directory, *attachment, input)
	if err != nil {
		return nil, nil, err
	}
	client, err := tools.videos.provider.ResolveVideo(ctx, directory, model)
	if err != nil {
		return nil, nil, shellToolFault("Unable to generate video: %v", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	token, err := tools.videos.submitVideo(client, request)
	if err != nil {
		return nil, nil, shellToolFault("Unable to generate video: %v", err)
	}
	job, err := tools.videos.recordVideo(model, token, directory, row.ID, attachment)
	if err != nil {
		return nil, nil, err
	}
	turn.runtime.publishJob(job.info(), job.location)
	return videoToolResult(job, ref, input.Model == "")
}

func selectVideoModel(models []session.V2ModelRef, preferred session.V2ModelRef, chatProvider, requested string) (session.V2ModelRef, error) {
	if requested != "" {
		ref, ok := commandModel(requested)
		if !ok {
			return session.V2ModelRef{}, shellToolFault("Invalid model %q. Use \"providerID/modelID\".", requested)
		}
		for _, model := range models {
			if model.ID == ref.ID && model.ProviderID == ref.ProviderID {
				return model, nil
			}
		}
		return session.V2ModelRef{}, shellToolFault("Model %q is not an available video model. Use the models tool with type: \"video\" to see what is available.", ref.ProviderID+"/"+ref.ID)
	}
	if len(models) == 0 {
		return session.V2ModelRef{}, shellToolFault("No video model is available.")
	}
	automatic := models[0]
	for _, model := range models {
		if model.ProviderID == chatProvider && automatic.ProviderID != chatProvider {
			automatic = model
		}
		if model.ID == preferred.ID && model.ProviderID == preferred.ProviderID {
			return model, nil
		}
	}
	return automatic, nil
}

func (tools *promptTools) videoInput(ctx context.Context, sessionID, directory string, target videoAttachment, input videoToolInput) (video.Input, error) {
	request := video.Input{Prompt: input.Prompt, Duration: input.Duration, Aspect: input.Aspect, Resolution: input.Resolution, Sound: input.Sound}
	for _, frame := range []struct {
		path string
		file **video.File
	}{{input.Start, &request.Start}, {input.End, &request.End}} {
		if frame.path == "" {
			continue
		}
		file, err := tools.videoInputFile(ctx, sessionID, directory, target, frame.path, true)
		if err != nil {
			return video.Input{}, err
		}
		*frame.file = &file
	}
	for _, path := range input.References {
		file, err := tools.videoInputFile(ctx, sessionID, directory, target, path, false)
		if err != nil {
			return video.Input{}, err
		}
		request.References = append(request.References, file)
	}
	return request, nil
}

func (tools *promptTools) videoInputFile(ctx context.Context, sessionID, directory string, target videoAttachment, path string, frame bool) (video.File, error) {
	permission := permissionInput{Source: &target.Permission, Agent: &target.Agent}
	if address, err := url.Parse(path); err == nil && (strings.EqualFold(address.Scheme, "http") || strings.EqualFold(address.Scheme, "https")) && address.Host != "" {
		permission.Action, permission.Resources = "webfetch", []string{path}
		permission.Metadata = map[string]any{"url": path}
		if err := tools.authorizeWrite(ctx, sessionID, permission); err != nil {
			return video.File{}, err
		}
		mimeType, _, _ := mime.ParseMediaType(mime.TypeByExtension(strings.ToLower(filepath.Ext(address.Path))))
		return validatedVideoFile(path, video.File{URL: path, MIME: mimeType}, frame)
	}
	data, err := tools.readMediaFile(ctx, sessionID, directory, target.ProjectRoot, path, "video", videoToolInputLimit, permission)
	if err != nil {
		return video.File{}, err
	}
	asset, err := validatedVideoFile(path, video.File{MIME: media.DetectType(data)}, frame)
	if err == nil {
		asset.Data = base64.StdEncoding.EncodeToString(data)
	}
	return asset, err
}

func validatedVideoFile(path string, file video.File, frame bool) (video.File, error) {
	kind, _, _ := strings.Cut(file.MIME, "/")
	if file.URL != "" && kind == "" {
		return file, nil
	}
	if frame && kind != "image" {
		return video.File{}, shellToolFault("%s must be image.", path)
	}
	if kind != "image" && kind != "video" && kind != "audio" {
		return video.File{}, shellToolFault("%s is not a supported image, video or audio file.", path)
	}
	return file, nil
}

func videoToolResult(job pendingVideo, ref string, automatic bool) ([]json.RawMessage, map[string]any, error) {
	start := fmt.Sprintf("Video job %s started in the background", job.id)
	if automatic {
		start += " with " + ref
	}
	content, err := shellTextContent([]string{strings.Join([]string{
		start + ". It will be saved to " + job.attachment.Path + "; if the model returns more than one video, the others are saved next to it with -1, -2, … added to the name.",
		"You will be notified automatically when it finishes or fails. Videos usually take a few minutes.",
		"DO NOT sleep, poll, check whether the file exists, or request the same video again while it runs.",
		"Work on other tasks, or briefly tell the user what you started and end your response.",
	}, "\n")})
	return content, map[string]any{"path": job.attachment.Path, "model": ref, "jobID": job.id, "truncated": false}, err
}
