package chat

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"strings"
)

// parseTierReply extracts only the assistant's text from an OpenAI, Claude or
// Responses-shaped answer, trims it, unwraps one simple quote pair, and requires
// an exact allowlist match.
//
// No token is ever scanned out of prose, and the raw envelope is never read:
// an error message, a model id or injected instructions that happen to contain
// "high" cannot choose a tier. An ambiguous answer ("low or research") is not a
// decision and falls back through the caller's named policy.
func parseTierReply(reply []byte) (tierName, bool) {
	text := tierReplyText(reply)
	if text == "" {
		return "", false
	}
	return parseClassifierTier(unwrapTierScalar(text))
}

// unwrapTierScalar trims whitespace and one matching pair of quotes around the
// whole answer. A quote inside the answer stays part of it, so it fails the
// exact match rather than being silently discarded.
func unwrapTierScalar(text string) string {
	text = strings.TrimSpace(text)
	if len(text) < 2 {
		return text
	}
	first, last := text[0], text[len(text)-1]
	if (first == '"' && last == '"') || (first == '\'' && last == '\'') {
		return strings.TrimSpace(text[1 : len(text)-1])
	}
	return text
}

func tierReplyText(reply []byte) string {
	if len(reply) == 0 {
		return ""
	}
	var openAI struct {
		Choices []struct {
			Message struct {
				Content jsontext.Value `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(reply, &openAI) == nil && len(openAI.Choices) > 0 {
		if text := tierContentText(openAI.Choices[0].Message.Content); text != "" {
			return text
		}
	}
	var claude struct {
		Content jsontext.Value `json:"content"`
	}
	if json.Unmarshal(reply, &claude) == nil {
		if text := tierContentText(claude.Content); text != "" {
			return text
		}
	}
	var responses struct {
		Output []struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if json.Unmarshal(reply, &responses) == nil {
		var parts []string
		for _, item := range responses.Output {
			for _, part := range item.Content {
				if part.Text != "" {
					parts = append(parts, part.Text)
				}
			}
		}
		return strings.Join(parts, " ")
	}
	return ""
}

// tierContentText reads a content value that is a string, an array of typed
// text parts, or an object with a text field.
func tierContentText(raw jsontext.Value) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			switch part.Type {
			case "text", "input_text", "output_text", "":
				if part.Text != "" {
					out = append(out, part.Text)
				}
			}
		}
		return strings.Join(out, " ")
	}
	var object struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &object) == nil {
		return object.Text
	}
	return ""
}

// tierReplyTokens reads usage.total_tokens (or input+output) from a JSON or SSE
// reply. It is advisory: zero means the token count could not be read, and the
// conservative estimate in tierClassifierUsage takes over.
func tierReplyTokens(reply []byte) int {
	if len(reply) == 0 {
		return 0
	}
	var envelope struct {
		Usage struct {
			TotalTokens  int `json:"total_tokens"`
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	best := 0
	if json.Unmarshal(reply, &envelope) == nil {
		best = envelope.Usage.TotalTokens
		if best == 0 {
			best = envelope.Usage.InputTokens + envelope.Usage.OutputTokens
		}
	}
	needle := []byte(`"total_tokens":`)
	for rest := reply; ; {
		idx := bytes.Index(rest, needle)
		if idx < 0 {
			break
		}
		rest = rest[idx+len(needle):]
		n, digits := 0, 0
		for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
			n = n*10 + int(rest[digits]-'0')
			digits++
		}
		if n > best {
			best = n
		}
	}
	return best
}
