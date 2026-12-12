package openai

import (
	"context"
	"errors"
	"net/http"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

// Compact requests provider-native replacement context.
func (c *ResponsesClient) Compact(ctx context.Context, req *llm.Request) (llm.NativeCheckpoint, error) {
	if c.endpointCompaction {
		return c.compactEndpoint(ctx, req)
	}
	checkpoint, usage, err := c.compactTrigger(ctx, req)
	if err != nil {
		return llm.NativeCheckpoint{}, err
	}
	return llm.NativeCheckpoint{
		Messages: []llm.ModelMessage{checkpointMessage(checkpoint)}, RetainLocalUsers: true, Usage: usage,
	}, nil
}

func checkpointMessage(checkpoint llm.CompactionPart) llm.ModelMessage {
	return llm.ModelMessage{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentCompaction, Checkpoint: &checkpoint},
	}}
}

func (c *ResponsesClient) compactTrigger(ctx context.Context, req *llm.Request) (llm.CompactionPart, *llm.TokenUsage, error) {
	body, err := c.build(req)
	if err != nil {
		return llm.CompactionPart{}, nil, err
	}
	body.Input = append(body.Input, map[string]any{"type": "compaction_trigger"})
	resp, err := c.client.post(ctx, "/responses", "text/event-stream", req.Headers, body)
	if err != nil {
		return llm.CompactionPart{}, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return llm.CompactionPart{}, nil, llm.ProviderFailure(responseFailure(resp))
	}
	defer func() { _ = resp.Body.Close() }()

	var checkpoint llm.CompactionPart
	var checkpointIndex int
	var usage *llm.TokenUsage
	var responseID string
	var failure error
	record := func(item responsesItem, index int) {
		if failure != nil || item.Type != "compaction" {
			return
		}
		if item.ID == "" || item.Encrypted == "" {
			failure = errors.New("compaction output is missing its ID or encrypted content")
			return
		}
		if checkpoint.ID != "" && (checkpoint.ID != item.ID || checkpoint.Encrypted != item.Encrypted || checkpointIndex != index) {
			failure = errors.New("compaction response must contain exactly one unchanged checkpoint")
			return
		}
		checkpoint = llm.CompactionPart{Provider: c.providerID, ID: item.ID, Encrypted: item.Encrypted}
		checkpointIndex = index
	}
	err = scanResponses(resp.Body, func(frame responsesFrame) bool {
		if id := frame.Response.ID; id != "" {
			if responseID != "" && id != responseID {
				failure = errors.New("compaction response ID changed during execution")
				return false
			}
			responseID = id
		}
		switch frame.Type {
		case "response.output_item.done":
			record(frame.Item, frame.Index)
		case "response.completed":
			if frame.Response.ID == "" || frame.Response.Status != "" && frame.Response.Status != "completed" {
				failure = errors.New("compaction response did not complete successfully")
				return false
			}
			for index, item := range frame.Response.Output {
				record(item, index)
			}
			if failure == nil && checkpoint.ID == "" {
				failure = errors.New("compaction response is missing its checkpoint")
			}
			usage = frame.Response.Usage.tokens()
			return false
		case "response.failed", "error":
			failure = llm.ProviderFailure(frame.failure())
		case "response.incomplete":
			failure = errors.New("compaction response was incomplete")
		}
		return failure == nil
	})
	err = errors.Join(err, failure)
	var providerFailure llm.ProviderHTTPError
	if err != nil && ctx.Err() == nil && !errors.As(err, &providerFailure) {
		err = llm.ProviderHTTPError{Code: "invalid_output", Message: err.Error(), NoRetry: true}
	}
	return checkpoint, usage, err
}
