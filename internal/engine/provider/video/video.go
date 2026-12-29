// Package video adapts the queued video workflows in OpenCode's native providers.
package video

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/engine/provider/mediahttp"
	"github.com/rotemmiz/opcode42/internal/engine/provider/openai"
)

// Protocol selects a provider's video wire format.
type Protocol string

// Native video protocol formats.
const (
	OpenRouter Protocol = "openrouter"
	XAI        Protocol = "xai"
	Seedance   Protocol = "seedance"
	MiniMax    Protocol = "minimax"
	Google     Protocol = "google"
)

type spec struct {
	name     string
	start    string
	status   string
	token    string
	complete string
}

func (protocol Protocol) spec() spec {
	switch protocol {
	case OpenRouter:
		return spec{"OpenRouter Video", "/videos", "/videos", "id", "completed"}
	case XAI:
		return spec{"xAI Video", "/videos/generations", "/videos", "request_id", "done"}
	case Seedance:
		return spec{"Seedance Video", "/contents/generations/tasks", "/contents/generations/tasks", "id", "succeeded"}
	case MiniMax:
		return spec{"MiniMax Video", "/v2/video_generation", "/v2/query/video_generation", "task_id", "succeeded"}
	case Google:
		return spec{"Google Interactions Video", "/interactions", "/interactions", "id", "completed"}
	default:
		panic("invalid video provider protocol")
	}
}

// Client uses the selected model's existing HTTP transport and configuration.
type Client struct {
	HTTP              *openai.Client
	Model             string
	Protocol          Protocol
	Native            map[string]any
	Body              map[string]any
	Query             url.Values
	MissingCredential string
}

// Submit sends exactly one paid request. Its token is private to the provider.
func (client Client) Submit(ctx context.Context, input Input) (string, error) {
	path, payload, err := client.request(input)
	if err != nil {
		return "", err
	}
	if client.MissingCredential != "" {
		return "", llm.ProviderHTTPError{Code: "authentication_error", Message: client.MissingCredential + " is not set", NoRetry: true}
	}
	response, err := client.HTTP.PostJSON(ctx, client.withQuery(path), payload)
	if err != nil {
		return "", err
	}
	var data map[string]json.RawMessage
	spec := client.Protocol.spec()
	var token string
	if json.Unmarshal(response, &data) != nil || json.Unmarshal(data[spec.token], &token) != nil || token == "" {
		return "", invalidOutput(spec.name + " returned no job ID")
	}
	return token, nil
}

func (client Client) withQuery(path string) string {
	if len(client.Query) == 0 {
		return path
	}
	return path + "?" + client.Query.Encode()
}

type providerJob struct {
	Status  string       `json:"status"`
	Task    *providerJob `json:"task"`
	URLs    []string     `json:"unsigned_urls"`
	Expires float64      `json:"expires_at"`
	Updated float64      `json:"updated_at"`
	Video   struct {
		URL       string `json:"url"`
		Moderated *bool  `json:"respect_moderation"`
	} `json:"video"`
	Content struct {
		URL      string `json:"url"`
		VideoURL string `json:"video_url"`
	} `json:"content"`
	Steps []struct {
		Type    string `json:"type"`
		Content []struct {
			Type string `json:"type"`
			Data string `json:"data"`
			URI  string `json:"uri"`
		} `json:"content"`
	} `json:"steps"`
}

func jobPathSegment(token string) string {
	segment := url.PathEscape(token)
	if token == "." || token == ".." {
		segment = strings.ReplaceAll(token, ".", "%2E")
	}
	return segment
}

func (client Client) readJob(ctx context.Context, token string) (*providerJob, error) {
	path := client.Protocol.spec().status + "/" + jobPathSegment(token)
	raw, err := client.HTTP.CallJSON(ctx, http.MethodGet, client.withQuery(path))
	if err != nil {
		return nil, err
	}
	job := &providerJob{}
	if err := json.Unmarshal(raw, job); err != nil {
		return nil, invalidOutput(client.Protocol.spec().name + " returned an invalid job")
	}
	if client.Protocol == MiniMax && job.Task != nil {
		job = job.Task
	}
	if client.Protocol != MiniMax && job.Status == "" {
		return nil, invalidOutput(client.Protocol.spec().name + " returned no job status")
	}
	return job, nil
}

// State represents a job still running, completed, or the reason it ended.
type State string

// Public video states and terminal reasons.
const (
	Running   State = "running"
	Completed State = "completed"
	Failed    State = "failed"
	Cancelled State = "cancelled"
	Expired   State = "expired"
)

func (client Client) state(status string) State {
	switch {
	case status == client.Protocol.spec().complete || (client.Protocol == Google && status == "incomplete"):
		return Completed
	case status == "failed":
		return Failed
	case status == "cancelled" && client.Protocol != XAI:
		return Cancelled
	case status == "expired" && (client.Protocol == OpenRouter || client.Protocol == XAI || client.Protocol == Seedance):
		return Expired
	default:
		return Running
	}
}

// Status checks one provider job without downloading its results.
func (client Client) Status(ctx context.Context, token string) (State, error) {
	job, err := client.readJob(ctx, token)
	if err != nil {
		return Running, err
	}
	return client.state(job.Status), nil
}

// Asset refers to a downloadable URL or inline base64 returned by the provider.
type Asset struct {
	url     string
	data    string
	expires float64
}

// Cancel asks the provider to stop a queued job when its protocol offers cancellation.
func (client Client) Cancel(ctx context.Context, token string) error {
	spec := client.Protocol.spec()
	segment := jobPathSegment(token)
	method, path := http.MethodDelete, spec.start+"/"+segment
	switch client.Protocol {
	case Google:
		method, path = http.MethodPost, spec.status+"/"+segment+"/cancel"
	case Seedance, MiniMax:
	default:
		return nil
	}
	_, err := client.HTTP.CallJSON(ctx, method, client.withQuery(path))
	return err
}

// Result reads the completed provider record again to get fresh result URLs.
func (client Client) Result(ctx context.Context, token string) ([]Asset, error) {
	job, err := client.readJob(ctx, token)
	if err != nil {
		return nil, err
	}
	spec := client.Protocol.spec()
	if state := client.state(job.Status); state != Completed {
		return nil, invalidOutput(fmt.Sprintf("%s job %s is %s", spec.name, token, state))
	}
	switch client.Protocol {
	case OpenRouter:
		if len(job.URLs) != 0 {
			assets := make([]Asset, 0, len(job.URLs))
			for _, raw := range job.URLs {
				assets = append(assets, Asset{url: raw, expires: job.Expires})
			}
			return assets, nil
		}
	case XAI:
		if job.Video.URL != "" {
			return []Asset{{url: job.Video.URL}}, nil
		}
		if job.Video.Moderated != nil && !*job.Video.Moderated {
			return nil, invalidOutput(spec.name + " withheld the video for moderation")
		}
	case Seedance:
		if job.Content.VideoURL != "" {
			expires := job.Updated
			if expires == 0 {
				expires = float64(time.Now().Unix())
			}
			return []Asset{{url: job.Content.VideoURL, expires: expires + float64((24*time.Hour)/time.Second)}}, nil
		}
	case MiniMax:
		if job.Content.URL != "" {
			return []Asset{{url: job.Content.URL}}, nil
		}
	case Google:
		return googleAssets(job)
	}
	return nil, invalidOutput(spec.name + " completed without a video URL")
}

func googleAssets(job *providerJob) ([]Asset, error) {
	var files []Asset
	for _, step := range job.Steps {
		if step.Type != "model_output" {
			continue
		}
		for _, content := range step.Content {
			if content.Type != "video" {
				continue
			}
			switch {
			case content.Data != "":
				data := strings.TrimRight(content.Data, "=")
				files = append(files, Asset{data: data})
			case content.URI != "":
				return nil, invalidOutput("Google Interactions Video returned a video reference without inline bytes")
			default:
				return nil, invalidOutput("Google Interactions Video returned a video without data or a URI")
			}
		}
	}
	if len(files) == 0 {
		return nil, invalidOutput("Google Interactions Video " + job.Status + " without a video")
	}
	return files, nil
}

func invalidOutput(message string) error {
	return llm.ProviderHTTPError{Status: http.StatusOK, Message: message, NoRetry: true}
}

// Open streams the asset. Provider credentials are used only for OpenRouter's
// own origin, since that protocol protects the content URLs with its API key.
func (client Client) Open(ctx context.Context, asset Asset) (io.ReadCloser, error) {
	if asset.data != "" {
		return io.NopCloser(base64.NewDecoder(base64.RawStdEncoding, strings.NewReader(asset.data))), nil
	}
	if asset.expires > 0 && asset.expires <= float64(time.Now().Unix()) {
		return nil, invalidOutput("The provider's video URL has expired")
	}
	var headers http.Header
	if client.Protocol == OpenRouter {
		headers = http.Header{}
		if client.HTTP.APIKey != "" {
			headers.Set("Authorization", "Bearer "+client.HTTP.APIKey)
		}
		for key, value := range client.HTTP.Headers {
			headers.Set(key, value)
		}
	}
	downloads, err := mediahttp.NewClient(client.HTTP.BaseURL, headers)
	if err != nil {
		return nil, err
	}
	resp, err := mediahttp.Open(ctx, downloads, asset.url)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}
