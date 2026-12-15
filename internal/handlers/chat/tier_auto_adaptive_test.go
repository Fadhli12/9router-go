package chat

import (
	"context"
	"errors"
	"strings"
	"testing"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/proxy/executor"
)

// ---- Policy parsing ----

func TestTierContinuationPolicyDefaultsToPin(t *testing.T) {
	tests := []struct {
		name   string
		policy string
		want   bool
	}{
		{"absent keeps the strict default", "", false},
		{"explicit pin", "pin", false},
		{"reclassify portable", "reclassify-portable", true},
		{"case and spaces", " ReClassify-Portable ", true},
		{"unknown falls back to pin", "yolo", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tierPlanFromStrategy(db.ComboStrategy{
				Strategy:               "tier-auto",
				TierContinuationPolicy: tt.policy,
			})
			if cfg.ReclassifyPortable != tt.want {
				t.Errorf("ReclassifyPortable = %v, want %v (policy %q)", cfg.ReclassifyPortable, tt.want, tt.policy)
			}
		})
	}
}

// ---- Portable transcript validation ----

func TestTierPortableTranscript(t *testing.T) {
	portableChat := `{"messages":[
		{"role":"user","content":"open the file"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call_1","content":"ok"}
	]}`
	portableClaude := `{"messages":[
		{"role":"user","content":"open the file"},
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"read","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}
	]}`
	tests := []struct {
		name string
		body string
		want bool
	}{
		{"portable openai pair", portableChat, true},
		{"portable claude pair", portableClaude, true},
		{"missing result", `{"messages":[
			{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]},
			{"role":"user","content":"where did it go"}]}`, false},
		{"orphan result", `{"messages":[
			{"role":"user","content":"x"},
			{"role":"tool","tool_call_id":"call_9","content":"ok"}]}`, false},
		{"duplicate result", `{"messages":[
			{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"a"},
			{"role":"tool","tool_call_id":"call_1","content":"b"}]}`, false},
		{"partial parallel batch", `{"messages":[
			{"role":"assistant","tool_calls":[
				{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}},
				{"id":"call_2","type":"function","function":{"name":"read","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"a"}]}`, false},
		{"server-side previous response", `{"previous_response_id":"resp_1","input":[
			{"type":"function_call","call_id":"c1"},
			{"type":"function_call_output","call_id":"c1","output":"ok"}]}`, false},
		{"reasoning item", `{"input":[
			{"type":"function_call","call_id":"c1"},
			{"type":"function_call_output","call_id":"c1","output":"ok"},
			{"type":"reasoning","id":"rs_1"}]}`, false},
		{"custom tool output", `{"input":[
			{"type":"custom_tool_call","call_id":"ct1"},
			{"type":"custom_tool_call_output","call_id":"ct1","output":"ok"}]}`, false},
		{"opaque thinking signature", `{"messages":[
			{"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"sig"}]},
			{"role":"user","content":"x"}]}`, false},
		{"media in history", `{"messages":[
			{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}]}`, false},
		{"special tool declaration", `{"tools":[{"type":"web_search"}],"messages":[
			{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"ok"}]}`, false},
		{"no tool pair at all", `{"messages":[{"role":"user","content":"hello"}]}`, false},
		{"nested tool result text is portable", `{"messages":[
			{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"read","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"ok"}]}]}]}`, true},
		{"nested tool result image is not portable", `{"messages":[
			{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"read","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}]}]}`, false},
		{"nested tool result file reference is not portable", `{"messages":[
			{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"read","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"file","file_id":"file_123"}]}]}]}`, false},
		{"result before call", `{"messages":[
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"read","input":{}}]}]}`, false},
		{"tool use in a user message", `{"messages":[
			{"role":"user","content":[{"type":"tool_use","id":"t1","name":"read","input":{}}]}]}`, false},
		{"tool result in an assistant message", `{"messages":[
			{"role":"assistant","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`, false},
		{"interleaved tool batch", `{"messages":[
			{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]},
			{"role":"assistant","tool_calls":[{"id":"call_2","type":"function","function":{"name":"read","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"a"},
			{"role":"tool","tool_call_id":"call_2","content":"b"}]}`, false},
		{"complete parallel batch", `{"messages":[
			{"role":"assistant","tool_calls":[
				{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}},
				{"id":"call_2","type":"function","function":{"name":"read","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_2","content":"b"},
			{"role":"tool","tool_call_id":"call_1","content":"a"}]}`, true},
		{"claude interleaved tool batch", `{"messages":[
			{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"read","input":{}}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"read","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"a"}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"b"}]}]}`, false},
		{"claude complete sequential batch", `{"messages":[
			{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"read","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"a"}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"read","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"b"}]}]}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, reason := tierPortableTranscript([]byte(tt.body))
			if got != tt.want {
				t.Errorf("tierPortableTranscript() = %v (%s), want %v", got, reason, tt.want)
			}
		})
	}
}

// ---- Pin generation CAS ----

func TestTierPinCommitIsGenerationChecked(t *testing.T) {
	h := &ChatHandler{}
	h.tierPinSet("conversation", tierPinEntry{Tier: tierLow, Child: "tier-low", Model: "openai/gpt-4o"})
	pin, ok := h.tierPinGet("conversation")
	if !ok || pin.Generation == 0 {
		t.Fatalf("pin = %+v, want a non-zero generation", pin)
	}
	if h.tierPinCommit("conversation", pin.Generation-1, tierPinEntry{Tier: tierHigh, Child: "tier-high", Model: "stale"}) {
		t.Fatal("stale generation committed")
	}
	if !h.tierPinCommit("conversation", pin.Generation, tierPinEntry{Tier: tierHigh, Child: "tier-high", Model: "openai/gpt-5"}) {
		t.Fatal("current generation did not commit")
	}
	got, _ := h.tierPinGet("conversation")
	if got.Child != "tier-high" || got.Model != "openai/gpt-5" {
		t.Fatalf("committed pin = %+v, want tier-high/openai/gpt-5", got)
	}
	if got.Generation != pin.Generation+1 {
		t.Errorf("generation = %d, want %d", got.Generation, pin.Generation+1)
	}
}

// ---- Adaptive continuation behaviour ----

func seedTierAdaptiveTree(t *testing.T, repo *db.Repo) {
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
	if err := repo.UpdateSettingsRaw(settings); err != nil {
		t.Fatalf("UpdateSettingsRaw: %v", err)
	}
}

func tierAdaptiveContinuationBody() []byte {
	return []byte(`{"messages":[
		{"role":"user","content":"open the file"},
		{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call_1","content":"file contents"}
	]}`)
}

func tierAdaptiveTestSetup(t *testing.T) (*ChatHandler, context.Context, []byte, string) {
	t.Helper()
	h, repo := newTierAutoHandler(t)
	seedTierAdaptiveTree(t, repo)
	ctx := withRequestMemos(handlerutil.WithSessionID(context.Background(), "session-adaptive"))
	body := tierAdaptiveContinuationBody()
	key := tierConversationKey(ctx, body, "tier-parent")
	if key == "" {
		t.Fatal("adaptive test conversation key is empty")
	}
	low, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-low")
	if err != nil {
		t.Fatalf("resolve tier-low: %v", err)
	}
	if len(low.ComboModels) == 0 {
		t.Fatal("tier-low has no models")
	}
	h.tierPinSet(key, tierPinEntry{Tier: tierLow, Child: "tier-low", Model: low.ComboModels[0], Reasoning: "low"})
	return h, ctx, body, key
}

func resolveTierAdaptiveParent(t *testing.T, h *ChatHandler, ctx context.Context) *ModelInfo {
	t.Helper()
	parent, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-parent")
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	return parent
}

func TestTierContinuationDefaultsToStrictPin(t *testing.T) {
	h, _, body, _ := tierAdaptiveTestSetup(t)
	settings := tierAutoSettings()
	strategies := settings["comboStrategies"].(map[string]any)
	delete(strategies, "tier-research")
	if err := h.Repo.UpdateSettingsRaw(settings); err != nil {
		t.Fatalf("UpdateSettingsRaw: %v", err)
	}
	ctx := withRequestMemos(handlerutil.WithSessionID(context.Background(), "session-adaptive"))
	parent := resolveTierAdaptiveParent(t, h, ctx)
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		t.Error("classifier ran on a continuation without opt-in")
		return tierHigh, tierUsage{}, nil
	})
	_, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, body)
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if out.Info == nil || out.Info.RoutingCombo != "tier-low" {
		t.Fatalf("default continuation left the pin: %+v", out.Info)
	}
	if out.Decision.Reason != tierReasonPinnedTool {
		t.Errorf("reason = %q, want %q", out.Decision.Reason, tierReasonPinnedTool)
	}
}

func TestTierAdaptiveSwitchCommitsOnlyAfterSuccess(t *testing.T) {
	h, ctx, body, key := tierAdaptiveTestSetup(t)
	parent := resolveTierAdaptiveParent(t, h, ctx)
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		return tierHigh, tierUsage{}, nil
	})
	routeCtx, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, body)
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if out.Info == nil || out.Info.RoutingCombo != "tier-high" {
		t.Fatalf("routed child = %+v, want tier-high", out.Info)
	}
	if out.Decision.Reason != tierReasonAdaptiveTool {
		t.Errorf("reason = %q, want %q", out.Decision.Reason, tierReasonAdaptiveTool)
	}
	before, _ := h.tierPinGet(key)
	if before.Child != "tier-low" {
		t.Fatalf("pin was overwritten at decision time: %+v", before)
	}
	candidate, ok := tierAdaptiveCandidateFrom(routeCtx)
	if !ok {
		t.Fatal("no pending adaptive candidate on the routed context")
	}
	if candidate.Entry.Model != "" {
		t.Errorf("pending candidate carries a model before success: %+v", candidate.Entry)
	}
	if h.tierPinCommit(key, candidate.Generation+1, tierPinEntry{Model: "stale"}) {
		t.Fatal("stale candidate generation committed")
	}
	h.tierPinCommitDispatch(routeCtx, "openai/gpt-5")
	after, _ := h.tierPinGet(key)
	if after.Child != "tier-high" || after.Model != "openai/gpt-5" {
		t.Fatalf("committed pin = %+v, want tier-high/openai/gpt-5", after)
	}
}

func TestTierAdaptiveClassifierErrorRetainsPin(t *testing.T) {
	h, ctx, body, key := tierAdaptiveTestSetup(t)
	parent := resolveTierAdaptiveParent(t, h, ctx)
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		return "", tierUsage{}, errors.New("classifier unavailable")
	})
	_, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, body)
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if out.Info == nil || out.Info.RoutingCombo != "tier-low" {
		t.Fatalf("routed child = %+v, want the pinned tier-low", out.Info)
	}
	if out.Decision.Reason != tierReasonPinnedTool {
		t.Errorf("reason = %q, want %q", out.Decision.Reason, tierReasonPinnedTool)
	}
	pin, _ := h.tierPinGet(key)
	if pin.Child != "tier-low" {
		t.Fatalf("classifier error moved the pin: %+v", pin)
	}
}

func TestTierAdaptiveCustomToolOutputStaysPinned(t *testing.T) {
	h, _, _, _ := tierAdaptiveTestSetup(t)
	body := []byte(`{"input":[{"type":"custom_tool_call_output","call_id":"ct_1","output":"ok"}]}`)
	ctx := withRequestMemos(handlerutil.WithSessionID(context.Background(), "session-adaptive"))
	parent := resolveTierAdaptiveParent(t, h, ctx)
	// The pin key is computed from the same body the routing call sees.
	key := tierConversationKey(ctx, body, "tier-parent")
	low, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-low")
	if err != nil {
		t.Fatalf("resolve tier-low: %v", err)
	}
	h.tierPinSet(key, tierPinEntry{Tier: tierLow, Child: "tier-low", Model: low.ComboModels[0]})
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		t.Error("classifier ran on a custom tool output")
		return tierHigh, tierUsage{}, nil
	})
	_, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, body)
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if out.Info == nil || out.Info.RoutingCombo != "tier-low" {
		t.Fatalf("routed child = %+v, want the pinned tier-low", out.Info)
	}
}

func TestTierAdaptiveFusionChildRejected(t *testing.T) {
	h, _, body, _ := tierAdaptiveTestSetup(t)
	settings := tierAutoSettings()
	strategies := settings["comboStrategies"].(map[string]any)
	delete(strategies, "tier-research")
	parentSettings := strategies["tier-parent"].(map[string]any)
	parentSettings["tierContinuationPolicy"] = "reclassify-portable"
	strategies["tier-high"] = map[string]any{"strategy": "fusion"}
	if err := h.Repo.UpdateSettingsRaw(settings); err != nil {
		t.Fatalf("UpdateSettingsRaw: %v", err)
	}
	// Fresh request memo: the settings holder must read the fusion strategy.
	ctx := withRequestMemos(handlerutil.WithSessionID(context.Background(), "session-adaptive"))
	parent := resolveTierAdaptiveParent(t, h, ctx)
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		return tierHigh, tierUsage{}, nil
	})
	_, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, body)
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if out.Info == nil || out.Info.RoutingCombo != "tier-low" {
		t.Fatalf("fusion destination was dispatched: %+v", out.Info)
	}
}

// ---- Effective provider wire ----

func TestTierProviderWireFamilyUsesRealTransport(t *testing.T) {
	executor.RegisterAll()
	h, _ := newTierAutoHandler(t)
	ctx := context.Background()
	tests := []struct {
		name     string
		provider string
		model    string
		want     tierWireFamily
		wantOK   bool
	}{
		{"openai plain forwarder", "openai", "gpt-4o", tierWireChat, true},
		// qwencloud now serves three lanes on one key: the chat endpoint,
		// an Anthropic-shaped Messages endpoint, and a Responses endpoint
		// (upstream feat/qwencloud-claude-responses-lanes, registry/qwencloud.js
		// transports[]; pinned by TestQwenCloudLanes_Registry and
		// providers_known.go:532-549). A dual-wire provider has no
		// executor-level proof of which lane a request takes, so
		// tierProviderWireFamilyConn fails closed (portable:736) instead of
		// proving Chat from the base URL.
		{"qwencloud dual wire is refused", "qwencloud", "qwen4-max", "", false},
		{"claude is the messages lane", "claude", "claude-sonnet-4-5", tierWireMessages, true},
		{"minimax-code explicitly declares messages", "minimax-code", "minimax-m2.7", tierWireMessages, true},
		{"codex runs a responses executor", "codex", "gpt-5", "", false},
		{"muse declares responses", "muse", "muse-spark-1.3", "", false},
		// Model metadata is not the dispatch decision. provider_opencode.go
		// (Messages-only model set, ~245-255) and provider_opencode_go.go
		// (~496) override the static format tables, so a registered custom
		// executor is refused before any metadata is accepted. The old
		// "messages" expectation recorded the table, not the executor.
		{"opencode zen gpt is a custom executor", "opencode-zen", "gpt-5", "", false},
		{"opencode zen claude is a custom executor", "opencode-zen", "claude-sonnet-5", "", false},
		{"opencode go deepseek is a custom executor", "opencode-go", "deepseek-v4.1-flash", "", false},
		{"opencode go minimax is a custom executor", "opencode-go", "minimax-m2.7", "", false},
		{"qoder has a custom executor", "qoder", "qwen3-max", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := h.tierProviderWireFamily(ctx, tt.provider, tt.model)
			if ok != tt.wantOK || got != tt.want {
				t.Errorf("tierProviderWireFamily(%q,%q) = (%q,%v), want (%q,%v)",
					tt.provider, tt.model, got, ok, tt.want, tt.wantOK)
			}
		})
	}
	// A dual-wire provider can serve the same request on its Messages endpoint
	// and convert a Chat body (fallback_forward.go:261/305); v1 refuses it.
	if family, ok := h.tierProviderWireFamily(ctx, "alitp-intl", "qwen4-max"); ok {
		t.Errorf("dual-wire provider was proven as %q", family)
	}
}

func TestTierPortableDestinationResolvesSeatAliases(t *testing.T) {
	executor.RegisterAll()
	h, _ := newTierAutoHandler(t)
	ctx := context.Background()
	info := &ModelInfo{ComboModels: []string{"ds/deepseek-chat"}}
	if ok, reason := h.tierPortableDestination(ctx, tierWireChat, info); !ok {
		t.Fatalf("alias seat was not resolved to a concrete provider: %s", reason)
	}
	unresolved := &ModelInfo{ComboModels: []string{"not-a-provider/x"}}
	if ok, _ := h.tierPortableDestination(ctx, tierWireChat, unresolved); ok {
		t.Fatal("unknown seat was proven portable")
	}
}

func TestTierResolvedWireRefusesDualWireConnection(t *testing.T) {
	executor.RegisterAll()
	h, repo := newTierAutoHandler(t)
	ctx := context.Background()
	if family, ok := h.tierProviderWireFamily(ctx, "alitp-intl", "qwen4-max"); ok {
		t.Fatalf("dual-wire provider proved %q", family)
	}
	// The merged connection config keeps the registry's second Messages
	// endpoint, so a connection override must not turn the dual-wire
	// provider into a proven Chat lane.
	if err := repo.CreateProviderConnectionFull(ctx, "conn-alitp", "alitp-intl", "api-key", "alitp", nil,
		`{"baseUrl":"https://example.test/v1/chat/completions"}`); err != nil {
		t.Fatalf("seed dual-wire connection: %v", err)
	}
	if family, ok := h.tierResolvedWire(ctx, &ModelInfo{Provider: "alitp-intl", Model: "qwen4-max", ConnectionID: "conn-alitp"}); ok {
		t.Fatalf("merged dual-wire connection proved %q", family)
	}
}

func TestTierResolvedWireFailsClosedOnConnectionProblems(t *testing.T) {
	executor.RegisterAll()
	h, repo := newTierAutoHandler(t)
	ctx := context.Background()

	// A resolved connection that no longer exists must not fall back to the
	// provider registry wire.
	if _, ok := h.tierResolvedWire(ctx, &ModelInfo{Provider: "openai", Model: "gpt-4o", ConnectionID: "gone"}); ok {
		t.Fatal("missing connection row was proven portable")
	}
	// Data that does not decode as a connection payload is a pin, not a pass.
	// Seed a valid row, then write the malformed payload verbatim (the
	// dashboard update path does not re-encode it).
	if err := repo.CreateProviderConnectionFull(ctx, "conn-bad", "openai", "api-key", "bad", nil, `{}`); err != nil {
		t.Fatalf("seed connection: %v", err)
	}
	if err := repo.UpdateProviderConnection("conn-bad", "bad", nil, true, `{"providerSpecificData":"not-a-map"}`); err != nil {
		t.Fatalf("write malformed connection data: %v", err)
	}
	if _, ok := h.tierResolvedWire(ctx, &ModelInfo{Provider: "openai", Model: "gpt-4o", ConnectionID: "conn-bad"}); ok {
		t.Fatal("malformed connection data was proven portable")
	}
	// A Responses lane hint on the concrete connection is refused even when
	// the registry provider looks like Chat.
	if err := repo.CreateProviderConnectionFull(ctx, "conn-resp", "openai", "api-key", "resp", nil, `{"providerSpecificData":{"apiType":"responses"}}`); err != nil {
		t.Fatalf("seed responses connection: %v", err)
	}
	if _, ok := h.tierResolvedWire(ctx, &ModelInfo{Provider: "openai", Model: "gpt-4o", ConnectionID: "conn-resp"}); ok {
		t.Fatal("responses connection lane was proven portable")
	}
	// A plain chat connection passes, and its data is the merged effective
	// config handed to getProviderConfigCtx.
	if err := repo.CreateProviderConnectionFull(ctx, "conn-chat", "openai", "api-key", "chat", nil, `{"baseUrl":"https://example.test/v1/chat/completions"}`); err != nil {
		t.Fatalf("seed chat connection: %v", err)
	}
	if family, ok := h.tierResolvedWire(ctx, &ModelInfo{Provider: "openai", Model: "gpt-4o", ConnectionID: "conn-chat"}); !ok || family != tierWireChat {
		t.Fatalf("plain chat connection = (%q,%v), want chat", family, ok)
	}
	// Rotation over the same provider now includes unproven connections, so
	// the whole rotatable set cannot be proven.
	if _, ok := h.tierResolvedWire(ctx, &ModelInfo{Provider: "openai", Model: "gpt-4o"}); ok {
		t.Fatal("rotation with an unproven eligible connection was proven portable")
	}
}

// A compatible node whose stored customJson is an explicit JSON null is still a
// plain Chat Completions node. jsontext.Value keeps that null as the four bytes
// "null", so a length-only check misread it as a configured custom JSON
// business API and refused the seat with source-wire-unproven.
func TestTierResolvedWireProvesChatNodeWithNullCustomJSON(t *testing.T) {
	executor.RegisterAll()
	h, repo := newTierAutoHandler(t)
	ctx := context.Background()
	const (
		provider = "openai-compatible-chat-token-run"
		model    = "deepseek-v4-1-flash"
		connID   = "conn-token-run"
	)
	nodeData := `{"prefix":"token-run","apiType":"chat","baseUrl":"https://upstream.example/v1","customJson":null}`
	if _, err := repo.CreateProviderNode(provider, "openai-compatible", "token-run", nodeData); err != nil {
		t.Fatalf("CreateProviderNode: %v", err)
	}
	connData := `{"baseUrl":"https://upstream.example/v1","providerSpecificData":{"apiType":"chat","customJson":null}}`
	if err := repo.CreateProviderConnectionFull(ctx, connID, provider, "api-key", "token-run", nil, connData); err != nil {
		t.Fatalf("CreateProviderConnectionFull: %v", err)
	}
	family, ok := h.tierResolvedWire(ctx, &ModelInfo{Provider: provider, Model: model, ConnectionID: connID})
	if !ok || family != tierWireChat {
		t.Fatalf("tierResolvedWire(chat node, null customJson) = (%q,%v), want (%q,true)", family, ok, tierWireChat)
	}
}

// ---- Adaptive classifier context ----

func TestTierAdaptiveContextAddsBoundedToolEvidence(t *testing.T) {
	body := []byte(`{"system":"secret system prompt","messages":[
		{"role":"user","content":"fix the failing test"},
		{"role":"assistant","content":"assistant prose"},
		{"role":"tool","content":"TOOL EVIDENCE: expected 3 got 4"}
	]}`)
	got := tierAdaptiveContextForClassifier(body, 400)
	if !strings.Contains(got, "fix the failing test") {
		t.Errorf("context lost the user intent: %q", got)
	}
	if !strings.Contains(got, "TOOL EVIDENCE") {
		t.Errorf("context lost the tool evidence: %q", got)
	}
	for _, banned := range []string{"secret system prompt", "assistant prose"} {
		if strings.Contains(got, banned) {
			t.Errorf("context carries %q: %q", banned, got)
		}
	}
	if len(got) > 400 {
		t.Errorf("context is %d bytes, want <= 400", len(got))
	}
}
