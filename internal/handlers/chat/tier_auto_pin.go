package chat

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"strings"
	"time"

	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/middleware"
)

// A tool turn spans several HTTP requests. Re-classifying each one can move a
// continuation to another child (or another model) after the model already
// emitted a tool call that only it can interpret. The pin is keyed by the
// client session plus the conversation's first user message, so a genuine new
// user turn is classified afresh while tool results and function outputs reuse
// the selection that opened the turn.
const (
	tierPinTTL = 2 * time.Hour
	tierPinMax = 5000
)

func (h *ChatHandler) tierPinGet(key string) (tierPinEntry, bool) {
	if h == nil || key == "" {
		return tierPinEntry{}, false
	}
	h.tierPinMu.Lock()
	defer h.tierPinMu.Unlock()
	h.pruneTierPinsLocked()
	entry, ok := h.tierPin[key]
	if !ok {
		return tierPinEntry{}, false
	}
	if time.Since(entry.LastUsed) > tierPinTTL {
		delete(h.tierPin, key)
		return tierPinEntry{}, false
	}
	entry.LastUsed = time.Now()
	h.tierPin[key] = entry
	return entry, true
}

func (h *ChatHandler) tierPinSet(key string, entry tierPinEntry) {
	if h == nil || key == "" {
		return
	}
	h.tierPinMu.Lock()
	defer h.tierPinMu.Unlock()
	h.pruneTierPinsLocked()
	if h.tierPin == nil {
		h.tierPin = make(map[string]tierPinEntry)
	}
	entry.LastUsed = time.Now()
	h.tierPin[key] = entry
}

// tierPinUpdateModel records the model that actually led dispatch, so the next
// continuation reuses it instead of trusting the child's rotation cursor.
func (h *ChatHandler) tierPinUpdateModel(key, model string) {
	if h == nil || key == "" || model == "" {
		return
	}
	h.tierPinMu.Lock()
	defer h.tierPinMu.Unlock()
	entry, ok := h.tierPin[key]
	if !ok {
		return
	}
	entry.Model = model
	entry.LastUsed = time.Now()
	h.tierPin[key] = entry
}

// pruneTierPinsLocked bounds the pin map by TTL and size. The key contains a
// client session id, so it is client-driven and must not grow unbounded.
//
// Eviction is one linear pass: TTL-expired entries first, then arbitrary map
// entries until the map is back under its cap. Fairness between pins has no
// value here, and a sort (or worse, a repeated min-scan) would put O(n log n)
// or O(n²) work under the mutex on a 1 vCPU box.
func (h *ChatHandler) pruneTierPinsLocked() {
	if len(h.tierPin) < tierPinMax {
		return
	}
	now := time.Now()
	for key, entry := range h.tierPin {
		if now.Sub(entry.LastUsed) > tierPinTTL {
			delete(h.tierPin, key)
		}
	}
	if len(h.tierPin) < tierPinMax {
		return
	}
	for key := range h.tierPin {
		delete(h.tierPin, key)
		if len(h.tierPin) < tierPinMax {
			return
		}
	}
}

// tierConversationKey identifies one conversation for pinning.
//
// The namespace is the authenticated key plus the requested parent combo plus
// the client session: two keys sharing a session header, or two auto combos in
// one session, must never read each other's pinned child. The fingerprint is
// the first user message, which stays stable as the history grows.
//
// A body with no user history at all (a Responses function-output-only
// continuation) falls back to a stable "no-history" marker rather than
// returning empty: the pin must still hold for that turn instead of silently
// reclassifying to medium.
func tierConversationKey(ctx context.Context, body []byte, requested string) string {
	session := handlerutil.GetSessionID(ctx)
	keyID := ""
	if key := middleware.AuthenticatedApiKeyFromContext(ctx); key != nil {
		keyID = key.ID
	}
	if session == "" && keyID == "" {
		return ""
	}
	// Hash the normalized first user text, not the raw body: the entry point
	// sees the client's wire format while the dispatch loop sees the translated
	// one, and a raw-content hash would give the same conversation two keys.
	fp := "no-history"
	if first := tierFirstUserText(body); first != "" {
		sum := sha256.Sum256([]byte(first))
		fp = hex.EncodeToString(sum[:16])
	}
	return keyID + "\x00" + requested + "\x00" + session + "\x00" + fp
}

func tierFirstUserText(body []byte) string {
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
	for _, message := range request.Messages {
		if message.Role == "user" {
			if text := strings.TrimSpace(tierContentText(message.Content)); text != "" {
				return text
			}
		}
	}
	if turns := tierInputUserTurns(request.Input); len(turns) > 0 {
		return turns[0]
	}
	return strings.TrimSpace(request.Prompt)
}

// tierIsToolContinuation reports whether this request continues an active tool
// turn rather than starting a new user ask. It handles Messages-style messages
// and Responses-style input items.
func tierIsToolContinuation(body []byte) bool {
	var request struct {
		Messages []struct {
			Role    string         `json:"role"`
			Content jsontext.Value `json:"content"`
		} `json:"messages"`
		Input jsontext.Value `json:"input"`
	}
	if json.Unmarshal(body, &request) != nil {
		return false
	}
	for i := len(request.Messages) - 1; i >= 0; i-- {
		message := request.Messages[i]
		switch message.Role {
		case "tool":
			return true
		case "user":
			// A user message carrying tool_result blocks and no real text is a
			// continuation; one with text is a new ask. A media-only turn
			// (image/pdf/video, no text) is also a new ask: it has no tool
			// result to continue, and treating it as one returned 409 before
			// the vision route could ever run.
			if contentHasText(message.Content) {
				return false
			}
			return contentHasToolResult(message.Content)
		case "assistant":
			return false
		}
	}
	if len(request.Input) == 0 {
		return false
	}
	var items []struct {
		Type    string         `json:"type"`
		Role    string         `json:"role"`
		Content jsontext.Value `json:"content"`
	}
	if json.Unmarshal(request.Input, &items) != nil {
		return false
	}
	for i := len(items) - 1; i >= 0; i-- {
		item := items[i]
		switch {
		case item.Type == "function_call_output" || item.Type == "tool_result" || item.Type == "computer_call_output":
			return true
		case item.Type == "message" && item.Role == "user":
			if contentHasText(item.Content) {
				return false
			}
			return contentHasToolResult(item.Content)
		case item.Type == "message" && item.Role == "assistant":
			return false
		}
	}
	return false
}

// contentHasToolResult reports whether a content value carries an actual
// tool_result block. It is the tool-continuation signal; the absence of text
// is not, because a media-only user turn has no text either.
func contentHasToolResult(content jsontext.Value) bool {
	if len(content) == 0 {
		return false
	}
	var parts []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(content, &parts) != nil {
		return false
	}
	for _, part := range parts {
		if part.Type == "tool_result" {
			return true
		}
	}
	return false
}

// tierForChild maps a configured child back to its tier for the pinned header.
func tierForChild(cfg tierPlanConfig, child string) (tierName, bool) {
	for tier, configured := range cfg.Children {
		if configured == child {
			return tier, true
		}
	}
	return "", false
}
