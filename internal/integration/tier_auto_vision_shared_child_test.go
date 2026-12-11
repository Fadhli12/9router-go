//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"9router/proxy/internal/providers"
)

// Shared child between the medium and vision tiers. When one child serves two
// labels, the reverse map (tierForChild) is ambiguous: it ranges a Go map, so
// its answer is randomly "medium" or "vision" on every call. The pin stores the
// tier that opened the tool turn, and that stored value must win.
//
// These fixtures reuse visionProbe/visionBody/visionTools/visionToolReply from
// tier_auto_vision_probe_test.go. Every provider call is a fake upstream.

const (
	sharedVisionRuns = 10
	// o3 is vision- AND reasoning-capable in the catalog, unlike gpt-4o, so it
	// can observe the pinned effort on the wire.
	sharedVisionReasoningModel = "openai/o3"
)

// sharedToolSequence answers each opening turn with a tool call and each
// continuation with a plain completion. Runs are strictly sequential, so
// odd/even calls identify opening/continuation without inspecting the body
// (the Upstream recorder consumes it before the handler runs).
func sharedToolSequence(calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1)%2 == 1 {
			JSONResponder(http.StatusOK, visionToolReply)(w, r)
			return
		}
		chatCompletionResponder()(w, r)
	}
}

// sharedVisionContinuation replays the opening image turn, the assistant tool
// call and its result, so tierIsToolContinuation sees an active tool turn. The
// first user content is identical to the opening request, which keeps the pin
// key stable across both requests of one run.
func sharedVisionContinuation() map[string]any {
	return map[string]any{
		"model": visionParentCombo, "stream": false, "tools": visionTools(),
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "Describe the attached image."},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": tinyPNGDataURI}},
			}},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "call_vision_read", "type": "function", "function": map[string]any{
					"name": "read_file", "arguments": `{"path":"main.go"}`,
				}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "call_vision_read", "content": "package main"},
		},
	}
}

// TestTierAutoVisionSharedChildPinIsDeterministic maps medium and vision to the
// same child, opens an image tool turn ten times and asserts every
// continuation reports the stored vision tier. Ten independent sessions make a
// regression to the unordered reverse map fail with probability 1-(1/2)^10.
func TestTierAutoVisionSharedChildPinIsDeterministic(t *testing.T) {
	var calls atomic.Int32
	probe := newVisionProbe(t, func(c *visionProbeConfig) {
		c.capable = sharedToolSequence(&calls)
		c.children = map[string]any{"vision": visionChildCombo, "medium": visionChildCombo}
	})

	for run := 0; run < sharedVisionRuns; run++ {
		t.Run(fmt.Sprintf("run-%02d", run), func(t *testing.T) {
			session := WithHeader("X-Session-ID", fmt.Sprintf("shared-vision-pin-%02d", run))

			first := visionBody("/v1/chat/completions", visionParentCombo, false)
			first["tools"] = visionTools()
			res := probe.env.Post(t, "/v1/chat/completions", first, session)
			if res.Status != http.StatusOK {
				t.Fatalf("opening status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
			}
			requireHeader(t, res, "X-9Router-Tier", "vision")
			requireHeader(t, res, "X-9Router-Tier-Reason", "vision-capability")
			requireHeader(t, res, "X-9Router-Tier-Combo", visionChildCombo)
			opening := probe.capable.Last(t)
			if !strings.Contains(string(opening.Body), tinyPNGBase64) {
				t.Errorf("opening upstream body lost the image payload: %s", truncate(opening.Body))
			}

			next := probe.env.Post(t, "/v1/chat/completions", sharedVisionContinuation(), session)
			if next.Status != http.StatusOK {
				t.Fatalf("continuation status = %d, want 200 (body: %s)", next.Status, truncate(next.Body))
			}
			requireHeader(t, next, "X-9Router-Tier", "vision")
			requireHeader(t, next, "X-9Router-Tier-Reason", "pinned-tool")
			requireHeader(t, next, "X-9Router-Tier-Combo", visionChildCombo)
		})
	}

	if got := probe.classifier.Count(); got != 0 {
		t.Errorf("classifier upstream received %d requests, want 0: a visual turn and its pin never classify", got)
	}
	if got := probe.incapable.Count(); got != 0 {
		t.Errorf("incapable member upstream received %d requests, want 0", got)
	}
	if got := probe.text.Count(); got != 0 {
		t.Errorf("text tier upstream received %d requests, want 0", got)
	}
}

// seedSharedChildVisionReasoning rewrites the parent's strategy so the
// tierReasoning map under test is the only variable. The combo map is written
// whole because UpdateSettingsRaw merges top-level keys only.
func seedSharedChildVisionReasoning(t *testing.T, env *Env, level string) {
	t.Helper()
	if err := env.Repo.UpdateSettingsRaw(map[string]any{
		"comboStrategies": map[string]any{
			visionParentCombo: map[string]any{
				"strategy":            "tier-auto",
				"tierClassifierModel": visionClassifierModel,
				"tierFallback":        "medium",
				"tierChildren":        map[string]any{"vision": visionChildCombo, "medium": visionChildCombo},
				"tierReasoning":       map[string]any{"vision": level},
			},
			visionChildCombo: map[string]any{"strategy": "fallback"},
		},
	}); err != nil {
		t.Fatalf("seed shared-child vision reasoning %q: %v", level, err)
	}
}

// TestTierAutoVisionSharedChildPinnedEffortSurvivesMapChange proves the
// continuation keeps the opening turn's requested effort after the operator
// changes the tierReasoning map mid-turn. It runs only when the fixture model
// publishes thinking levels; otherwise the wire carries nothing to assert.
func TestTierAutoVisionSharedChildPinnedEffortSurvivesMapChange(t *testing.T) {
	if levels := providers.GetThinkingLevels("openai", "o3"); len(levels) == 0 {
		t.Skip("fixture: openai/o3 declares no thinking levels")
	}
	var calls atomic.Int32
	probe := newVisionProbe(t, func(c *visionProbeConfig) {
		c.capable = sharedToolSequence(&calls)
		c.visionModels = []string{sharedVisionReasoningModel}
		c.children = map[string]any{"vision": visionChildCombo, "medium": visionChildCombo}
	})
	seedSharedChildVisionReasoning(t, probe.env, "medium")
	session := WithHeader("X-Session-ID", "shared-vision-effort")

	first := visionBody("/v1/chat/completions", visionParentCombo, false)
	first["tools"] = visionTools()
	res := probe.env.Post(t, "/v1/chat/completions", first, session)
	if res.Status != http.StatusOK {
		t.Fatalf("opening status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	requireHeader(t, res, "X-9Router-Tier", "vision")
	requireHeader(t, res, "X-9Router-Tier-Reason", "vision-capability")
	openingEffort := auditReasonWireEffort(t, probe.capable.Last(t).Body)
	if openingEffort != "medium" {
		t.Fatalf("opening upstream reasoning_effort = %q, want medium", openingEffort)
	}

	// The operator changes the map between the tool call and its result.
	seedSharedChildVisionReasoning(t, probe.env, "high")

	next := probe.env.Post(t, "/v1/chat/completions", sharedVisionContinuation(), session)
	if next.Status != http.StatusOK {
		t.Fatalf("continuation status = %d, want 200 (body: %s)", next.Status, truncate(next.Body))
	}
	requireHeader(t, next, "X-9Router-Tier", "vision")
	requireHeader(t, next, "X-9Router-Tier-Reason", "pinned-tool")
	requireHeader(t, next, "X-9Router-Tier-Combo", visionChildCombo)
	if got := auditReasonWireEffort(t, probe.capable.Last(t).Body); got != openingEffort {
		t.Errorf("continuation upstream reasoning_effort = %q, want the pinned %q despite the map change to high", got, openingEffort)
	}
	if got := probe.classifier.Count(); got != 0 {
		t.Errorf("classifier upstream received %d requests, want 0", got)
	}
}
