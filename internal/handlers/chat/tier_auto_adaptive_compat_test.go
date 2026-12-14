package chat

import (
	"context"
	"slices"
	"testing"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/proxy/executor"
)

// The selective compatible fallback is an opt-in parent policy: it filters an
// adaptive continuation's destination to the seats (and connections) that can
// carry the turn instead of refusing the whole child. These tests pin the
// default-strict parse, the seat filter, the connection filter, and the final
// attempt guard that must stay fail-closed whatever the filters approved.

func TestTierSelectiveFallbackDefaultsToStrict(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{"absent keeps the whole-child gate", "", false},
		{"explicit strict", "strict", false},
		{"compatible only opts in", tierSelectiveFallbackCompatibleOnly, true},
		{"case and spaces normalize", " Compatible-Only ", true},
		{"unknown value falls back to strict", "all-compatible", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tierPlanFromStrategy(db.ComboStrategy{Strategy: "tier-auto", TierSelectiveFallback: tt.raw})
			if cfg.SelectiveFallback != tt.want {
				t.Errorf("SelectiveFallback = %v, want %v (value %q)", cfg.SelectiveFallback, tt.want, tt.raw)
			}
		})
	}
}

// seedTierSelectiveTree builds a parent whose adaptive continuation moves from
// tier-low to tier-high, with the destination seats and the opt-in chosen by
// the caller.
func seedTierSelectiveTree(t *testing.T, repo *db.Repo, highSeats []string, selective bool) {
	t.Helper()
	seedTierCombo(t, repo, "tier-parent", []string{"tier-low", "tier-medium", "tier-high"})
	seedTierCombo(t, repo, "tier-low", []string{"openai/gpt-4o"})
	seedTierCombo(t, repo, "tier-medium", []string{"openai/gpt-4.1"})
	seedTierCombo(t, repo, "tier-high", highSeats)
	settings := tierAutoSettings()
	strategies := settings["comboStrategies"].(map[string]any)
	delete(strategies, "tier-research")
	parent := strategies["tier-parent"].(map[string]any)
	parent["tierContinuationPolicy"] = "reclassify-portable"
	if selective {
		parent["tierSelectiveFallback"] = tierSelectiveFallbackCompatibleOnly
	}
	if err := repo.UpdateSettingsRaw(settings); err != nil {
		t.Fatalf("UpdateSettingsRaw: %v", err)
	}
}

// tierSelectiveRouting opens a pinned tool continuation on tier-low and lets
// the classifier answer reply, returning the routed context and pin key.
func tierSelectiveRouting(t *testing.T, highSeats []string, selective bool, reply tierName) (*ChatHandler, context.Context, tierOutcome, string) {
	t.Helper()
	h, repo := newTierAutoHandler(t)
	seedTierSelectiveTree(t, repo, highSeats, selective)
	ctx := withRequestMemos(handlerutil.WithSessionID(context.Background(), "session-selective"))
	body := tierAdaptiveContinuationBody()
	parent, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-parent")
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	low, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-low")
	if err != nil || len(low.ComboModels) == 0 {
		t.Fatalf("resolve tier-low: %v", err)
	}
	key := tierConversationKey(ctx, body, "tier-parent")
	if key == "" {
		t.Fatal("selective conversation key is empty")
	}
	h.tierPinSet(key, tierPinEntry{Tier: tierLow, Child: "tier-low", Model: low.ComboModels[0], Reasoning: "low"})
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		return reply, tierUsage{}, nil
	})
	routeCtx, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, body)
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	return h, routeCtx, out, key
}

// TestTierSelectiveFallbackKeepsOnlyCompatibleSeats pins the mixed destination:
// one compatible seat survives, the incompatible one is dropped, and the
// child's own strategy and routing identity are preserved over the survivors.
func TestTierSelectiveFallbackKeepsOnlyCompatibleSeats(t *testing.T) {
	executor.RegisterAll()
	_, routeCtx, out, _ := tierSelectiveRouting(t, []string{"openai/gpt-4.1", "codex/gpt-5"}, true, tierHigh)
	if out.Info == nil || out.Info.RoutingCombo != "tier-high" {
		t.Fatalf("routed child = %+v, want tier-high", out.Info)
	}
	if want := []string{"openai/gpt-4.1"}; !slices.Equal(out.Info.ComboModels, want) {
		t.Fatalf("ComboModels = %v, want only the compatible seat %v", out.Info.ComboModels, want)
	}
	if out.Info.Strategy != "round-robin" {
		t.Errorf("child strategy = %q, want the configured round-robin", out.Info.Strategy)
	}
	if out.Decision.Reason != tierReasonAdaptiveTool {
		t.Errorf("reason = %q, want %q", out.Decision.Reason, tierReasonAdaptiveTool)
	}
	candidate, ok := tierAdaptiveCandidateFrom(routeCtx)
	if !ok || candidate.Entry.Child != "tier-high" {
		t.Fatalf("candidate = %+v (ok=%v), want a tier-high switch", candidate, ok)
	}
	filter, ok := tierAdaptiveConnectionFilterFrom(routeCtx)
	if !ok || filter.Family != tierWireChat || filter.Replay {
		t.Fatalf("connection filter = %+v (ok=%v), want chat without replay", filter, ok)
	}
}

// TestTierSelectiveFallbackDefaultsToWholeChildGate proves the strict default
// is unchanged: one incompatible seat still rejects the whole destination and
// keeps the pin, and no connection filter is installed.
func TestTierSelectiveFallbackDefaultsToWholeChildGate(t *testing.T) {
	executor.RegisterAll()
	_, routeCtx, out, _ := tierSelectiveRouting(t, []string{"openai/gpt-4.1", "codex/gpt-5"}, false, tierHigh)
	if out.Info == nil || out.Info.RoutingCombo != "tier-low" {
		t.Fatalf("routed child = %+v, want the pinned tier-low", out.Info)
	}
	if out.Decision.Reason != tierReasonPinnedTool {
		t.Errorf("reason = %q, want %q", out.Decision.Reason, tierReasonPinnedTool)
	}
	if _, ok := tierAdaptiveCandidateFrom(routeCtx); ok {
		t.Fatal("strict policy produced an adaptive switch candidate")
	}
	if _, ok := tierAdaptiveConnectionFilterFrom(routeCtx); ok {
		t.Fatal("strict policy installed a connection filter")
	}
}

// TestTierSelectiveFallbackZeroEligibleRetainsPin pins the no-eligible case: the
// tier is not forced across a wire it did not prove, the pin is untouched, and
// no connection filter exists because no switch happened.
func TestTierSelectiveFallbackZeroEligibleRetainsPin(t *testing.T) {
	executor.RegisterAll()
	h, routeCtx, out, key := tierSelectiveRouting(t, []string{"codex/gpt-5", "qoder/qwen3-max"}, true, tierHigh)
	if out.Info == nil || out.Info.RoutingCombo != "tier-low" {
		t.Fatalf("routed child = %+v, want the pinned tier-low", out.Info)
	}
	if out.Decision.Reason != tierReasonPinnedTool {
		t.Errorf("reason = %q, want %q", out.Decision.Reason, tierReasonPinnedTool)
	}
	if _, ok := tierAdaptiveCandidateFrom(routeCtx); ok {
		t.Fatal("zero eligible seats produced a switch candidate")
	}
	if _, ok := tierAdaptiveConnectionFilterFrom(routeCtx); ok {
		t.Fatal("zero eligible seats installed a connection filter")
	}
	pin, ok := h.tierPinGet(key)
	if !ok || pin.Child != "tier-low" || pin.Model != "openai/gpt-4o" {
		t.Fatalf("pin = %+v (ok=%v), want the untouched tier-low pin", pin, ok)
	}
}

// TestTierSelectiveFallbackResolvesSeatAliasesCanonically pins the alias rule:
// a destination entry is resolved before it is judged, so an alias for a
// compatible provider survives and an alias for an incompatible one is dropped.
// Comparing raw prefixes would have kept the wrong one.
func TestTierSelectiveFallbackResolvesSeatAliasesCanonically(t *testing.T) {
	executor.RegisterAll()
	_, _, out, _ := tierSelectiveRouting(t, []string{"ds/deepseek-chat", "cx/gpt-5"}, true, tierHigh)
	if out.Info == nil || out.Info.RoutingCombo != "tier-high" {
		t.Fatalf("routed child = %+v, want tier-high", out.Info)
	}
	if want := []string{"ds/deepseek-chat"}; !slices.Equal(out.Info.ComboModels, want) {
		t.Fatalf("ComboModels = %v, want the canonical-alias survivor %v", out.Info.ComboModels, want)
	}
}

// TestTierSelectiveFallbackLeavesFreshTurnPoolIntact pins the scope: the policy
// belongs to an adaptive continuation, never a fresh turn. A fresh turn keeps
// the selected child's whole configured pool even when the parent opted in.
func TestTierSelectiveFallbackLeavesFreshTurnPoolIntact(t *testing.T) {
	executor.RegisterAll()
	h, repo := newTierAutoHandler(t)
	seedTierSelectiveTree(t, repo, []string{"openai/gpt-4.1", "codex/gpt-5"}, true)
	ctx := withRequestMemos(handlerutil.WithSessionID(context.Background(), "session-selective-fresh"))
	parent, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-parent")
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		return tierHigh, tierUsage{}, nil
	})
	routeCtx, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent,
		[]byte(`{"messages":[{"role":"user","content":"route me"}]}`))
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if out.Info == nil || out.Info.RoutingCombo != "tier-high" || len(out.Info.ComboModels) != 2 {
		t.Fatalf("fresh turn info = %+v, want the whole tier-high pool", out.Info)
	}
	if _, ok := tierAdaptiveConnectionFilterFrom(routeCtx); ok {
		t.Fatal("fresh turn installed an adaptive connection filter")
	}
}

// TestTierSeatHasApprovedAttemptAcceptsOneExactPair pins the multi-account seat
// rule: one approved connection/model pair is enough to keep the seat, because
// the dispatch filter is what stops the standby account from being dialled. A
// pair approved for another model does not transfer.
func TestTierSeatHasApprovedAttemptAcceptsOneExactPair(t *testing.T) {
	executor.RegisterAll()
	h, repo := newTierAutoHandler(t)
	ctx := context.Background()
	for _, id := range []string{"conn-approved", "conn-standby"} {
		if err := repo.CreateProviderConnectionFull(ctx, id, "openai", "api-key", id, nil, `{}`); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	policy := tierPlaintextReasoningReplayPolicy{
		Enabled:     true,
		Connections: map[string]struct{}{"conn-approved": {}},
		Models:      map[string]map[string]struct{}{"conn-approved": {"gpt-4o": {}}},
	}
	seat := &ModelInfo{Provider: "openai", Model: "gpt-4o"}
	if !h.tierSeatHasApprovedAttempt(ctx, seat, policy) {
		t.Fatal("a seat with one approved attempt was refused")
	}
	if h.tierSeatHasApprovedAttempt(ctx, &ModelInfo{Provider: "openai", Model: "gpt-4.1"}, policy) {
		t.Fatal("an approval for gpt-4o transferred to another model")
	}
	pinnedUnsafe := &ModelInfo{Provider: "openai", Model: "gpt-4o", ConnectionID: "conn-standby"}
	if h.tierSeatHasApprovedAttempt(ctx, pinnedUnsafe, policy) {
		t.Fatal("a concrete resolution onto the standby account was approved")
	}
}

// TestTierAdaptiveConnectionFilterNeverDialsUnapprovedAccount pins the dispatch
// half: the filter narrows the pool before rotation, an excluded approved
// account yields a terminal error instead of the standby, and removing the
// filter restores ordinary rotation (the restriction is request-local).
func TestTierAdaptiveConnectionFilterNeverDialsUnapprovedAccount(t *testing.T) {
	executor.RegisterAll()
	h, repo := newTierAutoHandler(t)
	ctx := context.Background()
	for _, id := range []string{"conn-approved", "conn-standby"} {
		if err := repo.CreateProviderConnectionFull(ctx, id, "openai", "api-key", id, nil, `{}`); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	policy := tierPlaintextReasoningReplayPolicy{
		Enabled:     true,
		Connections: map[string]struct{}{"conn-approved": {}},
		Models:      map[string]map[string]struct{}{"conn-approved": {"gpt-4o": {}}},
	}
	filterCtx := withTierAdaptiveConnectionFilter(ctx, tierAdaptiveConnectionFilter{
		Family: tierWireChat, Replay: true, Policy: policy,
	})
	conn, _, err := h.getBestConnectionWithContext(filterCtx, "openai", "", nil, "gpt-4o")
	if err != nil {
		t.Fatalf("getBestConnectionWithContext: %v", err)
	}
	if conn == nil || conn.ID != "conn-approved" {
		t.Fatalf("selected connection = %+v, want conn-approved", conn)
	}
	if _, _, err := h.getBestConnectionWithContext(filterCtx, "openai", "", []string{"conn-approved"}, "gpt-4o"); err == nil {
		t.Fatal("the filtered pool fell back to an unapproved account")
	}
	conn, _, err = h.getBestConnectionWithContext(ctx, "openai", "", []string{"conn-approved"}, "gpt-4o")
	if err != nil || conn == nil || conn.ID != "conn-standby" {
		t.Fatalf("unfiltered rotation = %+v (%v), want conn-standby", conn, err)
	}
}

// TestTierSelectiveFinalAttemptGuardStaysFailClosed pins the last gate: the
// connection filter's approval never authorizes an attempt the final guard
// refuses, and a policy change after the filter was built is not masked by the
// filter's older copy.
func TestTierSelectiveFinalAttemptGuardStaysFailClosed(t *testing.T) {
	executor.RegisterAll()
	h, _ := newTierAutoHandler(t)
	policy := tierPlaintextReasoningReplayPolicy{
		Enabled:     true,
		Connections: map[string]struct{}{"conn-approved": {}},
		Models:      map[string]map[string]struct{}{"conn-approved": {"gpt-4o": {}}},
	}
	ctx := withTierPlaintextReasoningPolicy(context.Background(), policy)
	ctx = withTierReasoningReplayContinuation(ctx)
	ctx = withTierReasoningReplayScope(ctx, tierReasoningReplayScope{Canonical: true, Approved: true})
	ctx = withTierAdaptiveConnectionFilter(ctx, tierAdaptiveConnectionFilter{Family: tierWireChat, Replay: true, Policy: policy})

	if !h.tierAdaptiveConnectionSafe(ctx, "openai", "gpt-4o", "conn-approved", nil) {
		t.Fatal("fixture: the approved pair should pass the connection filter")
	}
	if err := h.tierReasoningReplayAttemptError(ctx, "openai", "gpt-4o", "conn-approved", nil); err != nil {
		t.Fatalf("approved pair was refused by the final guard: %v", err)
	}
	if err := h.tierReasoningReplayAttemptError(ctx, "openai", "gpt-4o", "conn-standby", nil); err == nil {
		t.Fatal("the final guard authorized a connection the pair allowlist does not name")
	}

	changed := policy
	changed.Connections = map[string]struct{}{"conn-other": {}}
	changed.Models = map[string]map[string]struct{}{"conn-other": {"gpt-4o": {}}}
	ctx = withTierPlaintextReasoningPolicy(ctx, changed)
	if err := h.tierReasoningReplayAttemptError(ctx, "openai", "gpt-4o", "conn-approved", nil); err == nil {
		t.Fatal("a changed policy was bypassed by the connection filter's older approval")
	}
}
