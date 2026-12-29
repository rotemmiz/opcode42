package serverv2

import (
	"bytes"
	"context"
	"database/sql"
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

	"github.com/rotemmiz/opcode42/internal/media"
)

const maxPromptFileBytes = 20 << 20

type promptFieldError struct {
	apiError
	Field  string `json:"field,omitempty"`
	Skill  string `json:"skill,omitempty"`
	status int
}

func invalidPromptField(field, message string) *promptFieldError {
	return &promptFieldError{apiError: apiError{Tag: "InvalidRequestError", Message: message}, Field: field, status: http.StatusBadRequest}
}

func (inbox promptInbox) preparePayload(ctx context.Context, directory string, payload map[string]any) *promptFieldError {
	if files, ok := payload["files"].([]any); ok {
		for index, file := range files {
			prepared, invalid := inbox.preparePromptFile(ctx, file.(map[string]any))
			if invalid != nil {
				return invalid
			}
			files[index] = prepared
		}
	}
	if skills, ok := payload["skills"].([]any); ok {
		if len(skills) == 0 {
			delete(payload, "skills")
		} else if invalid := inbox.plugins.config.preparePromptSkills(ctx, directory, skills); invalid != nil {
			return invalid
		}
	}
	return nil
}

func (inbox promptInbox) preparePromptFile(ctx context.Context, file map[string]any) (map[string]any, *promptFieldError) {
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
	case "media":
		hash := strings.TrimPrefix(raw, media.SessionURI)
		if !media.ValidSessionHash(hash) {
			return nil, invalidPromptField("files", "Unsupported attachment URI: "+raw)
		}
		blob, err := inbox.writer.sessions.ReadMediaV2(ctx, hash, true)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, invalidPromptField("files", "Attachment is no longer stored: "+raw)
		}
		if err != nil {
			return nil, invalidPromptField("files", "Unable to read attachment: "+raw)
		}
		data, mediaType = blob.Data, blob.MIME
		source = map[string]string{"type": "inline"}
	default:
		return nil, invalidPromptField("files", "Unsupported attachment URI: "+raw)
	}
	if uri.Scheme != "media" {
		if invalid := validatePromptFile(file, raw, mediaType, data); invalid != nil {
			return nil, invalid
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

func validatePromptFile(file map[string]any, raw, mediaType string, data []byte) *promptFieldError {
	if len(data) > maxPromptFileBytes {
		return invalidPromptField("files", "Unable to read attachment: "+raw)
	}
	switch mediaType {
	case "image/gif", "image/jpeg", "image/png":
		if _, _, err := image.DecodeConfig(bytes.NewReader(data)); err != nil {
			name, _ := file["name"].(string)
			if name == "" {
				name = "image"
			}
			return invalidPromptField("files", "Image could not be decoded: "+name)
		}
	}
	return nil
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
