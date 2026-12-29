package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/catalog"
	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/transcript"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

func (turn promptExecution) summarizeWindow(ctx context.Context, work *compactionRecord, selected v2provider.Selection,
	request llm.Request, window transcript.ContextWindow, keepID, prompt string, buffer any, overflowInput int,
	onDelta func(string) error) (string, error) {
	overhead := compactionTokens(prompt) + compactionTokens(compactionReminder)
	var text string
	err := deliverCompaction(selected, request, window, keepID, buffer, overhead, overflowInput,
		func(request llm.Request, size int) error {
			var err error
			text, err = turn.requestSummary(ctx, work, selected, request, size, prompt, onDelta)
			return err
		})
	return text, err
}

func deliverCompaction(selected v2provider.Selection, request llm.Request, window transcript.ContextWindow,
	keepID string, buffer any, overhead, overflowInput int, send func(llm.Request, int) error) error {
	ceiling, summaryRoom := compactionBudget(selected.Model.Limit, buffer)
	target, fit := ceiling-overhead, ceiling-overhead
	if overhead > 0 {
		fit = max(ceiling, summaryRoom) - overhead
	}
	if overflowInput > 0 {
		target = min(ceiling, overflowInput*85/100) - overhead
		fit = target
	}
	full := request.Messages
	prefix := full
	if index := slices.IndexFunc(full, func(message llm.ModelMessage) bool {
		return keepID != "" && message.SourceID == keepID
	}); index >= 0 {
		prefix = full[:index]
	}
	system := 0
	for _, text := range request.SystemPrompts {
		system += compactionTokens(text)
	}
	tools := compactionToolTokens(request.Tools)
	prefixSize := system + tools + compactionMessageTokens(prefix)
	var fullSize int
	var hasMeasurement bool
	if overhead > 0 && overflowInput == 0 {
		fullSize, hasMeasurement = measuredCompactionPrompt(window, selected, full)
	}
	if !hasMeasurement {
		fullSize = prefixSize + compactionMessageTokens(full[len(prefix):])
	}
	var transcriptText *summaryTranscript
	var rejectedSize int
	round, forceText := 0, overflowInput > 0 && overhead > 0
	for {
		size := fullSize
		flat, atPrefix, usedMeasurement := false, len(prefix) == len(full), hasMeasurement && round == 0
		switch {
		case !forceText && size <= fit:
			request.Messages = full
		case !forceText && prefixSize <= target:
			request.Messages, size, atPrefix, usedMeasurement = prefix, prefixSize, true, false
		default:
			if transcriptText == nil {
				var err error
				transcriptText, err = prepareSummaryTranscript(window, prefix)
				if err != nil {
					return err
				}
			}
			request.Messages = transcriptText.fit(target - system)
			flat = request.Messages != nil
			if request.Messages == nil && round == 0 {
				// The estimate may be high. Let the provider decide if the
				// shortest request which preserves the checkpoint can fit.
				if forceText {
					request.Messages = transcriptText.fit(math.MaxInt - system)
					flat = true
				} else {
					request.Messages = prefix
				}
			}
			if request.Messages == nil {
				return promptFault{Type: "compaction.failed",
					Message: "The compaction request cannot be reduced further without losing the latest exchange or checkpoint"}
			}
			size, atPrefix, usedMeasurement = system+compactionMessageTokens(request.Messages), !flat, false
			if !flat {
				size += tools
			}
		}
		shaped := request
		if flat {
			shaped.Tools = nil
		}
		err := send(shaped, size)
		if err == nil {
			return nil
		}
		failure, overflow, oversized := compactionSizeError(err)
		switch {
		case oversized && !flat:
			forceText = true
			continue
		case !oversized && !overflow:
			return err
		}
		scales := [...]int{85, 70, 50, 35}
		if round >= len(scales) {
			return promptFault{Type: "provider.invalid-request", Message: failure.Message, Status: failure.Status,
				Response: &promptFaultResponse{Body: failure.Body}}
		}
		if round == 0 {
			rejectedSize = size + overhead
		}
		// Once we are down to the prefix, retry it as text. A rejected
		// measurement also invalidates the unchanged request's estimate.
		forceText = forceText || flat || usedMeasurement || atPrefix
		target = rejectedSize*scales[round]/100 - overhead
		fit = target
		round++
	}
}

func compactionSizeError(err error) (llm.ProviderHTTPError, bool, bool) {
	var failure llm.ProviderHTTPError
	if !errors.As(err, &failure) {
		return failure, false, false
	}
	if failure.Status == http.StatusRequestEntityTooLarge {
		return failure, false, true
	}
	detail := strings.ToLower(failure.Message)
	switch failure.Code {
	case "context_length_exceeded", "context_window_exceeded", "max_tokens_exceeded":
		return failure, true, false
	}
	return failure, strings.Contains(detail, "maximum context length") ||
		strings.Contains(detail, "context window exceeded") || strings.Contains(detail, "prompt is too long"), false
}

func compactionBudget(limit catalog.Limit, buffer any) (ceiling, room int) {
	window := limit.Context
	if limit.Input > 0 && (window <= 0 || limit.Input < window) {
		window = limit.Input
	}
	inputRoom := window
	if window <= 0 {
		window = 200000
	}
	reserve := window * 15 / 100
	if window >= 32000 {
		reserve = max(reserve, 16000)
	}
	configured := -1.0
	switch value := buffer.(type) {
	case float64:
		configured = value
	case string:
		if percent, ok := strings.CutSuffix(value, "%"); ok {
			if number, err := strconv.ParseFloat(percent, 64); err == nil {
				configured = math.Round(float64(window) * number / 100)
			}
		}
	}
	if configured >= 0 && configured < float64(window) {
		reserve = int(configured)
	}
	desired := limit.Output
	if desired <= 0 {
		desired = 32000
	}
	return window - reserve, max(0, inputRoom-min(16000, desired))
}

func compactionTokens(text string) int {
	// Match the pinned estimate's quarter of UTF-16 length, rounded.
	return (utf16Length(text) + 2) / 4
}

func utf16Length(text string) int {
	chars := 0
	for _, char := range text {
		chars++
		if char > 0xFFFF {
			chars++
		}
	}
	return chars
}

func compactionMessageTokens(messages []llm.ModelMessage) int {
	var size int
	for _, message := range messages {
		for _, part := range message.Content {
			switch part.Kind {
			case llm.ContentText, llm.ContentReasoning:
				size += compactionTokens(part.Text)
			case llm.ContentFile:
				size += compactionMediaTokens(part.MediaType)
			case llm.ContentToolCall:
				input, _ := json.Marshal(part.Input)
				size += compactionTokens(part.ToolName + string(input))
			case llm.ContentToolResult:
				size += compactionTokens(part.Output)
				for _, file := range part.ToolFiles {
					size += compactionMediaTokens(file.MediaType)
				}
			}
		}
	}
	return size
}

func compactionMediaTokens(mime string) int {
	switch {
	case strings.HasPrefix(strings.ToLower(mime), "image/"):
		return 1500
	case strings.EqualFold(mime, "application/pdf"):
		return 2000
	default:
		return 0
	}
}

func automaticCompactionEnabled(selected v2provider.Selection) bool {
	if enabled, configured := selected.Compaction["auto"].(bool); configured && !enabled {
		return false
	}
	return true
}

func compactionDue(window transcript.ContextWindow, selected v2provider.Selection, request *llm.Request) bool {
	limit := selected.Model.Limit
	if !automaticCompactionEnabled(selected) || limit.Context <= 0 && limit.Input <= 0 {
		return false
	}
	// A continuation may have just applied a manual compaction. Its new
	// checkpoint is ready for the model without another size check.
	if len(request.Messages) == 1 && len(window.Entries) > 0 && window.Entries[0].Type == "compaction" &&
		request.Messages[0].SourceID == window.Entries[0].ID {
		return false
	}
	ceiling, _ := compactionBudget(limit, selected.Compaction["buffer"])
	if window.Native != nil {
		if measured, _ := measuredCompactionPrompt(window, selected, request.Messages); measured == 0 {
			return false
		}
	}
	return primaryPromptTokens(window, selected, request) >= ceiling
}

func primaryPromptTokens(window transcript.ContextWindow, selected v2provider.Selection, request *llm.Request) int {
	size, _ := measuredCompactionPrompt(window, selected, request.Messages)
	if size == 0 {
		size = compactionMessageTokens(request.Messages)
		for _, system := range request.SystemPrompts {
			size += compactionTokens(system)
		}
		size += compactionToolTokens(request.Tools)
	}
	return size
}

func compactionToolTokens(tools []llm.ToolDefinition) int {
	var size int
	for _, tool := range tools {
		schema, _ := json.Marshal(tool.InputSchema)
		size += compactionTokens(tool.Name + tool.Description + string(schema))
	}
	return size
}

// The measured size is useful across models from the same provider. The
// second result says the request still uses the model, variant, and agent
// that populated the provider's cache.
func measuredCompactionPrompt(window transcript.ContextWindow, selected v2provider.Selection, messages []llm.ModelMessage) (int, bool) {
	for i := len(window.Entries) - 1; i >= 0; i-- {
		entry := window.Entries[i]
		assistant, ok := readPromptMeasurement(entry, selected.ProviderID)
		if !ok {
			continue
		}
		usage := *assistant.Tokens
		variant := ""
		if assistant.Model.Variant != nil {
			variant = *assistant.Model.Variant
		}
		matchesSelection := assistant.Agent == selected.Agent && assistant.Model.ID == selected.ModelID && variant == selected.Variant
		for index, message := range messages {
			if message.SourceID == entry.ID && message.Role == llm.RoleAssistant {
				return int(promptTokenTotal(usage)+usage.Output+usage.Reasoning) + compactionMessageTokens(messages[index+1:]), matchesSelection
			}
		}
		break
	}
	return 0, false
}

type promptMeasurement struct {
	Agent  string            `json:"agent"`
	Model  writeModel        `json:"model"`
	Time   assistantTurnTime `json:"time"`
	Error  *promptFault      `json:"error"`
	Tokens *session.Tokens   `json:"tokens"`
}

func promptTokenTotal(tokens session.Tokens) float64 {
	return tokens.Input + tokens.Cache.Read + tokens.Cache.Write
}

func readPromptMeasurement(entry transcript.Entry, providerID string) (promptMeasurement, bool) {
	var assistant promptMeasurement
	if entry.Type != "assistant" || entry.Legacy != nil || json.Unmarshal(entry.Native, &assistant) != nil {
		return assistant, false
	}
	return assistant, assistant.Model.ProviderID == providerID && assistant.Error == nil &&
		assistant.Time.Completed != nil && assistant.Tokens != nil && promptTokenTotal(*assistant.Tokens) > 0
}

type summaryTranscript struct {
	lead      []llm.ModelMessage
	exchanges [][]llm.ModelMessage
	recent    string
}

func prepareSummaryTranscript(window transcript.ContextWindow, messages []llm.ModelMessage) (*summaryTranscript, error) {
	result := &summaryTranscript{}
	if len(window.Native) > 0 && len(messages) >= len(window.Native) {
		result.lead, messages = messages[:len(window.Native)], messages[len(window.Native):]
	} else if len(messages) > 0 && len(window.Entries) > 0 {
		first := window.Entries[0]
		if first.Type == "compaction" && first.ID == messages[0].SourceID {
			previous, err := decodeModelCheckpoint(first.Native, window.Kept)
			if err != nil {
				return nil, err
			}
			if previous != nil {
				result.lead, result.recent = []llm.ModelMessage{previous.message("")}, previous.Recent
				messages = messages[1:]
			}
		}
	}
	system := make(map[string]bool)
	for _, entry := range window.Entries {
		if entry.Type == "system" {
			system[entry.ID] = true
		}
	}
	for _, message := range messages {
		if message.Role == llm.RoleSystem || system[message.SourceID] {
			continue
		}
		i := len(result.exchanges) - 1
		if i < 0 || message.Role == llm.RoleUser {
			result.exchanges = append(result.exchanges, []llm.ModelMessage{message})
		} else {
			result.exchanges[i] = append(result.exchanges[i], message)
		}
	}
	return result, nil
}

type transcriptDetail int

const (
	detailFull transcriptDetail = iota
	detailClippedOutputs
	detailNoOutputs
	detailUserOnly
	detailOmitted
)

func (text *summaryTranscript) fit(budget int) []llm.ModelMessage {
	var groups [][]llm.ModelMessage
	var rendered []string
	if text.recent != "" {
		groups, rendered = append(groups, nil), append(rendered, text.recent)
	}
	for _, exchange := range text.exchanges {
		if full := renderSummaryExchange(exchange, detailFull); full != "" {
			groups, rendered = append(groups, exchange), append(rendered, full)
		}
	}
	if len(rendered) == 0 {
		return nil
	}
	budget -= compactionMessageTokens(text.lead) + compactionTokens(omittedExchanges(len(rendered)))
	total := 0
	for _, value := range rendered {
		total += summaryExchangeTokens(value)
	}
	for level := detailClippedOutputs; level <= detailOmitted && total > budget; level++ {
		for index, group := range groups {
			if group == nil && level != detailOmitted {
				continue // The previous checkpoint's retained text is already flattened.
			}
			next := renderSummaryExchange(group, level)
			if index == len(groups)-1 && next == "" {
				continue // Keep the latest exchange even if only its available output remains.
			}
			total += summaryExchangeTokens(next) - summaryExchangeTokens(rendered[index])
			rendered[index] = next
			if total <= budget {
				break
			}
		}
	}
	if total > budget {
		return nil
	}
	kept := slices.DeleteFunc(rendered, func(text string) bool { return text == "" })
	return append(slices.Clone(text.lead),
		textMessage(llm.RoleUser, omittedExchanges(len(groups)-len(kept))+strings.Join(kept, "\n\n")))
}

func summaryExchangeTokens(text string) int {
	if text == "" {
		return 0
	}
	return compactionTokens(text) + 1
}

func omittedExchanges(count int) string {
	switch count {
	case 0:
		return ""
	case 1:
		return "[1 older exchange omitted]\n\n"
	default:
		return fmt.Sprintf("[%d older exchanges omitted]\n\n", count)
	}
}

func renderSummaryExchange(messages []llm.ModelMessage, detail transcriptDetail) string {
	if detail == detailOmitted {
		return ""
	}
	var lines []string
	for _, message := range messages {
		if detail == detailUserOnly && message.Role != llm.RoleUser {
			continue
		}
		for _, part := range message.Content {
			if line := renderSummaryPart(message.Role, part, detail); line != "" {
				lines = append(lines, line)
			}
		}
	}
	return strings.Join(lines, "\n")
}

func renderSummaryPart(role llm.Role, part llm.ContentPart, detail transcriptDetail) string {
	if part.Kind == llm.ContentText && part.Text != "" {
		text, label := part.Text, "[Assistant]: "
		if role == llm.RoleUser {
			label = "[User]: "
		}
		if detail == detailUserOnly {
			text = clipSummaryText(text)
		}
		return label + text
	}
	if detail == detailUserOnly {
		return ""
	}
	switch part.Kind {
	case llm.ContentFile:
		return "[" + part.MediaType + " omitted]"
	case llm.ContentToolCall:
		input, _ := json.Marshal(part.Input)
		text := string(input)
		if detail >= detailNoOutputs {
			text = clipSummaryText(text)
		}
		return "[Assistant tool call]: " + part.ToolName + "(" + text + ")"
	case llm.ContentToolResult:
		label, text := "Tool result", part.Output
		if part.TranscriptOutput != nil {
			text = *part.TranscriptOutput
		}
		if part.IsError {
			label = "Tool error"
		}
		if detail >= detailNoOutputs {
			return "[" + label + " omitted]"
		}
		if detail == detailClippedOutputs {
			text = clipSummaryText(text)
		}
		return "[" + label + "]: " + text
	}
	return ""
}

func clipSummaryText(text string) string {
	const limit = 2000
	if len(text) <= limit {
		return text
	}
	chars := []rune(text)
	if len(chars) <= limit {
		return text
	}
	return fmt.Sprintf("%s\n[… %d characters omitted …]\n%s", string(chars[:limit/2]), len(chars)-limit, string(chars[len(chars)-limit/2:]))
}
