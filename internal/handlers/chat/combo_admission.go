package chat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/log"
)

// errTierFusionUnsupported refuses a fusion child selected by tier-auto.
//
// Fusion fans out to a panel and a judge without the child's custom prompt,
// response timeout or call budget, so dispatching it under a tier selector
// would serve a contract the operator never configured for that child. The
// refusal is explicit instead of silently expanding fusion's own contract.
var errTierFusionUnsupported = errors.New("tier-auto: fusion child combos are not supported")

// tierFusionSelected reports whether tier-auto chose a child whose strategy is
// fusion. RoutingCombo is set only by resolveTierChild, so an ordinary fusion
// combo (selected directly by the client) never matches and keeps its behavior.
func tierFusionSelected(info *ModelInfo) bool {
	return info != nil && info.RoutingCombo != "" &&
		strings.EqualFold(strings.TrimSpace(info.Strategy), "fusion")
}

// rejectTierFusion answers an explicit refusal for a tier-selected fusion
// child. It reports whether the request was refused. Ordinary fusion is
// untouched: the check needs the RoutingCombo that only tier selection sets.
func rejectTierFusion(w http.ResponseWriter, info *ModelInfo) bool {
	if !tierFusionSelected(info) {
		return false
	}
	log.Warn("combo", "tier-auto fusion child refused", "combo", info.RoutingCombo)
	handlerutil.WriteJSONErrorType(w, http.StatusBadRequest, "invalid_request", "invalid_request",
		fmt.Sprintf("%s: %q", errTierFusionUnsupported, info.RoutingCombo))
	return true
}

// admitComboDispatch charges one dispatch against comboName's call budget.
//
// It reports false when the ceiling is already reached. The check and the
// charge are one atomic step (admitComboBudget), so concurrent requests cannot
// all pass a free-slot check before any of them spends it. The refused request
// is charged too, so retrying a withheld combo cannot beat the cap.
//
// Fusion is not exempt: a fusion turn is one served request (the panel is
// internal fan-out), so it is charged once before the fusion branch. That
// ordering is the explicit ceiling fix: previously fusion returned first and
// bypassed its own cap entirely.
//
// The caller then either refuses a tier-selected child (its selection is the
// contract) or degrades an ordinary combo to its first member, as documented on
// singleModelFromCombo.
//
// ctx is the request context: the budget reads its configuration through the
// request's settings holder, so admission shares the single settings-row read
// the rest of the request path pays instead of querying SQLite again.
func (h *ChatHandler) admitComboDispatch(ctx context.Context, comboName string) bool {
	if h == nil || h.Repo == nil {
		return true
	}
	if h.admitComboBudget(ctx, comboName) {
		return true
	}
	log.Info("combo", "budget ceiling reached, combo withheld", "combo", comboName)
	return false
}

// rejectTierBudget answers a tier-selected child whose call budget is spent.
//
// A tier selector's contract is the child it chose: degrading the turn to the
// child's first member would serve a model the tier never selected, and the
// parent's stored provider would leak into the answer. The refusal is the same
// quota contract the rest of the chat path uses (429 insufficient_quota), not a
// silent fallback. It reports whether the turn was handled; an ordinary combo
// keeps the documented degrade-to-first-member behavior.
func rejectTierBudget(w http.ResponseWriter, info *ModelInfo) bool {
	if info == nil || info.RoutingCombo == "" {
		return false
	}
	log.Warn("combo", "tier-auto child budget exhausted", "combo", info.RoutingCombo)
	handlerutil.WriteJSONErrorType(w, http.StatusTooManyRequests, "insufficient_quota", "insufficient_quota",
		fmt.Sprintf("combo %q call budget exhausted", info.RoutingCombo))
	return true
}

// tierAutoRequest reports whether requested is an explicit tier-auto selector.
//
// Entry points read it before selection so a parent's stored pool is not gated
// as if it were the pool that will serve: the classifier and the selected child
// are gated on the providers they actually dial after selection.
func (h *ChatHandler) tierAutoRequest(ctx context.Context, requested string) bool {
	_, ok := h.tierPlanFor(ctx, requested)
	return ok
}
