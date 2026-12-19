package serverv2

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/engine/provider/imagegen"
	"github.com/rotemmiz/opcode42/internal/engine/provider/mediahttp"
	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/media"
	"github.com/rotemmiz/opcode42/internal/v2shell"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

const imageToolName = "generate_image"
const imageReferenceLimit = 20 << 20

var imageExtensions = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp", "image/gif": ".gif"}

func imageExtension(data []byte) string {
	if ext := imageExtensions[media.DetectType(data)]; ext != "" {
		return ext
	}
	return ".png"
}

func imageStem(path string) string {
	ext := filepath.Ext(path)
	if ext == filepath.Base(path) {
		return path
	}
	return strings.TrimSuffix(path, ext)
}

type imageTarget struct {
	project   string
	requested string
	initial   string
	path      string
	agent     string
	source    permissionSource
}

func imageToolDefinition() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name: imageToolName,
		Description: "Create or edit one image at the user's request. Pass source images in order when editing. " +
			"The job runs in the background and reports the saved file path to the session.",
		InputSchema: map[string]any{
			"type": "object", "required": []string{"prompt"}, "additionalProperties": false,
			"properties": map[string]any{
				"prompt": map[string]any{"type": "string", "minLength": 1, "description": "What to create or change"},
				"images": map[string]any{"type": "array", "minItems": 1, "maxItems": 8,
					"items": map[string]any{"type": "string", "minLength": 1}, "description": "Reference image paths or HTTP(S) URLs"},
				"model": map[string]string{"type": "string", "description": "Explicit providerID/modelID or providerID/modelID#variant"},
				"path":  map[string]string{"type": "string", "description": "Destination path. The saved extension follows the image format"},
			},
		},
	}
}

func (tools *promptTools) generateImage(ctx context.Context, turn promptExecution, messageID, agent string, span *assistantSpan) (
	[]json.RawMessage, map[string]any, error,
) {
	var input struct {
		Prompt string   `json:"prompt"`
		Images []string `json:"images"`
		Model  string   `json:"model"`
		Path   string   `json:"path"`
	}
	if err := json.Unmarshal(span.State.Input, &input); err != nil || input.Prompt == "" {
		return nil, nil, shellToolFault("An image prompt is required")
	}
	if input.Images != nil && (len(input.Images) < 1 || len(input.Images) > 8 || slices.Contains(input.Images, "")) {
		return nil, nil, shellToolFault("Provide between one and eight image paths or URLs")
	}
	directory := worktree.Resolve(resolveLocationPath(turn.runtime.writer.cwd, turn.directory()))
	model, note, err := tools.images.provider.SessionImageModel(ctx, directory, turn.row.ProviderID, input.Model, len(input.Images) > 0)
	if err != nil {
		return nil, nil, shellToolFault("%v", err)
	}
	ref := model.ProviderID + "/" + model.ID
	if model.Variant != nil {
		ref += "#" + *model.Variant
	}
	target := imageTarget{project: worktree.Root(directory), agent: agent, source: permissionSource{Type: "tool", MessageID: messageID, ID: span.ID}}
	if target.project == string(filepath.Separator) {
		target.project = directory
	}
	sessionID := turn.row.ID
	permission := permissionInput{Action: imageToolName, Resources: []string{ref}, Source: &target.source, Agent: &agent}
	save := []string{"*"}
	permission.Save = &save
	_ = json.Unmarshal(span.State.Input, &permission.Metadata)
	permission.Metadata["model"] = ref
	if err := tools.authorizeWrite(ctx, sessionID, permission); err != nil {
		return nil, nil, err
	}
	jobID := id.Ascending("image")
	stem := filepath.Join(turn.runtime.temporaryDir, "images", sessionID, jobID)
	if input.Path != "" {
		target.requested = resolveLocationPath(directory, input.Path)
		resolved, err := resolveToolFile(directory, target.project, target.requested)
		if err != nil {
			return nil, nil, err
		}
		target.initial = resolved.resolved
		stem = imageStem(target.initial)
		png, err := resolveToolFile(directory, target.project, stem+".png")
		if err != nil {
			return nil, nil, err
		}
		scopes := slices.Clone(resolved.external)
		for _, scope := range png.external {
			if !slices.Contains(scopes, scope) {
				scopes = append(scopes, scope)
			}
		}
		if err := tools.authorizeExternalFiles(ctx, sessionID, scopes, &target.source, &agent); err != nil {
			return nil, nil, err
		}
		if err := tools.authorizeWrite(ctx, sessionID, permissionInput{Action: "edit", Resources: resolved.resources,
			Save: &resolved.resources, Source: &target.source, Agent: &agent}); err != nil {
			return nil, nil, err
		}
	}
	one := 1
	request := imagegen.Input{Prompt: input.Prompt, Count: &one}
	for _, source := range input.Images {
		file, err := tools.imageReference(ctx, sessionID, directory, target, source)
		if err != nil {
			return nil, nil, err
		}
		request.Images = append(request.Images, file)
	}
	client, err := tools.images.provider.ResolveImage(ctx, directory, model)
	if err != nil {
		return nil, nil, shellToolFault("Unable to generate image: %v", err)
	}
	job := imageJob{
		info: jobInfo{Kind: "image", ID: jobID, SessionID: sessionID, Status: "running", Title: input.Prompt, Path: stem,
			Model: ref, Time: v2shell.Times{Started: time.Now().UnixMilli()}},
		receipt: id.Ascending(id.Message), directory: directory, owner: currentListenerOwner(),
	}
	if err := tools.images.launch(ctx, turn, job, target, client, request); err != nil {
		return nil, nil, err
	}
	content, err := shellTextContent([]string{fmt.Sprintf(
		"Image job %s started in the background with %s. It will be saved as %s with the extension of its real format (.png, .jpg, .webp or .gif); the notice gives the exact path.%s\n"+
			"You will be notified automatically when it finishes or fails.\n"+
			"DO NOT sleep, poll, check whether the file exists, or request the same image again while it runs.\n"+
			"Work on other tasks, or briefly tell the user what you started and end your response.", jobID, ref, stem, note)})
	return content, map[string]any{"path": stem, "model": ref, "jobID": jobID, "truncated": false}, err
}

func (tools *promptTools) imageReference(ctx context.Context, sessionID, directory string, target imageTarget,
	source string,
) (imagegen.InputFile, error) {
	permission := permissionInput{Source: &target.source, Agent: &target.agent}
	var data []byte
	var err error
	if address, parseErr := url.Parse(source); parseErr == nil && address.Host != "" &&
		(address.Scheme == "http" || address.Scheme == "https") {
		permission.Action, permission.Resources = "webfetch", []string{source}
		permission.Metadata = map[string]any{"url": source}
		if err := tools.authorizeWrite(ctx, sessionID, permission); err != nil {
			return imagegen.InputFile{}, err
		}
		client, err := mediahttp.NewClient(source, nil)
		if err != nil {
			return imagegen.InputFile{}, err
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		response, err := mediahttp.Open(ctx, client, source)
		if err != nil {
			return imagegen.InputFile{}, err
		}
		defer func() { _ = response.Body.Close() }()
		data, err = readMediaBytes(response.Body, source, imageReferenceLimit)
		if err != nil {
			return imagegen.InputFile{}, err
		}
	} else {
		data, err = tools.readMediaFile(ctx, sessionID, directory, target.project, source, "image", imageReferenceLimit, permission)
		if err != nil {
			return imagegen.InputFile{}, err
		}
	}
	kind := media.DetectType(data)
	if imageExtensions[kind] == "" {
		return imagegen.InputFile{}, shellToolFault("%s is not a PNG, JPEG, WebP or GIF image.", source)
	}
	return imagegen.InputFile{Data: base64.StdEncoding.EncodeToString(data), MIME: kind}, nil
}

func (tools *promptTools) prepareImageSave(ctx context.Context, sessionID, directory string, target imageTarget, data []byte) (func() error, func(), error) {
	requested := target.requested
	if requested == "" {
		requested = target.path
	} else if target.path != target.initial {
		requested = imageStem(requested) + filepath.Ext(target.path)
	}
	resolved, err := resolveToolFile(directory, target.project, requested)
	if err != nil || resolved.resolved != target.path {
		return nil, nil, errors.New("image output path changed after authorization")
	}
	root, name, err := openWriteParent(target.path)
	if err != nil {
		return nil, nil, err
	}
	closeFile := func() { _ = root.Close() }
	before, err := readWritePreimage(root, name)
	if err != nil {
		return nil, closeFile, err
	}
	if target.requested != "" {
		row, err := tools.images.prompts.writer.sessions.GetV2(ctx, sessionID)
		if err != nil {
			return nil, closeFile, err
		}
		permission := permissionInput{Source: &target.source, Agent: &target.agent}
		for _, rule := range []struct {
			action    string
			resources []string
		}{{"external_directory", resolved.external}, {"edit", resolved.resources}} {
			if len(rule.resources) == 0 {
				continue
			}
			permission.Action, permission.Resources, permission.Save = rule.action, rule.resources, &rule.resources
			if rule.action == "edit" && target.path != target.initial && before.info != nil {
				if err := tools.authorizeWrite(ctx, sessionID, permission); err != nil {
					return nil, closeFile, err
				}
				continue
			}
			decision, _, _, err := tools.permissions.evaluate(ctx, row, permission)
			if err != nil {
				return nil, closeFile, err
			}
			if decision.Effect == permissionDeny {
				return nil, closeFile, shellToolFault("Write permission denied")
			}
		}
	}
	return func() error {
		return installFile(root, name, bytes.NewReader(data), before, true, func() error {
			resolved, err := shellPermissionPath("", requested)
			if err != nil || resolved != target.path || !writeRootUnchanged(root) {
				return errors.New("image output path changed after authorization")
			}
			return nil
		})
	}, closeFile, nil
}
