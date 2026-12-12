package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Completion is the text and usage from one buffered request.
type Completion struct {
	Text     string
	Reason   string
	Usage    TokenUsage
	HasUsage bool
}

// ProviderHTTPError preserves the status and retry hint of a failed completion.
type ProviderHTTPError struct {
	Status     int
	Code       string
	Message    string
	Body       string
	NoRetry    bool
	RetryAfter time.Duration
}

func (failure ProviderHTTPError) Error() string { return failure.Message }

// CollectCompletion buffers a provider stream without dispatching tools.
func CollectCompletion(ctx context.Context, provider Provider, request *Request, onDelta func(string) error) (Completion, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := provider.Stream(ctx, request)
	if err != nil {
		return Completion{}, err
	}
	var text strings.Builder
	var completion Completion
	var finished bool
	for event := range stream {
		switch event.Type {
		case EventTextDelta:
			text.WriteString(event.Text)
			if onDelta != nil {
				if err := onDelta(event.Text); err != nil {
					return Completion{}, err
				}
			}
		case EventStepFinish:
			finished = true
			completion.Reason = event.Reason
			if event.Usage != nil {
				completion.Usage = *event.Usage
				completion.HasUsage = true
			}
		case EventProviderError:
			return Completion{}, ProviderFailure(event)
		}
	}
	if err := ctx.Err(); err != nil {
		return Completion{}, err
	}
	if !finished {
		return Completion{}, errors.New("provider stream ended before completion")
	}
	completion.Text = text.String()
	return completion, nil
}

// ProviderFailure decodes the status and error envelope from a stream event.
func ProviderFailure(event Event) ProviderHTTPError {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Code    string `json:"code"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(event.Message), &envelope)
	message := envelope.Error.Message
	if message == "" {
		message = strings.TrimSpace(event.Message)
	}
	if message == "" {
		message = http.StatusText(event.StatusCode)
	}
	if message == "" {
		message = "provider stream failed"
	}
	code := envelope.Error.Code
	if code == "" {
		code = envelope.Error.Type
	}
	return ProviderHTTPError{Status: event.StatusCode, Code: code, Message: message, Body: event.Message,
		RetryAfter: event.RetryAfter, NoRetry: event.NoRetry}
}

// HTTPRetryAfter parses the standard retry hint with the pinned upper bound.
func HTTPRetryAfter(raw string) time.Duration {
	const limit = 15 * time.Minute
	if seconds, err := strconv.ParseUint(raw, 10, 64); err == nil {
		return time.Duration(min(seconds, uint64(limit/time.Second))) * time.Second
	}
	if date, err := http.ParseTime(raw); err == nil {
		return max(0, min(time.Until(date), limit))
	}
	return 0
}
