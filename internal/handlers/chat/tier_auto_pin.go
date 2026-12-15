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

	"github.com/samber/lo"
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

// nextTierPinGenerationLocked advances the handler-wide generation counter.
// A per-key counter would restart at one after an eviction, so a stale opening
// holding the old generation could match a reinserted pin with the same
// identity (ABA). One monotonic counter makes every write unique for the life
// of the handler. Callers must hold tierPinMu.
func (h *ChatHandler) nextTierPinGenerationLocked() uint64 {
	h.tierPinGeneration++
	return h.tierPinGeneration
}

func (h *ChatHandler) tierPinGet(key string) (tierPinEntry, bool) {
	if h == nil || key == "" {
		return tierPinEntry{}, false
	}
	h.tierPinMu.Lock()
	defer h.tierPinMu.Unlock()
	// A read needs no capacity: only expired entries are cleaned up here, and
	// only when the map is at its bound so the normal path stays O(1). Evicting
	// a live pin on a read would let the next continuation lose an affinity it
	// is actively using.
	now := time.Now()
	if len(h.tierPin) >= tierPinMax {
		h.expireTierPinsLocked(now)
	}
	entry, ok := h.tierPin[key]
	if !ok {
		return tierPinEntry{}, false
	}
	if now.Sub(entry.LastUsed) > tierPinTTL {
		delete(h.tierPin, key)
		return tierPinEntry{}, false
	}
	entry.LastUsed = now
	h.tierPin[key] = entry
	return entry, true
}

// tierPinSet stores one pin and returns the entry as stored, generation
// included. The returned entry is the opening source a later successful
// dispatch compares before mutating this pin.
func (h *ChatHandler) tierPinSet(key string, entry tierPinEntry) tierPinEntry {
	if h == nil || key == "" {
		return tierPinEntry{}
	}
	h.tierPinMu.Lock()
	defer h.tierPinMu.Unlock()
	if h.tierPin == nil {
		h.tierPin = make(map[string]tierPinEntry)
	}
	now := time.Now()
	// Replacing an existing key does not grow the map, so it must never evict
	// another live pin. Only a genuinely new key needs capacity.
	if _, exists := h.tierPin[key]; !exists {
		h.ensureTierPinCapacityLocked(now)
	}
	// Every mutation advances the handler-wide generation so an in-flight
	// adaptive commit holding an older one cannot overwrite this decision,
	// even when this key was evicted and reinserted since it was read.
	entry.Generation = h.nextTierPinGenerationLocked()
	entry.LastUsed = now
	h.tierPin[key] = entry
	return entry
}

// tierPinCommit applies a pending adaptive entry only when the pin is still the
// generation the decision read. A concurrent turn that already moved the pin
// wins; the stale branch is dropped instead of resurrecting an old affinity.
func (h *ChatHandler) tierPinCommit(key string, generation uint64, entry tierPinEntry) bool {
	if h == nil || key == "" {
		return false
	}
	h.tierPinMu.Lock()
	defer h.tierPinMu.Unlock()
	current, ok := h.tierPin[key]
	if !ok || current.Generation != generation {
		return false
	}
	entry.Generation = h.nextTierPinGenerationLocked()
	entry.LastUsed = time.Now()
	h.tierPin[key] = entry
	return true
}

// tierPinCommitSource is tierPinCommit plus source identity: the pin must still
// be the same generation AND the same child/model the adaptive decision read.
// A generation alone is not enough when a concurrent turn re-pinned the same
// key to another emitter; committing then would attach reasoning admitted for
// one model to another.
func (h *ChatHandler) tierPinCommitSource(key string, generation uint64, source, entry tierPinEntry) bool {
	if h == nil || key == "" {
		return false
	}
	h.tierPinMu.Lock()
	defer h.tierPinMu.Unlock()
	current, ok := h.tierPin[key]
	if !ok || current.Generation != generation ||
		current.Child != source.Child || current.Model != source.Model ||
		current.ConnectionID != source.ConnectionID {
		return false
	}
	entry.Generation = h.nextTierPinGenerationLocked()
	entry.LastUsed = time.Now()
	h.tierPin[key] = entry
	return true
}

// tierPinCommitServed records the attempt that actually served: the resolved
// model, its concrete connection, and any reasoning fingerprints admitted on
// this request. It is the successful-dispatch hook for the pinned path, with the
// same source-identity CAS as tierPinCommitSource so a concurrent re-pin wins.
func (h *ChatHandler) tierPinCommitServed(key string, source tierPinEntry, model, connectionID string, fingerprints []string) bool {
	if h == nil || key == "" {
		return false
	}
	h.tierPinMu.Lock()
	defer h.tierPinMu.Unlock()
	current, ok := h.tierPin[key]
	if !ok || current.Generation != source.Generation ||
		current.Child != source.Child || current.Model != source.Model ||
		current.ConnectionID != source.ConnectionID {
		return false
	}
	current.Model = model
	if connectionID != "" {
		current.ConnectionID = connectionID
	}
	current.ApprovedReasoning = tierReasoningLedgerAppend(current.ApprovedReasoning, fingerprints)
	current.Generation = h.nextTierPinGenerationLocked()
	current.LastUsed = time.Now()
	h.tierPin[key] = current
	return true
}

const (
	// tierReasoningLedgerMax bounds the per-pin approved-history ledger. A tool
	// turn longer than this keeps the pin once its oldest reasoning falls out:
	// re-admitting an entry the gateway no longer remembers would be exactly
	// the unbounded trust this ledger exists to avoid.
	tierReasoningLedgerMax = 16
	// tierReasoningFingerprintBytes is half of SHA-256. The ledger is a
	// membership set for reasoning this gateway already admitted, not a
	// cryptographic commitment to it; 128 bits makes an accidental collision
	// negligible while keeping 5000 pins' ledgers at a few megabytes.
	tierReasoningFingerprintBytes = 16
)

// tierReasoningFingerprint identifies one exact plaintext reasoning string.
// Only the fingerprint is retained; the text itself stays in the request.
func tierReasoningFingerprint(reasoning string) string {
	sum := sha256.Sum256([]byte(reasoning))
	return hex.EncodeToString(sum[:tierReasoningFingerprintBytes])
}

// tierReasoningLedgerAppend merges fingerprints into the bounded ledger,
// preserving first-seen order and keeping the most recent entries.
func tierReasoningLedgerAppend(ledger, fingerprints []string) []string {
	merged := lo.Uniq(append(append([]string{}, ledger...), fingerprints...))
	merged = lo.Filter(merged, func(fingerprint string, _ int) bool { return fingerprint != "" })
	if len(merged) > tierReasoningLedgerMax {
		merged = merged[len(merged)-tierReasoningLedgerMax:]
	}
	return merged
}

// tierReasoningLedgerSet turns the pin ledger into the membership set the
// transcript policy reads.
func tierReasoningLedgerSet(ledger []string) map[string]struct{} {
	if len(ledger) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(ledger))
	for _, fingerprint := range ledger {
		if fingerprint != "" {
			set[fingerprint] = struct{}{}
		}
	}
	return set
}

// tierPinUpdateModel records the model that actually led dispatch, so the next
// continuation reuses it instead of trusting the child's rotation cursor.
func (h *ChatHandler) tierPinUpdateModel(key, model string) {
	h.tierPinUpdateServed(key, model, "")
}

// tierPinUpdateServed is tierPinUpdateModel plus the concrete connection that
// served, which becomes part of the source identity the next adaptive decision
// compares.
func (h *ChatHandler) tierPinUpdateServed(key, model, connectionID string) {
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
	if connectionID != "" {
		entry.ConnectionID = connectionID
	}
	entry.Generation = h.nextTierPinGenerationLocked()
	entry.LastUsed = time.Now()
	h.tierPin[key] = entry
}

// expireTierPinsLocked deletes TTL-expired entries. It never evicts a live
// pin: expiry is a correctness cleanup, not a capacity knob.
func (h *ChatHandler) expireTierPinsLocked(now time.Time) {
	for key, entry := range h.tierPin {
		if now.Sub(entry.LastUsed) > tierPinTTL {
			delete(h.tierPin, key)
		}
	}
}

// ensureTierPinCapacityLocked makes room for one NEW insertion. The key
// contains a client session id, so the map is client-driven and must stay
// bounded; replacing an existing key or reading one is handled outside this
// function and never evicts.
//
// Eviction is one linear pass: TTL-expired entries first, then arbitrary map
// entries until there is room. Fairness between pins has no value here, and a
// sort (or worse, a repeated min-scan) would put O(n log n) or O(n²) work under
// the mutex on a 1 vCPU box.
func (h *ChatHandler) ensureTierPinCapacityLocked(now time.Time) {
	if len(h.tierPin) < tierPinMax {
		return
	}
	h.expireTierPinsLocked(now)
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

// tierPinSourceKey carries the pin entry a request opened with: the generation,
// child, model and connection read (or written) at routing time. A successful
// dispatch compares it before mutating, so a delayed turn cannot overwrite a
// newer pin that reused the same conversation key.
type tierPinSourceKey struct{}

func withTierPinSource(ctx context.Context, entry tierPinEntry) context.Context {
	if ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, tierPinSourceKey{}, entry)
}

func tierPinSourceFrom(ctx context.Context) (tierPinEntry, bool) {
	if ctx == nil {
		return tierPinEntry{}, false
	}
	entry, ok := ctx.Value(tierPinSourceKey{}).(tierPinEntry)
	return entry, ok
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
