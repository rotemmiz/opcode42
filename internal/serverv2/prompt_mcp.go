package serverv2

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
)

var locationInteractionCancelled = promptFault{Type: "aborted", Message: "Interaction cancelled because the location shut down"}

func (tools *promptTools) executeMCP(ctx context.Context, turn promptExecution, scope *mcpLocation, messageID, agent string, span *assistantSpan) ([]json.RawMessage, map[string]any, error) {
	unavailable := promptFault{Type: "tool.execution", Message: fmt.Sprintf("Tool %q is unavailable", span.Name)}
	if scope == nil {
		return nil, nil, unavailable
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(scope.ctx, cancel)
	defer stop()
	available := scope.manager.HasTool(ctx, span.Name)
	if cause := context.Cause(scope.ctx); cause != nil {
		return nil, nil, cause
	}
	if !available {
		return nil, nil, unavailable
	}
	var input map[string]any
	if err := json.Unmarshal(span.State.Input, &input); err != nil {
		return nil, nil, promptFault{Type: "tool.execution", Message: "Invalid MCP tool arguments"}
	}
	resources := []string{"*"}
	decision, err := tools.permissions.authorize(ctx, turn.row.ID, permissionInput{
		Action: span.Name, Resources: resources, Save: &resources, Metadata: map[string]any{"input": input}, Agent: &agent,
		Source: &permissionSource{Type: "tool", MessageID: messageID, ID: span.ID},
	})
	if cause := context.Cause(scope.ctx); cause != nil {
		return nil, nil, cause
	}
	if err != nil {
		return nil, nil, err
	}
	if decision.Effect != permissionAllow {
		message := decision.Message
		if message == "" {
			message = "MCP tool permission denied"
		}
		return nil, nil, promptFault{Type: "tool.execution", Message: message}
	}
	result, found, err := scope.manager.CallToolResult(ctx, span.Name, input)
	if cause := context.Cause(scope.ctx); cause != nil && (err != nil || !found) {
		return nil, nil, cause
	}
	if err != nil {
		return nil, nil, promptFault{Type: "tool.execution", Message: err.Error()}
	}
	if !found || result == nil {
		return nil, nil, unavailable
	}
	if result.IsError {
		var details []string
		for _, part := range result.Content {
			if text, ok := part.(mcp.TextContent); ok {
				details = append(details, text.Text)
			}
		}
		message := strings.Join(details, "\n")
		if message == "" {
			message = "MCP tool returned an error"
		}
		return nil, nil, promptFault{Type: "tool.execution", Message: message}
	}
	content, err := mcpToolContent(result)
	return content, map[string]any{"truncated": false}, err
}

func mcpToolContent(result *mcp.CallToolResult) ([]json.RawMessage, error) {
	content := make([]json.RawMessage, 0, len(result.Content))
	for _, part := range result.Content {
		var value map[string]string
		switch item := part.(type) {
		case mcp.TextContent:
			value = map[string]string{"type": "text", "text": item.Text}
		case mcp.ImageContent:
			value = mcpFileContent(item.Data, item.MIMEType)
		case mcp.AudioContent:
			value = mcpFileContent(item.Data, item.MIMEType)
		case mcp.ResourceLink:
			value = map[string]string{"type": "text", "text": item.URI}
		case mcp.EmbeddedResource:
			switch resource := item.Resource.(type) {
			case mcp.TextResourceContents:
				value = map[string]string{"type": "text", "text": resource.Text}
			case mcp.BlobResourceContents:
				value = mcpFileContent(resource.Blob, resource.MIMEType)
			}
		}
		if value == nil {
			continue
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		content = append(content, encoded)
	}
	if len(content) == 0 {
		text := ""
		if result.StructuredContent != nil {
			encoded, err := json.Marshal(result.StructuredContent)
			if err != nil {
				return nil, err
			}
			text = string(encoded)
		}
		return shellTextContent([]string{text})
	}
	return content, nil
}

func mcpFileContent(data, mime string) map[string]string {
	if mime == "" {
		mime = "application/octet-stream"
	}
	return map[string]string{"type": "file", "mime": mime, "uri": "data:" + mime + ";base64," + data}
}
