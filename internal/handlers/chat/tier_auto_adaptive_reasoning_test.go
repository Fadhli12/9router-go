package chat

import (
	"context"
	"fmt"
	"testing"

	json "encoding/json/v2"

	"9router/proxy/internal/db"
)

// The plaintext reasoning replay policy is a typed opt-in on the parent combo:
// a contract name plus an explicit connection allowlist. These tests pin the
// default-deny parse, the bounded fingerprint ledger, and the transcript rules
// without ever writing reasoning text into test output.

func TestTierPlaintextReasoningReplayPolicyParsing(t *testing.T) {
	tests := []struct {
		name        string
		replay      string
		connections []string
		models      map[string][]string
		wantEnabled bool
		wantConns   []string
		wantModels  map[string][]string
	}{
		{name: "absent is default deny"},
		{name: "empty value is deny", replay: ""},
		{name: "unknown dialect is deny", replay: "anthropic-thinking"},
		{
			name:   "value without connections stays inert",
			replay: tierPlaintextReasoningReplayOpenAI,
		},
		{
			name:        "value and connections without paired models stay inert",
			replay:      tierPlaintextReasoningReplayOpenAI,
			connections: []string{"conn-a"},
			wantConns:   []string{"conn-a"},
		},
		{
			name:        "canonical value with one approved pair enables",
			replay:      tierPlaintextReasoningReplayOpenAI,
			connections: []string{"conn-a"},
			models:      map[string][]string{"conn-a": {"model-a"}},
			wantEnabled: true,
			wantConns:   []string{"conn-a"},
			wantModels:  map[string][]string{"conn-a": {"model-a"}},
		},
		{
			name:        "case and spaces normalize",
			replay:      " OpenAI-Reasoning-Content ",
			connections: []string{"conn-a"},
			models:      map[string][]string{"conn-a": {"model-a"}},
			wantEnabled: true,
			wantConns:   []string{"conn-a"},
			wantModels:  map[string][]string{"conn-a": {"model-a"}},
		},
		{
			name:        "connections are trimmed and deduplicated by set",
			replay:      tierPlaintextReasoningReplayOpenAI,
			connections: []string{" conn-a ", "", "conn-b", "conn-a"},
			models:      map[string][]string{"conn-a": {"model-a"}},
			wantEnabled: true,
			wantConns:   []string{"conn-a", "conn-b"},
			wantModels:  map[string][]string{"conn-a": {"model-a"}},
		},
		{
			name:        "models are trimmed and empty entries dropped",
			replay:      tierPlaintextReasoningReplayOpenAI,
			connections: []string{"conn-a"},
			models:      map[string][]string{" conn-a ": {" model-a ", ""}},
			wantEnabled: true,
			wantConns:   []string{"conn-a"},
			wantModels:  map[string][]string{"conn-a": {"model-a"}},
		},
		{
			name:        "connections without the value stay inert",
			connections: []string{"conn-a"},
			models:      map[string][]string{"conn-a": {"model-a"}},
			wantConns:   []string{"conn-a"},
			wantModels:  map[string][]string{"conn-a": {"model-a"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tierPlanFromStrategy(db.ComboStrategy{
				Strategy:                          "tier-auto",
				TierPlaintextReasoningReplay:      tt.replay,
				TierPlaintextReasoningConnections: tt.connections,
				TierPlaintextReasoningModels:      tt.models,
			})
			if cfg.PlaintextReasoningReplay != tt.wantEnabled {
				t.Errorf("PlaintextReasoningReplay = %v, want %v (value %q)", cfg.PlaintextReasoningReplay, tt.wantEnabled, tt.replay)
			}
			if len(cfg.PlaintextReasoningConnections) != len(tt.wantConns) {
				t.Fatalf("connection set = %v, want %v", cfg.PlaintextReasoningConnections, tt.wantConns)
			}
			for _, id := range tt.wantConns {
				if _, ok := cfg.PlaintextReasoningConnections[id]; !ok {
					t.Errorf("connection %q missing from %v", id, cfg.PlaintextReasoningConnections)
				}
			}
			for connID, models := range tt.wantModels {
				got, ok := cfg.PlaintextReasoningModels[connID]
				if !ok || len(got) != len(models) {
					t.Fatalf("models for %q = %v, want %v", connID, got, models)
				}
				for _, model := range models {
					if _, ok := got[model]; !ok {
						t.Errorf("model %q missing from %v", model, got)
					}
				}
			}
		})
	}
}

func TestTierReasoningPairAllowlistIsExact(t *testing.T) {
	policy := tierPlaintextReasoningReplayPolicy{
		Enabled:     true,
		Connections: map[string]struct{}{"conn-a": {}, "conn-b": {}},
		Models: map[string]map[string]struct{}{
			"conn-a": {"model-a": {}},
			"conn-b": {"model-b": {}},
		},
	}
	tests := []struct {
		name  string
		ids   []string
		model string
		want  bool
	}{
		{name: "single approved pair", ids: []string{"conn-a"}, model: "model-a", want: true},
		{name: "unapproved rotation candidate", ids: []string{"conn-a", "conn-x"}, model: "model-a", want: false},
		{name: "same connection other model", ids: []string{"conn-a"}, model: "model-b", want: false},
		{name: "model approved on another connection", ids: []string{"conn-a"}, model: "model-b", want: false},
		{name: "empty attempt set", ids: nil, model: "model-a", want: false},
		{name: "empty model", ids: []string{"conn-a"}, model: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tierReasoningAttemptsApproved(tt.ids, tt.model, policy); got != tt.want {
				t.Errorf("tierReasoningAttemptsApproved(%v, %q) = %v, want %v", tt.ids, tt.model, got, tt.want)
			}
		})
	}
	if tierReasoningAttemptsApproved([]string{"conn-a"}, "model-a", tierPlaintextReasoningReplayPolicy{
		Enabled: true, Connections: map[string]struct{}{"conn-a": {}},
	}) {
		t.Error("a connection without a paired model list was approved")
	}
}

func TestTierReasoningLedgerIsBoundedAndDeduplicated(t *testing.T) {
	ledger := tierReasoningLedgerAppend(nil, []string{"a", "b", "a"})
	if want := []string{"a", "b"}; fmt.Sprint(ledger) != fmt.Sprint(want) {
		t.Fatalf("ledger = %v, want %v", ledger, want)
	}
	for i := 0; i < tierReasoningLedgerMax+5; i++ {
		ledger = tierReasoningLedgerAppend(ledger, []string{fmt.Sprintf("f%02d", i)})
	}
	if len(ledger) != tierReasoningLedgerMax {
		t.Fatalf("ledger length = %d, want the bound %d", len(ledger), tierReasoningLedgerMax)
	}
	if want := fmt.Sprintf("f%02d", tierReasoningLedgerMax+4); ledger[len(ledger)-1] != want {
		t.Errorf("ledger tail = %q, want the most recent %q", ledger[len(ledger)-1], want)
	}
	if got := tierReasoningLedgerSet(ledger); len(got) != len(ledger) {
		t.Errorf("ledger set size = %d, want %d", len(got), len(ledger))
	}
}

// tierReasoningUnitMessage builds one assistant turn with a complete tool pair
// so the transcript's ordered ledger stays satisfied.
func tierReasoningUnitMessage(callID string, fields map[string]any) []any {
	assistant := map[string]any{
		"role":    "assistant",
		"content": nil,
		"tool_calls": []any{
			map[string]any{"id": callID, "type": "function",
				"function": map[string]any{"name": "read", "arguments": `{"path":"a.go"}`}},
		},
	}
	for k, v := range fields {
		assistant[k] = v
	}
	return []any{assistant, map[string]any{"role": "tool", "tool_call_id": callID, "content": "ok"}}
}

func tierReasoningUnitBody(t *testing.T, turns ...[]any) []byte {
	t.Helper()
	messages := []any{map[string]any{"role": "user", "content": "go"}}
	for _, turn := range turns {
		messages = append(messages, turn...)
	}
	body, err := json.Marshal(map[string]any{"messages": messages})
	if err != nil {
		t.Fatalf("marshal transcript: %v", err)
	}
	return body
}

func TestTierPortableTranscriptPlaintextReasoning(t *testing.T) {
	const (
		older  = "TAR_UNIT_OLDER\t\u00a0line\n"
		latest = "TAR_UNIT_LATEST  \u2003✓"
	)
	olderApproved := map[string]struct{}{tierReasoningFingerprint(older): {}}
	twoTurns := tierReasoningUnitBody(t,
		tierReasoningUnitMessage("c0", map[string]any{"reasoning_content": older}),
		tierReasoningUnitMessage("c1", map[string]any{"reasoning_content": latest}),
	)
	tests := []struct {
		name         string
		body         []byte
		policy       tierPortableReasoningPolicy
		want         bool
		wantAdmitted int
	}{
		{
			name: "default deny still rejects reasoning",
			body: tierReasoningUnitBody(t, tierReasoningUnitMessage("c1", map[string]any{"reasoning_content": latest})),
		},
		{
			name:   "latest assistant turn admitted under opt in",
			body:   tierReasoningUnitBody(t, tierReasoningUnitMessage("c1", map[string]any{"reasoning_content": latest})),
			policy: tierPortableReasoningPolicy{AllowPlaintext: true},
			want:   true, wantAdmitted: 1,
		},
		{
			name:   "approved older history and latest admitted",
			body:   twoTurns,
			policy: tierPortableReasoningPolicy{AllowPlaintext: true, Approved: olderApproved},
			want:   true, wantAdmitted: 2,
		},
		{
			name:   "unknown older history keeps pin",
			body:   twoTurns,
			policy: tierPortableReasoningPolicy{AllowPlaintext: true},
		},
		{
			name:   "standalone alias never replayed",
			body:   tierReasoningUnitBody(t, tierReasoningUnitMessage("c1", map[string]any{"reasoning": latest})),
			policy: tierPortableReasoningPolicy{AllowPlaintext: true},
		},
		{
			name:   "conflicting aliases never replayed",
			body:   tierReasoningUnitBody(t, tierReasoningUnitMessage("c1", map[string]any{"reasoning": latest, "reasoning_content": latest})),
			policy: tierPortableReasoningPolicy{AllowPlaintext: true},
		},
		{
			name: "structured reasoning details never replayed",
			body: tierReasoningUnitBody(t, tierReasoningUnitMessage("c1", map[string]any{
				"reasoning_content": latest,
				"reasoning_details": []any{map[string]any{"type": "reasoning.text", "text": latest}},
			})),
			policy: tierPortableReasoningPolicy{AllowPlaintext: true},
		},
		{
			name: "thinking signature never replayed",
			body: tierReasoningUnitBody(t, []any{
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "thinking", "thinking": "opaque", "signature": "sig"},
				}},
				map[string]any{"role": "tool", "tool_call_id": "c1", "content": "ok"},
			}),
			policy: tierPortableReasoningPolicy{AllowPlaintext: true},
		},
		{
			name:   "encrypted responses item never replayed",
			body:   []byte(`{"input":[{"type":"message","role":"user","content":"x","encrypted_content":"opaque"}]}`),
			policy: tierPortableReasoningPolicy{AllowPlaintext: true},
		},
		{
			name: "reasoning on a non assistant role never replayed",
			body: []byte(`{"messages":[
				{"role":"user","content":"x","reasoning_content":"smuggled"},
				{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
				{"role":"tool","tool_call_id":"c1","content":"ok"}]}`),
			policy: tierPortableReasoningPolicy{AllowPlaintext: true},
		},
		{
			name:   "message signature never replayed",
			body:   tierReasoningUnitBody(t, tierReasoningUnitMessage("c1", map[string]any{"reasoning_content": latest, "signature": "sig"})),
			policy: tierPortableReasoningPolicy{AllowPlaintext: true},
		},
		{
			name: "tool call opaque metadata never replayed",
			body: []byte(`{"messages":[
				{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","signature":"sig","encrypted_content":"opaque","function":{"name":"read","arguments":"{}"}}]},
				{"role":"tool","tool_call_id":"c1","content":"ok"}]}`),
			policy: tierPortableReasoningPolicy{AllowPlaintext: true},
		},
		{
			name: "content part encrypted payload never replayed",
			body: []byte(`{"messages":[
				{"role":"assistant","content":[{"type":"text","text":"x","encrypted_content":"opaque"}]},
				{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
				{"role":"tool","tool_call_id":"c1","content":"ok"}]}`),
			policy: tierPortableReasoningPolicy{AllowPlaintext: true},
		},
		{
			name:   "empty reasoning is not history",
			body:   tierReasoningUnitBody(t, tierReasoningUnitMessage("c1", map[string]any{"reasoning_content": ""})),
			policy: tierPortableReasoningPolicy{AllowPlaintext: true},
			want:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, reason, admitted := tierPortableTranscriptPolicy(tt.body, tt.policy)
			if got != tt.want {
				t.Errorf("tierPortableTranscriptPolicy() = %v (%s), want %v", got, reason, tt.want)
			}
			if len(admitted) != tt.wantAdmitted {
				t.Errorf("admitted %d fingerprints, want %d", len(admitted), tt.wantAdmitted)
			}
		})
	}
}

func TestTierPlaintextReasoningSeatRejectsStrictProvider(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	ctx := context.Background()
	priority := 1
	data := `{"apiKey":"sk-strict","baseUrl":"http://127.0.0.1:1/chat/completions"}`
	if err := repo.CreateProviderConnectionFull(ctx, "conn-strict", "cerebras", "apikey", "Strict", &priority, data); err != nil {
		t.Fatalf("create strict connection: %v", err)
	}
	policy := tierPlaintextReasoningReplayPolicy{
		Enabled:     true,
		Connections: map[string]struct{}{"conn-strict": {}},
		Models:      map[string]map[string]struct{}{"conn-strict": {"llama-3.3-70b": {}}},
	}
	seat := &ModelInfo{Provider: "cerebras", Model: "llama-3.3-70b"}
	if h.tierReasoningSeatApproved(ctx, seat, policy) {
		t.Error("a provider that strips reasoning fields was approved for replay")
	}
}

func TestTierReasoningAttemptRequiresExactPairAndWire(t *testing.T) {
	h, _ := newTierAutoHandler(t)
	ctx := context.Background()
	policy := tierPlaintextReasoningReplayPolicy{
		Enabled:     true,
		Connections: map[string]struct{}{"conn-attempt": {}},
		Models:      map[string]map[string]struct{}{"conn-attempt": {"gpt-approved": {}}},
	}
	if h.tierReasoningAttemptApproved(ctx, "openai", "gpt-other", "conn-attempt", nil, policy) {
		t.Error("the same connection was approved for a model it was not paired with")
	}
	if !h.tierReasoningAttemptApproved(ctx, "openai", "gpt-approved", "conn-attempt", nil, policy) {
		t.Error("an approved connection/model pair on the plain Chat wire was refused")
	}
	if h.tierReasoningAttemptApproved(ctx, "openai", "gpt-approved", "", nil, policy) {
		t.Error("an attempt without a concrete connection was approved")
	}
	if h.tierReasoningAttemptApproved(ctx, "cerebras", "gpt-approved", "conn-attempt", nil, policy) {
		t.Error("a strict-stripping provider was approved on the attempt guard")
	}
}

func TestTierPinCommitSourceRejectsReusedGeneration(t *testing.T) {
	h := &ChatHandler{}
	h.tierPinSet("conversation", tierPinEntry{Tier: tierLow, Child: "tier-low", Model: "openai/gpt-4o"})
	source, _ := h.tierPinGet("conversation")
	h.tierPinSet("conversation", tierPinEntry{Tier: tierHigh, Child: "tier-high", Model: "openai/gpt-5"})
	current, _ := h.tierPinGet("conversation")
	if current.Generation == source.Generation {
		t.Fatal("expected the re-pin to advance the generation")
	}
	if h.tierPinCommitSource("conversation", source.Generation, source, tierPinEntry{Child: "tier-stale", Model: "stale"}) {
		t.Error("a commit holding a stale source identity was applied")
	}
	if !h.tierPinCommitSource("conversation", current.Generation, current, tierPinEntry{Child: "tier-next", Model: "openai/gpt-6"}) {
		t.Error("a commit with the current source identity was refused")
	}
}
