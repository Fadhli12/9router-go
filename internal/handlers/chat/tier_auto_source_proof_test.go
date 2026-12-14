package chat

import (
	"context"
	"encoding/json"
	"testing"

	"9router/proxy/internal/proxy/executor"
	"9router/proxy/internal/translator"
)

func tierSourceProofTestPolicy() tierPlaintextReasoningReplayPolicy {
	return tierPlaintextReasoningReplayPolicy{
		Enabled:     true,
		Connections: map[string]struct{}{"conn-guard": {}},
		Models:      map[string]map[string]struct{}{"conn-guard": {"gpt-4o": {}}},
	}
}

func tierSourceProofCanonicalBody() []byte {
	return []byte(`{"messages":[
		{"role":"user","content":"go"},
		{"role":"assistant","content":"","reasoning_content":"latest",
		 "tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"ok"}]}`)
}

// TestTierSourceProofMatrixCanonicalReplayIsTerminal covers every failed source
// proof, not one example: a canonical plaintext replay must be terminal before
// the forward whenever the positive source proof is absent, whatever the
// diagnostic reason. The destination pair is approved in every case, so only
// the source flag can refuse it.
func TestTierSourceProofMatrixCanonicalReplayIsTerminal(t *testing.T) {
	executor.RegisterAll()
	policy := tierSourceProofTestPolicy()
	body := tierSourceProofCanonicalBody()
	tests := []struct {
		name         string
		pin          tierPinEntry
		mutateCtx    func(context.Context) context.Context
		wantReason   string
		wantPortable bool
	}{
		{
			name: "client wire unsupported",
			pin:  tierPinEntry{Tier: tierLow, Child: "tier-low", Model: "openai/gpt-4o"},
			mutateCtx: func(ctx context.Context) context.Context {
				return translator.WithClientFormat(ctx, translator.ClientFormatResponses)
			},
			wantReason: "client-wire-unsupported",
		},
		{
			name:       "source model unresolved",
			pin:        tierPinEntry{Tier: tierLow, Child: "tier-low", Model: "not-a-combo"},
			wantReason: "source-model-unresolved",
		},
		{
			name:       "source wire unproven",
			pin:        tierPinEntry{Tier: tierLow, Child: "tier-low", Model: "codex/gpt-5"},
			wantReason: "source-wire-unproven",
		},
		{
			name: "reasoning wire unsupported is still switchportable",
			pin:  tierPinEntry{Tier: tierLow, Child: "tier-low", Model: "claude/claude-sonnet-4-5"},
			mutateCtx: func(ctx context.Context) context.Context {
				return translator.WithClientFormat(ctx, translator.ClientFormatClaude)
			},
			wantReason:   "reasoning-wire-unsupported",
			wantPortable: true,
		},
		{
			name:         "source connection and model unapproved",
			pin:          tierPinEntry{Tier: tierLow, Child: "tier-low", Model: "openai/gpt-4o"},
			wantReason:   "source-reasoning-unapproved",
			wantPortable: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _ := newTierAutoHandler(t)
			ctx := context.Background()
			if tt.mutateCtx != nil {
				ctx = tt.mutateCtx(ctx)
			}
			proof := h.tierSourceProof(ctx, tt.pin, body, policy)
			if proof.Authorized {
				t.Fatalf("source proof authorized a failed case: %+v", proof)
			}
			if proof.Reason != tt.wantReason {
				t.Fatalf("reason = %q, want %q (proof %+v)", proof.Reason, tt.wantReason, proof)
			}
			if proof.Portable != tt.wantPortable {
				t.Fatalf("Portable = %v, want %v (proof %+v)", proof.Portable, tt.wantPortable, proof)
			}
			scope := tierReasoningReplayScopeForBody(body, policy)
			if !scope.Canonical {
				t.Fatal("fixture scope has no canonical reasoning")
			}
			guardCtx := withTierPlaintextReasoningPolicy(context.Background(), policy)
			guardCtx = withTierReasoningReplayContinuation(guardCtx)
			guardCtx = withTierReasoningReplayScope(guardCtx, tierSourceProofScope(scope, proof))
			if !h.tierReasoningAttemptApproved(guardCtx, "openai", "gpt-4o", "conn-guard", nil, policy) {
				t.Fatal("fixture: the destination pair itself should be approved")
			}
			if err := h.tierReasoningReplayAttemptError(guardCtx, "openai", "gpt-4o", "conn-guard", nil); err == nil {
				t.Fatal("canonical replay with a failed source proof reached the forward")
			}
		})
	}
}

// TestTierSourceProofScopeLeavesPlainAndOpaqueOnlyPinned pins the other half:
// without canonical plaintext, a failed source proof changes nothing.
func TestTierSourceProofScopeLeavesPlainAndOpaqueOnlyPinned(t *testing.T) {
	policy := tierSourceProofTestPolicy()
	h, _ := newTierAutoHandler(t)
	proof := h.tierSourceProof(context.Background(), tierPinEntry{Model: "openai/gpt-4o"}, tierSourceProofCanonicalBody(), policy)
	if proof.Authorized {
		t.Fatalf("fixture source unexpectedly authorized: %+v", proof)
	}
	tests := []struct {
		name string
		body string
	}{
		{"plain text turn", `{"messages":[{"role":"user","content":"hello"}]}`},
		{"opaque thinking only", `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"sig"}]}]}`},
		{"opaque redacted thinking only", `{"messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"opaque"}]}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scope := tierReasoningReplayScopeForBody([]byte(tt.body), policy)
			if scope.Canonical {
				t.Fatalf("scope = %+v, want no canonical plaintext", scope)
			}
			guardCtx := withTierPlaintextReasoningPolicy(context.Background(), policy)
			guardCtx = withTierReasoningReplayContinuation(guardCtx)
			guardCtx = withTierReasoningReplayScope(guardCtx, tierSourceProofScope(scope, proof))
			if err := h.tierReasoningReplayAttemptError(guardCtx, "glm", "glm-4.6", "conn-unapproved", nil); err != nil {
				t.Fatalf("a non-canonical continuation was refused instead of staying pinned: %v", err)
			}
		})
	}
}

func tierOpaqueMatrixBodies(t *testing.T, mutate func(map[string]any)) (canonical, opaqueOnly []byte) {
	t.Helper()
	build := func(withReasoning bool) []byte {
		message := map[string]any{
			"role": "assistant",
			"tool_calls": []any{
				map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "read", "arguments": "{}"}},
			},
		}
		if withReasoning {
			message["reasoning_content"] = "latest"
		}
		mutate(message)
		body, err := json.Marshal(map[string]any{"messages": []any{
			message,
			map[string]any{"role": "tool", "tool_call_id": "c1", "content": "ok"},
		}})
		if err != nil {
			t.Fatalf("marshal opaque matrix body: %v", err)
		}
		return body
	}
	return build(true), build(false)
}

// TestTierReasoningReplayOpaqueMatrix pins every opaque shape the transcript
// validator refuses. Type enums count on their own: redacted_thinking carries
// data instead of thinking, and an empty thinking block is still reasoning
// state. Canonical plaintext beside any of them is terminal; the same body
// without plaintext stays pinned.
func TestTierReasoningReplayOpaqueMatrix(t *testing.T) {
	executor.RegisterAll()
	policy := tierSourceProofTestPolicy()
	h, _ := newTierAutoHandler(t)
	tests := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{name: "empty thinking type", mutate: func(m map[string]any) {
			m["content"] = []any{map[string]any{"type": "thinking", "thinking": ""}}
		}},
		{name: "redacted thinking data", mutate: func(m map[string]any) {
			m["content"] = []any{map[string]any{"type": "redacted_thinking", "data": "opaque"}}
		}},
		{name: "thinking signature", mutate: func(m map[string]any) {
			m["content"] = []any{map[string]any{"type": "thinking", "thinking": "x", "signature": "sig"}}
		}},
		{name: "content encrypted payload", mutate: func(m map[string]any) {
			m["content"] = []any{map[string]any{"type": "text", "text": "x", "encrypted_content": "enc"}}
		}},
		{name: "content thought signature", mutate: func(m map[string]any) {
			m["content"] = []any{map[string]any{"type": "text", "text": "x", "thought_signature": "ts"}}
		}},
		{name: "message signature", mutate: func(m map[string]any) { m["signature"] = "sig" }},
		{name: "message encrypted content", mutate: func(m map[string]any) { m["encrypted_content"] = "enc" }},
		{name: "message reasoning details", mutate: func(m map[string]any) {
			m["reasoning_details"] = []any{map[string]any{"type": "reasoning.encrypted", "data": "x"}}
		}},
		{name: "message extra content", mutate: func(m map[string]any) {
			m["extra_content"] = map[string]any{"google": map[string]any{"thought_signature": "x"}}
		}},
		{name: "tool call signature", mutate: func(m map[string]any) {
			m["tool_calls"].([]any)[0].(map[string]any)["signature"] = "sig"
		}},
		{name: "tool call encrypted content", mutate: func(m map[string]any) {
			m["tool_calls"].([]any)[0].(map[string]any)["encrypted_content"] = "enc"
		}},
		{name: "tool call extra content", mutate: func(m map[string]any) {
			m["tool_calls"].([]any)[0].(map[string]any)["extra_content"] = map[string]any{"google": map[string]any{"thought_signature": "x"}}
		}},
		{name: "nested tool result redacted thinking", mutate: func(m map[string]any) {
			m["content"] = []any{map[string]any{
				"type": "tool_result", "tool_use_id": "c1",
				"content": []any{map[string]any{"type": "redacted_thinking", "data": "opaque"}},
			}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			canonical, opaqueOnly := tierOpaqueMatrixBodies(t, tt.mutate)
			scope := tierReasoningReplayScopeForBody(canonical, policy)
			if !scope.Canonical || !scope.Approved || !scope.Opaque {
				t.Fatalf("mixed scope = %+v, want canonical+approved+opaque", scope)
			}
			guardCtx := withTierPlaintextReasoningPolicy(context.Background(), policy)
			guardCtx = withTierReasoningReplayContinuation(guardCtx)
			guardCtx = withTierReasoningReplayScope(guardCtx, scope)
			if !h.tierReasoningAttemptApproved(guardCtx, "openai", "gpt-4o", "conn-guard", nil, policy) {
				t.Fatal("fixture: the destination pair itself should be approved")
			}
			if err := h.tierReasoningReplayAttemptError(guardCtx, "openai", "gpt-4o", "conn-guard", nil); err == nil {
				t.Fatal("mixed canonical+opaque reasoning reached the forward")
			}

			opaqueScope := tierReasoningReplayScopeForBody(opaqueOnly, policy)
			if opaqueScope.Canonical {
				t.Fatalf("opaque-only scope = %+v, want no canonical", opaqueScope)
			}
			guardCtx = withTierReasoningReplayScope(guardCtx, opaqueScope)
			if err := h.tierReasoningReplayAttemptError(guardCtx, "glm", "glm-4.6", "conn-unapproved", nil); err != nil {
				t.Fatalf("opaque-only continuation was refused instead of staying pinned: %v", err)
			}
		})
	}
}

// TestTierReasoningReplayOpaqueResponsesItem covers the Input side of the same
// detector: a reasoning item beside canonical messages is terminal.
func TestTierReasoningReplayOpaqueResponsesItem(t *testing.T) {
	policy := tierSourceProofTestPolicy()
	h, _ := newTierAutoHandler(t)
	body := []byte(`{"messages":[
		{"role":"assistant","content":"","reasoning_content":"latest",
		 "tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"ok"}],
		"input":[{"type":"reasoning","id":"rs_1"}]}`)
	scope := tierReasoningReplayScopeForBody(body, policy)
	if !scope.Canonical || !scope.Opaque {
		t.Fatalf("scope = %+v, want canonical+opaque", scope)
	}
	guardCtx := withTierPlaintextReasoningPolicy(context.Background(), policy)
	guardCtx = withTierReasoningReplayContinuation(guardCtx)
	guardCtx = withTierReasoningReplayScope(guardCtx, scope)
	if err := h.tierReasoningReplayAttemptError(guardCtx, "openai", "gpt-4o", "conn-guard", nil); err == nil {
		t.Fatal("canonical reasoning beside an opaque Responses item reached the forward")
	}
}
