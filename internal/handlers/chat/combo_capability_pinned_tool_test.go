package chat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"9router/proxy/internal/handlerutil"
)

// pinnedToolTurn seeds a pin for a text-only child and returns the routing
// context, the parent and the continuation body that carries it.
func pinnedToolTurn(t *testing.T, session string, continuation string) (context.Context, *ChatHandler, *ModelInfo, []byte) {
	t.Helper()
	h, repo := newTierAutoHandler(t)
	seedTierVisionTree(t, repo, tierVisionFixture{WithVision: true})
	ctx := withRequestMemos(handlerutil.WithSessionID(context.Background(), session))
	opening := []byte(`{"messages":[{"role":"user","content":"open the tool turn"}]}`)
	pinKey := tierConversationKey(ctx, opening, "tier-parent")
	h.tierPinSet(pinKey, tierPinEntry{Tier: tierMedium, Child: "tier-medium", Model: "fake/medium-a"})
	return ctx, h, tierParentForTest(t, h), []byte(continuation)
}

// TestPinnedToolTextKeepsPinAndSeat is the routing half of the canary
// regression: a tool result whose text quotes a data URI must keep the pinned
// text child, and the pinned seat must survive the capacity policy that runs
// next. Arming vision on that text left no seat and answered 400.
func TestPinnedToolTextKeepsPinAndSeat(t *testing.T) {
	calls := new(int)
	ctx, h, parent, body := pinnedToolTurn(t, "session-pinned-tool-text", `{"messages":[
		{"role":"user","content":"open the tool turn"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"t1","type":"function","function":{"name":"x","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"t1","content":"snippet: data:image/png;base64,AAAA"}
	]}`)
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		*calls = *calls + 1
		return tierHigh, tierUsage{}, nil
	})

	ctxOut, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, body)
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if *calls != 0 {
		t.Errorf("classifier ran %d time(s) for a pinned continuation", *calls)
	}
	if out.Decision.Reason != tierReasonPinnedTool {
		t.Errorf("reason = %q, want %q", out.Decision.Reason, tierReasonPinnedTool)
	}
	if out.Info.RoutingCombo != "tier-medium" {
		t.Fatalf("pinned route = %q, want tier-medium", out.Info.RoutingCombo)
	}

	required := DetectRequiredCapabilities(body)
	if required["vision"] {
		t.Fatalf("required = %v: tool output text must not arm vision", required)
	}
	kept, _, _, err := h.applyTierCapacityPolicy(ctxOut, out.Info, out.Info.ComboModels, out.Info.Strategy, nil, required)
	if err != nil {
		t.Fatalf("applyTierCapacityPolicy: %v", err)
	}
	if !slices.Equal(kept, []string{"fake/medium-a"}) {
		t.Errorf("kept seats = %v, want the pinned text seat", kept)
	}
}

// TestPinnedToolRealImageRefusedByTextOnlySeat pins the unchanged contract on
// the other side: a REAL typed image still demands vision, so a text-only pin
// is refused with 400 before any dispatch.
func TestPinnedToolRealImageRefusedByTextOnlySeat(t *testing.T) {
	ctx, h, parent, body := pinnedToolTurn(t, "session-pinned-tool-image", `{"messages":[
		{"role":"user","content":"open the tool turn"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"t1","type":"function","function":{"name":"x","arguments":"{}"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}
	]}`)

	ctxOut, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, body)
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	required := DetectRequiredCapabilities(body)
	if !required["vision"] {
		t.Fatalf("required = %v: a typed image block must arm vision", required)
	}
	_, _, _, err = h.applyTierCapacityPolicy(ctxOut, out.Info, out.Info.ComboModels, out.Info.Strategy, nil, required)
	if !errors.Is(err, errTierUnsupportedCapability) {
		t.Fatalf("error = %v, want errTierUnsupportedCapability", err)
	}
	rec := httptest.NewRecorder()
	writeTierCapacityError(context.Background(), rec, err)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}
