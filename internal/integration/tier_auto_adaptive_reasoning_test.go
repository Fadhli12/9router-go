//go:build integration

package integration

import (
	"net/http"
	"strings"
	"testing"

	json "encoding/json/v2"
)

// Plaintext reasoning replay is a narrow opt-in of the tier-auto adaptive
// continuation policy. These tests drive the real router with fake upstreams:
//
//   - the parent combo carries tierPlaintextReasoningReplay=
//     "openai-reasoning-content" and an explicit tierPlaintextReasoningConnections
//     allowlist;
//   - every source and destination attempt, rotation candidates included, must
//     resolve to a listed concrete connection;
//   - only canonical assistant reasoning_content is replayed, byte for byte,
//     and only for the latest assistant turn or for history this gateway
//     already admitted (fingerprints on the pin ledger);
//   - standalone "reasoning" and structured/opaque reasoning keep the existing
//     pin when no canonical plaintext rides with them; unapproved canonical
//     history is a terminal refusal (the source proof never authorizes it).
//
// The reasoning strings below are synthetic markers, not model output. Failure
// messages report lengths and positions, never the text.

const (
	tarParentCombo = "tar-tier-parent"
	tarLowCombo    = "tar-tier-low"
	tarHighCombo   = "tar-tier-high"

	tarClassifierModel = "groq/llama-3.3-70b-versatile"
	tarLowModel        = "deepseek/deepseek-chat"
	tarHighModel       = "minimax/MiniMax-M3"

	tarReplayKey      = "tierPlaintextReasoningReplay"
	tarReplayValue    = "openai-reasoning-content"
	tarConnectionsKey = "tierPlaintextReasoningConnections"
	tarModelsKey      = "tierPlaintextReasoningModels"
)

// Synthetic reasoning markers. They exercise Unicode whitespace, a CRLF, an
// em dash, an emoji and CJK so a lossy round trip is visible.
const (
	tarReasonA = "TAR_SYNTHETIC_A\tline one\nline two \u00a0 ✓"
	tarReasonB = "TAR_SYNTHETIC_B\r\n  spaced  \t"
	tarReasonC = "TAR_SYNTHETIC_C \u2003 emoji 🚦 and CJK 検査"
	tarReasonX = "TAR_SYNTHETIC_X unknown past turn"
)

type tarProbe struct {
	env        *Env
	classifier *Upstream
	low        *Upstream
	high       *Upstream
	lowModel   string
	highModel  string
	session    RequestOpt
}

// newTarProbe seeds the standard two-tier tree with fake upstreams. extra runs
// before the combos are written, so it may add connections or change the models
// a child serves (for alias and rotation cases).
func newTarProbe(
	t *testing.T,
	classifier http.HandlerFunc,
	lowReply, highReply http.HandlerFunc,
	overrides map[string]any,
	extra func(*Env, *tarProbe),
) *tarProbe {
	t.Helper()
	if classifier == nil {
		classifier = tierReplyResponder("low")
	}
	if lowReply == nil {
		lowReply = chatCompletionResponder()
	}
	if highReply == nil {
		highReply = chatCompletionResponder()
	}
	env := newEnv(t)
	probe := &tarProbe{
		env:        env,
		classifier: env.NewUpstream(t, classifier),
		low:        env.NewUpstream(t, lowReply),
		high:       env.NewUpstream(t, highReply),
		lowModel:   tarLowModel,
		highModel:  tarHighModel,
	}
	env.AddConnection(t, "conn-tar-classifier", "groq", "TAR Classifier", probe.classifier, "sk-tar-classifier")
	env.AddConnection(t, "conn-tar-low", "deepseek", "TAR Low", probe.low, "sk-tar-low")
	env.AddConnection(t, "conn-tar-high", "minimax", "TAR High", probe.high, "sk-tar-high")
	if extra != nil {
		extra(env, probe)
	}
	parentModels := []string{probe.lowModel}
	if probe.highModel != probe.lowModel {
		parentModels = append(parentModels, probe.highModel)
	}
	env.AddCombo(t, "combo-tar-parent", tarParentCombo, parentModels)
	env.AddCombo(t, "combo-tar-low", tarLowCombo, []string{probe.lowModel})
	env.AddCombo(t, "combo-tar-high", tarHighCombo, []string{probe.highModel})

	parent := map[string]any{
		"strategy":               "tier-auto",
		"tierClassifierModel":    tarClassifierModel,
		"tierFallback":           "low",
		"tierContinuationPolicy": "reclassify-portable",
		"tierChildren":           map[string]any{"low": tarLowCombo, "high": tarHighCombo},
		tarReplayKey:             tarReplayValue,
		tarConnectionsKey:        []any{"conn-tar-low", "conn-tar-high"},
		tarModelsKey: map[string]any{
			"conn-tar-low":  []any{"deepseek-chat"},
			"conn-tar-high": []any{"MiniMax-M3"},
		},
	}
	for key, value := range overrides {
		parent[key] = value
	}
	if err := env.Repo.UpdateSettingsRaw(map[string]any{
		"comboStrategies": map[string]any{
			tarParentCombo: parent,
			tarLowCombo:    map[string]any{"strategy": "fallback"},
			tarHighCombo:   map[string]any{"strategy": "fallback"},
		},
	}); err != nil {
		t.Fatalf("seed plaintext reasoning settings: %v", err)
	}
	probe.session = WithHeader("X-Session-ID", "tar-"+strings.NewReplacer("/", "-", " ", "-").Replace(t.Name()))
	return probe
}

func (p *tarProbe) post(t *testing.T, body map[string]any) *Result {
	t.Helper()
	return p.env.Post(t, "/v1/chat/completions", body, p.session)
}

func tarOpeningBody(prompt string, tools []any) map[string]any {
	return map[string]any{
		"model": tarParentCombo, "stream": false, "tools": tools,
		"messages": []any{map[string]any{"role": "user", "content": prompt}},
	}
}

func tarContinuationBody(prompt string, tools []any, history ...any) map[string]any {
	messages := []any{map[string]any{"role": "user", "content": prompt}}
	messages = append(messages, history...)
	return map[string]any{"model": tarParentCombo, "stream": false, "tools": tools, "messages": messages}
}

func tarToolResult(callID, content string) map[string]any {
	return map[string]any{"role": "tool", "tool_call_id": callID, "content": content}
}

// tarReasoningTurn is one assistant tool call as the client echoes it back,
// with a plaintext reasoning string attached.
func tarReasoningTurn(t *testing.T, res *Result, callID, reasoning string) map[string]any {
	t.Helper()
	message := taaAssistantMessage(t, res, 1)
	if got := tarToolCallID(t, message); got != callID {
		t.Fatalf("assistant tool call id = %q, want %q", got, callID)
	}
	message["reasoning_content"] = reasoning
	return message
}

func tarToolCallID(t *testing.T, message map[string]any) string {
	t.Helper()
	calls, _ := message["tool_calls"].([]any)
	if len(calls) == 0 {
		t.Fatal("assistant message has no tool calls")
	}
	first, _ := calls[0].(map[string]any)
	id, _ := first["id"].(string)
	return id
}

type tarOutbound struct {
	Messages []struct {
		Role             string `json:"role"`
		Content          any    `json:"content"`
		ReasoningContent string `json:"reasoning_content"`
		ToolCallID       string `json:"tool_call_id"`
		ToolCalls        []struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"messages"`
}

func tarDecodeOutbound(t *testing.T, req RecordedRequest) tarOutbound {
	t.Helper()
	var out tarOutbound
	if err := json.Unmarshal(req.Body, &out); err != nil {
		t.Fatalf("decode forwarded request: %v", err)
	}
	return out
}

// tarRequireReasoning pins every plaintext reasoning string on the outbound
// wire, in order, byte for byte. The single-space value is the placeholder the
// reasoning-content injector writes for assistant turns that carried none; it
// is not client history and is skipped. Failure messages never print the text.
func tarRequireReasoning(t *testing.T, req RecordedRequest, want []string) {
	t.Helper()
	out := tarDecodeOutbound(t, req)
	var got []string
	for i, message := range out.Messages {
		if message.ReasoningContent == "" || message.ReasoningContent == " " {
			continue
		}
		if message.Role != "assistant" {
			t.Errorf("message %d carries reasoning_content on role %q", i, message.Role)
			continue
		}
		got = append(got, message.ReasoningContent)
	}
	if len(got) != len(want) {
		t.Fatalf("outbound carried %d reasoning strings, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("reasoning[%d] mismatch: got %d bytes, want %d bytes", i, len(got[i]), len(want[i]))
		}
	}
	for i, message := range out.Messages {
		text, ok := message.Content.(string)
		if !ok {
			continue
		}
		for j, reasoning := range want {
			if reasoning != "" && strings.Contains(text, reasoning) {
				t.Errorf("reasoning[%d] was merged into the content of message %d", j, i)
			}
		}
	}
}

// tarRequireToolHistory pins that every expected assistant call and its tool
// result survived the switch, and that each call kept its exact arguments.
func tarRequireToolHistory(t *testing.T, req RecordedRequest, wantResults map[string]string, wantArgs map[string]string) {
	t.Helper()
	out := tarDecodeOutbound(t, req)
	calls := map[string]string{}
	results := map[string]string{}
	for _, message := range out.Messages {
		for _, call := range message.ToolCalls {
			calls[call.ID] = call.Function.Arguments
		}
		if message.Role == "tool" {
			if text, ok := message.Content.(string); ok {
				results[message.ToolCallID] = text
			}
		}
	}
	for id, result := range wantResults {
		if _, ok := calls[id]; !ok {
			t.Errorf("forwarded history lost assistant tool call %q", id)
		}
		if results[id] != result {
			t.Errorf("forwarded tool result %q = %q, want %q", id, results[id], result)
		}
	}
	for id, arguments := range wantArgs {
		if calls[id] != arguments {
			t.Errorf("forwarded tool call %q arguments = %q, want %q", id, calls[id], arguments)
		}
	}
}

// TestTierAdaptivePlaintextReasoningPreservesUnicodeAndToolHistory is the
// primary contract: low -> high -> low -> high with canonical reasoning_content
// on every assistant turn, each outbound attempt carrying the exact strings
// (Unicode whitespace included), the tool ids/arguments/results, and the full
// low-high-low history.
func TestTierAdaptivePlaintextReasoningPreservesUnicodeAndToolHistory(t *testing.T) {
	const (
		prompt  = "Debug the race in main.go; read the file first"
		callA   = "call_tar_alpha"
		callB   = "call_tar_beta"
		callC   = "call_tar_gamma"
		resultA = "TAR_RESULT_ALPHA"
		resultB = "TAR_RESULT_BETA"
		resultC = "TAR_RESULT_GAMMA"
	)
	classifier, classifierCalls := taaSequenceClassifier("low", "high", "low", "high")
	probe := newTarProbe(t, classifier,
		taaSequenceResponder(taaToolReply(callA, `{"path":"main.go"}`), taaToolReply(callC, `{"path":"main.go"}`)),
		taaSequenceResponder(taaToolReply(callB, `{"path":"main.go"}`)),
		nil, nil,
	)
	tools := mmTools()

	opening := probe.post(t, tarOpeningBody(prompt, tools))
	if opening.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
	}
	requireTier(t, opening, "low", tarLowCombo, "classifier")
	assistantA := tarReasoningTurn(t, opening, callA, tarReasonA)

	first := probe.post(t, tarContinuationBody(prompt, tools,
		assistantA, tarToolResult(callA, resultA)))
	if first.Status != http.StatusOK {
		t.Fatalf("first continuation status = %d: %s", first.Status, truncate(first.Body))
	}
	requireHeader(t, first, "X-9Router-Tier", "high")
	requireHeader(t, first, "X-9Router-Tier-Combo", tarHighCombo)
	requireHeader(t, first, "X-9Router-Tier-Reason", "adaptive-tool-boundary")
	tarRequireReasoning(t, probe.high.Last(t), []string{tarReasonA})
	tarRequireToolHistory(t, probe.high.Last(t),
		map[string]string{callA: resultA},
		map[string]string{callA: `{"path":"main.go"}`})
	assistantB := tarReasoningTurn(t, first, callB, tarReasonB)

	second := probe.post(t, tarContinuationBody(prompt, tools,
		assistantA, tarToolResult(callA, resultA),
		assistantB, tarToolResult(callB, resultB)))
	if second.Status != http.StatusOK {
		t.Fatalf("second continuation status = %d: %s", second.Status, truncate(second.Body))
	}
	requireHeader(t, second, "X-9Router-Tier", "low")
	requireHeader(t, second, "X-9Router-Tier-Combo", tarLowCombo)
	requireHeader(t, second, "X-9Router-Tier-Reason", "adaptive-tool-boundary")
	tarRequireReasoning(t, probe.low.Last(t), []string{tarReasonA, tarReasonB})
	tarRequireToolHistory(t, probe.low.Last(t),
		map[string]string{callA: resultA, callB: resultB},
		map[string]string{callA: `{"path":"main.go"}`, callB: `{"path":"main.go"}`})
	assistantC := tarReasoningTurn(t, second, callC, tarReasonC)

	third := probe.post(t, tarContinuationBody(prompt, tools,
		assistantA, tarToolResult(callA, resultA),
		assistantB, tarToolResult(callB, resultB),
		assistantC, tarToolResult(callC, resultC)))
	if third.Status != http.StatusOK {
		t.Fatalf("third continuation status = %d: %s", third.Status, truncate(third.Body))
	}
	requireHeader(t, third, "X-9Router-Tier", "high")
	requireHeader(t, third, "X-9Router-Tier-Combo", tarHighCombo)
	requireHeader(t, third, "X-9Router-Tier-Reason", "adaptive-tool-boundary")
	tarRequireReasoning(t, probe.high.Last(t), []string{tarReasonA, tarReasonB, tarReasonC})
	tarRequireToolHistory(t, probe.high.Last(t),
		map[string]string{callA: resultA, callB: resultB, callC: resultC},
		map[string]string{callA: `{"path":"main.go"}`, callB: `{"path":"main.go"}`, callC: `{"path":"main.go"}`})
	if got := classifierCalls.Load(); got != 4 {
		t.Errorf("classifier calls = %d, want one per turn", got)
	}
}

// TestTierAdaptiveReasoningDefaultDenyKeepsPin is the no-opt-in guard: the same
// reasoning history must keep the pinned child. It passes on the base commit.
func TestTierAdaptiveReasoningDefaultDenyKeepsPin(t *testing.T) {
	classifier, _ := taaSequenceClassifier("low", "high")
	probe := newTarProbe(t, classifier,
		taaSequenceResponder(taaToolReply("call_tar_default", `{"path":"main.go"}`)),
		nil,
		map[string]any{tarReplayKey: ""}, nil,
	)
	tools := mmTools()
	opening := probe.post(t, tarOpeningBody("keep the pin", tools))
	if opening.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
	}
	assistant := tarReasoningTurn(t, opening, "call_tar_default", tarReasonA)
	continuation := probe.post(t, tarContinuationBody("keep the pin", tools,
		assistant, tarToolResult("call_tar_default", "ok")))
	if continuation.Status != http.StatusOK {
		t.Fatalf("continuation status = %d: %s", continuation.Status, truncate(continuation.Body))
	}
	if got := probe.high.Count(); got != 0 {
		t.Errorf("high upstream received %d requests, want 0 under default deny", got)
	}
	if got := probe.low.Count(); got != 2 {
		t.Errorf("low upstream received %d requests, want the opening and the pinned continuation", got)
	}
}

// TestTierAdaptiveReasoningUnapprovedRotationKeepsPin proves the allowlist
// covers every rotation candidate: a second minimax account makes the seat
// unapproved even though the first connection is listed.
func TestTierAdaptiveReasoningUnapprovedRotationKeepsPin(t *testing.T) {
	classifier, classifierCalls := taaSequenceClassifier("low", "high")
	var extra *Upstream
	probe := newTarProbe(t, classifier,
		taaSequenceResponder(taaToolReply("call_tar_rot", `{"path":"main.go"}`)),
		nil, nil,
		func(env *Env, _ *tarProbe) {
			extra = env.NewUpstream(t, chatCompletionResponder())
			env.AddConnectionWithPriority(t, "conn-tar-high-extra", "minimax", "TAR High Extra", extra, "sk-tar-high-extra", 2)
		},
	)
	tools := mmTools()
	opening := probe.post(t, tarOpeningBody("rotation scope", tools))
	if opening.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
	}
	assistant := tarReasoningTurn(t, opening, "call_tar_rot", tarReasonA)
	continuation := probe.post(t, tarContinuationBody("rotation scope", tools,
		assistant, tarToolResult("call_tar_rot", "ok")))
	if continuation.Status != http.StatusOK {
		t.Fatalf("continuation status = %d: %s", continuation.Status, truncate(continuation.Body))
	}
	if got := probe.high.Count(); got != 0 {
		t.Errorf("high upstream received %d requests, want 0 with an unapproved rotation candidate", got)
	}
	if got := extra.Count(); got != 0 {
		t.Errorf("extra rotation upstream received %d requests, want 0", got)
	}
	if got := classifierCalls.Load(); got != 2 {
		t.Errorf("classifier calls = %d, want the opening and the continuation", got)
	}
}

// TestTierAdaptiveReasoningAliasCannotBypassAllowlist uses the "mm" provider
// alias for the destination. The seat must be resolved to minimax and checked
// against the connection allowlist, not matched as a raw string.
func TestTierAdaptiveReasoningAliasCannotBypassAllowlist(t *testing.T) {
	classifier, _ := taaSequenceClassifier("low", "high")
	probe := newTarProbe(t, classifier,
		taaSequenceResponder(taaToolReply("call_tar_alias", `{"path":"main.go"}`)),
		nil,
		map[string]any{tarConnectionsKey: []any{"conn-tar-low"}},
		func(_ *Env, probe *tarProbe) { probe.highModel = "mm/MiniMax-M3" },
	)
	tools := mmTools()
	opening := probe.post(t, tarOpeningBody("alias scope", tools))
	if opening.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
	}
	assistant := tarReasoningTurn(t, opening, "call_tar_alias", tarReasonA)
	continuation := probe.post(t, tarContinuationBody("alias scope", tools,
		assistant, tarToolResult("call_tar_alias", "ok")))
	if continuation.Status != http.StatusOK {
		t.Fatalf("continuation status = %d: %s", continuation.Status, truncate(continuation.Body))
	}
	if got := probe.high.Count(); got != 0 {
		t.Errorf("minimax upstream received %d requests, want 0: the mm alias bypassed the allowlist", got)
	}
}

// TestTierAdaptiveReasoningSameConnectionOtherModelKeepsPin is the account-vs-
// model scope: connection 68ff (here conn-tar-high) may serve a model that was
// never accepted, so a listed connection alone must not approve a new model.
func TestTierAdaptiveReasoningSameConnectionOtherModelKeepsPin(t *testing.T) {
	classifier, _ := taaSequenceClassifier("low", "high")
	probe := newTarProbe(t, classifier,
		taaSequenceResponder(taaToolReply("call_tar_model", `{"path":"main.go"}`)),
		nil,
		map[string]any{
			tarConnectionsKey: []any{"conn-tar-low", "conn-tar-high"},
			tarModelsKey: map[string]any{
				"conn-tar-low":  []any{"deepseek-chat"},
				"conn-tar-high": []any{"MiniMax-M3"},
			},
		},
		func(_ *Env, probe *tarProbe) { probe.highModel = "minimax/GLM-5" },
	)
	tools := mmTools()
	opening := probe.post(t, tarOpeningBody("model scope", tools))
	if opening.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
	}
	assistant := tarReasoningTurn(t, opening, "call_tar_model", tarReasonA)
	continuation := probe.post(t, tarContinuationBody("model scope", tools,
		assistant, tarToolResult("call_tar_model", "ok")))
	if continuation.Status != http.StatusOK {
		t.Fatalf("continuation status = %d: %s", continuation.Status, truncate(continuation.Body))
	}
	if got := probe.high.Count(); got != 0 {
		t.Errorf("high upstream received %d requests, want 0: the connection was approved for another model", got)
	}
}

// TestTierAdaptiveReasoningUnknownHistoryKeepsPin builds one approved switch,
// then replays an older reasoning message the gateway never admitted. Only the
// latest turn and the pin ledger are trusted, so the unknown entry keeps the
// pin instead of moving it.
func TestTierAdaptiveReasoningUnknownHistoryKeepsPin(t *testing.T) {
	const (
		prompt = "unknown history"
		callA  = "call_tar_known"
		callB  = "call_tar_latest"
		callX  = "call_tar_unknown"
	)
	classifier, classifierCalls := taaSequenceClassifier("low", "high", "low")
	probe := newTarProbe(t, classifier,
		taaSequenceResponder(taaToolReply(callA, `{"path":"main.go"}`)),
		taaSequenceResponder(taaToolReply(callB, `{"path":"main.go"}`)),
		nil, nil,
	)
	tools := mmTools()
	opening := probe.post(t, tarOpeningBody(prompt, tools))
	if opening.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
	}
	assistantA := tarReasoningTurn(t, opening, callA, tarReasonA)
	first := probe.post(t, tarContinuationBody(prompt, tools,
		assistantA, tarToolResult(callA, "ok")))
	if first.Status != http.StatusOK {
		t.Fatalf("first continuation status = %d: %s", first.Status, truncate(first.Body))
	}
	requireHeader(t, first, "X-9Router-Tier", "high")
	assistantB := tarReasoningTurn(t, first, callB, tarReasonB)
	unknown := map[string]any{
		"role": "assistant", "content": nil, "reasoning_content": tarReasonX,
		"tool_calls": []any{map[string]any{
			"id": callX, "type": "function",
			"function": map[string]any{"name": "read", "arguments": `{"path":"old.go"}`},
		}},
	}
	second := probe.post(t, tarContinuationBody(prompt, tools,
		assistantA, tarToolResult(callA, "ok"),
		unknown, tarToolResult(callX, "old"),
		assistantB, tarToolResult(callB, "latest")))
	// Review (plaintext replay security): an older canonical reasoning string
	// the pin ledger never admitted is a terminal refusal, not a pinned 200.
	// The old expectation recorded the pre-fix behavior where the pinned path
	// forwarded it; this assertion fails on that code and passes only when the
	// unapproved history is refused before any upstream attempt.
	if second.Status != http.StatusForbidden {
		t.Fatalf("second continuation status = %d, want 403: %s", second.Status, truncate(second.Body))
	}
	if got := classifierCalls.Load(); got != 2 {
		t.Errorf("classifier calls = %d, want 2: unknown history must keep the pin before classification", got)
	}
	if got := probe.high.Count(); got != 1 {
		t.Errorf("high upstream received %d requests, want only the approved switch: the refused turn must produce no answer", got)
	}
	if got := probe.low.Count(); got != 1 {
		t.Errorf("low upstream received %d requests, want only the opening", got)
	}
}

// TestTierAdaptiveReasoningSourcePinUsesActualConnection pins the emitter the
// continuation actually came from, not today's rotation. The opening turn is
// served by connection A; A is then deactivated so only B is eligible. The
// source proof must still approve (A, resolved model) and read A's merged wire,
// while also covering B. Substituting the current rotation for the actual
// emitter would approve A's history on B alone.
func TestTierAdaptiveReasoningSourcePinUsesActualConnection(t *testing.T) {
	const prompt = "source identity"
	tests := []struct {
		name                string
		connections         []any
		models              map[string]any
		wantStatus          int
		wantClassifierCalls int32
	}{
		{
			// Review (plaintext replay security): the pin records the emitter
			// that actually served, and that pair is not allowlisted here, so
			// the continuation is terminal 403. The old 200 expectation
			// recorded the pre-fix behavior where an approved rotation could
			// stand in for the unapproved actual emitter; this fails on that
			// code and passes only when the source proof is refused.
			name:                "actual emitter unapproved though rotation is approved",
			connections:         []any{"conn-tar-b"},
			models:              map[string]any{"conn-tar-b": []any{"deepseek-chat"}},
			wantStatus:          http.StatusForbidden,
			wantClassifierCalls: 1,
		},
		{
			name:                "actual emitter and rotation both approved",
			connections:         []any{"conn-tar-low", "conn-tar-b"},
			models:              map[string]any{"conn-tar-low": []any{"deepseek-chat"}, "conn-tar-b": []any{"deepseek-chat"}},
			wantStatus:          http.StatusOK,
			wantClassifierCalls: 2,
		},
		{
			// Review (plaintext replay security): a seat without a concrete
			// resolution is approved only when EVERY eligible connection is
			// allowlisted, because the next attempt can rotate to any of them.
			// The recorded emitter is approved here, but the current rotation
			// candidate is not, so the positive source proof is negative and
			// the request is refused before classification: 403 with one
			// classifier call (the opening). The old count of 2 recorded the
			// intermediate contract that checked only the actual emitter
			// before classifying; this assertion fails on that code. The 403
			// and zero upstream answer stay unchanged.
			name:                "rotation candidate unapproved though actual emitter is approved",
			connections:         []any{"conn-tar-low"},
			models:              map[string]any{"conn-tar-low": []any{"deepseek-chat"}},
			wantStatus:          http.StatusForbidden,
			wantClassifierCalls: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			classifier, classifierCalls := taaSequenceClassifier("low", "high")
			var rotation *Upstream
			probe := newTarProbe(t, classifier,
				taaSequenceResponder(taaToolReply("call_tar_src", `{"path":"main.go"}`)),
				nil,
				map[string]any{
					tarConnectionsKey: tt.connections,
					tarModelsKey:      tt.models,
				},
				func(env *Env, probe *tarProbe) {
					rotation = env.NewUpstream(t, chatCompletionResponder())
					env.AddConnectionWithPriority(t, "conn-tar-b", "deepseek", "TAR B", rotation, "sk-tar-b", 2)
					probe.highModel = "deepseek/deepseek-chat"
				},
			)
			tools := mmTools()
			opening := probe.post(t, tarOpeningBody(prompt, tools))
			if opening.Status != http.StatusOK {
				t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
			}
			// A served the opening and is now recorded on the pin; taking it
			// out of the rotation must not erase that source identity.
			if err := probe.env.Repo.SetConnectionStatus("conn-tar-low", false); err != nil {
				t.Fatalf("deactivate the opening emitter: %v", err)
			}
			assistant := tarReasoningTurn(t, opening, "call_tar_src", tarReasonA)
			continuation := probe.post(t, tarContinuationBody(prompt, tools,
				assistant, tarToolResult("call_tar_src", "ok")))
			if continuation.Status != tt.wantStatus {
				t.Fatalf("continuation status = %d, want %d: %s", continuation.Status, tt.wantStatus, truncate(continuation.Body))
			}
			if got := classifierCalls.Load(); got != tt.wantClassifierCalls {
				t.Errorf("classifier calls = %d, want %d", got, tt.wantClassifierCalls)
			}
			if tt.wantStatus != http.StatusOK && rotation.Count() != 0 {
				t.Errorf("rotation upstream received %d requests, want 0 before a terminal refusal", rotation.Count())
			}
		})
	}
}

// TestTierAdaptiveReasoningConcreteSeatDoesNotRequireUnusedRotation pins the
// preflight boundary: a seat resolved to one concrete connection is approved on
// that connection alone. The node's second active account is never dialed, so
// requiring it would block a canary for an unused rotation candidate. If the
// pinned attempt fails, the dispatch-attempt guard refuses any unapproved
// sibling before it is forwarded.
func TestTierAdaptiveReasoningConcreteSeatDoesNotRequireUnusedRotation(t *testing.T) {
	const (
		prompt    = "concrete seat scope"
		nodeID    = "openai-compatible-chat-tar"
		prefix    = "tarnode"
		model     = "canary-model"
		seat      = prefix + "/" + model
		pinConn   = "conn-tar-node-pin"
		otherConn = "conn-tar-node-other"
		callID    = "call_tar_concrete"
	)
	classifier, classifierCalls := taaSequenceClassifier("low", "high")
	var unused *Upstream
	probe := newTarProbe(t, classifier,
		nil, nil,
		map[string]any{
			tarConnectionsKey: []any{pinConn},
			tarModelsKey:      map[string]any{pinConn: []any{model}},
		},
		func(env *Env, probe *tarProbe) {
			if _, err := env.Repo.CreateProviderNode(nodeID, "openai-compatible", "TAR Node",
				`{"prefix":"`+prefix+`","apiType":"chat"}`); err != nil {
				t.Fatalf("create provider node: %v", err)
			}
			pinned := env.NewUpstream(t, taaSequenceResponder(taaToolReply(callID, `{"path":"main.go"}`)))
			unused = env.NewUpstream(t, chatCompletionResponder())
			env.AddConnectionWithPriority(t, pinConn, nodeID, "TAR Node Pin", pinned, "sk-tar-node-pin", 1)
			env.AddConnectionWithPriority(t, otherConn, nodeID, "TAR Node Other", unused, "sk-tar-node-other", 2)
			probe.lowModel = seat
			probe.highModel = seat
		},
	)
	tools := mmTools()
	opening := probe.post(t, tarOpeningBody(prompt, tools))
	if opening.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
	}
	assistant := tarReasoningTurn(t, opening, callID, tarReasonA)
	continuation := probe.post(t, tarContinuationBody(prompt, tools,
		assistant, tarToolResult(callID, "ok")))
	if continuation.Status != http.StatusOK {
		t.Fatalf("continuation status = %d: %s", continuation.Status, truncate(continuation.Body))
	}
	requireHeader(t, continuation, "X-9Router-Tier", "high")
	if got := classifierCalls.Load(); got != 2 {
		t.Errorf("classifier calls = %d, want 2: the unused unapproved account blocked the switch", got)
	}
	if got := unused.Count(); got != 0 {
		t.Errorf("unused rotation upstream received %d requests, want 0", got)
	}
}

// TestTierAdaptiveReasoningClassifierFailureKeepsPin pins that an operational
// classifier failure on a reasoning-bearing continuation keeps the existing
// affinity rather than committing a fallback tier.
func TestTierAdaptiveReasoningClassifierFailureKeepsPin(t *testing.T) {
	classifier, _ := taaFailingClassifier(2, "low", "high")
	probe := newTarProbe(t, classifier,
		taaSequenceResponder(taaToolReply("call_tar_fail", `{"path":"main.go"}`)),
		nil, nil, nil,
	)
	tools := mmTools()
	opening := probe.post(t, tarOpeningBody("failure pin", tools))
	if opening.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
	}
	assistant := tarReasoningTurn(t, opening, "call_tar_fail", tarReasonA)
	continuation := probe.post(t, tarContinuationBody("failure pin", tools,
		assistant, tarToolResult("call_tar_fail", "ok")))
	if continuation.Status != http.StatusOK {
		t.Fatalf("continuation status = %d: %s", continuation.Status, truncate(continuation.Body))
	}
	if got := probe.high.Count(); got != 0 {
		t.Errorf("high upstream received %d requests, want 0 after a classifier failure", got)
	}
	if got := probe.low.Count(); got != 2 {
		t.Errorf("low upstream received %d requests, want the opening and the pinned continuation", got)
	}
}
