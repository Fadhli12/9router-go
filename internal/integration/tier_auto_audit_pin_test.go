//go:build integration

package integration

import (
	"net/http"
	"testing"
)

// auditTierChatToolContinuation is a Chat Completions tool result for the given
// parent: the last message is a tool result, so the turn is a continuation.
func auditTierChatToolContinuation(model, prompt string) map[string]any {
	return map[string]any{"model": model, "stream": false, "tools": mmTools(), "messages": []any{
		map[string]any{"role": "user", "content": prompt},
		map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
			map[string]any{"id": "call_audit_missing", "type": "function", "function": map[string]any{
				"name": "read_file", "arguments": "{}",
			}},
		}},
		map[string]any{"role": "tool", "tool_call_id": "call_audit_missing", "content": "package main"},
	}}
}

// auditTierMessagesToolContinuation is the Messages-wire equivalent: the last
// message is a user message carrying only a tool_result block.
func auditTierMessagesToolContinuation(prompt string) map[string]any {
	return map[string]any{"model": tierParentCombo, "max_tokens": 64, "stream": false, "messages": []any{
		map[string]any{"role": "user", "content": prompt},
		map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": "toolu_audit_missing", "name": "read_file", "input": map[string]any{}},
		}},
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_audit_missing", "content": "package main"},
		}},
	}}
}

// auditTierResponsesToolContinuation is the Responses-wire equivalent: the last
// input item is a function_call_output.
func auditTierResponsesToolContinuation(prompt string) map[string]any {
	return map[string]any{"model": tierParentCombo, "stream": false, "input": []any{
		map[string]any{"type": "message", "role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": prompt},
		}},
		map[string]any{"type": "function_call", "call_id": "call_audit_missing", "name": "read_file", "arguments": "{}"},
		map[string]any{"type": "function_call_output", "call_id": "call_audit_missing", "output": "package main"},
	}}
}

// auditTierRequireTierCounts pins the answer-pool traffic of one probe turn.
func auditTierRequireTierCounts(t *testing.T, probe *tierProbe, want map[string]int) {
	t.Helper()
	for name, upstream := range probe.answerUpstreams() {
		if got := upstream.Count(); got != want[name] {
			t.Errorf("%s upstream received %d requests, want %d (models %v)",
				name, got, want[name], servedModels(upstream))
		}
	}
}

// TestTierAutoAuditPinIsScopedToKeyAndParent proves the tool-turn pin is not
// shared across client keys or across tier-auto parents: another key, or another
// parent combo, in the same session and conversation must fail closed instead of
// inheriting the first turn's child. The matching continuation is the control:
// it succeeds, so the refusals come from the pin namespace and not from a pin
// that was never written.
func TestTierAutoAuditPinIsScopedToKeyAndParent(t *testing.T) {
	const prompt = "Debug the race in main.go; read the file first"

	t.Run("another client key", func(t *testing.T) {
		probe := newTierProbe(t, tierReplyResponder("high"))
		if err := probe.env.Repo.CreateApiKey("audit-second-key", "sk-audit-second", "Audit Second", ""); err != nil {
			t.Fatalf("CreateApiKey: %v", err)
		}
		session := WithHeader("X-Session-ID", "audit-tier-pin-cross-key")
		opening := endpointBody("/v1/chat/completions", tierParentCombo, prompt)
		opening["tools"] = mmTools()
		if res := probe.env.Post(t, "/v1/chat/completions", opening, session); res.Status != http.StatusOK {
			t.Fatalf("opening turn status = %d: %s", res.Status, truncate(res.Body))
		}

		foreign := probe.env.Post(t, "/v1/chat/completions",
			auditTierChatToolContinuation(tierParentCombo, prompt), session, WithAPIKey("sk-audit-second"))
		if foreign.Status != http.StatusConflict {
			t.Fatalf("continuation under a second key = %d, want exactly 409: %s",
				foreign.Status, truncate(foreign.Body))
		}
		if got := probe.classifier.Count(); got != 1 {
			t.Errorf("classifier calls after the refused continuation = %d, want 1", got)
		}

		control := probe.env.Post(t, "/v1/chat/completions",
			auditTierChatToolContinuation(tierParentCombo, prompt), session)
		if control.Status != http.StatusOK {
			t.Fatalf("control continuation under the original key = %d, want 200: %s",
				control.Status, truncate(control.Body))
		}
		requireTier(t, control, "high", tierHighCombo, "pinned-tool")
		auditTierRequireTierCounts(t, probe, map[string]int{"high": 2})
	})

	t.Run("another parent combo", func(t *testing.T) {
		probe := newTierProbe(t, tierReplyResponder("high"))
		probe.env.AddCombo(t, "combo-parent-two", "tier-parent-two",
			[]string{tierLowModelA, tierMediumModel, tierHighModel, tierResearchModel})
		probe.setComboStrategy(t, "tier-parent-two", map[string]any{
			"strategy":            "tier-auto",
			"tierClassifierModel": tierClassifierModel,
			"tierFallback":        "medium",
			"tierChildren": map[string]any{
				"low": tierLowCombo, "medium": tierMediumCombo, "high": tierHighCombo, "research": tierResearch,
			},
		})
		session := WithHeader("X-Session-ID", "audit-tier-pin-cross-parent")
		opening := endpointBody("/v1/chat/completions", tierParentCombo, prompt)
		opening["tools"] = mmTools()
		if res := probe.env.Post(t, "/v1/chat/completions", opening, session); res.Status != http.StatusOK {
			t.Fatalf("opening turn status = %d: %s", res.Status, truncate(res.Body))
		}

		foreign := probe.env.Post(t, "/v1/chat/completions",
			auditTierChatToolContinuation("tier-parent-two", prompt), session)
		if foreign.Status != http.StatusConflict {
			t.Fatalf("continuation under a second parent = %d, want exactly 409: %s",
				foreign.Status, truncate(foreign.Body))
		}
		if got := probe.classifier.Count(); got != 1 {
			t.Errorf("classifier calls after the refused continuation = %d, want 1", got)
		}

		control := probe.env.Post(t, "/v1/chat/completions",
			auditTierChatToolContinuation(tierParentCombo, prompt), session)
		if control.Status != http.StatusOK {
			t.Fatalf("control continuation under the original parent = %d, want 200: %s",
				control.Status, truncate(control.Body))
		}
		requireTier(t, control, "high", tierHighCombo, "pinned-tool")
		auditTierRequireTierCounts(t, probe, map[string]int{"high": 2})
	})
}

// TestTierAutoAuditMissingPinIs409OnEveryProtocol pins the fail-closed answer
// for a tool continuation with no usable pin on all three entry points. It is
// exactly 409 with the typed continuity error: a permissive 200 would move the
// turn to a model that never saw the tool call, and a 409 accepted loosely would
// hide a 200.
func TestTierAutoAuditMissingPinIs409OnEveryProtocol(t *testing.T) {
	probe := newTierProbe(t, tierReplyResponder("high"))
	tests := []struct {
		name     string
		endpoint string
		body     map[string]any
	}{
		{"chat completions", "/v1/chat/completions", auditTierChatToolContinuation(tierParentCombo, "start this task")},
		{"messages", "/v1/messages", auditTierMessagesToolContinuation("start this task")},
		{"responses", "/v1/responses", auditTierResponsesToolContinuation("start this task")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := probe.env.Post(t, tt.endpoint, tt.body)
			if res.Status != http.StatusConflict {
				t.Fatalf("status = %d, want exactly 409 (body: %s)", res.Status, truncate(res.Body))
			}
			envelope := auditTierDecodeError(t, res)
			code, _ := envelope.Error.Code.(string)
			if envelope.Error.Type != "tool_continuity_lost" || code != "tool_continuity_lost" {
				t.Errorf("error type/code = %q/%v, want tool_continuity_lost/tool_continuity_lost",
					envelope.Error.Type, envelope.Error.Code)
			}
			if got := probe.classifier.Count(); got != 0 {
				t.Errorf("classifier calls = %d, want 0: a missing pin must not reclassify", got)
			}
			requireNoAnswerCalls(t, probe)
		})
	}
}
