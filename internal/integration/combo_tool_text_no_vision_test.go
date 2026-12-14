//go:build integration

package integration

import (
	"net/http"
	"sync/atomic"
	"testing"
)

// toolTextOpening asks a text-only question that declares tools.
func toolTextOpening() map[string]any {
	return map[string]any{
		"model": visionParentCombo, "stream": false,
		"tools": visionTools(),
		"messages": []any{
			map[string]any{"role": "user", "content": "Open main.go and report what it contains."},
		},
	}
}

// toolTextResultTurn is the next client request after the assistant emitted a
// tool call: the tool result's text quotes a data URI, then the user asks a
// follow-up. No block is typed as media and the tool result carries no image,
// so the request needs no vision model.
func toolTextResultTurn() map[string]any {
	return map[string]any{
		"model": visionParentCombo, "stream": false,
		"tools": visionTools(),
		"messages": []any{
			map[string]any{"role": "user", "content": "Open main.go and report what it contains."},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "call_tool_text", "type": "function", "function": map[string]any{
					"name": "read_file", "arguments": `{"path":"main.go"}`,
				}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "call_tool_text",
				"content": "main.go:1: // fixture: data:image/png;base64," + tinyPNGBase64},
			map[string]any{"role": "user", "content": "Summarize the tool output."},
		},
	}
}

// TestToolResultTextDoesNotRequireVision is the canary regression: a tool
// result's text quoting data:image/ used to arm vision. With a vision child
// configured that steered a text turn into the vision route, and with a
// text-only vision pool it refused a request that had no media in it at all.
// The opening turn and the tool-result turn must keep the same text child.
func TestToolResultTextDoesNotRequireVision(t *testing.T) {
	t.Run("capable vision pool stays idle", func(t *testing.T) {
		probe := newVisionProbe(t)
		opening := probe.env.Post(t, "/v1/chat/completions", toolTextOpening())
		if opening.Status != http.StatusOK {
			t.Fatalf("opening status = %d, want 200 (body: %s)", opening.Status, truncate(opening.Body))
		}
		requireHeader(t, opening, "X-9Router-Tier-Reason", "classifier")
		requireHeader(t, opening, "X-9Router-Tier-Combo", visionMediumCombo)

		res := probe.env.Post(t, "/v1/chat/completions", toolTextResultTurn())
		if res.Status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
		}
		requireHeader(t, res, "X-9Router-Tier-Reason", "classifier")
		requireHeader(t, res, "X-9Router-Tier-Combo", visionMediumCombo)
		if got := probe.classifier.Count(); got != 2 {
			t.Errorf("classifier upstream received %d requests, want 2 (one per turn)", got)
		}
		requireVisionUpstreamsIdle(t, probe)
		if got := probe.text.Count(); got != 2 {
			t.Errorf("text tier upstream received %d requests, want 2 (both turns kept the text child)", got)
		}
	})

	t.Run("text-only vision pool still answers", func(t *testing.T) {
		probe := newVisionProbe(t, func(c *visionProbeConfig) {
			c.visionModels = []string{visionIncapableModel}
		})
		res := probe.env.Post(t, "/v1/chat/completions", toolTextResultTurn())
		if res.Status != http.StatusOK {
			t.Fatalf("status = %d, want 200: a text-only tool result must not demand vision (body: %s)", res.Status, truncate(res.Body))
		}
		requireHeader(t, res, "X-9Router-Tier-Reason", "classifier")
		if got := probe.classifier.Count(); got != 1 {
			t.Errorf("classifier upstream received %d requests, want 1", got)
		}
		if got := probe.incapable.Count(); got != 0 {
			t.Errorf("vision pool upstream received %d requests, want 0 on a text turn", got)
		}
		if got := probe.text.Count(); got != 1 {
			t.Errorf("text tier upstream received %d requests, want 1", got)
		}
	})
}

// TestTypedImageWithTextOnlyPoolRefused is the other half of the canary
// contract: a REAL typed image still demands vision, so a pool that cannot
// serve it is the explicit 400 with zero upstream calls. The text-only fix must
// not become a false negative.
func TestTypedImageWithTextOnlyPoolRefused(t *testing.T) {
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
		t.Errorf("text tier upstream received %d requests, want 0: a real image must not fall back to text", got)
	}
}

// newPinnedToolProbe is the vision probe with a text-only medium tier whose
// fake upstream answers the opening turn with a real tool call. The vision
// pool is wired and must stay idle.
func newPinnedToolProbe(t *testing.T) *visionProbe {
	t.Helper()
	requireVisionCapabilities(t)
	env := newEnv(t)
	var textCalls atomic.Int32
	text := env.NewUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if textCalls.Add(1) == 1 {
			JSONResponder(http.StatusOK, visionToolReply)(w, r)
			return
		}
		chatCompletionResponder()(w, r)
	})
	probe := &visionProbe{
		env:        env,
		classifier: env.NewUpstream(t, tierReplyResponder("medium")),
		incapable:  env.NewUpstream(t, chatCompletionResponder()),
		capable:    env.NewUpstream(t, chatCompletionResponder()),
		text:       text,
	}
	env.AddConnection(t, "conn-pinned-tool-classifier", "groq", "Pinned Tool Classifier", probe.classifier, "sk-pinned-tool-classifier")
	env.AddConnection(t, "conn-pinned-tool-text", "deepseek", "Pinned Tool Text", probe.text, "sk-pinned-tool-text")
	env.AddConnection(t, "conn-pinned-tool-vision", "openai", "Pinned Tool Vision", probe.capable, "sk-pinned-tool-vision")
	env.AddCombo(t, "combo-pinned-tool-parent", visionParentCombo, []string{visionIncapableModel})
	env.AddCombo(t, "combo-pinned-tool-medium", visionMediumCombo, []string{visionIncapableModel})
	env.AddCombo(t, "combo-pinned-tool-vision", visionChildCombo, []string{visionCapableModel})
	if err := env.Repo.UpdateSettingsRaw(map[string]any{
		"comboStrategies": map[string]any{
			visionParentCombo: map[string]any{
				"strategy":            "tier-auto",
				"tierClassifierModel": visionClassifierModel,
				"tierFallback":        "medium",
				"tierChildren":        map[string]any{"vision": visionChildCombo, "medium": visionMediumCombo},
			},
			visionMediumCombo: map[string]any{"strategy": "fallback"},
			visionChildCombo:  map[string]any{"strategy": "fallback"},
		},
	}); err != nil {
		t.Fatalf("seed pinned tool settings: %v", err)
	}
	return probe
}

// toolTextPinnedContinuation is the request the client sends right after the
// assistant emitted its tool call: the tool result's text quotes a data URI and
// nothing follows it, so the turn is a tool continuation of the opening one.
func toolTextPinnedContinuation() map[string]any {
	return map[string]any{
		"model": visionParentCombo, "stream": false,
		"tools": visionTools(),
		"messages": []any{
			map[string]any{"role": "user", "content": "Open main.go and report what it contains."},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "call_vision_read", "type": "function", "function": map[string]any{
					"name": "read_file", "arguments": `{"path":"main.go"}`,
				}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "call_vision_read",
				"content": "main.go:1: // fixture: data:image/png;base64," + tinyPNGBase64},
		},
	}
}

// TestToolResultTextKeepsPinnedTool pins the whole canary flow on the real
// router: the opening turn receives an actual fake tool call and records the
// pin, then the continuation carrying that tool result's text (which quotes
// data:image/) must answer 200 on the same pinned child and model, never the
// vision route.
func TestToolResultTextKeepsPinnedTool(t *testing.T) {
	probe := newPinnedToolProbe(t)
	session := WithHeader("X-Session-ID", "tool-text-pin")

	opening := probe.env.Post(t, "/v1/chat/completions", toolTextOpening(), session)
	if opening.Status != http.StatusOK {
		t.Fatalf("opening status = %d, want 200 (body: %s)", opening.Status, truncate(opening.Body))
	}
	requireHeader(t, opening, "X-9Router-Tier-Reason", "classifier")
	requireHeader(t, opening, "X-9Router-Tier-Combo", visionMediumCombo)

	res := probe.env.Post(t, "/v1/chat/completions", toolTextPinnedContinuation(), session)
	if res.Status != http.StatusOK {
		t.Fatalf("continuation status = %d, want 200 on the pinned text child (body: %s)", res.Status, truncate(res.Body))
	}
	requireHeader(t, res, "X-9Router-Tier-Reason", "pinned-tool")
	requireHeader(t, res, "X-9Router-Tier-Combo", visionMediumCombo)
	if got := probe.classifier.Count(); got != 1 {
		t.Errorf("classifier upstream received %d requests, want 1 (opening turn only)", got)
	}
	requireVisionUpstreamsIdle(t, probe)

	requests := probe.text.Requests()
	if len(requests) != 2 {
		t.Fatalf("text upstream received %d requests, want 2 (opening + pinned continuation)", len(requests))
	}
	if first, next := requests[0].Model(t), requests[1].Model(t); first != next {
		t.Errorf("continuation model = %q, want the pinned %q", next, first)
	}
}
