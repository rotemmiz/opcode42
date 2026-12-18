package decision

import (
	"encoding/json"
	"fmt"
	"strconv"
)

func decodeOpenAIAnswers(raw json.RawMessage, name string) (map[string]responseAnswer, error) {
	var rows []responseAnswer
	if json.Unmarshal(raw, &rows) != nil || rows == nil {
		return nil, malformed(name)
	}
	answers := make(map[string]responseAnswer, len(rows))
	for _, row := range rows {
		answer := responseAnswer{Type: row.Type, Name: row.Name}
		switch row.Type {
		case "refusal":
			answer.Type, answer.Reason, answer.Message = "error", "refusal", row.Message
		case "predicate":
			if !probability(row.Probability) {
				return nil, malformed(name)
			}
			answer.Probability = row.Probability
		case "choice", "score":
			if !validDistribution(row) {
				return nil, malformed(name)
			}
			answer.Probabilities, answer.Confidence = row.Probabilities, row.Confidence
			if row.Type == "choice" {
				answer.Choice = row.Choice
			} else {
				answer.Score = row.Score
			}
		default:
			return nil, malformed(name)
		}
		if _, duplicate := answers[row.Name]; duplicate {
			return nil, errMismatchedAnswers
		}
		answers[row.Name] = answer
	}
	return answers, nil
}

func validDistribution(row responseAnswer) bool {
	if row.Probabilities == nil || !probability(row.Confidence) {
		return false
	}
	if row.Type == "choice" && !choiceValue(row.Choice) || row.Type == "score" && row.Score == nil {
		return false
	}
	for index, item := range row.Probabilities {
		valid := choiceValue(item.Value)
		if row.Type == "score" {
			level, ok := item.Value.(float64)
			valid = ok && float64(int(level)) == level && item.Label != nil
		} else {
			row.Probabilities[index].Label = nil
		}
		if !valid || !probability(item.Probability) {
			return false
		}
	}
	return true
}

func choiceValue(value any) bool {
	switch value.(type) {
	case string, bool:
		return true
	default:
		return false
	}
}

func decodeKeyedAnswers(raw json.RawMessage, questions []question, name string) (map[string]responseAnswer, error) {
	var rows map[string]struct {
		Type          string              `json:"type"`
		Noul          *float64            `json:"noul"`
		Choice        *string             `json:"choice"`
		Score         *float64            `json:"score"`
		Probabilities map[string]*float64 `json:"probabilities"`
		Confidence    *float64            `json:"confidence"`
		Message       *string             `json:"message"`
	}
	if json.Unmarshal(raw, &rows) != nil || rows == nil {
		return nil, malformed(name)
	}
	answers := make(map[string]responseAnswer, len(rows))
	for _, question := range questions {
		row, found := rows[question.Name]
		if !found {
			continue
		}
		answer := responseAnswer{Type: row.Type, Name: question.Name}
		switch row.Type {
		case "refusal":
			answer.Type, answer.Reason, answer.Message = "error", "refusal", row.Message
		case "noul":
			if !probability(row.Noul) {
				return nil, malformed(name)
			}
			answer.Type, answer.Probability = "predicate", row.Noul
		case "choice", "score":
			if row.Probabilities == nil || !probability(row.Confidence) {
				return nil, malformed(name)
			}
			for _, value := range row.Probabilities {
				if !probability(value) {
					return nil, malformed(name)
				}
			}
			answer.Confidence = row.Confidence
			if row.Type == "choice" {
				if row.Choice == nil {
					return nil, malformed(name)
				}
				answer.Choice = *row.Choice
				for _, choice := range question.Choices {
					key := fmt.Sprint(choice.Value)
					if key == *row.Choice {
						answer.Choice = choice.Value
					}
					if chance, present := row.Probabilities[key]; present {
						answer.Probabilities = append(answer.Probabilities, distributionItem{Value: choice.Value, Probability: chance})
					}
				}
			} else {
				if row.Score == nil {
					return nil, malformed(name)
				}
				answer.Score = row.Score
				for index, level := range question.Levels {
					if chance, present := row.Probabilities[strconv.Itoa(index)]; present {
						answer.Probabilities = append(answer.Probabilities, distributionItem{Value: float64(index),
							Label: &level.Label, Probability: chance})
					}
				}
			}
			if len(answer.Probabilities) != len(row.Probabilities) {
				return nil, errMismatchedAnswers
			}
		default:
			return nil, malformed(name)
		}
		answers[question.Name] = answer
	}
	if len(answers) != len(rows) {
		route := name
		if route == "Cloudflare Run" {
			route = "System One"
		}
		return nil, invalidOutput(route+" answers do not match the requested questions", 200)
	}
	return answers, nil
}
