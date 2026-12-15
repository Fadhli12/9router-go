package chat

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"strings"
	"unicode/utf8"
)

// tierContextForClassifier keeps the latest user intent plus bounded preceding
// USER turns. Tool results, assistant prose and system prompts are skipped:
// they are the bulk of a long agent turn and are not what the user asked for.
func tierContextForClassifier(body []byte, maxChars int) string {
	if maxChars < minTierClassifierMaxChars || maxChars > maxTierClassifierMaxChars {
		maxChars = defaultTierClassifierMaxChars
	}
	var request struct {
		Messages []struct {
			Role    string         `json:"role"`
			Content jsontext.Value `json:"content"`
		} `json:"messages"`
		Input  jsontext.Value `json:"input"`
		Prompt string         `json:"prompt"`
	}
	if json.Unmarshal(body, &request) != nil {
		return ""
	}
	turns := make([]string, 0, maxTierContextTurns)
	for _, message := range request.Messages {
		if message.Role != "user" {
			continue
		}
		if text := strings.TrimSpace(tierContentText(message.Content)); text != "" {
			turns = append(turns, text)
		}
	}
	if len(turns) == 0 {
		turns = tierInputUserTurns(request.Input)
	}
	if len(turns) == 0 && strings.TrimSpace(request.Prompt) != "" {
		turns = []string{strings.TrimSpace(request.Prompt)}
	}
	if len(turns) > maxTierContextTurns {
		turns = turns[len(turns)-maxTierContextTurns:]
	}
	return boundTierContext(turns, maxChars)
}

func tierInputUserTurns(raw jsontext.Value) []string {
	if len(raw) == 0 {
		return nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil && strings.TrimSpace(text) != "" {
		return []string{strings.TrimSpace(text)}
	}
	var items []struct {
		Type    string         `json:"type"`
		Role    string         `json:"role"`
		Content jsontext.Value `json:"content"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	var turns []string
	for _, item := range items {
		if item.Type != "" && item.Type != "message" {
			continue
		}
		if item.Role != "user" {
			continue
		}
		if text := strings.TrimSpace(tierContentText(item.Content)); text != "" {
			turns = append(turns, text)
		}
	}
	return turns
}

// boundTierContext keeps the latest turn's head AND tail, and the tail of
// older turns, so the total is bounded while both the opening intent and the
// ask usually placed at the end of a long prompt survive. Cuts happen on rune
// boundaries: a split UTF-8 sequence would corrupt the classifier prompt.
func boundTierContext(turns []string, maxChars int) string {
	if len(turns) == 0 {
		return ""
	}
	parts := make([]string, 0, len(turns))
	remaining := maxChars
	for i := len(turns) - 1; i >= 0; i-- {
		text := strings.TrimSpace(turns[i])
		if text == "" {
			continue
		}
		separator := 0
		if len(parts) > 0 {
			separator = len("\n---\n")
		}
		allowance := remaining - separator
		if allowance <= 0 {
			break
		}
		if len(text) > allowance {
			if i == len(turns)-1 {
				text = cutTierHeadTail(text, allowance)
			} else {
				text = cutTierTail(text, allowance)
			}
		}
		parts = append(parts, text)
		remaining -= separator + len(text)
	}
	for left, right := 0, len(parts)-1; left < right; left, right = left+1, right-1 {
		parts[left], parts[right] = parts[right], parts[left]
	}
	return strings.Join(parts, "\n---\n")
}

// tierElision marks a cut in the middle of the latest turn.
const tierElision = "…"

// cutTierHead keeps at most max bytes from the start, on a rune boundary.
func cutTierHead(text string, max int) string {
	if max <= 0 {
		return ""
	}
	used := 0
	for i, r := range text {
		size := len(string(r))
		if used+size > max {
			return text[:i]
		}
		used += size
	}
	return text
}

// cutTierTail keeps at most max bytes from the end, on a rune boundary.
func cutTierTail(text string, max int) string {
	if max <= 0 {
		return ""
	}
	used := 0
	for i := len(text); i > 0; {
		_, size := utf8.DecodeLastRuneInString(text[:i])
		if used+size > max {
			return text[i:]
		}
		used += size
		i -= size
	}
	return text
}

// cutTierHeadTail keeps both ends of the latest turn: the ask often lives at
// the end of a long prompt while the intent is stated at the start.
func cutTierHeadTail(text string, max int) string {
	if max <= 0 {
		return ""
	}
	if max <= len(tierElision)+2 {
		return cutTierTail(text, max)
	}
	headBudget := max / 3
	tailBudget := max - headBudget - len(tierElision)
	head := cutTierHead(text, headBudget)
	tail := cutTierTail(text, tailBudget)
	if head == "" {
		return tail
	}
	if tail == "" {
		return head
	}
	return head + tierElision + tail
}
