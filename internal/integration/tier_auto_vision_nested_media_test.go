//go:build integration

package integration

import (
	"net/http"
	"testing"
)

// anthropicNestedToolImageTurn carries a REAL image inside an Anthropic
// tool_result content array, plus a text block so the turn is a fresh ask
// rather than a tool continuation. The old detector never looked inside
// tool_result.content, so this request was classified as text and forwarded to
// a text-only seat.
func anthropicNestedToolImageTurn() map[string]any {
	return map[string]any{
		"model": visionParentCombo, "stream": false, "max_tokens": 64,
		"messages": []any{
			map[string]any{"role": "user", "content": "read the file"},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": "t1", "name": "read_file", "input": map[string]any{}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": []any{
					map[string]any{"type": "image", "source": map[string]any{
						"type": "base64", "media_type": "image/png", "data": tinyPNGBase64,
					}},
				}},
				map[string]any{"type": "text", "text": "what is in this image?"},
			}},
		},
	}
}

// TestTierAutoVisionNestedToolImageRefused is the router-level regression for
// the nested-media miss: the image must be detected, the configured vision pool
// has no seat that can serve it, and the answer is the explicit 400 with no
// upstream forward at all.
func TestTierAutoVisionNestedToolImageRefused(t *testing.T) {
	probe := newVisionProbe(t, func(c *visionProbeConfig) {
		c.visionModels = []string{visionIncapableModel}
	})
	res := probe.env.Post(t, "/v1/messages", anthropicNestedToolImageTurn())
	if res.Status != http.StatusBadRequest {
		t.Fatalf("status = %d, want an explicit 400 for a real nested image (body: %s)", res.Status, truncate(res.Body))
	}
	requireVisionClassifierSilent(t, probe)
	requireVisionUpstreamsIdle(t, probe)
	if got := probe.text.Count(); got != 0 {
		t.Errorf("text tier upstream received %d requests, want 0: an unsupported nested image must not be forwarded", got)
	}
}

// TestTierAutoVisionQuotedTextStaysText is the other side: a user string that
// merely quotes a data URI is prose. It must keep the text route (200 on the
// same medium child) instead of arming the vision pool.
func TestTierAutoVisionQuotedTextStaysText(t *testing.T) {
	probe := newVisionProbe(t)
	body := map[string]any{
		"model": visionParentCombo, "stream": false,
		"messages": []any{
			map[string]any{"role": "user", "content": "what is data:image/png;base64," + tinyPNGBase64 + "?"},
		},
	}
	res := probe.env.Post(t, "/v1/chat/completions", body)
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	requireHeader(t, res, "X-9Router-Tier-Reason", "classifier")
	requireHeader(t, res, "X-9Router-Tier-Combo", visionMediumCombo)
	if got := probe.classifier.Count(); got != 1 {
		t.Errorf("classifier upstream received %d requests, want 1", got)
	}
	requireVisionUpstreamsIdle(t, probe)
	if got := probe.text.Count(); got != 1 {
		t.Errorf("text tier upstream received %d requests, want 1", got)
	}
}

// TestTierAutoVisionQuotedNestedToolTextKeepsPin covers the pinned half: a
// tool_result whose nested string content quotes a data URI is still text, so
// the continuation must answer 200 on the SAME pinned child and model.
func TestTierAutoVisionQuotedNestedToolTextKeepsPin(t *testing.T) {
	probe := newPinnedToolProbe(t)
	session := WithHeader("X-Session-ID", "nested-tool-text-pin")

	opening := probe.env.Post(t, "/v1/chat/completions", toolTextOpening(), session)
	if opening.Status != http.StatusOK {
		t.Fatalf("opening status = %d, want 200 (body: %s)", opening.Status, truncate(opening.Body))
	}

	continuation := map[string]any{
		"model": visionParentCombo, "stream": false, "tools": visionTools(),
		"messages": []any{
			map[string]any{"role": "user", "content": "Open main.go and report what it contains."},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "call_nested_text", "type": "function", "function": map[string]any{
					"name": "read_file", "arguments": `{"path":"main.go"}`,
				}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "call_nested_text",
					"content": "snippet: data:image/png;base64," + tinyPNGBase64},
			}},
		},
	}
	res := probe.env.Post(t, "/v1/chat/completions", continuation, session)
	if res.Status != http.StatusOK {
		t.Fatalf("continuation status = %d, want 200 on the pinned child (body: %s)", res.Status, truncate(res.Body))
	}
	requireHeader(t, res, "X-9Router-Tier-Reason", "pinned-tool")
	requireHeader(t, res, "X-9Router-Tier-Combo", visionMediumCombo)
	requireVisionUpstreamsIdle(t, probe)

	requests := probe.text.Requests()
	if len(requests) != 2 {
		t.Fatalf("text upstream received %d requests, want opening plus continuation", len(requests))
	}
	if first, next := requests[0].Model(t), requests[1].Model(t); first != next {
		t.Errorf("continuation model = %q, want the pinned %q", next, first)
	}
}

// TestTierAutoVisionTypedImageGuard pins that the structural fix did not turn
// into a false negative: a top-level typed image still demands vision, and a
// text-only pool is still refused with no forward.
func TestTierAutoVisionTypedImageGuard(t *testing.T) {
	probe := newVisionProbe(t, func(c *visionProbeConfig) {
		c.visionModels = []string{visionIncapableModel}
	})
	res := probe.env.Post(t, "/v1/chat/completions", visionBody("/v1/chat/completions", visionParentCombo, false))
	if res.Status != http.StatusBadRequest {
		t.Fatalf("status = %d, want an explicit 400 (body: %s)", res.Status, truncate(res.Body))
	}
	requireVisionClassifierSilent(t, probe)
	requireVisionUpstreamsIdle(t, probe)
	if got := probe.text.Count(); got != 0 {
		t.Errorf("text tier upstream received %d requests, want 0", got)
	}
}
