//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	json "encoding/json/v2"

	"9router/proxy/internal/thinking"
)

// Reasoning E2E: the tier decision is made by the real classifier path, the
// answer goes through the real forwarding path, and the assertion is on the
// payload the fake upstream actually received. Every child names the same
// provider/model so the only variable between a low and a high turn is the
// effort the answer policy writes.

const (
	auditReasonParentCombo   = tierParentCombo
	auditReasonLowCombo      = "audit-reason-low"
	auditReasonMediumCombo   = "audit-reason-medium"
	auditReasonHighCombo     = "audit-reason-high"
	auditReasonResearchCombo = "audit-reason-research"

	// The classifier is a reasoning-capable Groq model on purpose: if the
	// answer's tier reasoning policy leaked into the classifier sub-call, the
	// qwen writer would put a reasoning field on its wire and the safeguard
	// assertion below would catch it.
	auditReasonClassifierModel = "groq/qwen/qwen3-32b"
	auditReasonAnswerModel     = "openai/o3"
)

type auditReasonEnv struct {
	probe  *tierProbe
	answer *Upstream
}

// newAuditReasonEnv seeds a tier-auto parent whose four children all resolve
// to the same OpenAI model, then adds one classifier connection and one answer
// connection. The parent strategy carries the tierReasoning map under test.
func newAuditReasonEnv(t *testing.T, classifier, answer http.HandlerFunc) *auditReasonEnv {
	t.Helper()
	probe := newTierProbe(t, classifier, map[string]any{
		"tierClassifierModel": auditReasonClassifierModel,
		"tierReasoning": map[string]any{
			"low": "low", "medium": "medium", "high": "high", "research": "high",
		},
		"tierChildren": map[string]any{
			"low":      auditReasonLowCombo,
			"medium":   auditReasonMediumCombo,
			"high":     auditReasonHighCombo,
			"research": auditReasonResearchCombo,
		},
	})
	answerUp := probe.env.NewUpstream(t, answer)
	probe.env.AddConnection(t, "conn-audit-reason-answer", "openai", "Audit Reason Answer",
		answerUp, "sk-audit-reason")
	for _, combo := range []struct{ id, name string }{
		{"combo-audit-reason-low", auditReasonLowCombo},
		{"combo-audit-reason-medium", auditReasonMediumCombo},
		{"combo-audit-reason-high", auditReasonHighCombo},
		{"combo-audit-reason-research", auditReasonResearchCombo},
	} {
		probe.env.AddCombo(t, combo.id, combo.name, []string{auditReasonAnswerModel})
	}
	return &auditReasonEnv{probe: probe, answer: answerUp}
}

// auditReasonSequence answers classifier calls with the next label, repeating
// the last one if the gateway ever calls more often than the test expects.
func auditReasonSequence(calls *atomic.Int32, labels ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1)) - 1
		if n >= len(labels) {
			n = len(labels) - 1
		}
		tierReplyResponder(labels[n])(w, r)
	}
}

// auditReasonTurnBody builds one request with the prior user/assistant turns,
// so the three calls are one conversation with a new user ask each time.
func auditReasonTurnBody(endpoint string, userTurns []string) map[string]any {
	switch endpoint {
	case "/v1/messages":
		messages := make([]any, 0, len(userTurns)*2)
		for i, turn := range userTurns {
			if i > 0 {
				messages = append(messages, map[string]any{"role": "assistant", "content": "prior reply"})
			}
			messages = append(messages, map[string]any{"role": "user", "content": turn})
		}
		return map[string]any{"model": auditReasonParentCombo, "max_tokens": 64, "stream": false, "messages": messages}
	case "/v1/responses":
		items := make([]any, 0, len(userTurns)*2)
		for i, turn := range userTurns {
			if i > 0 {
				items = append(items, map[string]any{"type": "message", "role": "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": "prior reply"}}})
			}
			items = append(items, map[string]any{"type": "message", "role": "user",
				"content": []any{map[string]any{"type": "input_text", "text": turn}}})
		}
		return map[string]any{"model": auditReasonParentCombo, "stream": false, "input": items}
	default:
		messages := make([]any, 0, len(userTurns)*2)
		for i, turn := range userTurns {
			if i > 0 {
				messages = append(messages, map[string]any{"role": "assistant", "content": "prior reply"})
			}
			messages = append(messages, map[string]any{"role": "user", "content": turn})
		}
		return map[string]any{"model": auditReasonParentCombo, "stream": false, "messages": messages}
	}
}

// auditReasonWireEffort reads the OpenAI-wire effort the fake upstream saw.
func auditReasonWireEffort(t *testing.T, body []byte) string {
	t.Helper()
	var wire struct {
		ReasoningEffort string `json:"reasoning_effort"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("decode upstream body %q: %v", truncate(body), err)
	}
	return wire.ReasoningEffort
}

// auditReasonRequireNoReasoning asserts a payload carries no reasoning dialect
// at all. Used for the classifier sub-call and for a non-reasoning answer model.
func auditReasonRequireNoReasoning(t *testing.T, body []byte, where string) {
	t.Helper()
	if thinking.BodyMentionsThinking(body) {
		t.Errorf("%s payload carries a reasoning dialect: %s", where, truncate(body))
	}
}

// TestTierAutoReasoningFollowsTierAcrossProtocols is the core contract: three
// fresh user turns in one conversation get classifier answers low, high, low,
// and the real upstream payload shows effort low, high, low on all three client
// protocols. Same child provider/model every tier, so effort is the only change.
func TestTierAutoReasoningFollowsTierAcrossProtocols(t *testing.T) {
	tests := []struct{ name, endpoint string }{
		{"chat completions", "/v1/chat/completions"},
		{"messages", "/v1/messages"},
		{"responses", "/v1/responses"},
	}
	turns := []struct{ label, child, effort string }{
		{"low", auditReasonLowCombo, "low"},
		{"high", auditReasonHighCombo, "high"},
		{"low", auditReasonLowCombo, "low"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var classifierCalls atomic.Int32
			env := newAuditReasonEnv(t,
				auditReasonSequence(&classifierCalls, "low", "high", "low"),
				chatCompletionResponder())
			var userTurns []string
			for i, turn := range turns {
				userTurns = append(userTurns, fmt.Sprintf("user turn %d asks for %s work", i+1, turn.label))
				res := env.probe.env.Post(t, tt.endpoint, auditReasonTurnBody(tt.endpoint, userTurns))
				if res.Status != http.StatusOK {
					t.Fatalf("turn %d status = %d: %s", i+1, res.Status, truncate(res.Body))
				}
				requireTier(t, res, turn.label, turn.child, "classifier")
				requireClassifierRequest(t, env.probe, fmt.Sprintf("user turn %d", i+1))
				auditReasonRequireNoReasoning(t, env.probe.classifier.Last(t).Body, "classifier")
				if got, want := auditReasonWireEffort(t, env.answer.Last(t).Body), turn.effort; got != want {
					t.Errorf("turn %d upstream reasoning_effort = %q, want %q (body %s)",
						i+1, got, want, truncate(env.answer.Last(t).Body))
				}
			}
			if got := classifierCalls.Load(); got != int32(len(turns)) {
				t.Errorf("classifier calls = %d, want %d", got, len(turns))
			}
			if got := env.answer.Count(); got != len(turns) {
				t.Errorf("answer upstream calls = %d, want %d", got, len(turns))
			}
		})
	}
}

// TestTierAutoReasoningToolContinuationKeepsEffort pins the opening turn's
// effort across a tool continuation: the classifier is not consulted again,
// so a would-be low answer cannot move the pinned high turn.
func TestTierAutoReasoningToolContinuationKeepsEffort(t *testing.T) {
	var classifierCalls atomic.Int32
	var answerCalls atomic.Int32
	answer := func(w http.ResponseWriter, r *http.Request) {
		if answerCalls.Add(1) == 1 {
			JSONResponder(http.StatusOK, auditTierToolReply)(w, r)
			return
		}
		chatCompletionResponder()(w, r)
	}
	env := newAuditReasonEnv(t, auditReasonSequence(&classifierCalls, "high", "low"), answer)
	session := WithHeader("X-Session-ID", "audit-reason-tool")
	const prompt = "Debug the race in main.go; read the file first"

	first := auditReasonTurnBody("/v1/chat/completions", []string{prompt})
	first["tools"] = mmTools()
	res := env.probe.env.Post(t, "/v1/chat/completions", first, session)
	if res.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d: %s", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", auditReasonHighCombo, "classifier")
	if got := auditReasonWireEffort(t, env.answer.Last(t).Body); got != "high" {
		t.Errorf("opening upstream reasoning_effort = %q, want high", got)
	}
	assistant := auditReasonToolMessage(t, res)

	continuation := map[string]any{"model": auditReasonParentCombo, "stream": false, "tools": mmTools(), "messages": []any{
		map[string]any{"role": "user", "content": prompt},
		assistant,
		map[string]any{"role": "tool", "tool_call_id": "call_audit_read", "content": "package main"},
	}}
	next := env.probe.env.Post(t, "/v1/chat/completions", continuation, session)
	if next.Status != http.StatusOK {
		t.Fatalf("tool continuation status = %d: %s", next.Status, truncate(next.Body))
	}
	requireTier(t, next, "high", auditReasonHighCombo, "pinned-tool")
	if got := classifierCalls.Load(); got != 1 {
		t.Errorf("classifier calls after the tool continuation = %d, want 1", got)
	}
	if got := auditReasonWireEffort(t, env.answer.Last(t).Body); got != "high" {
		t.Errorf("continuation upstream reasoning_effort = %q, want the pinned high", got)
	}
	if got := env.answer.Count(); got != 2 {
		t.Errorf("answer upstream calls = %d, want opening plus continuation", got)
	}
}

// TestTierAutoReasoningExplicitBodyBeatsHighAuto: the classifier says high, but
// the client's own reasoning_effort is an explicit intent and must reach the
// upstream unchanged instead of being overwritten by the tier policy.
func TestTierAutoReasoningExplicitBodyBeatsHighAuto(t *testing.T) {
	env := newAuditReasonEnv(t, tierReplyResponder("high"), chatCompletionResponder())
	body := auditReasonTurnBody("/v1/chat/completions", []string{"deep task with an explicit low effort"})
	body["reasoning_effort"] = "low"
	res := env.probe.env.Post(t, "/v1/chat/completions", body)
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d: %s", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", auditReasonHighCombo, "classifier")
	if got := auditReasonWireEffort(t, env.answer.Last(t).Body); got != "low" {
		t.Errorf("upstream reasoning_effort = %q, want the explicit low", got)
	}
	if got := env.probe.classifier.Count(); got != 1 {
		t.Errorf("classifier calls = %d, want 1", got)
	}
}

// TestTierAutoReasoningSuffixBeatsHighAuto: the "(low)" suffix is the same
// override in model-name form. It must win over the high tier policy and must
// not leak into the upstream model id.
func TestTierAutoReasoningSuffixBeatsHighAuto(t *testing.T) {
	env := newAuditReasonEnv(t, tierReplyResponder("high"), chatCompletionResponder())
	body := auditReasonTurnBody("/v1/chat/completions", []string{"deep task with a suffix effort"})
	body["model"] = auditReasonParentCombo + "(low)"
	res := env.probe.env.Post(t, "/v1/chat/completions", body)
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d: %s", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", auditReasonHighCombo, "classifier")
	last := env.answer.Last(t)
	if got := auditReasonWireEffort(t, last.Body); got != "low" {
		t.Errorf("upstream reasoning_effort = %q, want the suffix low", got)
	}
	if got := last.Model(t); got != "o3" {
		t.Errorf("upstream model = %q, want the suffix-free o3", got)
	}
}

// TestTierAutoReasoningNonReasoningModelOmits: a tier policy may ask for high
// effort, but a model that declares no reasoning levels must receive no
// reasoning field at all.
func TestTierAutoReasoningNonReasoningModelOmits(t *testing.T) {
	probe := newTierProbe(t, tierReplyResponder("high"), map[string]any{
		"tierReasoning": map[string]any{"low": "low", "medium": "medium", "high": "high", "research": "high"},
		"tierChildren":  map[string]any{"high": "audit-reason-plain"},
	})
	probe.env.AddCombo(t, "combo-audit-reason-plain", "audit-reason-plain", []string{tierHighModel})
	res := probe.env.Post(t, "/v1/chat/completions",
		endpointBody("/v1/chat/completions", tierParentCombo, "route to a non-reasoning model"))
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d: %s", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", "audit-reason-plain", "classifier")
	auditReasonRequireNoReasoning(t, probe.high.Last(t).Body, "non-reasoning answer")
}

// newAuditReasonClaudeEnv points the high child at a Claude-Messages upstream
// so the native Claude lane (client and upstream both Messages) is exercised.
func newAuditReasonClaudeEnv(t *testing.T, classifier http.HandlerFunc) (*tierProbe, *Upstream) {
	t.Helper()
	probe := newTierProbe(t, classifier, map[string]any{
		"tierReasoning": map[string]any{"low": "low", "medium": "medium", "high": "high", "research": "high"},
		"tierChildren":  map[string]any{"high": "audit-reason-claude"},
	})
	upstream := probe.env.NewUpstream(t, JSONResponder(http.StatusOK, claudeMessagesResponseJSON))
	addMCodeConnection(t, probe.env, "conn-audit-reason-claude", upstream)
	probe.env.AddCombo(t, "combo-audit-reason-claude", "audit-reason-claude", []string{"minimax-code/MiniMax-M3"})
	// The /v1/messages lane decides "native Claude" from the requested model's
	// provider before tier selection, so the parent itself must resolve to the
	// Claude-serving provider for this lane to be the native one.
	if err := probe.env.Repo.UpdateCombo("combo-parent", tierParentCombo, "llm",
		`["minimax-code/MiniMax-M3"]`, "fallback", ""); err != nil {
		t.Fatalf("point the parent at the Claude upstream: %v", err)
	}
	return probe, upstream
}

// TestTierAutoReasoningNativeClaudeDisabled: the control turn proves the high
// tier policy does materialise a thinking block on the native Claude wire; the
// disabled turn then proves the client's explicit disable blocks it.
func TestTierAutoReasoningNativeClaudeDisabled(t *testing.T) {
	var calls atomic.Int32
	probe, upstream := newAuditReasonClaudeEnv(t, auditReasonSequence(&calls, "high"))
	decode := func(t *testing.T, res *Result) map[string]any {
		t.Helper()
		if res.Status != http.StatusOK {
			t.Fatalf("status = %d: %s", res.Status, truncate(res.Body))
		}
		var wire map[string]any
		if err := json.Unmarshal(upstream.Last(t).Body, &wire); err != nil {
			t.Fatalf("decode Claude upstream body: %v", err)
		}
		return wire
	}

	control := probe.env.Post(t, "/v1/messages", endpointBody("/v1/messages", tierParentCombo, "plan a deep refactor"))
	requireTier(t, control, "high", "audit-reason-claude", "classifier")
	controlWire := decode(t, control)
	controlThinking, _ := controlWire["thinking"].(map[string]any)
	if controlThinking == nil || controlThinking["type"] == "disabled" {
		t.Fatalf("control turn must materialise an enabled thinking block, got %v (body %s)",
			controlWire["thinking"], truncate(upstream.Last(t).Body))
	}

	disabledBody := endpointBody("/v1/messages", tierParentCombo, "plan a deep refactor but do not think")
	disabledBody["thinking"] = map[string]any{"type": "disabled"}
	disabled := probe.env.Post(t, "/v1/messages", disabledBody)
	requireTier(t, disabled, "high", "audit-reason-claude", "classifier")
	disabledWire := decode(t, disabled)
	if block, present := disabledWire["thinking"].(map[string]any); present && block["type"] != "disabled" {
		t.Errorf("explicit disabled thinking reached upstream as %v", block)
	}
	if _, present := disabledWire["output_config"]; present {
		t.Errorf("explicit disabled thinking still carried output_config: %s", truncate(upstream.Last(t).Body))
	}
	if _, present := disabledWire["reasoning_effort"]; present {
		t.Errorf("explicit disabled thinking carried reasoning_effort: %s", truncate(upstream.Last(t).Body))
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("classifier calls = %d, want one per fresh turn", got)
	}
}

// auditReasonToolMessage decodes the assistant message of a tool-call answer so
// a continuation can replay it as history.
func auditReasonToolMessage(t *testing.T, res *Result) map[string]any {
	t.Helper()
	var answer struct {
		Choices []struct {
			Message map[string]any `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(res.Body, &answer); err != nil || len(answer.Choices) == 0 {
		t.Fatalf("decode tool answer: %v: %s", err, truncate(res.Body))
	}
	if calls, ok := answer.Choices[0].Message["tool_calls"].([]any); !ok || len(calls) != 1 {
		t.Fatalf("answer did not expose one tool call: %s", truncate(res.Body))
	}
	return answer.Choices[0].Message
}
