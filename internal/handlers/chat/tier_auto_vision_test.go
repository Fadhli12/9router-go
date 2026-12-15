package chat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlerutil"
)

// tierVisionFixture configures the optional vision child on top of the common
// tier tree. WithVision=false is the backward-compatible shape: no "vision"
// key at all, so a media turn keeps the pre-vision classifier route.
type tierVisionFixture struct {
	WithVision   bool
	EmptyVision  bool
	VisionModels []string
	Reasoning    map[string]any
}

func seedTierVisionTree(t *testing.T, repo *db.Repo, fixture tierVisionFixture) {
	t.Helper()
	seedTierCombo(t, repo, "tier-parent", []string{"tier-low", "tier-medium", "tier-high", "tier-research", "tier-vision"})
	seedTierCombo(t, repo, "tier-low", []string{"fake/low-a"})
	seedTierCombo(t, repo, "tier-medium", []string{"fake/medium-a"})
	seedTierCombo(t, repo, "tier-high", []string{"fake/high-a"})
	seedTierCombo(t, repo, "tier-research", []string{"fake/research-a"})
	visionModels := fixture.VisionModels
	if visionModels == nil {
		// gemini-4-neon is a real catalog entry declaring vision, pdf and
		// videoInput; the fixture must exercise every media shape without
		// weakening the hard-cap filter.
		visionModels = []string{"fake/text-only", "ag/gemini-4-neon"}
	}
	seedTierCombo(t, repo, "tier-vision", visionModels)

	settings := tierAutoSettings()
	strategies := settings["comboStrategies"].(map[string]any)
	parent := strategies["tier-parent"].(map[string]any)
	children := parent["tierChildren"].(map[string]any)
	if fixture.WithVision {
		child := "tier-vision"
		if fixture.EmptyVision {
			child = ""
		}
		children["vision"] = child
	}
	strategies["tier-vision"] = map[string]any{"strategy": "round-robin"}
	if fixture.Reasoning != nil {
		parent["tierReasoning"] = fixture.Reasoning
	}
	if err := repo.UpdateSettingsRaw(settings); err != nil {
		t.Fatalf("UpdateSettingsRaw: %v", err)
	}
}

func tierParentForTest(t *testing.T, h *ChatHandler) *ModelInfo {
	t.Helper()
	parent, err := h.resolveModelForRequest(withRequestMemos(context.Background()), providerPreferences{}, "tier-parent")
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	return parent
}

func withTierClassifierCount(t *testing.T, reply tierName) *int {
	t.Helper()
	count := new(int)
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		*count = *count + 1
		return reply, tierUsage{}, nil
	})
	return count
}

func TestTierAutoVisionSelectsTypedVisualMedia(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "openai image_url block",
			body: `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`,
		},
		{
			name: "claude image block",
			body: `{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`,
		},
		{
			name: "gemini inline image",
			body: `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"AAAA"}}]}]}`,
		},
		{
			name: "openai pdf file",
			body: `{"messages":[{"role":"user","content":[{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,AAAA"}}]}]}`,
		},
		{
			name: "gemini inline video",
			body: `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"video/mp4","data":"AAAA"}}]}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, repo := newTierAutoHandler(t)
			seedTierVisionTree(t, repo, tierVisionFixture{WithVision: true})
			calls := withTierClassifierCount(t, tierHigh)
			parent := tierParentForTest(t, h)
			_, out, err := h.applyTierAutoRouting(withRequestMemos(context.Background()), providerPreferences{}, "tier-parent", parent, []byte(tt.body))
			if err != nil {
				t.Fatalf("applyTierAutoRouting: %v", err)
			}
			if *calls != 0 {
				t.Errorf("classifier ran %d time(s) for a visual media turn", *calls)
			}
			if out.Decision.Tier != tierVision || out.Decision.ChildCombo != "tier-vision" {
				t.Fatalf("decision = %+v, want vision/tier-vision", out.Decision)
			}
			if out.Decision.Reason != tierReasonVisionCapability {
				t.Errorf("reason = %q, want %q", out.Decision.Reason, tierReasonVisionCapability)
			}
			want := []string{"ag/gemini-4-neon"}
			if !slices.Equal(out.Info.ComboModels, want) {
				t.Errorf("ComboModels = %v, want only capable seats %v", out.Info.ComboModels, want)
			}
		})
	}
}

func TestTierAutoVisionLeavesTextAndNonVisualTurnsToClassifier(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"plain text", `{"messages":[{"role":"user","content":"explain this function"}]}`},
		{"audio only is not vision", `{"messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}]}]}`},
		{"text mentions image", `{"messages":[{"role":"user","content":"generate an image of a cat"}]}`},
		{"plain string image is text", `{"messages":[{"role":"user","content":"image"}]}`},
		{
			name: "historical image does not pin the latest text turn",
			body: `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]},{"role":"assistant","content":"seen"},{"role":"user","content":"summarize the thread"}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, repo := newTierAutoHandler(t)
			seedTierVisionTree(t, repo, tierVisionFixture{WithVision: true})
			calls := withTierClassifierCount(t, tierHigh)
			parent := tierParentForTest(t, h)
			_, out, err := h.applyTierAutoRouting(withRequestMemos(context.Background()), providerPreferences{}, "tier-parent", parent, []byte(tt.body))
			if err != nil {
				t.Fatalf("applyTierAutoRouting: %v", err)
			}
			if *calls != 1 {
				t.Errorf("classifier ran %d time(s), want exactly once", *calls)
			}
			if out.Decision.Tier != tierHigh || out.Decision.ChildCombo != "tier-high" {
				t.Fatalf("decision = %+v, want classifier result high/tier-high", out.Decision)
			}
		})
	}
}

func TestTierAutoVisionAbsentKeepsLegacyRoute(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierVisionTree(t, repo, tierVisionFixture{WithVision: false})
	calls := withTierClassifierCount(t, tierHigh)
	parent := tierParentForTest(t, h)
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`)
	_, out, err := h.applyTierAutoRouting(withRequestMemos(context.Background()), providerPreferences{}, "tier-parent", parent, body)
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if *calls != 1 {
		t.Errorf("classifier ran %d time(s), want once when no vision child is configured", *calls)
	}
	if out.Decision.Tier != tierHigh {
		t.Fatalf("decision = %+v, want the old classifier route", out.Decision)
	}
}

func TestTierAutoVisionExplicitEmptyChildIsTyped400(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierVisionTree(t, repo, tierVisionFixture{WithVision: true, EmptyVision: true})
	calls := withTierClassifierCount(t, tierHigh)
	parent := tierParentForTest(t, h)
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`)
	_, _, err := h.applyTierAutoRouting(withRequestMemos(context.Background()), providerPreferences{}, "tier-parent", parent, body)
	if !errors.Is(err, errTierVisionUnavailable) {
		t.Fatalf("error = %v, want errTierVisionUnavailable", err)
	}
	if *calls != 0 {
		t.Errorf("classifier ran %d time(s), want none for an explicit vision mapping", *calls)
	}
	rec := httptest.NewRecorder()
	writeTierError(context.Background(), rec, err)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestTierAutoVisionUnusableChildIsTyped400(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierVisionTree(t, repo, tierVisionFixture{WithVision: true, VisionModels: []string{"fake/text-only"}})
	parent := tierParentForTest(t, h)
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`)
	_, _, err := h.applyTierAutoRouting(withRequestMemos(context.Background()), providerPreferences{}, "tier-parent", parent, body)
	if !errors.Is(err, errTierVisionUnavailable) {
		t.Fatalf("error = %v, want errTierVisionUnavailable", err)
	}
	rec := httptest.NewRecorder()
	writeTierError(context.Background(), rec, err)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestTierAutoVisionDoesNotOverridePinnedToolTurn(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierVisionTree(t, repo, tierVisionFixture{WithVision: true})
	calls := withTierClassifierCount(t, tierHigh)
	ctx := withRequestMemos(handlerutil.WithSessionID(context.Background(), "session-vision-pin"))
	opening := []byte(`{"messages":[{"role":"user","content":"open the tool turn"}]}`)
	pinKey := tierConversationKey(ctx, opening, "tier-parent")
	h.tierPinSet(pinKey, tierPinEntry{Tier: tierMedium, Child: "tier-medium", Model: "fake/medium-a", Reasoning: "high"})
	parent := tierParentForTest(t, h)
	continuation := []byte(`{"messages":[
		{"role":"user","content":"open the tool turn"},
		{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"x","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}
	]}`)
	ctxOut, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, continuation)
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if *calls != 0 {
		t.Errorf("classifier ran %d time(s) for a pinned continuation", *calls)
	}
	if out.Info.RoutingCombo != "tier-medium" || !slices.Equal(out.Info.ComboModels, []string{"fake/medium-a"}) {
		t.Fatalf("pinned route = %q %v, want tier-medium [fake/medium-a]", out.Info.RoutingCombo, out.Info.ComboModels)
	}
	if out.Decision.Reason != tierReasonPinnedTool {
		t.Errorf("reason = %q, want %q", out.Decision.Reason, tierReasonPinnedTool)
	}
	choice, ok := tierAutoReasoningFrom(ctxOut)
	if !ok || choice.Level != "high" {
		t.Errorf("pinned reasoning = %+v ok=%v, want high", choice, ok)
	}
}

// TestTierVisionPinSourceIsTheExactWrite pins the opening source to the entry
// tierPinSet stored. A read-back after the write could capture a concurrent
// turn's pin, and the successful-dispatch hook would then CAS against the
// wrong opening.
func TestTierVisionPinSourceIsTheExactWrite(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierVisionTree(t, repo, tierVisionFixture{WithVision: true})
	ctx := withRequestMemos(handlerutil.WithSessionID(context.Background(), "session-vision-pin-source"))
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`)
	pinKey := tierConversationKey(ctx, body, "tier-parent")
	if pinKey == "" {
		t.Fatal("vision pin conversation key is empty")
	}
	routed, out, err := h.applyTierVisionRouting(ctx, providerPreferences{}, "tier-parent", "tier-vision", DetectRequiredCapabilities(body), pinKey)
	if err != nil {
		t.Fatalf("applyTierVisionRouting: %v", err)
	}
	if out.Decision.Tier != tierVision {
		t.Fatalf("decision = %+v, want vision", out.Decision)
	}
	source, ok := tierPinSourceFrom(routed)
	if !ok {
		t.Fatal("the vision route did not carry the pin entry it wrote")
	}
	stored, ok := h.tierPinGet(pinKey)
	if !ok || stored.Generation != source.Generation || stored.Tier != source.Tier || stored.Child != source.Child {
		t.Fatalf("carried source %+v does not match the stored pin %+v", source, stored)
	}
	// A concurrent re-pin after the route must not retarget the carried source.
	h.tierPinSet(pinKey, tierPinEntry{Tier: tierHigh, Child: "tier-high", Model: "fake/high-a"})
	later, _ := tierPinSourceFrom(routed)
	if later.Generation != source.Generation || later.Child != "tier-vision" {
		t.Fatalf("carried source changed after a concurrent re-pin: got %+v, want %+v", later, source)
	}
}

func TestTierAutoVisionReasoningDefaultsMedium(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierVisionTree(t, repo, tierVisionFixture{WithVision: true, Reasoning: map[string]any{"low": "low"}})
	parent := tierParentForTest(t, h)
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`)
	ctxOut, out, err := h.applyTierAutoRouting(withRequestMemos(context.Background()), providerPreferences{}, "tier-parent", parent, body)
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if out.Decision.Tier != tierVision {
		t.Fatalf("decision = %+v, want vision", out.Decision)
	}
	choice, ok := tierAutoReasoningFrom(ctxOut)
	if !ok || choice.Tier != tierVision || choice.Level != "medium" {
		t.Fatalf("vision reasoning = %+v ok=%v, want vision/medium", choice, ok)
	}
}

func TestTierAutoVisionClientReasoningWins(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierVisionTree(t, repo, tierVisionFixture{WithVision: true, Reasoning: map[string]any{"vision": "high"}})
	parent := tierParentForTest(t, h)
	body := []byte(`{"reasoning_effort":"low","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`)
	ctxOut, out, err := h.applyTierAutoRouting(withRequestMemos(context.Background()), providerPreferences{}, "tier-parent", parent, body)
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if out.Decision.Tier != tierVision {
		t.Fatalf("decision = %+v, want vision", out.Decision)
	}
	if choice, ok := tierAutoReasoningFrom(ctxOut); ok {
		t.Errorf("automatic reasoning %+v applied over the client's explicit intent", choice)
	}
}

func TestTierClassifierVocabularyExcludesVision(t *testing.T) {
	if _, ok := parseTierName("vision"); !ok {
		t.Fatal("parseTierName must accept the vision child key")
	}
	if _, ok := parseClassifierTier("vision"); ok {
		t.Fatal("parseClassifierTier must reject vision: it is a deterministic media route, not a difficulty")
	}
	if got, ok := parseTierReply([]byte(`{"choices":[{"message":{"content":"vision"}}]}`)); ok {
		t.Fatalf("classifier reply vision parsed as %q", got)
	}
}

func TestTierToolContinuationDistinguishesMediaFromToolResult(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{"image only user turn is a fresh ask", `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`, false},
		{"pdf only user turn is a fresh ask", `{"messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:application/pdf;base64,AAAA"}}]}]}`, false},
		{"tool role continues", `{"messages":[{"role":"tool","content":"ok"}]}`, true},
		{"tool result only continues", `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`, true},
		{"tool result plus text stays a fresh ask", `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"text","text":"explain"}]}]}`, false},
		{"responses function output continues", `{"input":[{"type":"function_call_output","call_id":"c1","output":"ok"}]}`, true},
		{"responses image only is a fresh ask", `{"input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}]}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tierIsToolContinuation([]byte(tt.body)); got != tt.want {
				t.Errorf("tierIsToolContinuation() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTierCapacityPolicyDropsEveryUnsupportedSeat(t *testing.T) {
	h, _ := newTierAutoHandler(t)
	info := &ModelInfo{
		RoutingCombo: "tier-vision",
		ComboModels:  []string{"fake/text-only", "ag/gemini-3.8-flash-high"},
		Strategy:     "round-robin",
	}
	got, _, _, err := h.applyTierCapacityPolicy(context.Background(), info, info.ComboModels, info.Strategy, nil, map[string]bool{"vision": true})
	if err != nil {
		t.Fatalf("applyTierCapacityPolicy: %v", err)
	}
	want := []string{"ag/gemini-3.8-flash-high"}
	if !slices.Equal(got, want) {
		t.Fatalf("returned seats = %v, want %v", got, want)
	}
	if !slices.Equal(info.ComboModels, want) {
		t.Fatalf("Info.ComboModels = %v, want %v for the fusion path", info.ComboModels, want)
	}
}

func TestTierCapacityPolicyRefusesUnsupportedPinnedSeat(t *testing.T) {
	h, _ := newTierAutoHandler(t)
	info := &ModelInfo{
		RoutingCombo: "tier-vision",
		ComboModels:  []string{"fake/text-only"},
		Strategy:     "fallback",
	}
	_, _, _, err := h.applyTierCapacityPolicy(context.Background(), info, info.ComboModels, info.Strategy, nil, map[string]bool{"vision": true})
	if !errors.Is(err, errTierUnsupportedCapability) {
		t.Fatalf("error = %v, want errTierUnsupportedCapability", err)
	}
}
