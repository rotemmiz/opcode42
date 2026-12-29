// Package imagegen adapts buffered image requests and results across native providers.
package imagegen

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"mime/multipart"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/engine/provider/openai"
)

// InputFile contains a base64-encoded reference image.
type InputFile struct {
	Data string `json:"data"`
	MIME string `json:"mime"`
}

// Input holds the shared V2 image generation fields.
type Input struct {
	Prompt     string      `json:"prompt"`
	Images     []InputFile `json:"images"`
	Count      *int        `json:"n"`
	Aspect     string      `json:"aspect"`
	Resolution string      `json:"resolution"`
}

type outputFile struct {
	Type string `json:"type"`
	Data string `json:"data"`
	MIME string `json:"mime"`
}

// Result is the stateless image data and optional provider metadata.
type Result struct {
	Images []outputFile              `json:"images"`
	Tokens map[string]float64        `json:"tokens,omitempty"`
	Native map[string]map[string]any `json:"native,omitempty"`
}

// Protocol selects the wire format served by a native image model.
type Protocol string

// Protocols used by OpenCode's image provider packages.
const (
	OpenAI     Protocol = "openai"
	OpenRouter Protocol = "openrouter"
	Vercel     Protocol = "vercel"
	XAI        Protocol = "xai"
	Google     Protocol = "google"
	ZAI        Protocol = "zai"
	Alibaba    Protocol = "alibaba"
	MiniMax    Protocol = "minimax"
	Meta       Protocol = "meta"
	WorkersAI  Protocol = "cloudflare-workers-ai"
)

// Client shares the provider's authenticated transport and the selected image model settings.
type Client struct {
	HTTP        *openai.Client
	Protocol    Protocol
	Model       string
	MetadataKey string
	Native      map[string]any
	Body        map[string]any
	Query       url.Values
	JSONEdits   bool
	AuthMissing bool
}

// InvalidInput describes an image request the selected provider cannot send.
type InvalidInput string

func (err InvalidInput) Error() string { return string(err) }

// Generation keeps the provider response separate from asset downloads so a
// failed download cannot repeat paid generation.
type Generation struct {
	files  []imageAsset
	tokens map[string]float64
	native map[string]map[string]any
}

type imageAsset struct {
	data []byte
	mime string
	url  string
}

type imageRequest struct {
	path   string
	fields map[string]any
	forms  []upload
}

type upload struct {
	field, name string
	file        InputFile
}

// Generate sends one provider call and decodes its image references.
func (client Client) Generate(ctx context.Context, input Input) (Generation, error) {
	if input.shaped() {
		ratio, pixels := input.ratio(), input.pixels()
		if ratio <= 0 || math.IsNaN(ratio) || math.IsInf(ratio, 0) || math.IsInf(pixels, 0) {
			return Generation{}, InvalidInput("Invalid image aspect or resolution")
		}
	}
	request, err := client.request(input)
	if err != nil {
		return Generation{}, err
	}
	if client.AuthMissing {
		return Generation{}, llm.ProviderHTTPError{Code: "authentication_error", Message: "Missing auth credential: apiKey", NoRetry: true}
	}
	payload, mediaType, err := request.encode()
	if err != nil {
		return Generation{}, err
	}
	if len(client.Query) > 0 {
		request.path += "?" + client.Query.Encode()
	}
	result, resultType, err := client.HTTP.PostMedia(ctx, request.path, mediaType, payload)
	if err != nil {
		return Generation{}, err
	}
	return client.decode(result, resultType, request.fields)
}

func (request imageRequest) encode() ([]byte, string, error) {
	if request.forms == nil {
		result, err := json.Marshal(request.fields)
		return result, "application/json", err
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for key, value := range request.fields {
		text, ok := value.(string)
		if !ok {
			raw, err := json.Marshal(value)
			if err != nil {
				return nil, "", err
			}
			text = string(raw)
		}
		if err := form.WriteField(key, text); err != nil {
			return nil, "", err
		}
	}
	for _, item := range request.forms {
		data, err := fromBase64(item.file.Data)
		if err != nil {
			return nil, "", InvalidInput("Image input contains invalid base64 data")
		}
		headers := make(textproto.MIMEHeader)
		headers.Set("Content-Disposition", "form-data; name="+strconv.Quote(item.field)+"; filename="+strconv.Quote(item.name))
		headers.Set("Content-Type", strings.ToLower(item.file.MIME))
		part, err := form.CreatePart(headers)
		if err != nil {
			return nil, "", err
		}
		if _, err := part.Write(data); err != nil {
			return nil, "", err
		}
	}
	err := form.Close()
	return body.Bytes(), form.FormDataContentType(), err
}

func (file InputFile) dataURL() string {
	return "data:" + strings.ToLower(file.MIME) + ";base64," + file.Data
}

func fromBase64(encoded string) ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err == nil {
		return data, nil
	}
	return base64.RawStdEncoding.DecodeString(encoded)
}

func providerOutputError(message string, status int) error {
	return llm.ProviderHTTPError{Message: message, Status: status, NoRetry: true}
}

func number(values map[string]any, key string) (float64, bool) {
	value, ok := values[key].(float64)
	return value, ok
}

func readTokens(usage map[string]any, input, output string) map[string]float64 {
	tokens := map[string]float64{}
	if value, ok := number(usage, input); ok {
		tokens["input"] = value
	}
	if value, ok := number(usage, output); ok {
		tokens["output"] = value
	}
	return tokens
}

func copyFields(target map[string]any, source map[string]any, renamed map[string]string) {
	for key, value := range source {
		if alias, ok := renamed[key]; ok {
			key = alias
		}
		if value != nil {
			target[key] = value
		}
	}
}

func tooManyImages(provider string, count int) InvalidInput {
	return InvalidInput(fmt.Sprintf("%s generates one image per request; call it once per image instead of n=%d", provider, count))
}
