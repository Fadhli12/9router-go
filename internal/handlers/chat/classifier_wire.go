package chat

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"reflect"
	"strconv"

	"9router/proxy/internal/providers"
	"9router/proxy/internal/proxy/executor"
)

// This file owns the classifier sub-call's wire contract: which dispatch lanes
// can honour its fixed output ceiling, and the last-pass bound applied to the
// body those lanes receive. The routing decision itself stays in
// tier_auto.go / tier_auto_classifier.go.

// classifierLaneRefusal reports whether a classifier sub-call can run on the
// resolved dispatch lane while its 32-token ceiling stays guaranteed.
//
// The supported lanes are the shared OpenAI passthrough (registered as
// ForwardOpenAI) and the generic forwarder used when no executor claims the
// provider. Every other lane owns the body after this handler hands it over:
// Codex deletes all three output-limit fields, OpenCode and OpenCode Go raise
// them to their reasoning floor, Muse does the same, and the native Gemini and
// Claude lanes rewrite the envelope. A handler-side clamp cannot bind those,
// so they are refused explicitly rather than served with a ceiling nobody
// enforces.
func classifierLaneRefusal(exec executor.Executor, cfg *providers.ProviderConfig, claudeNative, upstreamClaude, customJSON bool) error {
	refuse := func(lane string) error {
		return &ErrPolicyUnavailable{Message: fmt.Sprintf(
			"tier-auto: classifier lane %s is not supported; configure an OpenAI-compatible classifier model", lane)}
	}
	switch {
	case customJSON:
		return refuse("custom-json")
	case claudeNative || upstreamClaude:
		return refuse("claude-messages")
	case cfg != nil && cfg.IsGeminiNative():
		return refuse("gemini-native")
	case exec == nil:
		return nil
	case sameExecutor(exec, executor.ForwardOpenAI):
		return nil
	default:
		return refuse("provider-executor")
	}
}

// sameExecutor compares two executor function values by the code they run.
// Go function values are not comparable, but the registry hands out the same
// top-level function for a given lane, so pointer identity answers "is this
// the shared passthrough?" without a provider-id table.
func sameExecutor(a, b executor.Executor) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

// classifierOutputBudgetFields is every output-budget spelling that can be on
// the classifier wire after a translation.
var classifierOutputBudgetFields = []string{"max_tokens", "max_completion_tokens", "max_output_tokens"}

// classifierReasoningFields is every top-level reasoning control the unified
// thinking pass can write. None of them belongs on a classifier request.
var classifierReasoningFields = []string{
	"reasoning_effort", "reasoning", "thinking", "thinkingConfig",
	"thinking_budget", "output_config", "enable_thinking",
}

// enforceClassifierOutputCeiling bounds the final classifier payload: every
// output-budget field is capped at tierClassifierMaxTokens, a missing budget is
// written, and every reasoning control is removed.
//
// It runs after the unified thinking pass so no writer can widen the budget
// behind it. It refuses a body it cannot read or a budget that is not a
// positive integer instead of guessing a value.
func enforceClassifierOutputCeiling(body []byte) ([]byte, error) {
	var m map[string]jsontext.Value
	if err := json.Unmarshal(body, &m); err != nil || m == nil {
		return nil, fmt.Errorf("body is not a JSON object")
	}
	changed := false
	for _, field := range classifierReasoningFields {
		if _, ok := m[field]; ok {
			delete(m, field)
			changed = true
		}
	}
	bounded := false
	for _, field := range classifierOutputBudgetFields {
		raw, ok := m[field]
		if !ok {
			continue
		}
		var n int
		if err := json.Unmarshal(raw, &n); err != nil || n <= 0 {
			return nil, fmt.Errorf("%s is not a positive integer budget", field)
		}
		bounded = true
		if n > tierClassifierMaxTokens {
			m[field] = jsontext.Value(strconv.Itoa(tierClassifierMaxTokens))
			changed = true
		}
	}
	if !bounded {
		m["max_tokens"] = jsontext.Value(strconv.Itoa(tierClassifierMaxTokens))
		changed = true
	}
	if !changed {
		return body, nil
	}
	out, err := json.Marshal(m, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("marshal bounded body: %w", err)
	}
	return out, nil
}
