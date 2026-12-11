package serverv2

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	_ "image/gif"  // register GIF validation
	_ "image/jpeg" // register JPEG validation
	_ "image/png"  // register PNG validation
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/resource"
)

const maxPromptFileBytes = 20 << 20

type promptFieldError struct {
	apiError
	Field string `json:"field"`
}

func invalidPromptField(field, message string) *promptFieldError {
	return &promptFieldError{apiError: apiError{Tag: "InvalidRequestError", Message: message}, Field: field}
}

func prepareInboxPayload(directory string, payload map[string]any) *promptFieldError {
	if files, ok := payload["files"].([]any); ok {
		for index, file := range files {
			prepared, invalid := preparePromptFile(file.(map[string]any))
			if invalid != nil {
				return invalid
			}
			files[index] = prepared
		}
	}
	if skills, ok := payload["skills"].([]any); ok {
		if len(skills) == 0 {
			delete(payload, "skills")
		} else if invalid := preparePromptSkills(directory, skills); invalid != nil {
			return invalid
		}
	}
	return nil
}

func preparePromptFile(file map[string]any) (map[string]any, *promptFieldError) {
	raw := file["uri"].(string)
	uri, err := url.Parse(raw)
	if err != nil {
		return nil, invalidPromptField("files", "Unsupported attachment URI: "+raw)
	}
	var data []byte
	var mediaType string
	var source map[string]string
	switch uri.Scheme {
	case "data":
		data, mediaType, err = decodePromptDataURI(raw)
		if err != nil {
			return nil, invalidPromptField("files", "Unable to read attachment: "+raw)
		}
		source = map[string]string{"type": "inline"}
	case "file":
		data, mediaType, err = readPromptFile(uri)
		if err != nil {
			return nil, invalidPromptField("files", "Unable to read attachment: "+raw)
		}
		source = map[string]string{"type": "uri", "uri": raw}
	default:
		return nil, invalidPromptField("files", "Unsupported attachment URI: "+raw)
	}
	if len(data) > maxPromptFileBytes {
		return nil, invalidPromptField("files", "Unable to read attachment: "+raw)
	}
	switch mediaType {
	case "image/gif", "image/jpeg", "image/png":
		if _, _, err := image.DecodeConfig(bytes.NewReader(data)); err != nil {
			name, _ := file["name"].(string)
			if name == "" {
				name = "image"
			}
			return nil, invalidPromptField("files", "Image could not be decoded: "+name)
		}
	}
	attachment := map[string]any{"data": base64.StdEncoding.EncodeToString(data), "mime": mediaType, "source": source}
	if supplied, ok := file["source"]; ok {
		attachment["source"] = supplied
	}
	for _, key := range []string{"name", "description", "mention"} {
		if value, ok := file[key]; ok {
			attachment[key] = value
		}
	}
	return attachment, nil
}

func decodePromptDataURI(raw string) ([]byte, string, error) {
	header, encoded, ok := strings.Cut(raw[len("data:"):], ",")
	if !ok || len(encoded) > maxPromptFileBytes*3 {
		return nil, "", errors.New("invalid data URI")
	}
	value, err := url.PathUnescape(encoded)
	if err != nil {
		return nil, "", err
	}
	data := []byte(value)
	if strings.HasSuffix(header, ";base64") {
		header = strings.TrimSuffix(header, ";base64")
		data, err = base64.StdEncoding.DecodeString(value)
		if err != nil {
			data, err = base64.RawStdEncoding.DecodeString(value)
		}
		if err != nil {
			return nil, "", err
		}
	}
	mediaType, _, err := mime.ParseMediaType(header)
	if err != nil || mediaType == "" {
		mediaType = "text/plain"
	}
	return data, mediaType, nil
}

func readPromptFile(uri *url.URL) ([]byte, string, error) {
	if uri.Host != "" && uri.Host != "localhost" {
		return nil, "", errors.New("attachment file host must be local")
	}
	path := filepath.FromSlash(uri.Path)
	info, err := os.Stat(path)
	if err != nil {
		return nil, "", err
	}
	if !info.Mode().IsRegular() || info.Size() > maxPromptFileBytes {
		return nil, "", errors.New("invalid attachment file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxPromptFileBytes+1))
	if err != nil {
		return nil, "", err
	}
	hint := mime.TypeByExtension(filepath.Ext(path))
	if hint == "" {
		hint = http.DetectContentType(data)
	}
	mediaType, _, err := mime.ParseMediaType(hint)
	if err != nil {
		return nil, "", err
	}
	return data, mediaType, nil
}

func preparePromptSkills(directory string, requested []any) *promptFieldError {
	cfg, err := config.LoadV2(directory)
	if err != nil {
		return invalidPromptField("skills", "Unable to load skills")
	}
	skills := make(map[string]resource.Skill)
	for _, skill := range resource.LoadSkills(directory, cfg) {
		skills[skill.Name] = skill
	}
	for index, entry := range requested {
		item := entry.(map[string]any)
		id := item["id"].(string)
		skill, ok := skills[id]
		if !ok {
			return invalidPromptField("skills", "Skill not found: "+id)
		}
		item["name"] = skill.Name
		item["text"] = skill.Content
		requested[index] = item
	}
	return nil
}
