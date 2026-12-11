package chat

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/thinking"
)

func TestTierReasoningLevelMapping(t *testing.T) {
	tests := []struct {
		name       string
		configured map[string]string
		tier       tierName
		want       string
		wantOK     bool
	}{
		{"disabled", nil, tierHigh, "", false},
		{"default low", map[string]string{"medium": "medium"}, tierLow, "low", true},
		{"default medium", map[string]string{"low": "low"}, tierMedium, "medium", true},
		{"default high", map[string]string{"medium": "medium"}, tierHigh, "high", true},
		{"research is high never research", map[string]string{"low": "low"}, tierResearch, "high", true},
		{"explicit override", map[string]string{"high": "xhigh"}, tierHigh, "xhigh", true},
		{"empty entry omits", map[string]string{"high": ""}, tierHigh, "", false},
		{"unknown entry omits", map[string]string{"high": "warp-speed"}, tierHigh, "", false},
		{"auto accepted", map[string]string{"high": "auto"}, tierHigh, "auto", true},
		{"none accepted", map[string]string{"high": "none"}, tierHigh, "none", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := tierReasoningLevel(tt.configured, tt.tier)
			if got != tt.want || ok != tt.wantOK {
				t.Fatalf("tierReasoningLevel(%v, %q) = (%q, %v), want (%q, %v)",
					tt.configured, tt.tier, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestTierReasoningExplicitClientWins(t *testing.T) {
	tests := []struct {
		name      string
		model     string
		body      string
		wantMode  thinking.Mode
		wantLevel string
		wantBud   int
	}{
		{
			name: "openai effort", model: "gpt-5.4",
			body: `{"reasoning_effort":"low"}`, wantMode: thinking.ModeLevel, wantLevel: "low",
		},
		{
			name: "claude budget", model: "gpt-5.4",
			body: `{"thinking":{"type":"enabled","budget_tokens":2048}}`, wantMode: thinking.ModeBudget, wantBud: 2048,
		},
		{
			name: "gemini dialect", model: "gpt-5.4",
			body: `{"generationConfig":{"thinkingConfig":{"thinkingBudget":4096}}}`, wantMode: thinking.ModeBudget, wantBud: 4096,
		},
		{
			name: "reasoning disabled", model: "gpt-5.4",
			body: `{"reasoning":{"enabled":false}}`, wantMode: thinking.ModeNone,
		},
		{
			name: "suffix override", model: "gpt-5.4(low)",
			body: `{}`, wantMode: thinking.ModeLevel, wantLevel: "low",
		},
		{
			name: "display only blocks auto", model: "gpt-5.4",
			body: `{"reasoning":{"summary":"auto"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := withTierAutoReasoning(context.Background(), tierHigh, "high")
			h := wireHandler()
			body := []byte(tt.body)
			_, _, intent := h.prepareInboundThinking(ctx, "openai", tt.model, body, false)
			if tt.wantMode == "" {
				if intent != nil {
					t.Fatalf("intent = %+v, want nil (explicit client intent must block auto)", intent)
				}
				return
			}
			if intent == nil || intent.Mode != tt.wantMode {
				t.Fatalf("intent = %+v, want mode %q", intent, tt.wantMode)
			}
			if tt.wantLevel != "" && intent.Level != tt.wantLevel {
				t.Errorf("level = %q, want %q", intent.Level, tt.wantLevel)
			}
			if tt.wantBud != 0 && intent.Budget != tt.wantBud {
				t.Errorf("budget = %d, want %d", intent.Budget, tt.wantBud)
			}
		})
	}
}

func TestTierReasoningResolvesAgainstModelLevels(t *testing.T) {
	levels := providers.GetThinkingLevels("openai", "gpt-5.4")
	for _, want := range []string{"low", "medium", "high"} {
		if !slices.Contains(levels, want) {
			t.Fatalf("fixture model no longer advertises %q: %v", want, levels)
		}
	}
	for _, level := range []string{"low", "medium", "high"} {
		intent := tierReasoningIntentForModel("openai", "gpt-5.4", level)
		if intent == nil || intent.Mode != thinking.ModeLevel || intent.Level != level {
			t.Fatalf("level %q intent = %+v", level, intent)
		}
	}
	if intent := tierReasoningIntentForModel("kiro", "definitely-not-a-kiro-effort-model", "high"); intent != nil {
		t.Fatalf("unsupported model must omit reasoning, got %+v", intent)
	}
	// DeepSeek advertises high/max only: a low request resolves upward instead
	// of forwarding a level it does not accept.
	if intent := tierReasoningIntentForModel("deepseek", "deepseek-v4-pro", "low"); intent == nil || intent.Level != "high" {
		t.Fatalf("deepseek low = %+v, want clamped high", intent)
	}
}

func seedTierReasoningTree(t *testing.T, repo *db.Repo, settings map[string]any) {
	t.Helper()
	seedTierCombo(t, repo, "tier-parent", []string{"tier-low", "tier-medium", "tier-high", "tier-research"})
	for _, name := range []string{"tier-low", "tier-medium", "tier-high", "tier-research"} {
		seedTierCombo(t, repo, name, []string{"openai/gpt-5.4"})
	}
	if err := repo.UpdateSettingsRaw(settings); err != nil {
		t.Fatalf("UpdateSettingsRaw: %v", err)
	}
}

func tierReasoningSettings() map[string]any {
	return tierReasoningSettingsWith(map[string]any{"low": "low", "medium": "medium", "high": "high"})
}

func tierReasoningSettingsWith(levels map[string]any) map[string]any {
	settings := tierAutoSettings()
	parent := settings["comboStrategies"].(map[string]any)["tier-parent"].(map[string]any)
	parent["tierReasoning"] = levels
	return settings
}

func TestTierReasoningOffByDefault(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierTree(t, repo)
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		return tierHigh, tierUsage{}, nil
	})
	ctx := withRequestMemos(context.Background())
	parent, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-parent")
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	ctx, _, err = h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent,
		[]byte(`{"messages":[{"role":"user","content":"route me"}]}`))
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if choice, ok := tierAutoReasoningFrom(ctx); ok {
		t.Fatalf("reasoning must stay off for an existing combo, got %+v", choice)
	}
}

// TestTierReasoningFollowsTheTurn drives three fresh user turns through the real
// selection and the real outbound writer, asserting the wire effort moves
// low→high→low rather than a response header.
func TestTierReasoningFollowsTheTurn(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierReasoningTree(t, repo, tierReasoningSettings())
	replies := []tierName{tierLow, tierHigh, tierLow}
	calls := 0
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		reply := replies[calls]
		calls++
		return reply, tierUsage{}, nil
	})
	want := []string{"low", "high", "low"}
	for i, wantLevel := range want {
		ctx := withRequestMemos(handlerutil.WithSessionID(context.Background(), "sess-dynamic"))
		parent, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-parent")
		if err != nil {
			t.Fatalf("turn %d resolve parent: %v", i, err)
		}
		body := []byte(`{"model":"tier-parent","messages":[{"role":"user","content":"turn"}]}`)
		ctx, _, err = h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, body)
		if err != nil {
			t.Fatalf("turn %d applyTierAutoRouting: %v", i, err)
		}
		_, _, intent := h.prepareInboundThinking(ctx, "openai", "gpt-5.4", body, false)
		wire := thinking.ApplyJSON(body, "openai", "openai", "gpt-5.4", intent)
		var decoded struct {
			ReasoningEffort string `json:"reasoning_effort"`
		}
		if err := json.Unmarshal(wire, &decoded); err != nil {
			t.Fatalf("turn %d unmarshal wire %s: %v", i, wire, err)
		}
		if decoded.ReasoningEffort != wantLevel {
			t.Fatalf("turn %d wire effort = %q, want %q (body %s)", i, decoded.ReasoningEffort, wantLevel, wire)
		}
	}
	if calls != len(want) {
		t.Fatalf("classifier calls = %d, want %d", calls, len(want))
	}
}

// TestTierReasoningPinnedToolKeepsEffort pins the opening turn's effort across a
// tool continuation. The classifier is not consulted again, and its would-be
// low answer cannot move the pinned high turn.
func TestTierReasoningPinnedToolKeepsEffort(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierReasoningTree(t, repo, tierReasoningSettings())
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		return tierHigh, tierUsage{}, nil
	})
	ctx := withRequestMemos(handlerutil.WithSessionID(context.Background(), "sess-pin"))
	parent, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-parent")
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	firstBody := []byte(`{"model":"tier-parent","messages":[{"role":"user","content":"same first ask"}]}`)
	ctx, _, err = h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, firstBody)
	if err != nil {
		t.Fatalf("first applyTierAutoRouting: %v", err)
	}
	pinKey := tierDispatchPin(ctx)
	h.tierPinUpdateModel(pinKey, "openai/gpt-5.4")
	// Change the map mid-turn: the continuation must keep the level it opened
	// with, because the model holding the tool call planned under it.
	if err := repo.UpdateSettingsRaw(tierReasoningSettingsWith(
		map[string]any{"low": "low", "medium": "medium", "high": "low"})); err != nil {
		t.Fatalf("UpdateSettingsRaw: %v", err)
	}
	classifierCalls := 0
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		classifierCalls++
		return tierLow, tierUsage{}, nil
	})
	toolBody := []byte(`{"model":"tier-parent","messages":[` +
		`{"role":"user","content":"same first ask"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"c1","content":"result"}]}`)
	// A new request context re-reads settings, exactly like the next HTTP
	// request; the pin is what carries the opening effort across.
	ctx = withRequestMemos(handlerutil.WithSessionID(context.Background(), "sess-pin"))
	parent, err = h.resolveModelForRequest(ctx, providerPreferences{}, "tier-parent")
	if err != nil {
		t.Fatalf("resolve parent again: %v", err)
	}
	ctx, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, toolBody)
	if err != nil {
		t.Fatalf("pinned applyTierAutoRouting: %v", err)
	}
	if classifierCalls != 0 {
		t.Fatalf("classifier ran %d times on a pinned tool continuation", classifierCalls)
	}
	if out.Decision.Reason != tierReasonPinnedTool {
		t.Fatalf("reason = %q, want pinned-tool", out.Decision.Reason)
	}
	if choice, ok := tierAutoReasoningFrom(ctx); !ok || choice.Level != "high" {
		t.Fatalf("pinned reasoning = %+v (ok=%v), want high despite the changed map", choice, ok)
	}
}

func TestTierReasoningPreconversionExplicitGuard(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierReasoningTree(t, repo, tierReasoningSettings())
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		return tierHigh, tierUsage{}, nil
	})
	ctx := withRequestMemos(context.Background())
	parent, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-parent")
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	explicitBody := []byte(`{"model":"tier-parent","reasoning_effort":"low","messages":[{"role":"user","content":"x"}]}`)
	ctx, _, err = h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, explicitBody)
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if choice, ok := tierAutoReasoningFrom(ctx); ok {
		t.Fatalf("an explicit body dialect must block auto at selection, got %+v", choice)
	}
	// The converter may strip the dialect before dispatch. The marker taken
	// from the original body still keeps the automatic policy out.
	stripped := []byte(`{"model":"tier-parent","messages":[{"role":"user","content":"x"}]}`)
	if _, _, intent := h.prepareInboundThinking(ctx, "openai", "gpt-5.4", stripped, false); intent != nil {
		t.Fatalf("auto revived after the explicit dialect was stripped: %+v", intent)
	}
}

func TestTierReasoningMaterialisesForNativeClaude(t *testing.T) {
	ctx := withTierAutoReasoning(context.Background(), tierHigh, "high")
	h := wireHandler()
	body := []byte(`{"model":"claude-haiku-4.5","messages":[{"role":"user","content":"hi"}]}`)
	out, _, intent := h.prepareInboundThinking(ctx, "claude", "claude-haiku-4.5", body, true)
	if intent == nil || intent.Mode != thinking.ModeLevel || intent.Level != "high" {
		t.Fatalf("intent = %+v, want high", intent)
	}
	var decoded map[string]any
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("unmarshal %s: %v", out, err)
	}
	block, _ := decoded["thinking"].(map[string]any)
	if block == nil || block["type"] == nil {
		t.Fatalf("native Claude body must carry the materialised thinking block: %s", out)
	}

	// A tool continuation ends on a tool-result user turn, so the shape
	// normalisation must not drop the materialised block.
	toolBody := []byte(`{"model":"claude-haiku-4.5","messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"f","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`)
	toolOut, _, _ := h.prepareInboundThinking(ctx, "claude", "claude-haiku-4.5", toolBody, true)
	var toolDecoded map[string]any
	if err := json.Unmarshal(toolOut, &toolDecoded); err != nil {
		t.Fatalf("unmarshal tool body %s: %v", toolOut, err)
	}
	if _, has := toolDecoded["thinking"]; !has {
		t.Fatalf("tool continuation lost the pinned thinking block: %s", toolOut)
	}
}
