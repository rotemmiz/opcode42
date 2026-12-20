package imagegen

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/provider/mediahttp"
	"github.com/rotemmiz/opcode42/internal/media"
)

const maxImageBytes = 64 << 20

// Materialize produces the wire result without forwarding provider credentials to asset URLs.
func (client Client) Materialize(ctx context.Context, generated Generation) (Result, error) {
	result := Result{Images: make([]outputFile, 0, len(generated.files)), Tokens: generated.tokens, Native: generated.native}
	downloads, err := mediahttp.NewClient(client.HTTP.BaseURL, nil)
	if err != nil {
		return Result{}, err
	}
	remaining := int64(maxImageBytes)
	for _, file := range generated.files {
		file, err = materializeImage(ctx, downloads, file, remaining)
		if err != nil {
			return Result{}, err
		}
		remaining -= int64(len(file.data))
		mediaType := file.mime
		if mediaType == "" || mediaType == "application/octet-stream" {
			if detected := sniffImage(file.data); detected != "" {
				mediaType = detected
			}
		}
		if mediaType == "" {
			mediaType = "application/octet-stream"
		}
		result.Images = append(result.Images, outputFile{Type: "image", Data: base64.StdEncoding.EncodeToString(file.data), MIME: mediaType})
	}
	return result, nil
}

// FirstImage obtains bytes for a session file without encoding them for the HTTP API.
func (client Client) FirstImage(ctx context.Context, generated Generation) ([]byte, error) {
	if len(generated.files) == 0 {
		return nil, errors.New("provider returned no image")
	}
	downloads, err := mediahttp.NewClient(client.HTTP.BaseURL, nil)
	if err != nil {
		return nil, err
	}
	image, err := materializeImage(ctx, downloads, generated.files[0], maxImageBytes)
	return image.data, err
}

func materializeImage(ctx context.Context, client *http.Client, file imageAsset, limit int64) (imageAsset, error) {
	if file.url != "" {
		var err error
		file, err = fetchImage(ctx, client, file, limit)
		if err != nil {
			return imageAsset{}, err
		}
	}
	if int64(len(file.data)) > limit {
		return imageAsset{}, errors.New("image data exceeds the response limit")
	}
	return file, nil
}

func fetchImage(ctx context.Context, client *http.Client, file imageAsset, limit int64) (imageAsset, error) {
	resp, err := mediahttp.Open(ctx, client, file.url)
	if err != nil {
		return imageAsset{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return imageAsset{}, err
	}
	file.data = data
	if file.mime == "" {
		file.mime = sniffImage(data)
		if file.mime == "" {
			file.mime, _, _ = mime.ParseMediaType(resp.Header.Get("Content-Type"))
		}
	}
	return file, nil
}

func sniffImage(data []byte) string {
	if detected := media.DetectType(data); strings.HasPrefix(detected, "image/") {
		return detected
	}
	if detected := http.DetectContentType(data); strings.HasPrefix(detected, "image/") {
		return detected
	}
	return ""
}
