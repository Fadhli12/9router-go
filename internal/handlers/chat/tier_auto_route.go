package chat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/log"
	"9router/proxy/internal/middleware"
)

// tierRouteSelection rides the request context: Requested is the combo the
// client named (kept for audit), Child is the combo whose behaviour governs.
type tierRouteSelection struct {
	Requested string
	Child     string
}

type tierRouteSelectionKey struct{}
type tierRouteDepthKey struct{}

func withTierRouteSelection(ctx context.Context, requested, child string) context.Context {
	return context.WithValue(ctx, tierRouteSelectionKey{}, tierRouteSelection{Requested: requested, Child: child})
}

func tierRouteSelectionFrom(ctx context.Context) (tierRouteSelection, bool) {
	if ctx == nil {
		return tierRouteSelection{}, false
	}
	sel, ok := ctx.Value(tierRouteSelectionKey{}).(tierRouteSelection)
	return sel, ok
}

// tierRoutingCombo returns the child combo when tier-auto selected one, else
// the caller's combo. Settings and rotation state are keyed by this value.
func tierRoutingCombo(ctx context.Context, fallback string) string {
	if sel, ok := tierRouteSelectionFrom(ctx); ok && sel.Child != "" &&
		(fallback == sel.Requested || fallback == sel.Child) {
		return sel.Child
	}
	return fallback
}

// tierRequestedCombo returns the client's original combo for audit fields.
func tierRequestedCombo(ctx context.Context, fallback string) string {
	if sel, ok := tierRouteSelectionFrom(ctx); ok && sel.Requested != "" &&
		(fallback == sel.Requested || fallback == sel.Child) {
		return sel.Requested
	}
	return fallback
}

func withTierRouteDepth(ctx context.Context) context.Context {
	depth := 0
	if ctx != nil {
		depth, _ = ctx.Value(tierRouteDepthKey{}).(int)
	}
	return context.WithValue(ctx, tierRouteDepthKey{}, depth+1)
}

func tierRouteDepth(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	depth, _ := ctx.Value(tierRouteDepthKey{}).(int)
	return depth
}

// applyTierAutoRouting is the entry-point hook shared by Chat Completions,
// Messages and Responses. It is a no-op unless the requested combo opted in.
//
// The child is selected and resolved before any of the parent's custom prompt,
// timeout, budget or strategy state is loaded, so the selected child's whole
// routing contract applies. The parent name stays on the context for usage
// audit. A configured-but-unusable tier-auto plan returns an error: silently
// dispatching the flattened union of every tier would be the failure this
// strategy exists to prevent.
func (h *ChatHandler) applyTierAutoRouting(ctx context.Context, prefs providerPreferences, requested string, info *ModelInfo, body []byte) (context.Context, tierOutcome, error) {
	out := tierOutcome{Info: info}
	if h == nil || h.Repo == nil || info == nil {
		return ctx, out, nil
	}
	cfg, ok := h.tierPlanFor(ctx, requested)
	if !ok {
		return ctx, out, nil
	}
	// One live-catalog memo for this request, shared by the vision route and
	// the capability filter. It is returned on ctx so the dispatch loop reuses
	// the same fetches instead of resolving a feed per seat.
	ctx = withTierVisionFeedMemo(ctx)
	// The client's own reasoning intent is recorded on the original body,
	// before any converter can strip the dialect that expressed it.
	ctx = withTierExplicitReasoningFromRequest(ctx, body)
	if tierRouteDepth(ctx) >= maxTierRouteDepth {
		return ctx, out, fmt.Errorf("tier-auto: route depth exceeded for combo %q", requested)
	}

	// A tool continuation reuses the child and model that opened the turn. The
	// classifier runs only for a genuine new user ask.
	pinKey := tierConversationKey(ctx, body, requested)
	ctx = context.WithValue(ctx, tierDispatchPinKey{}, pinKey)
	isToolContinuation := tierIsToolContinuation(body)
	// A Responses tool output is a continuation the generic detector does not
	// know (custom_tool_call_output, local_shell_call_output, ...). The pinned
	// model emitted the call, so it stays on the pin instead of being
	// classified as a fresh ask.
	if !isToolContinuation && tierHasUnrecognizedToolContinuation(body) {
		isToolContinuation = true
	}
	if pinKey != "" && isToolContinuation {
		if pin, ok := h.tierPinGet(pinKey); ok {
			ctx = withTierPinSource(ctx, pin)
			ctx = withTierReasoningReplayContinuation(ctx)
			// An active tool turn is a continuity contract. If its pinned child
			// was removed, denied, or no longer holds the pinned model, say so;
			// silently reclassifying would move the continuation to a model that
			// never saw the tool call.
			// The pin records the tier that opened the turn. Prefer it over the
			// reverse child map, which is unordered when one child serves two
			// labels; a legacy pin without a tier still falls back to that map.
			tier, mapped := pin.Tier, pin.Tier != "" && cfg.Children[pin.Tier] == pin.Child
			if !mapped && pin.Tier == "" {
				tier, mapped = tierForChild(cfg, pin.Child)
			}
			if !mapped {
				return ctx, out, fmt.Errorf("tier-auto: pinned child %q is no longer configured for combo %q", pin.Child, requested)
			}
			childInfo, err := h.resolveTierChild(ctx, prefs, requested, pin.Child)
			if err != nil {
				return ctx, out, fmt.Errorf("tier-auto: pinned child %q is unusable: %w", pin.Child, err)
			}
			if pin.Model == "" {
				return ctx, out, errTierContinuityLost
			}
			if !slices.Contains(childInfo.ComboModels, pin.Model) {
				return ctx, out, fmt.Errorf("tier-auto: pinned model %q left child %q", pin.Model, pin.Child)
			}
			// Adaptive routing is opt-in and narrow. Every unproven transcript,
			// wire pair or destination keeps the pin; a terminal refusal
			// (authorization, policy, budget) is returned unchanged.
			if cfg.ReclassifyPortable {
				adaptCtx, adaptOut, switched, adaptErr := h.tryTierAdaptiveContinuation(ctx, prefs, requested, cfg, pin, body)
				if adaptErr != nil {
					return ctx, out, adaptErr
				}
				if switched {
					return adaptCtx, adaptOut, nil
				}
				// The pinned path still carries the replay policy and the
				// fingerprints admitted on this request; the successful-dispatch
				// hook is the only place that writes them to the ledger.
				ctx = adaptCtx
			}
			// Tool results belong to their emitter. A singleton prevents child
			// ranking, provider ordering, or fallback from selecting a sibling.
			childInfo.ComboModels = []string{pin.Model}
			childInfo.Strategy = "fallback"
			if serving := h.resolveModelEntry(ctx, pin.Model); serving != nil {
				childInfo.Provider = serving.Provider
				childInfo.Model = serving.Model
				childInfo.ConnectionID = serving.ConnectionID
			}
			ctx = withTierRouteSelection(ctx, requested, pin.Child)
			if !tierExplicitReasoningFrom(ctx) {
				ctx = h.withPinnedTierAutoReasoning(ctx, requested, tier, pin.Reasoning)
			}
			decision := tierDecision{Tier: tier, ChildCombo: pin.Child, Reason: tierReasonPinnedTool}
			log.Info("combo", "tier-auto pinned tool turn",
				"combo", requested, "tier", tier, "child", pin.Child, "model", pin.Model)
			return ctx, tierOutcome{Info: childInfo, Decision: decision}, nil
		}
	}

	if isToolContinuation {
		return ctx, out, errTierContinuityLost
	}

	// Visual media on the current user turn is a deterministic capability
	// route, not a difficulty judgement: when the operator mapped a vision
	// child, it is selected before the classifier runs. An absent mapping keeps
	// the pre-vision classifier route unchanged. DetectRequiredCapabilities
	// scans only the trailing user run, so media from older turns cannot pin a
	// later text turn here.
	if cfg.VisionConfigured {
		required := DetectRequiredCapabilities(body)
		if tierNeedsVision(required) {
			child := cfg.Children[tierVision]
			if child == "" {
				return ctx, out, fmt.Errorf("%w: tierChildren.vision has no child combo", errTierVisionUnavailable)
			}
			// The vision route carries the exact pin entry it wrote on the
			// returned context; no read-back can capture a concurrent re-pin.
			return h.applyTierVisionRouting(ctx, prefs, requested, child, required, pinKey)
		}
	}

	decision, err := h.decideTier(ctx, cfg, body)
	if err != nil {
		return ctx, out, err
	}
	out.Decision = decision
	childInfo, err := h.resolveTierChild(ctx, prefs, requested, decision.ChildCombo)
	if err != nil {
		return ctx, out, err
	}
	out.Info = childInfo
	ctx = withTierRouteSelection(ctx, requested, decision.ChildCombo)
	if !tierExplicitReasoningFrom(ctx) {
		ctx = h.withTierAutoReasoningForCombo(ctx, requested, decision.Tier)
	}
	if pinKey != "" && len(childInfo.ComboModels) > 0 {
		reasoning, _ := tierAutoReasoningFrom(ctx)
		opened := h.tierPinSet(pinKey, tierPinEntry{Tier: decision.Tier, Child: decision.ChildCombo, Reasoning: reasoning.Level})
		ctx = withTierPinSource(ctx, opened)
	}
	log.Info("combo", "tier-auto selected",
		"combo", requested, "tier", decision.Tier, "child", decision.ChildCombo, "reason", decision.Reason)
	return ctx, out, nil
}

// resolveTierChild resolves one configured child and enforces the same safety
// every path (classifier or pinned) needs: no self-route, no nested selector,
// a usable combo, and the caller's model access.
func (h *ChatHandler) resolveTierChild(ctx context.Context, prefs providerPreferences, requested, child string) (*ModelInfo, error) {
	if child == "" {
		return nil, fmt.Errorf("tier-auto: combo %q has no child for the selected tier", requested)
	}
	if child == requested {
		return nil, fmt.Errorf("tier-auto: combo %q routes to itself", requested)
	}
	childCtx := withTierRouteDepth(ctx)
	childInfo, err := h.resolveModelForRequest(childCtx, prefs, child)
	if err != nil {
		return nil, fmt.Errorf("tier-auto: resolve child %q: %w", child, err)
	}
	if childInfo == nil || len(childInfo.ComboModels) == 0 {
		return nil, fmt.Errorf("tier-auto: child %q is not a usable combo", child)
	}
	if strings.EqualFold(strings.TrimSpace(childInfo.Strategy), "tier-auto") {
		return nil, fmt.Errorf("tier-auto: child %q is itself tier-auto; nested selectors are not supported", child)
	}
	if key := middleware.AuthenticatedApiKeyFromContext(ctx); key != nil {
		if err := h.checkModelAccessCtx(ctx, key, child); err != nil {
			return nil, err
		}
	}
	childInfo.RoutingCombo = child
	return childInfo, nil
}

// errTierUnsupportedCapability is returned when the selected tier's own pool
// cannot serve a hard capability. Borrowing a model from another pool would
// break the tier decision, so the request is refused explicitly instead.
var errTierUnsupportedCapability = errors.New("tier-auto: selected tier cannot serve required capabilities")

// applyTierCapacityPolicy keeps a tier-selected dispatch inside its chosen
// child. Capacity adapters may prepend models from other providers and replace
// the child's strategy with the adapter's; both would undo the selection. Every
// seat that cannot serve a hard capability is removed from the pool, and the
// filtered list is written back to info so the fusion path sees the same one.
// An unsupported pinned emitter is a refusal, never a switch to a sibling.
func (h *ChatHandler) applyTierCapacityPolicy(ctx context.Context, info *ModelInfo, augmented []string, strategy string, injected []string, required map[string]bool) ([]string, string, []string, error) {
	if info == nil || info.RoutingCombo == "" {
		return augmented, strategy, injected, nil
	}
	if len(required) == 0 {
		return info.ComboModels, info.Strategy, nil, nil
	}
	hard := requiredHardCaps(required)
	kept := h.tierCapableSeats(ctx, info.ComboModels, hard)
	if len(kept) == 0 {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, "", nil, ctxErr
		}
		return nil, "", nil, fmt.Errorf("%w: %s", errTierUnsupportedCapability, keysString(required))
	}
	if len(kept) != len(info.ComboModels) {
		info.ComboModels = kept
		h.setTierChildPrimary(ctx, info, kept)
	}
	return info.ComboModels, info.Strategy, nil, nil
}

// tierFallbackAllowed prevents a selected child from escaping its pool through
// any combo-level fallback. Model fallback within the child remains available
// for fresh turns; pinned tool continuations contain only their emitter.
func (h *ChatHandler) tierFallbackAllowed(ctx context.Context, _ string) bool {
	sel, ok := tierRouteSelectionFrom(ctx)
	return !ok || sel.Child == ""
}

// writeTierRoutingHeaders exposes the decision without prompt text or secrets.
// The child combo rides the existing provider/model headers too, but the tier
// header is what a probe can assert without guessing a model id.
func writeTierRoutingHeaders(w http.ResponseWriter, decision tierDecision) {
	if w == nil || decision.Tier == "" {
		return
	}
	w.Header().Set("X-9Router-Tier", string(decision.Tier))
	w.Header().Set("X-9Router-Tier-Reason", decision.Reason)
	if decision.ChildCombo != "" {
		w.Header().Set("X-9Router-Tier-Combo", decision.ChildCombo)
	}
}

type tierDispatchPinKey struct{}

func tierDispatchPin(ctx context.Context) string {
	key, _ := ctx.Value(tierDispatchPinKey{}).(string)
	return key
}

var errTierContinuityLost = errors.New("tier-auto: tool continuation affinity is unavailable; resend complete conversation history or start a new user turn")

// writeTierCapacityError keeps a cancelled request a cancellation. The
// capacity filter can return ctx.Err() when seat checks were abandoned, and
// answering that as a 400 blamed the client for a request it cancelled.
func writeTierCapacityError(ctx context.Context, w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	if (ctx != nil && ctx.Err() != nil) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		writeTierError(ctx, w, err)
		return
	}
	handlerutil.WriteJSONError(w, http.StatusBadRequest, err.Error())
}

// writeTierError keeps a tier-auto configuration failure observable. A client
// cancellation is answered as one, never as a bad gateway.
func writeTierError(ctx context.Context, w http.ResponseWriter, err error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.Canceled) {
			w.WriteHeader(StatusClientClosedRequest)
			_, _ = w.Write([]byte(clientClosedBody))
			return
		}
		w.WriteHeader(http.StatusGatewayTimeout)
		_, _ = w.Write([]byte(`{"error":{"message":"request deadline exceeded","type":"deadline_exceeded"}}`))
		return
	}
	if errors.Is(err, errTierContinuityLost) {
		handlerutil.WriteJSONErrorType(w, http.StatusConflict, "tool_continuity_lost", "tool_continuity_lost", errTierContinuityLost.Error())
		return
	}
	var denied *ErrModelNotAllowed
	if IsPolicyUnavailable(err) || errors.As(err, &denied) {
		writeModelAccessError(w, err)
		return
	}
	var refusal *middleware.CallerBudgetRefusal
	if errors.As(err, &refusal) {
		switch refusal.Axis {
		case "budget_tokens", "budget_cost", "budget_cost_unknown":
			handlerutil.WriteJSONErrorType(w, http.StatusPaymentRequired, "budget_exhausted", "budget_exhausted",
				"Caller budget is exhausted for this request.")
		case "token_quota":
			handlerutil.WriteJSONErrorType(w, http.StatusTooManyRequests, "insufficient_quota", "insufficient_quota",
				"Caller token quota is exhausted for this request.")
		default:
			handlerutil.WriteJSONErrorType(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limit_error",
				"Caller rate limit has no room for the classifier and the answer.")
		}
		return
	}
	// The optional vision child is a request-side capability refusal, not a
	// gateway failure: the operator mapped it, but it is missing, unusable, or
	// cannot serve the media. Auth and policy errors were answered above, so
	// this sentinel never masks their 403/503.
	if errors.Is(err, errTierVisionUnavailable) {
		handlerutil.WriteJSONErrorType(w, http.StatusBadRequest, "invalid_request", "invalid_request", err.Error())
		return
	}
	w.WriteHeader(http.StatusBadGateway)
	_, _ = w.Write(upstreamErrorBody(err.Error()))
}
