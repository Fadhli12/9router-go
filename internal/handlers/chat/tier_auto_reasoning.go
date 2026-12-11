package chat

import (
	"context"
	json "encoding/json/v2"
	"strings"

	"9router/proxy/internal/providers"
	"9router/proxy/internal/thinking"
)

// Tier-auto answer reasoning is opt-in per combo: the selected complexity tier
// is mapped to a requested reasoning level, and the level is resolved against
// the serving model's declared thinking levels. The tier is a routing decision;
// the level is a request, not a promise that the upstream chain reasons.
//
// This is deliberately not a second classifier. The bounded tier classifier
// already chose the child; re-reading the turn to choose an effort would spend
// another call and could disagree with the tier that produced the answer.

// tierAutoReasoning is the per-request answer policy selected with the tier.
type tierAutoReasoning struct {
	Tier  tierName
	Level string
}

type tierAutoReasoningKey struct{}

// defaultTierReasoning is used for a tier the operator left out of an enabled
// map. Research maps to high, never to a literal "research" effort: research is
// a complexity tier, not a level any provider understands. Vision defaults to
// medium: seeing an image asks for more than a lookup, not for the deepest
// reasoning, and the operator can still map "vision" explicitly.
var defaultTierReasoning = map[tierName]string{
	tierLow:      "low",
	tierMedium:   "medium",
	tierHigh:     "high",
	tierResearch: "high",
	tierVision:   "medium",
}

func withTierAutoReasoning(ctx context.Context, tier tierName, level string) context.Context {
	if ctx == nil || tier == "" || level == "" {
		return ctx
	}
	return context.WithValue(ctx, tierAutoReasoningKey{}, tierAutoReasoning{Tier: tier, Level: level})
}

func tierAutoReasoningFrom(ctx context.Context) (tierAutoReasoning, bool) {
	if ctx == nil {
		return tierAutoReasoning{}, false
	}
	choice, ok := ctx.Value(tierAutoReasoningKey{}).(tierAutoReasoning)
	return choice, ok && choice.Level != ""
}

type tierExplicitReasoningKey struct{}

// withTierExplicitReasoningFromRequest records, before any converter rewrites
// the body, that the client spoke about reasoning itself. The per-attempt body
// check cannot see a dialect a converter already removed, so the entry point
// keeps this conservative marker for the rest of the request.
func withTierExplicitReasoningFromRequest(ctx context.Context, body []byte) context.Context {
	if ctx == nil {
		return ctx
	}
	if thinking.SuffixIntentFromContext(ctx) != nil || thinking.ModelSuffixIntent(body) != nil ||
		tierBodyExpressesReasoning(body) {
		return context.WithValue(ctx, tierExplicitReasoningKey{}, true)
	}
	return ctx
}

func tierExplicitReasoningFrom(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	explicit, _ := ctx.Value(tierExplicitReasoningKey{}).(bool)
	return explicit
}

// tierReasoningDialectKeys mirrors the top-level keys the thinking pass owns.
// The check is top-level on purpose: a historical reasoning_content inside
// messages[] is not a request intent and must not block the policy forever.
var tierReasoningDialectKeys = []string{
	"thinking", "reasoning_effort", "reasoning", "thinkingConfig",
	"enable_thinking", "thinking_budget", "output_config",
}

func tierBodyExpressesReasoning(body []byte) bool {
	var raw map[string]any
	if json.Unmarshal(body, &raw) != nil || raw == nil {
		return false
	}
	for _, key := range tierReasoningDialectKeys {
		if _, ok := raw[key]; ok {
			return true
		}
	}
	if gc, ok := raw["generationConfig"].(map[string]any); ok {
		if _, ok := gc["thinkingConfig"]; ok {
			return true
		}
	}
	if req, ok := raw["request"].(map[string]any); ok {
		if gc, ok := req["generationConfig"].(map[string]any); ok {
			if _, ok := gc["thinkingConfig"]; ok {
				return true
			}
		}
	}
	if params, ok := raw["params"].(map[string]any); ok {
		for _, key := range []string{"reasoning_effort", "thinking"} {
			if _, ok := params[key]; ok {
				return true
			}
		}
	}
	return false
}

// normalizeTierReasoningLevel accepts only values the thinking pipeline can
// express. An empty or unknown value omits reasoning for that tier rather than
// forwarding a level no provider understands.
func normalizeTierReasoningLevel(raw string) (string, bool) {
	level := strings.ToLower(strings.TrimSpace(raw))
	switch level {
	case "auto", "none":
		return level, true
	}
	if thinking.KnownEffort(level) {
		return level, true
	}
	return "", false
}

// tierReasoningLevel resolves one tier against the operator's map. A tier with
// no entry uses the default; an explicit empty/unknown entry omits reasoning.
func tierReasoningLevel(configured map[string]string, tier tierName) (string, bool) {
	if len(configured) == 0 || tier == "" {
		return "", false
	}
	if raw, ok := configured[string(tier)]; ok {
		return normalizeTierReasoningLevel(raw)
	}
	level, ok := defaultTierReasoning[tier]
	return level, ok
}

// withTierAutoReasoningForCombo is the selection-time hook. It reads the same
// memoized settings row the routing decision used, so enabling the map on a
// tier-auto combo costs no extra query.
func (h *ChatHandler) withTierAutoReasoningForCombo(ctx context.Context, combo string, tier tierName) context.Context {
	if h == nil || h.Repo == nil || combo == "" || tier == "" {
		return ctx
	}
	settings := h.settingsForRequest(ctx)
	if settings == nil {
		return ctx
	}
	cs, ok := settings.ComboStrategies[combo]
	if !ok {
		return ctx
	}
	level, ok := tierReasoningLevel(cs.TierReasoning, tier)
	if !ok {
		return ctx
	}
	return withTierAutoReasoning(ctx, tier, level)
}

// withPinnedTierAutoReasoning reuses the level stored when the tool turn
// opened. A settings change mid-turn must not move the continuation: the model
// holding the tool call planned under the old effort. An older pin with no
// stored level falls back to the current map.
func (h *ChatHandler) withPinnedTierAutoReasoning(ctx context.Context, combo string, tier tierName, pinned string) context.Context {
	if pinned != "" {
		return withTierAutoReasoning(ctx, tier, pinned)
	}
	return h.withTierAutoReasoningForCombo(ctx, combo, tier)
}

// resolveTierAutoReasoningIntent returns the automatic answer intent, or nil
// when the client already expressed one, when the body carries any reasoning
// dialect (including a display-only field), or when the serving model declares
// no reasoning support.
//
// suffixPresent covers a "(level)" override even when its value is unknown:
// the client spoke about reasoning, so the automatic policy stays out.
func resolveTierAutoReasoningIntent(
	ctx context.Context,
	provider, model string,
	body []byte,
	explicit *thinking.Intent,
	suffixPresent bool,
	operatorMode string,
) *thinking.Intent {
	choice, ok := tierAutoReasoningFrom(ctx)
	if !ok || explicit != nil || suffixPresent || tierExplicitReasoningFrom(ctx) {
		return nil
	}
	if thinking.BodyMentionsThinking(body) {
		return nil
	}
	if mode, valid := thinking.NormalizeProviderThinkingMode(operatorMode); valid && mode != "auto" {
		return nil
	}
	return tierReasoningIntentForModel(provider, model, choice.Level)
}

// tierReasoningIntentForModel resolves the requested level against the
// model's own declared levels. No provider is named here: the capability table
// decides what the model accepts, and an unsupported model omits reasoning.
func tierReasoningIntentForModel(provider, model, level string) *thinking.Intent {
	levels := providers.GetThinkingLevels(provider, model)
	if len(levels) == 0 {
		return nil
	}
	level, ok := normalizeTierReasoningLevel(level)
	if !ok {
		return nil
	}
	switch level {
	case "auto":
		return &thinking.Intent{Mode: thinking.ModeAuto}
	case "none":
		return &thinking.Intent{Mode: thinking.ModeNone}
	}
	resolved, ok := tierLevelForModel(level, levels)
	if !ok {
		return nil
	}
	return &thinking.Intent{Mode: thinking.ModeLevel, Level: resolved}
}

// tierLevelForModel maps a requested effort onto the closest level the model
// advertises. It mirrors the writer's rule: an exact match wins, otherwise the
// highest supported level at or below the request, otherwise the lowest one.
func tierLevelForModel(level string, supported []string) (string, bool) {
	for _, candidate := range supported {
		if candidate == level {
			return level, true
		}
	}
	if level == "minimal" {
		for _, candidate := range supported {
			if candidate == "low" {
				return "low", true
			}
		}
	}
	want := tierEffortRank(level)
	if want < 0 {
		return "", false
	}
	best, bestRank := "", -1
	lowest, lowestRank := "", 1<<30
	for _, candidate := range supported {
		if candidate == "none" {
			continue
		}
		rank := tierEffortRank(candidate)
		if rank < 0 {
			continue
		}
		if rank <= want && rank > bestRank {
			best, bestRank = candidate, rank
		}
		if rank < lowestRank {
			lowest, lowestRank = candidate, rank
		}
	}
	if best != "" {
		return best, true
	}
	if lowest != "" {
		return lowest, true
	}
	return "", false
}

func tierEffortRank(level string) int {
	for i, known := range thinking.EffortLevels {
		if known == level {
			return i
		}
	}
	return -1
}
