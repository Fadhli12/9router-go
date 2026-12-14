package chat

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"9router/proxy/internal/db"
	"9router/proxy/internal/log"
	"9router/proxy/internal/middleware"
)

// Tier-aware auto routing is an opt-in combo strategy: the operator maps task
// complexity tiers to existing child combos, one cheap classifier call reads
// the turn, and exactly one child is dispatched with its own strategy, weights,
// timeout and rotation pool preserved. It is a custom 9router-go feature, not an
// upstream 9router contract; the merged upstream behaviour for nested combos is
// deliberately unchanged.

// tierName is the closed decision vocabulary. Nothing outside this set can
// select a child: the classifier's raw reply is never used as a destination.
type tierName string

const (
	tierLow      tierName = "low"
	tierMedium   tierName = "medium"
	tierHigh     tierName = "high"
	tierResearch tierName = "research"
	// tierVision is not a difficulty label. It is the deterministic
	// input-modality route the optional tierChildren["vision"] child serves,
	// selected only when the current user turn carries image/pdf/video input.
	tierVision tierName = "vision"
)

// tierClassifierVocabulary is the four difficulty labels the classifier may
// answer. parseClassifierTier enforces it, so a model reply of "vision" is
// never a decision even though the child map accepts the vision key.
var tierClassifierVocabulary = []tierName{tierLow, tierMedium, tierHigh, tierResearch}

// tierChildVocabulary is the destination set: the four difficulty tiers plus
// the optional deterministic vision route.
var tierChildVocabulary = []tierName{tierLow, tierMedium, tierHigh, tierResearch, tierVision}

// Reasons are observable labels, never prompt text or credentials.
const (
	tierReasonClassifier             = "classifier"
	tierReasonClassifierError        = "classifier-error"
	tierReasonClassifierUnconfigured = "classifier-unconfigured"
	tierReasonUnknown                = "unknown-tier"
	tierReasonPinnedTool             = "pinned-tool"
	tierReasonVisionCapability       = "vision-capability"
	// tierReasonAdaptiveTool marks a continuation that moved to another tier
	// at a portable tool boundary under the opt-in continuation policy.
	tierReasonAdaptiveTool = "adaptive-tool-boundary"
)

// tierContinuationMode is the closed set of tool-continuation policies.
type tierContinuationMode string

// tierPlaintextReasoningReplayOpenAI is the only accepted value of the
// plaintext reasoning replay policy. It names the canonical OpenAI
// assistant-message field (reasoning_content); the standalone "reasoning"
// alias is not replayed in v1 because the outbound normalizer may canonicalize
// it, so a byte-for-byte round trip is not proven.
const tierPlaintextReasoningReplayOpenAI = "openai-reasoning-content"

// tierSelectiveFallbackCompatibleOnly is the only accepted value of the
// selective fallback policy. It narrows an adaptive continuation's destination
// pool to the seats that can actually carry the turn - and, at dispatch, to the
// connections that prove the same wire (plus the exact approved pair when
// canonical plaintext reasoning is replayed) - instead of refusing the whole
// child because one seat cannot. The policy lives on the parent combo only and
// never adds a seat, provider or pool.
const tierSelectiveFallbackCompatibleOnly = "compatible-only"

// Continuation policies. Strict pinning is the default and the only behavior
// existing tier-auto combos get; reclassify-portable is an explicit opt-in.
const (
	tierContinuationPin                tierContinuationMode = "pin"
	tierContinuationReclassifyPortable tierContinuationMode = "reclassify-portable"
)

const (
	// A classifier call is one small completion. The floor keeps a configured
	// value from turning it into a no-op, and the ceiling keeps a bad setting
	// from outliving the request it classifies.
	defaultTierClassifierTimeout = 8 * time.Second
	minTierClassifierTimeout     = 100 * time.Millisecond
	maxTierClassifierTimeout     = 30 * time.Second
	// Only the latest user intent plus a bounded amount of preceding USER
	// context is sent. Tool output, assistant prose and system prompts are
	// excluded: they are the bulk of a long agent turn and are not what the
	// user is asking for.
	defaultTierClassifierMaxChars = 2000
	minTierClassifierMaxChars     = 128
	maxTierClassifierMaxChars     = 16000
	maxTierContextTurns           = 3
	// A selection may be applied at the entry point and, if a fallback combo
	// is itself tier-auto, once more. More than that is a dynamic cycle.
	maxTierRouteDepth = 2
)

// tierPlanConfig is the validated, data-only description of one tier-auto
// combo. It carries combo names, never provider or model names.
type tierPlanConfig struct {
	ClassifierModel string
	Timeout         time.Duration
	MaxChars        int
	Children        map[tierName]string
	Fallback        tierName
	// VisionConfigured records that the operator wrote a "vision" key, even
	// an empty one. An absent key keeps the pre-vision classifier route for
	// media turns; an explicit but unusable mapping is a visible 400.
	VisionConfigured bool
	// ReclassifyPortable is true only when the operator opted into adaptive
	// tool-boundary routing (tierContinuationPolicy="reclassify-portable").
	// The zero value keeps strict pinning for every existing combo.
	ReclassifyPortable bool
	// SelectiveFallback is true only when the operator opted into filtering an
	// adaptive continuation's destination seats instead of the whole-child
	// gate (tierSelectiveFallback="compatible-only"). It has no effect on a
	// fresh turn or on a pinned continuation: those keep their existing paths.
	SelectiveFallback bool
	// PlaintextReasoningReplay is true only when the operator opted into
	// preserving canonical assistant reasoning_content history across an
	// adaptive switch (tierPlaintextReasoningReplay=
	// "openai-reasoning-content"). It is a policy switch, never a claim that
	// the history was generated by any particular model.
	PlaintextReasoningReplay bool
	// PlaintextReasoningConnections is the explicit set of concrete provider
	// connection ids approved for that replay. Every source and destination
	// attempt, rotation candidates included, must resolve to one of these.
	PlaintextReasoningConnections map[string]struct{}
	// PlaintextReasoningModels is the paired half: per connection id, the
	// exact resolved models approved on it. A listed connection serving any
	// other model is denied, so one seat's approval never transfers.
	PlaintextReasoningModels map[string]map[string]struct{}
}

// tierDecision is the typed outcome. ChildCombo is always one of the configured
// children (or empty when the plan is unusable), never classifier text.
type tierDecision struct {
	Tier                 tierName
	ChildCombo           string
	Reason               string
	ClassifierTokens     int
	ClassifierCostMicros int64
}

// tierUsage is the classifier's measured spend. Both fields are request-local:
// tokens come from the reply or the canonical usage observer, cost from the
// same observer.
type tierUsage struct {
	Tokens     int
	CostMicros int64
}

// tierOutcome bundles the routed ModelInfo with the decision that produced it.
type tierOutcome struct {
	Info     *ModelInfo
	Decision tierDecision
}

// tierClassifierFunc is the classifier seam. The production value issues one
// ordinary forwarded completion; tests replace it to drive decisions offline.
type tierClassifierFunc func(ctx context.Context, model string, body []byte, maxChars int) (tierName, tierUsage, error)

var tierClassifier tierClassifierFunc

// tierContinuationPolicy normalizes the operator value to the closed set.
// An absent, unknown or malformed value is the strict default.
func tierContinuationPolicy(raw string) tierContinuationMode {
	if strings.EqualFold(strings.TrimSpace(raw), string(tierContinuationReclassifyPortable)) {
		return tierContinuationReclassifyPortable
	}
	return tierContinuationPin
}

// tierSelectiveFallbackPolicy normalizes the operator value to the opt-in
// decision. Absent, unknown or malformed values are the strict default: the
// whole-child destination gate stays in force.
func tierSelectiveFallbackPolicy(raw string) bool {
	return strings.EqualFold(strings.TrimSpace(raw), tierSelectiveFallbackCompatibleOnly)
}

func parseTierFrom(vocabulary []tierName, raw string) (tierName, bool) {
	normalized := tierName(strings.ToLower(strings.TrimSpace(raw)))
	for _, known := range vocabulary {
		if normalized == known {
			return known, true
		}
	}
	return "", false
}

// parseTierName is the child-map allowlist boundary: it accepts the four
// difficulty tiers and the optional vision destination.
func parseTierName(raw string) (tierName, bool) {
	return parseTierFrom(tierChildVocabulary, raw)
}

// parseClassifierTier is the classifier-reply boundary. It deliberately knows
// only the four difficulty labels: "vision" is a deterministic media route,
// never something the classifier can choose.
func parseClassifierTier(raw string) (tierName, bool) {
	return parseTierFrom(tierClassifierVocabulary, raw)
}

// tierPlanFromStrategy validates the operator's JSON into a plan. Unknown tier
// keys and empty children are dropped rather than becoming destinations.
func tierPlanFromStrategy(cs db.ComboStrategy) tierPlanConfig {
	cfg := tierPlanConfig{
		ClassifierModel: strings.TrimSpace(cs.TierClassifierModel),
		Timeout:         time.Duration(cs.TierClassifierTimeoutMs) * time.Millisecond,
		MaxChars:        cs.TierClassifierMaxChars,
		Children:        make(map[tierName]string, len(cs.TierChildren)),
		Fallback:        tierMedium,
	}
	if cfg.Timeout < minTierClassifierTimeout || cfg.Timeout > maxTierClassifierTimeout {
		cfg.Timeout = defaultTierClassifierTimeout
	}
	if cfg.MaxChars < minTierClassifierMaxChars || cfg.MaxChars > maxTierClassifierMaxChars {
		cfg.MaxChars = defaultTierClassifierMaxChars
	}
	if fallback, ok := parseTierName(cs.TierFallback); ok {
		cfg.Fallback = fallback
	}
	cfg.ReclassifyPortable = tierContinuationPolicy(cs.TierContinuationPolicy) == tierContinuationReclassifyPortable
	cfg.SelectiveFallback = tierSelectiveFallbackPolicy(cs.TierSelectiveFallback)
	if len(cs.TierPlaintextReasoningConnections) > 0 {
		cfg.PlaintextReasoningConnections = make(map[string]struct{}, len(cs.TierPlaintextReasoningConnections))
		for _, id := range cs.TierPlaintextReasoningConnections {
			if id = strings.TrimSpace(id); id != "" {
				cfg.PlaintextReasoningConnections[id] = struct{}{}
			}
		}
	}
	if len(cs.TierPlaintextReasoningModels) > 0 {
		cfg.PlaintextReasoningModels = make(map[string]map[string]struct{}, len(cs.TierPlaintextReasoningModels))
		for connID, models := range cs.TierPlaintextReasoningModels {
			if connID = strings.TrimSpace(connID); connID == "" {
				continue
			}
			approved := make(map[string]struct{}, len(models))
			for _, model := range models {
				if model = strings.TrimSpace(model); model != "" {
					approved[model] = struct{}{}
				}
			}
			if len(approved) > 0 {
				cfg.PlaintextReasoningModels[connID] = approved
			}
		}
	}
	// The replay value alone is not an armed policy: without at least one
	// approved connection/model pair every seat check would deny, so the plan
	// records the half-configured state as disabled instead of
	// enabled-but-unusable.
	cfg.PlaintextReasoningReplay = strings.EqualFold(strings.TrimSpace(cs.TierPlaintextReasoningReplay), tierPlaintextReasoningReplayOpenAI) &&
		len(cfg.PlaintextReasoningConnections) > 0 && len(cfg.PlaintextReasoningModels) > 0
	for rawTier, rawChild := range cs.TierChildren {
		tier, ok := parseTierName(rawTier)
		if !ok {
			continue
		}
		if tier == tierVision {
			cfg.VisionConfigured = true
		}
		child := strings.TrimSpace(rawChild)
		if child == "" {
			continue
		}
		cfg.Children[tier] = child
	}
	return cfg
}

// tierPlanFor reads the effective per-combo settings. Only an explicit
// per-combo "tier-auto" strategy opts in; the global combo strategy cannot turn
// every combo into a selector.
func (h *ChatHandler) tierPlanFor(ctx context.Context, comboName string) (tierPlanConfig, bool) {
	if h == nil || h.Repo == nil || comboName == "" {
		return tierPlanConfig{}, false
	}
	settings := h.settingsForRequest(ctx)
	if settings == nil {
		return tierPlanConfig{}, false
	}
	cs, ok := settings.ComboStrategies[comboName]
	if !ok || !strings.EqualFold(strings.TrimSpace(cs.Strategy), "tier-auto") {
		return tierPlanConfig{}, false
	}
	return tierPlanFromStrategy(cs), true
}

// tierFallback returns the named fallback decision. The child may be empty when
// the operator mapped no child for the fallback tier; the caller turns that into
// a visible configuration error instead of flattening the parent pool.
func tierFallback(cfg tierPlanConfig, reason string, usage tierUsage) tierDecision {
	tier := cfg.Fallback
	if _, ok := parseClassifierTier(string(tier)); !ok {
		tier = tierMedium
	}
	return tierDecision{
		Tier: tier, ChildCombo: cfg.Children[tier], Reason: reason,
		ClassifierTokens: usage.Tokens, ClassifierCostMicros: usage.CostMicros,
	}
}

// decideTier runs the bounded classifier and maps its typed answer to a child.
//
// Failure policy is explicit: a classifier error, timeout or out-of-vocabulary
// answer uses the named fallback tier (medium by default). Client cancellation
// is not a classifier failure and is propagated, so a gone client does not
// start a fallback route.
func (h *ChatHandler) decideTier(ctx context.Context, cfg tierPlanConfig, body []byte) (tierDecision, error) {
	if err := ctx.Err(); err != nil {
		return tierDecision{}, err
	}
	if cfg.ClassifierModel == "" {
		return tierFallback(cfg, tierReasonClassifierUnconfigured, tierUsage{}), nil
	}
	classify := tierClassifier
	if classify == nil {
		classify = h.classifyTierUpstream
	}
	// Reserve the classifier's own TPM before spending it. The request already
	// holds its RPM/concurrency slot, so this must not acquire another one.
	estimate := cfg.MaxChars/3 + 256
	settle, reserved := h.reserveClassifierTPM(ctx, estimate)
	if !reserved {
		return tierDecision{}, &middleware.CallerBudgetRefusal{Axis: "tpm_classifier"}
	}
	classifierCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	tier, usage, err := classify(classifierCtx, cfg.ClassifierModel, body, cfg.MaxChars)
	settle(usage.Tokens)
	// Authorization failures are policy decisions, not transient classifier
	// failures. Preserve their typed 403/503 semantics instead of routing a
	// fallback answer that the caller did not authorize.
	var denied *ErrModelNotAllowed
	if errors.As(err, &denied) || IsPolicyUnavailable(err) {
		return tierDecision{}, err
	}
	if admissionErr := h.admitAfterClassifier(ctx, body, cfg, usage); admissionErr != nil {
		return tierDecision{}, admissionErr
	}
	if err != nil {
		if parentErr := ctx.Err(); parentErr != nil {
			return tierDecision{}, parentErr
		}
		log.Warn("combo", "tier-auto classifier failed, using named fallback",
			"fallback", cfg.Fallback, "error", err)
		return tierFallback(cfg, tierReasonClassifierError, usage), nil
	}
	if _, ok := parseClassifierTier(string(tier)); !ok {
		return tierFallback(cfg, tierReasonUnknown, usage), nil
	}
	child, ok := cfg.Children[tier]
	if !ok || child == "" {
		return tierDecision{}, fmt.Errorf("tier-auto: no child combo configured for tier %q", tier)
	}
	return tierDecision{
		Tier: tier, ChildCombo: child, Reason: tierReasonClassifier,
		ClassifierTokens: usage.Tokens, ClassifierCostMicros: usage.CostMicros,
	}, nil
}

// reserveClassifierTPM charges the classifier's bounded prompt against the
// caller's token bucket. It is an independent charge: the answer's reservation
// is left untouched, so a classifier that fails, or a child that is denied,
// cannot make the classifier spend disappear.
func (h *ChatHandler) reserveClassifierTPM(ctx context.Context, estimate int) (func(int), bool) {
	key := middleware.AuthenticatedApiKeyFromContext(ctx)
	if h == nil || h.RateLimiter == nil || key == nil {
		return func(int) {}, true
	}
	return h.RateLimiter.ReserveClassifierTPM(ctx, h.rateLimitDefaults(), key, estimate)
}

// admitAfterClassifier is the post-classifier budget gate. The pre-handler
// checks ran once, before the classifier spent anything; the usage ledger is
// written asynchronously, so re-reading it here would miss that spend. The
// admission-time baseline captured by RequireRateLimit plus the local classifier
// spend is the only non-double-counting view.
func (h *ChatHandler) admitAfterClassifier(ctx context.Context, body []byte, cfg tierPlanConfig, usage tierUsage) error {
	// A provider that omitted usage, or a malformed capture, must not turn the
	// gate off. Fall back to a conservative estimate rather than skipping.
	tokens := usage.Tokens
	if tokens <= 0 {
		tokens = len(tierContextForClassifier(body, cfg.MaxChars))/3 + tierClassifierMaxTokens
	}
	if tokens <= 0 {
		tokens = tierClassifierMaxTokens
	}
	if key := middleware.AuthenticatedApiKeyFromContext(ctx); key != nil && h.RateLimiter != nil {
		if h.RateLimiter.TPMHeadroom(ctx, h.rateLimitDefaults(), key) <= 0 {
			return &middleware.CallerBudgetRefusal{Axis: "tpm"}
		}
	}
	state := middleware.CallerSpendStateFrom(ctx)
	if state == nil {
		return nil
	}
	// An unpriceable classifier under a hard dollar ceiling cannot be admitted
	// safely. Refuse the final dispatch rather than inventing a cheap floor.
	if usage.CostMicros <= 0 && state.HasHardCostBudget() {
		return &middleware.CallerBudgetRefusal{Axis: "budget_cost_unknown"}
	}
	finalEstimate := middleware.EstimatePromptTokens(body)
	return state.AdmitLocalSpend(int64(tokens), usage.CostMicros, finalEstimate)
}
