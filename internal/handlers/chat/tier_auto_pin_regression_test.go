package chat

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/translator"
)

// ---- Successful-dispatch CAS against a newer pin ----

func TestTierFreshTurnStaleDispatchKeepsNewerPin(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierTree(t, repo)
	ctx := withRequestMemos(handlerutil.WithSessionID(context.Background(), "session-fresh-stale"))
	parent, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-parent")
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	body := []byte(`{"messages":[{"role":"user","content":"same opening ask"}]}`)
	reply := tierLow
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		return reply, tierUsage{}, nil
	})

	// Turn A opens on low but its successful dispatch is delayed.
	ctxA, outA, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, body)
	if err != nil {
		t.Fatalf("turn A applyTierAutoRouting: %v", err)
	}
	if outA.Decision.Tier != tierLow {
		t.Fatalf("turn A tier = %q, want low", outA.Decision.Tier)
	}
	// Turn B reuses the same conversation key and opens on high.
	reply = tierHigh
	ctxB, outB, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, body)
	if err != nil {
		t.Fatalf("turn B applyTierAutoRouting: %v", err)
	}
	if outB.Decision.Tier != tierHigh {
		t.Fatalf("turn B tier = %q, want high", outB.Decision.Tier)
	}
	key := tierDispatchPin(ctxA)
	if key == "" || key != tierDispatchPin(ctxB) {
		t.Fatalf("turns do not share one pin key: A=%q B=%q", key, tierDispatchPin(ctxB))
	}

	// B succeeds first, then the delayed A finishes with its low result.
	h.tierPinCommitDispatch(ctxB, "fake/high-a")
	afterB, ok := h.tierPinGet(key)
	if !ok || afterB.Child != "tier-high" || afterB.Model != "fake/high-a" {
		t.Fatalf("pin after B success = %+v (ok=%v), want tier-high/fake/high-a", afterB, ok)
	}
	h.tierPinCommitDispatch(ctxA, "fake/low-a")
	afterA, ok := h.tierPinGet(key)
	if !ok {
		t.Fatal("pin disappeared after the stale dispatch")
	}
	if afterA.Child != "tier-high" || afterA.Model != "fake/high-a" || afterA.Generation != afterB.Generation {
		t.Fatalf("stale A dispatch corrupted the newer pin: got %+v, want %+v", afterA, afterB)
	}
}

// ---- Pin generation: monotonic across eviction and reinsertion ----

func TestTierPinGenerationMonotonicAcrossEvictReinsert(t *testing.T) {
	h := &ChatHandler{}
	stale := h.tierPinSet("conversation", tierPinEntry{Tier: tierLow, Child: "tier-low", Model: "openai/gpt-4o"})

	// Make every entry expired, including this one, and fill the map to its
	// bound. The next NEW key then evicts deterministically: expiry deletes all
	// of them before any live entry is chosen arbitrarily.
	expired := time.Now().Add(-tierPinTTL - time.Minute)
	h.tierPin["conversation"] = tierPinEntry{
		Tier: tierLow, Child: "tier-low", Model: "openai/gpt-4o",
		Generation: stale.Generation, LastUsed: expired,
	}
	for i := 0; i < tierPinMax-1; i++ {
		h.tierPin[fmt.Sprintf("expired-%d", i)] = tierPinEntry{LastUsed: expired}
	}
	h.tierPinSet("newcomer", tierPinEntry{Child: "tier-high", Model: "m"})
	if _, ok := h.tierPin["conversation"]; ok {
		t.Fatal("the expired conversation pin was not evicted")
	}

	// Reinsert the same identity. A per-key generation would restart at one
	// here; the stale opening below would then match it (ABA).
	reinserted := h.tierPinSet("conversation", tierPinEntry{Tier: tierLow, Child: "tier-low", Model: "openai/gpt-4o"})
	if reinserted.Generation <= stale.Generation {
		t.Fatalf("generation restarted after eviction: stale=%d reinserted=%d", stale.Generation, reinserted.Generation)
	}
	if h.tierPinCommitSource("conversation", stale.Generation, stale, tierPinEntry{Child: "tier-high", Model: "openai/gpt-5"}) {
		t.Fatal("a stale opening committed into a reinserted pin with the same identity")
	}
}

// ---- Pin capacity: reads and replacements never evict ----

func fillTierPins(h *ChatHandler, now time.Time) {
	h.tierPin = make(map[string]tierPinEntry, tierPinMax)
	for i := 0; i < tierPinMax; i++ {
		h.tierPin[fmt.Sprintf("k-%d", i)] = tierPinEntry{Child: "tier-low", Model: "m", LastUsed: now}
	}
}

func TestTierPinReadAtCapacityDoesNotEvict(t *testing.T) {
	h := &ChatHandler{}
	fillTierPins(h, time.Now())
	if _, ok := h.tierPinGet("k-1234"); !ok {
		t.Fatal("an existing live pin was not returned at capacity")
	}
	if got := len(h.tierPin); got != tierPinMax {
		t.Fatalf("a read evicted a live pin: map has %d entries, want %d", got, tierPinMax)
	}
}

func TestTierPinReplaceAtCapacityDoesNotEvictOthers(t *testing.T) {
	h := &ChatHandler{}
	fillTierPins(h, time.Now())
	// A replacement does not grow the map, so no other pin may be dropped.
	// Repeat with different targets so a base implementation that evicts one
	// arbitrary entry cannot pass by chance.
	for i := 0; i < 20; i++ {
		target := fmt.Sprintf("k-%d", i)
		h.tierPinSet(target, tierPinEntry{Child: "tier-high", Model: "m2"})
		for j := 0; j < tierPinMax; j++ {
			key := fmt.Sprintf("k-%d", j)
			if _, ok := h.tierPin[key]; !ok {
				t.Fatalf("iteration %d: replacing %q evicted live pin %q", i, target, key)
			}
		}
	}
}

// ---- Attempt guard: only an actual canonical reasoning replay is authorized ----

func seedTierReplayGuardTree(t *testing.T, repo *db.Repo) {
	t.Helper()
	seedTierCombo(t, repo, "tier-parent", []string{"tier-low", "tier-medium", "tier-high"})
	seedTierCombo(t, repo, "tier-low", []string{"openai/gpt-4o"})
	seedTierCombo(t, repo, "tier-medium", []string{"openai/gpt-4.1"})
	seedTierCombo(t, repo, "tier-high", []string{"openai/gpt-5"})
	settings := tierAutoSettings()
	strategies := settings["comboStrategies"].(map[string]any)
	delete(strategies, "tier-research")
	parent := strategies["tier-parent"].(map[string]any)
	parent["tierContinuationPolicy"] = "reclassify-portable"
	parent["tierPlaintextReasoningReplay"] = tierPlaintextReasoningReplayOpenAI
	parent["tierPlaintextReasoningConnections"] = []string{"conn-guard"}
	parent["tierPlaintextReasoningModels"] = map[string][]string{"conn-guard": {"gpt-4o"}}
	if err := repo.UpdateSettingsRaw(settings); err != nil {
		t.Fatalf("UpdateSettingsRaw: %v", err)
	}
}

// tierReplayGuardRequest opens a pinned tool continuation with the replay
// policy armed and returns the routed context the attempt guard reads.
func tierReplayGuardRequest(t *testing.T, body []byte) (*ChatHandler, context.Context) {
	t.Helper()
	return tierReplayGuardRequestCtx(t, body, handlerutil.WithSessionID(context.Background(), "session-replay-guard"))
}

func tierReplayGuardRequestCtx(t *testing.T, body []byte, ctx context.Context) (*ChatHandler, context.Context) {
	t.Helper()
	return tierReplayGuardRequestWithClassifier(t, body, ctx,
		func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
			return tierLow, tierUsage{}, nil
		})
}

func tierReplayGuardRequestWithClassifier(t *testing.T, body []byte, ctx context.Context, classifier tierClassifierFunc) (*ChatHandler, context.Context) {
	t.Helper()
	return tierReplayGuardRequestFull(t, body, ctx, nil, classifier)
}

func tierReplayGuardRequestWithPin(t *testing.T, body []byte, ctx context.Context, pin tierPinEntry, classifier tierClassifierFunc) (*ChatHandler, context.Context) {
	t.Helper()
	return tierReplayGuardRequestFull(t, body, ctx, &pin, classifier)
}

func tierReplayGuardRequestFull(t *testing.T, body []byte, ctx context.Context, pinned *tierPinEntry, classifier tierClassifierFunc) (*ChatHandler, context.Context) {
	t.Helper()
	h, repo := newTierAutoHandler(t)
	seedTierReplayGuardTree(t, repo)
	ctx = withRequestMemos(ctx)
	parent, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-parent")
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	low, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-low")
	if err != nil || len(low.ComboModels) == 0 {
		t.Fatalf("resolve tier-low: %v", err)
	}
	pinKey := tierConversationKey(ctx, body, "tier-parent")
	if pinKey == "" {
		t.Fatal("replay guard conversation key is empty")
	}
	entry := tierPinEntry{Tier: tierLow, Child: "tier-low", Model: low.ComboModels[0], Reasoning: "low"}
	if pinned != nil {
		entry = *pinned
	}
	h.tierPinSet(pinKey, entry)
	withTierClassifier(t, classifier)
	routed, _, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, body)
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	return h, routed
}

func TestTierReasoningReplayGuardRequiresActualReasoning(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		provider  string
		model     string
		connID    string
		wantError bool
	}{
		{
			name: "GLM-like pinned plain continuation without reasoning is not rejected",
			body: `{"messages":[
				{"role":"user","content":"open the file"},
				{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
				{"role":"tool","tool_call_id":"c1","content":"ok"}]}`,
			provider: "glm", model: "glm-4.6", connID: "conn-unapproved",
		},
		{
			name: "opaque reasoning stays pinned instead of being rejected",
			body: `{"messages":[
				{"role":"user","content":"open the file"},
				{"role":"assistant","content":[{"type":"thinking","thinking":"opaque","signature":"sig"}],"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
				{"role":"tool","tool_call_id":"c1","content":"ok"}]}`,
			provider: "glm", model: "glm-4.6", connID: "conn-unapproved",
		},
		{
			name: "approved latest reasoning still requires an approved attempt",
			body: `{"messages":[
				{"role":"user","content":"open the file"},
				{"role":"assistant","content":"","reasoning_content":"latest","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
				{"role":"tool","tool_call_id":"c1","content":"ok"}]}`,
			provider: "glm", model: "glm-4.6", connID: "conn-unapproved",
			wantError: true,
		},
		{
			name: "unapproved older reasoning is never forwarded even to an approved attempt",
			body: `{"messages":[
				{"role":"user","content":"open the file"},
				{"role":"assistant","content":null,"reasoning_content":"older","tool_calls":[{"id":"c0","type":"function","function":{"name":"read","arguments":"{}"}}]},
				{"role":"tool","tool_call_id":"c0","content":"ok"},
				{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
				{"role":"tool","tool_call_id":"c1","content":"ok"}]}`,
			provider: "openai", model: "gpt-4o", connID: "conn-guard",
			wantError: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, ctx := tierReplayGuardRequest(t, []byte(tt.body))
			err := h.tierReasoningReplayAttemptError(ctx, tt.provider, tt.model, tt.connID, nil)
			if gotError := err != nil; gotError != tt.wantError {
				t.Fatalf("tierReasoningReplayAttemptError() error = %v, want error %v", err, tt.wantError)
			}
		})
	}
}

// TestTierReasoningReplayGuardRejectsOpaqueBesideCanonical pins the mixed body:
// an approved reasoning_content must not authorize forwarding when the same
// transcript also carries signed/encrypted reasoning. Opaque ONLY stays pinned.
func TestTierReasoningReplayGuardRejectsOpaqueBesideCanonical(t *testing.T) {
	h, _ := newTierAutoHandler(t)
	policy := tierPlaintextReasoningReplayPolicy{
		Enabled:     true,
		Connections: map[string]struct{}{"conn-guard": {}},
		Models:      map[string]map[string]struct{}{"conn-guard": {"gpt-4o": {}}},
	}
	mixed := []byte(`{"messages":[
		{"role":"assistant","content":[{"type":"thinking","thinking":"opaque","signature":"sig"}],"reasoning_content":"latest",
		 "tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"ok"}]}`)
	scope := tierReasoningReplayScopeForBody(mixed, policy)
	if !scope.Canonical || !scope.Approved || !scope.Opaque {
		t.Fatalf("mixed scope = %+v, want canonical+approved+opaque", scope)
	}
	ctx := withTierPlaintextReasoningPolicy(context.Background(), policy)
	ctx = withTierReasoningReplayContinuation(ctx)
	ctx = withTierReasoningReplayScope(ctx, scope)
	if !h.tierReasoningAttemptApproved(ctx, "openai", "gpt-4o", "conn-guard", nil, policy) {
		t.Fatal("fixture: the destination pair itself should be approved")
	}
	if err := h.tierReasoningReplayAttemptError(ctx, "openai", "gpt-4o", "conn-guard", nil); err == nil {
		t.Fatal("mixed canonical+opaque reasoning reached the forward")
	}

	opaqueOnly := []byte(`{"messages":[
		{"role":"assistant","content":[{"type":"thinking","thinking":"opaque","signature":"sig"}],
		 "tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"ok"}]}`)
	if opaqueScope := tierReasoningReplayScopeForBody(opaqueOnly, policy); opaqueScope.Canonical {
		t.Fatalf("opaque-only scope = %+v, want no canonical", opaqueScope)
	}
	ctx = withTierReasoningReplayScope(ctx, tierReasoningReplayScopeForBody(opaqueOnly, policy))
	if err := h.tierReasoningReplayAttemptError(ctx, "glm", "glm-4.6", "conn-unapproved", nil); err != nil {
		t.Fatalf("opaque-only continuation was refused instead of staying pinned: %v", err)
	}
}

// TestTierAdaptiveCarriesFailedSourceProofToGuard pins the wiring: a source
// proof failure that is not the last diagnostic string still reaches the
// attempt guard as terminal. Without the explicit proof outcome, the pinned
// route would forward because the destination pair is approved.
func TestTierAdaptiveCarriesFailedSourceProofToGuard(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"user","content":"open the file"},
		{"role":"assistant","content":"","reasoning_content":"latest","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"ok"}]}`)
	ctx := translator.WithClientFormat(
		handlerutil.WithSessionID(context.Background(), "session-replay-guard"),
		translator.ClientFormatResponses)
	var classifierCalls atomic.Int32
	h, routed := tierReplayGuardRequestWithClassifier(t, body, ctx,
		func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
			classifierCalls.Add(1)
			return tierLow, tierUsage{}, nil
		})
	if got := classifierCalls.Load(); got != 0 {
		t.Fatalf("classifier calls = %d, want 0: an unauthorized canonical source is terminal before classification", got)
	}
	if err := h.tierReasoningReplayAttemptError(routed, "openai", "gpt-4o", "conn-guard", nil); err == nil {
		t.Fatal("a canonical replay with an unsupported client wire reached the forward")
	}
}

// TestTierAdaptiveUnapprovedActualEmitterSkipsClassifier is the narrow
// regression for the integration case: the pin's recorded emitter is outside
// the allowlist while the transcript itself stays portable. The source proof is
// already negative, so no classifier call may be spent before the terminal
// guard.
func TestTierAdaptiveUnapprovedActualEmitterSkipsClassifier(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"user","content":"open the file"},
		{"role":"assistant","content":"","reasoning_content":"latest","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"ok"}]}`)
	var classifierCalls atomic.Int32
	h, routed := tierReplayGuardRequestWithPin(t, body,
		handlerutil.WithSessionID(context.Background(), "session-replay-guard"),
		tierPinEntry{Tier: tierLow, Child: "tier-low", Model: "openai/gpt-4o", ConnectionID: "conn-unapproved", Reasoning: "low"},
		func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
			classifierCalls.Add(1)
			return tierLow, tierUsage{}, nil
		})
	if got := classifierCalls.Load(); got != 0 {
		t.Fatalf("classifier calls = %d, want 0: an unapproved actual emitter is terminal before classification", got)
	}
	if err := h.tierReasoningReplayAttemptError(routed, "openai", "gpt-4o", "conn-guard", nil); err == nil {
		t.Fatal("canonical reasoning from an unapproved actual emitter reached the forward")
	}
}

// TestTierReasoningReplayGuardRejectsUnapprovedSourceEmitter pins the source
// half: the actual destination pair is approved, but the pin has no recorded
// emitter, so the history's origin is not authorized and the forward is
// terminal.
func TestTierReasoningReplayGuardRejectsUnapprovedSourceEmitter(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"user","content":"open the file"},
		{"role":"assistant","content":"","reasoning_content":"latest","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"ok"}]}`)
	h, ctx := tierReplayGuardRequest(t, body)
	policy, ok := tierPlaintextReasoningPolicyFrom(ctx)
	if !ok {
		t.Fatal("replay policy missing from the routed context")
	}
	if !h.tierReasoningAttemptApproved(ctx, "openai", "gpt-4o", "conn-guard", nil, policy) {
		t.Fatal("fixture: the destination pair itself should be approved")
	}
	if err := h.tierReasoningReplayAttemptError(ctx, "openai", "gpt-4o", "conn-guard", nil); err == nil {
		t.Fatal("canonical reasoning from an unapproved source emitter reached the forward")
	}
}
