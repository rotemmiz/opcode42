package serverv2

import (
	"encoding/json"
	"strings"

	"github.com/rotemmiz/opcode42/internal/session"
)

// recentMessageText renders one retained record without embedding attachment
// data or provider reasoning in a summary's verbatim tail.
func recentMessageText(raw json.RawMessage) (string, error) {
	var message struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		Name     string          `json:"name"`
		Location sessionLocation `json:"location"`
		Command  string          `json:"command"`
		Files    []struct {
			MIME   string  `json:"mime"`
			Name   *string `json:"name"`
			Source struct {
				Type string `json:"type"`
				URI  string `json:"uri"`
			} `json:"source"`
		} `json:"files"`
		Skills []struct {
			Name string  `json:"name"`
			Text *string `json:"text"`
		} `json:"skills"`
		Content []struct {
			Type  string             `json:"type"`
			Text  string             `json:"text"`
			Name  string             `json:"name"`
			State assistantToolState `json:"state"`
		} `json:"content"`
		Metadata struct {
			Background any `json:"background"`
		} `json:"metadata"`
		Output struct {
			Output string `json:"output"`
		} `json:"output"`
	}
	if err := json.Unmarshal(raw, &message); err != nil {
		return "", err
	}
	var lines []string
	switch message.Type {
	case "user":
		for _, skill := range message.Skills {
			if skill.Text != nil {
				lines = append(lines, "[Skill activated: "+skill.Name+"]\n"+*skill.Text)
			}
		}
		lines = append(lines, "[User]: "+message.Text)
		for _, file := range message.Files {
			name := "inline attachment"
			if file.Name != nil {
				name = *file.Name
			} else if file.Source.Type == "uri" {
				name = file.Source.URI
			}
			lines = append(lines, "[Attached "+file.MIME+": "+name+"]")
		}
	case "location-switched":
		lines = append(lines, "[User]: "+workingDirectoryNotice(message.Location.Directory))
	case "assistant":
		for _, span := range message.Content {
			switch span.Type {
			case "text":
				lines = append(lines, "[Assistant]: "+span.Text)
			case "tool":
				formatted, err := recentToolText(span.Name, span.State)
				if err != nil {
					return "", err
				}
				lines = append(lines, formatted...)
			}
		}
	case "synthetic":
		lines = append(lines, "[Synthetic context]: "+message.Text)
	case "skill":
		lines = append(lines, "[Skill activated: "+message.Name+"]\n"+message.Text)
	case "shell":
		if message.Metadata.Background != true {
			lines = append(lines, "[Shell]: "+message.Command+"\n"+truncateRecentOutput(message.Output.Output))
		}
	}
	return strings.Join(lines, "\n"), nil
}

func recentToolText(name string, state assistantToolState) ([]string, error) {
	var input string
	if err := json.Unmarshal(state.Input, &input); err != nil {
		raw, err := session.CompactV2InstructionJSON(state.Input)
		if err != nil {
			return nil, err
		}
		input = string(raw)
	}
	lines := []string{"[Assistant tool call]: " + name + "(" + input + ")"}
	switch state.Status {
	case "completed":
		var parts []string
		for _, raw := range state.Content {
			var part struct {
				Type string  `json:"type"`
				Text string  `json:"text"`
				MIME string  `json:"mime"`
				Name *string `json:"name"`
			}
			if err := json.Unmarshal(raw, &part); err != nil {
				return nil, err
			}
			if part.Type == "text" {
				parts = append(parts, part.Text)
			} else {
				parts = append(parts, recentAttachmentText(part.MIME, part.Name))
			}
		}
		lines = append(lines, "[Tool result]: "+truncateRecentOutput(strings.Join(parts, "\n")))
	case "error":
		lines = append(lines, "[Tool error]: "+state.Error.Message)
	}
	return lines, nil
}

func recentAttachmentText(mime string, name *string) string {
	attachment := "[Attached " + mime
	if name != nil {
		attachment += ": " + *name
	}
	return attachment + "]"
}

func truncateRecentOutput(output string) string {
	const limit = 1250
	count := 0
	for index := range output {
		if count == limit {
			return output[:index] + "\n[truncated]"
		}
		count++
	}
	return output
}
