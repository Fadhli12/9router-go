package chat

import (
	"context"
	"math"
	"time"

	"9router/proxy/internal/db"
)

// ComboBudgetCalls is the ceiling on how many requests a combo may serve
// inside one budget window before it stops being dispatched.
//
// A budget is an admission gate, not a rotation strategy: it does not reorder
// candidates, it withholds the combo entirely once the ceiling is reached, so
// the caller falls through to whatever it would have used without the combo.
// That is the whole point — an operator caps a combo because they want the
// spend behind it to stop, not because they want a different model to be
// tried next.
//
// The counter is in memory and process-local, on purpose. A restart is a fresh
// window: a durable counter would make a gateway that was down for a day come
// back with its combo still capped from before the outage, which is a budget
// the operator cannot account for. See timeoutBench for the same reasoning.
const (
	// DefaultBudgetWindowMs is the window a call ceiling spans when the
	// combo does not set its own.
	DefaultBudgetWindowMs = 60 * 60 * 1000
)

// budgetWindow returns the configured window in milliseconds.
func budgetWindow(cfg db.ComboStrategy) int {
	if cfg.BudgetWindowMs > 0 {
		return cfg.BudgetWindowMs
	}
	return DefaultBudgetWindowMs
}

// comboBudgetKey separates one combo's counter from another's.
func comboBudgetKey(comboName string) string {
	if comboName == "" {
		return "__default__"
	}
	return comboName
}

// comboBudgetEntryLocked returns comboName's live counter, starting a fresh
// window when none exists or the previous one elapsed. Caller holds
// comboBudgetMu.
func (h *ChatHandler) comboBudgetEntryLocked(comboName string, windowMs int, now time.Time) *comboBudgetCounter {
	if h.comboBudget == nil {
		h.comboBudget = make(map[string]*comboBudgetCounter)
	}
	key := comboBudgetKey(comboName)
	entry, ok := h.comboBudget[key]
	if !ok || now.Sub(entry.WindowStart) >= time.Duration(windowMs)*time.Millisecond {
		entry = &comboBudgetCounter{WindowStart: now, WindowMs: windowMs}
		h.comboBudget[key] = entry
	}
	return entry
}

// chargeComboBudgetLocked counts one offered request against entry, saturating
// at MaxInt. The counter answers "at or above the ceiling", so saturation keeps
// that answer true forever instead of overflowing into a negative count that
// would re-open the cap. Caller holds comboBudgetMu.
func chargeComboBudgetLocked(entry *comboBudgetCounter) {
	if entry.Count < math.MaxInt {
		entry.Count++
	}
}

// pruneComboBudgetLocked drops expired neighbours. Each entry expires against
// the window it was created under, not the recording combo's: comparing against
// the current combo deleted a neighbour's live counter whenever this window was
// shorter, which quietly reopened the operator's cap. Caller holds
// comboBudgetMu.
func (h *ChatHandler) pruneComboBudgetLocked(recording string, fallbackWindowMs int, now time.Time) {
	key := comboBudgetKey(recording)
	for k, v := range h.comboBudget {
		if k == key {
			continue
		}
		w := v.WindowMs
		if w <= 0 {
			w = fallbackWindowMs
		}
		if now.Sub(v.WindowStart) >= time.Duration(w)*time.Millisecond {
			delete(h.comboBudget, k)
		}
	}
}

// admitComboBudget atomically checks and charges one dispatch against
// comboName's call budget, reading the configuration once.
//
// The configuration comes from the request's settings holder (ctx), not from a
// fresh GetSettings: admission runs inside a request that already read the row,
// so a direct query would be a second read of data that cannot change within
// the request. Without a holder the lookup still answers correctly, paying one
// row read exactly as before.
//
// The window init, the ceiling check, the increment and the prune all happen
// under one comboBudgetMu hold. The old split (comboBudgetExhausted followed by
// recordComboBudgetCall, two separate locks) let every concurrent request
// observe a free slot before any of them charged it, so N requests slipped past
// a ceiling of 1. A refused call is charged too, so retrying a withheld combo
// cannot beat the cap.
func (h *ChatHandler) admitComboBudget(ctx context.Context, comboName string) bool {
	if h == nil || h.Repo == nil {
		return true
	}
	settings := h.settingsForRequest(ctx)
	if settings == nil {
		return true
	}
	cfg, ok := settings.ComboStrategies[comboName]
	if !ok || cfg.BudgetCalls <= 0 {
		return true
	}
	return h.admitComboBudgetConfig(comboName, cfg)
}

// admitComboBudgetConfig is admitComboBudget's atomic core once the operator's
// configuration is in hand. Splitting it keeps the concurrency contract
// testable without a live settings row, and keeps the row read to exactly one
// per admission.
func (h *ChatHandler) admitComboBudgetConfig(comboName string, cfg db.ComboStrategy) bool {
	if cfg.BudgetCalls <= 0 {
		return true
	}
	windowMs := budgetWindow(cfg)
	now := time.Now()

	h.comboBudgetMu.Lock()
	defer h.comboBudgetMu.Unlock()
	entry := h.comboBudgetEntryLocked(comboName, windowMs, now)
	admitted := entry.Count < cfg.BudgetCalls
	chargeComboBudgetLocked(entry)
	h.pruneComboBudgetLocked(comboName, windowMs, now)
	return admitted
}

// comboBudgetCounter is one combo's spend inside one window.
//
// WindowMs is the window this entry was created under, carried on the entry
// rather than re-read from settings: another combo's prune pass compares
// against *its* window, so an entry that recorded its own window is expired on
// its own terms instead of a neighbour's.
type comboBudgetCounter struct {
	WindowStart time.Time
	WindowMs    int
	Count       int
}

// singleModelFromCombo rewrites a combo ModelInfo into the single-model shape
// for the first member of the chain, so a withheld combo degrades into the
// same request the client would have made without the combo.
//
// The member is resolved through resolveModelEntry, the same function the
// non-combo path uses, rather than through resolvePrefixProvider or a
// hand-written split:
//
//   - resolvePrefixProvider only resolves provider *node* prefixes. It returns
//     nil for an ordinary registry provider ("openai/gpt-4o"), and the
//     fallback used to store the whole "provider/model" string in both
//     Provider and Model, so the request went upstream with the prefixed id
//     and was answered 400. A combo whose first member is a registry provider
//     is the common case, not an edge one.
//   - resolveModelEntry handles the alias, the connection-map spelling and the
//     provider/model split, and sets Model to the unprefixed upstream id, so a
//     degraded request is byte-identical to the one the client would have made
//     without the combo.
//
// The single-name branch (a combo nested in another combo's list) is left to
// resolveModelEntry as well: it expands the nested combo and returns its first
// concrete model, which is what the client's own request for that name would
// have produced.
func (h *ChatHandler) singleModelFromCombo(ctx context.Context, info *ModelInfo, augmented []string) *ModelInfo {
	out := &ModelInfo{ComboModels: nil, Strategy: "", StickyLimit: 0, JudgeModel: ""}
	if len(augmented) > 0 {
		if resolved := h.resolveModelEntry(ctx, augmented[0]); resolved != nil {
			out.Provider = resolved.Provider
			out.Model = resolved.Model
			out.ConnectionID = resolved.ConnectionID
			return out
		}
		// Resolution refused the entry outright. Keep it as the target so the
		// failure the client sees names the member that could not be resolved,
		// rather than silently dispatching to some other model.
		out.Provider = augmented[0]
		out.Model = augmented[0]
		return out
	}
	if info != nil {
		out.Provider = info.Provider
		out.Model = info.Model
		out.ConnectionID = info.ConnectionID
	}
	return out
}
