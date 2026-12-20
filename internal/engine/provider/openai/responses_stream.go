package openai

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

type responsesError struct {
	Type    string `json:"type,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type responsesFrame struct {
	Type      string        `json:"type"`
	Index     int           `json:"output_index"`
	Delta     string        `json:"delta"`
	Arguments string        `json:"arguments"`
	Item      responsesItem `json:"item"`
	Response  struct {
		ID         string          `json:"id"`
		Status     string          `json:"status"`
		Output     []responsesItem `json:"output"`
		Error      *responsesError `json:"error"`
		Usage      *responsesUsage `json:"usage"`
		Incomplete struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
	} `json:"response"`
	Error *responsesError `json:"error"`
	responsesError
}

type responsesItem struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Encrypted string `json:"encrypted_content"`
	Content   []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
}

type responsesUsage struct {
	Input        float64 `json:"input_tokens"`
	Output       float64 `json:"output_tokens"`
	InputDetails struct {
		CacheRead float64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputDetails struct {
		Reasoning float64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func (usage *responsesUsage) tokens() *llm.TokenUsage {
	if usage == nil {
		return nil
	}
	cache, reasoning := usage.InputDetails.CacheRead, usage.OutputDetails.Reasoning
	return &llm.TokenUsage{Input: max(0, usage.Input-cache), Output: max(0, usage.Output-reasoning),
		CacheRead: cache, Reasoning: reasoning}
}

func scanResponses(body io.Reader, consume func(responsesFrame) bool) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	for scanner.Scan() {
		data, ok := sseData(scanner.Text())
		if !ok || data == "" || data == "[DONE]" {
			continue
		}
		var frame responsesFrame
		if err := json.Unmarshal([]byte(data), &frame); err != nil {
			return fmt.Errorf("decode Responses event: %w", err)
		}
		if !consume(frame) {
			return nil
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return errors.New("responses stream ended before completion")
}

func (frame responsesFrame) failure() llm.Event {
	fault := frame.Response.Error
	if fault == nil {
		fault = frame.Error
	}
	if fault == nil {
		fault = &frame.responsesError
	}
	if fault.Message == "" {
		fault.Message = "Responses request failed"
	}
	body, _ := json.Marshal(map[string]*responsesError{"error": fault})
	return llm.Event{Type: llm.EventProviderError, Message: string(body)}
}

func (c *ResponsesClient) consume(ctx context.Context, body io.ReadCloser, ch chan<- llm.Event) {
	defer close(ch)
	defer func() { _ = body.Close() }()
	c.consumeFrames(ctx, ch, func(yield func(responsesFrame) bool) error {
		return scanResponses(body, yield)
	})
}

func (c *ResponsesClient) consumeFrames(ctx context.Context, ch chan<- llm.Event, scan func(func(responsesFrame) bool) error) {
	tools := make(map[int]*toolAccum)
	seenText := make(map[int]bool)
	var toolOrder []int
	var refused bool
	toolDelta := func(index int, item responsesItem, args string) bool {
		delta := toolCallDelta{Index: index, ID: item.CallID}
		delta.Function.Name, delta.Function.Arguments = item.Name, args
		return c.client.handleToolDelta(ctx, ch, delta, tools, &toolOrder)
	}
	completeItem := func(index int, item responsesItem) bool {
		switch item.Type {
		case "function_call":
			args := item.Arguments
			if tool := tools[index]; tool != nil {
				if suffix, ok := strings.CutPrefix(args, tool.args.String()); ok {
					args = suffix
				} else if tool.args.Len() != 0 {
					args = ""
				}
			}
			return toolDelta(index, item, args)
		case "message":
			if seenText[index] {
				return true
			}
			seenText[index] = true
			for _, part := range item.Content {
				if part.Type == "refusal" {
					refused = true
				}
				if part.Text != "" && !emit(ctx, ch, llm.Event{Type: llm.EventTextDelta, Text: part.Text}) {
					return false
				}
			}
		}
		return true
	}
	err := scan(func(frame responsesFrame) bool {
		switch frame.Type {
		case "response.output_text.delta":
			seenText[frame.Index] = true
			return emit(ctx, ch, llm.Event{Type: llm.EventTextDelta, Text: frame.Delta})
		case "response.reasoning_summary_text.delta":
			return emit(ctx, ch, llm.Event{Type: llm.EventReasoningDelta, Text: frame.Delta})
		case "response.refusal.delta":
			refused = true
		case "response.output_item.added":
			if frame.Item.Type == "function_call" {
				return toolDelta(frame.Index, frame.Item, "")
			}
		case "response.function_call_arguments.delta":
			return toolDelta(frame.Index, responsesItem{}, frame.Delta)
		case "response.output_item.done":
			return completeItem(frame.Index, frame.Item)
		case "response.failed", "error":
			emit(ctx, ch, frame.failure())
			return false
		case "response.completed", "response.incomplete":
			for index, item := range frame.Response.Output {
				if !completeItem(index, item) {
					return false
				}
			}
			reason := "stop"
			switch {
			case refused || frame.Response.Incomplete.Reason == "content_filter":
				reason = "content-filter"
			case frame.Type == "response.incomplete":
				reason = "length"
			case len(toolOrder) != 0:
				reason = "tool-calls"
			}
			if !emitToolCalls(ctx, ch, tools, toolOrder, reason == "length") {
				return false
			}
			if emit(ctx, ch, llm.Event{Type: llm.EventStepFinish, Reason: reason, RawReason: frame.Response.Incomplete.Reason,
				Usage: frame.Response.Usage.tokens()}) {
				emit(ctx, ch, llm.Event{Type: llm.EventFinish})
			}
			return false
		}
		return true
	})
	if err != nil {
		emit(ctx, ch, llm.Event{Type: llm.EventProviderError, Message: err.Error()})
	}
}
