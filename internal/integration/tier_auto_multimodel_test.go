//go:build integration

package integration

import (
	json "encoding/json/v2"
	"net/http"
	"sync/atomic"
	"testing"
)

// Multi-model tier children: the tier pin must name the member that actually
// served the tool call, not the rotation head the attempt loop started from.
//
// Both members live on different providers so each one has its own fake
// upstream and the test can see which member the gateway dialled.

const (
	mmParentCombo = "mm-tier-parent"
	mmChildCombo  = "mm-tier-child"

	mmClassifierModel = "groq/llama-3.3-70b-versatile"
	mmModelA          = "deepseek/deepseek-chat"
	mmModelB          = "openrouter/meta-llama/llama-3.3-70b-instruct"
)

type multimodelTierEnv struct {
	env *Env
	upA *Upstream
	upB *Upstream
}

// newMultimodelTierEnv seeds a tier-auto parent whose high child is a
// two-member round-robin combo with the smallest sticky window (1), so the
// child's own strategy rotates on every new turn. Every provider call is a
// fake upstream; nothing reaches the network.
func newMultimodelTierEnv(t *testing.T, childStrategy string, classifier http.HandlerFunc, responderA, responderB http.HandlerFunc) *multimodelTierEnv {
	t.Helper()
	env := newEnv(t)
	classifierUp := env.NewUpstream(t, classifier)
	upA := env.NewUpstream(t, responderA)
	upB := env.NewUpstream(t, responderB)
	env.AddConnection(t, "conn-mm-classifier", "groq", "MM Classifier", classifierUp, "sk-mm-classifier")
	env.AddConnection(t, "conn-mm-a", "deepseek", "MM A", upA, "sk-mm-a")
	env.AddConnection(t, "conn-mm-b", "openrouter", "MM B", upB, "sk-mm-b")
	env.AddCombo(t, "combo-mm-parent", mmParentCombo, []string{mmModelA, mmModelB})
	env.AddCombo(t, "combo-mm-child", mmChildCombo, []string{mmModelA, mmModelB})
	if err := env.Repo.UpdateSettingsRaw(map[string]any{
		"comboStrategies": map[string]any{
			mmParentCombo: map[string]any{
				"strategy":            "tier-auto",
				"tierClassifierModel": mmClassifierModel,
				"tierFallback":        "high",
				"tierChildren":        map[string]any{"high": mmChildCombo},
			},
			// Round-robin with the smallest sticky window: the child rotates
			// on every new turn unless the tool-turn pin holds it in place.
			mmChildCombo: map[string]any{"strategy": childStrategy, "stickyLimit": 1},
		},
	}); err != nil {
		t.Fatalf("seed multimodel tier settings: %v", err)
	}
	return &multimodelTierEnv{env: env, upA: upA, upB: upB}
}

// mmToolReply is an OpenAI-shaped tool call, the answer the second member emits
// on the opening turn.
const mmToolReply = `{"id":"chatcmpl-mm-tool","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_mm_read","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"main.go\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`

func mmTools() []any {
	return []any{map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":       "read_file",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
		},
	}}
}

// The opening turn's round-robin head (member A) fails with a 500 and member B
// serves the tool call. The tool result continues the same turn, so it MUST be
// dispatched to B. Re-pinning A would hand the continuation to a model that
// never saw the tool call it is answering.
func TestTierAutoToolContinuationDoesNotRetryFailedRoundRobinHead(t *testing.T) {
	var aCalls, bCalls atomic.Int32
	// The round-robin head rejects the opening turn as a bad request: the combo
	// advances to the second member, and a request-scoped 4xx records no model
	// cooldown, so the head is still selectable on the continuation.
	a := func(w http.ResponseWriter, r *http.Request) {
		if aCalls.Add(1) == 1 {
			JSONResponder(http.StatusBadRequest, `{"error":{"message":"invalid request for this member"}}`)(w, r)
			return
		}
		chatCompletionResponder()(w, r)
	}
	b := func(w http.ResponseWriter, r *http.Request) {
		if bCalls.Add(1) == 1 {
			JSONResponder(http.StatusOK, mmToolReply)(w, r)
			return
		}
		chatCompletionResponder()(w, r)
	}
	m := newMultimodelTierEnv(t, "round-robin", tierReplyResponder("high"), a, b)
	session := WithHeader("X-Session-ID", "mm-tool-pin-chat")

	first := endpointBody("/v1/chat/completions", mmParentCombo, "Debug the race in main.go; read the file first")
	first["tools"] = mmTools()
	res := m.env.Post(t, "/v1/chat/completions", first, session)
	if res.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", mmChildCombo, "classifier")
	if got := m.upB.Count(); got != 1 {
		t.Fatalf("opening turn served by B %d times, want 1 (A count %d)", got, m.upA.Count())
	}

	continuation := map[string]any{
		"model":  mmParentCombo,
		"stream": false,
		"tools":  first["tools"],
		"messages": []any{
			map[string]any{"role": "user", "content": "Debug the race in main.go; read the file first"},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "call_mm_read", "type": "function", "function": map[string]any{
					"name": "read_file", "arguments": "{\"path\":\"main.go\"}",
				}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "call_mm_read", "content": "package main\nvar shared = map[string]int{}"},
		},
	}
	next := m.env.Post(t, "/v1/chat/completions", continuation, session)
	if next.Status != http.StatusOK {
		t.Fatalf("tool continuation status = %d, want 200 (body: %s)", next.Status, truncate(next.Body))
	}
	requireHeader(t, next, "X-9Router-Tier", "high")
	requireHeader(t, next, "X-9Router-Tier-Combo", mmChildCombo)
	if got := m.upA.Count(); got != 1 {
		t.Errorf("failed round-robin head received %d requests, want only the opening one: the continuation retried %q instead of reusing %q, the member that emitted the tool call",
			got, mmModelA, mmModelB)
	}
	if got := m.upB.Count(); got != 2 {
		t.Errorf("tool-call member received %d requests, want opening plus continuation", got)
	}
}

// Same contract on /v1/messages: the Messages loop records the pin too, and a
// Claude-native tool_result continuation must not be sent back to the member
// that already failed the opening turn.
func TestTierAutoMessagesToolContinuationDoesNotRetryFailedRoundRobinHead(t *testing.T) {
	var aCalls, bCalls atomic.Int32
	// The round-robin head rejects the opening turn as a bad request: the combo
	// advances to the second member, and a request-scoped 4xx records no model
	// cooldown, so the head is still selectable on the continuation.
	a := func(w http.ResponseWriter, r *http.Request) {
		if aCalls.Add(1) == 1 {
			JSONResponder(http.StatusBadRequest, `{"error":{"message":"invalid request for this member"}}`)(w, r)
			return
		}
		chatCompletionResponder()(w, r)
	}
	b := func(w http.ResponseWriter, r *http.Request) {
		if bCalls.Add(1) == 1 {
			JSONResponder(http.StatusOK, mmToolReply)(w, r)
			return
		}
		chatCompletionResponder()(w, r)
	}
	m := newMultimodelTierEnv(t, "round-robin", tierReplyResponder("high"), a, b)
	session := WithHeader("X-Session-ID", "mm-tool-pin-messages")

	first := endpointBody("/v1/messages", mmParentCombo, "Debug the race in main.go; read the file first")
	first["tools"] = []any{map[string]any{
		"name":        "read_file",
		"description": "read a file",
		"input_schema": map[string]any{
			"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}},
		},
	}}
	res := m.env.Post(t, "/v1/messages", first, session)
	if res.Status != http.StatusOK {
		t.Fatalf("opening Messages turn status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", mmChildCombo, "classifier")
	if got := m.upB.Count(); got != 1 {
		t.Fatalf("opening Messages turn served by B %d times, want 1 (A count %d)", got, m.upA.Count())
	}

	continuation := map[string]any{
		"model":      mmParentCombo,
		"max_tokens": 64,
		"stream":     false,
		"tools":      first["tools"],
		"messages": []any{
			map[string]any{"role": "user", "content": "Debug the race in main.go; read the file first"},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": "toolu_mm_read", "name": "read_file", "input": map[string]any{"path": "main.go"}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "toolu_mm_read", "content": "package main\nvar shared = map[string]int{}"},
			}},
		},
	}
	next := m.env.Post(t, "/v1/messages", continuation, session)
	if next.Status != http.StatusOK {
		t.Fatalf("Messages tool continuation status = %d, want 200 (body: %s)", next.Status, truncate(next.Body))
	}
	requireHeader(t, next, "X-9Router-Tier", "high")
	requireHeader(t, next, "X-9Router-Tier-Combo", mmChildCombo)
	if got := m.upA.Count(); got != 1 {
		t.Errorf("failed round-robin head received %d requests, want only the opening one: the Messages continuation retried %q instead of reusing %q, the member that emitted the tool call",
			got, mmModelA, mmModelB)
	}
	if got := m.upB.Count(); got != 2 {
		t.Errorf("tool-call member received %d requests, want opening plus continuation", got)
	}
}

// Independent of failure handling: an order-only strategy ranks the members on
// the continuation and moves the turn off the member that emitted the tool
// call. least-used charges the opening head, so the continuation's ranking
// prefers the other member even though the tier pin named the emitter.
func TestTierAutoToolContinuationOutranksLeastUsedRanking(t *testing.T) {
	var aCalls, bCalls atomic.Int32
	a := func(w http.ResponseWriter, r *http.Request) {
		if aCalls.Add(1) == 1 {
			JSONResponder(http.StatusOK, mmToolReply)(w, r)
			return
		}
		chatCompletionResponder()(w, r)
	}
	b := func(w http.ResponseWriter, r *http.Request) {
		bCalls.Add(1)
		chatCompletionResponder()(w, r)
	}
	m := newMultimodelTierEnv(t, "least-used", tierReplyResponder("high"), a, b)
	session := WithHeader("X-Session-ID", "mm-tool-pin-least-used")

	first := endpointBody("/v1/chat/completions", mmParentCombo, "Debug the race in main.go; read the file first")
	first["tools"] = mmTools()
	res := m.env.Post(t, "/v1/chat/completions", first, session)
	if res.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", mmChildCombo, "classifier")
	if got := m.upA.Count(); got != 1 {
		t.Fatalf("opening turn served by A %d times, want 1", got)
	}

	continuation := map[string]any{
		"model":  mmParentCombo,
		"stream": false,
		"tools":  first["tools"],
		"messages": []any{
			map[string]any{"role": "user", "content": "Debug the race in main.go; read the file first"},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "call_mm_read", "type": "function", "function": map[string]any{
					"name": "read_file", "arguments": "{\"path\":\"main.go\"}",
				}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "call_mm_read", "content": "package main\nvar shared = map[string]int{}"},
		},
	}
	next := m.env.Post(t, "/v1/chat/completions", continuation, session)
	if next.Status != http.StatusOK {
		t.Fatalf("tool continuation status = %d, want 200 (body: %s)", next.Status, truncate(next.Body))
	}
	requireHeader(t, next, "X-9Router-Tier", "high")
	requireHeader(t, next, "X-9Router-Tier-Combo", mmChildCombo)
	if got := m.upB.Count(); got != 0 {
		t.Errorf("least-used ranking moved the tool continuation to %q (%d requests); the continuation must stay on %q, the member that emitted the tool call",
			mmModelB, got, mmModelA)
	}
	if got := m.upA.Count(); got != 2 {
		t.Errorf("tool-call member received %d requests, want opening plus continuation", got)
	}
}

// Responses entry point, same round-robin child. Its continuation carries
// function_call_output items, and the ordering pass reads only `messages`, so a
// Responses tool continuation is treated as a new turn and the rotation
// advances. The pin reordered the list first, so the rotation is what decides:
// the continuation must still reach the member that emitted the function call.
func TestTierAutoResponsesToolContinuationKeepsRoundRobinPin(t *testing.T) {
	var aCalls atomic.Int32
	a := func(w http.ResponseWriter, r *http.Request) {
		if aCalls.Add(1) == 1 {
			JSONResponder(http.StatusOK, mmToolReply)(w, r)
			return
		}
		chatCompletionResponder()(w, r)
	}
	m := newMultimodelTierEnv(t, "round-robin", tierReplyResponder("high"), a, chatCompletionResponder())
	session := WithHeader("X-Session-ID", "mm-tool-pin-responses")
	const prompt = "Debug the race in main.go; read the file first"

	first := endpointBody("/v1/responses", mmParentCombo, prompt)
	first["tools"] = []any{map[string]any{
		"type": "function", "name": "read_file",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
	}}
	res := m.env.Post(t, "/v1/responses", first, session)
	if res.Status != http.StatusOK {
		t.Fatalf("opening Responses turn status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", mmChildCombo, "classifier")
	var answer struct {
		Output []struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
		} `json:"output"`
	}
	if err := json.Unmarshal(res.Body, &answer); err != nil {
		t.Fatalf("decode opening Responses tool call: %v (body: %s)", err, truncate(res.Body))
	}
	callID := ""
	for _, item := range answer.Output {
		if item.Type == "function_call" {
			callID = item.CallID
		}
	}
	if callID == "" {
		t.Fatalf("opening Responses turn exposed no function_call: %s", truncate(res.Body))
	}

	continuation := map[string]any{
		"model":  mmParentCombo,
		"stream": false,
		"tools":  first["tools"],
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": prompt},
			}},
			map[string]any{"type": "function_call", "call_id": callID, "name": "read_file", "arguments": `{"path":"main.go"}`},
			map[string]any{"type": "function_call_output", "call_id": callID, "output": "package main\nvar shared = map[string]int{}"},
		},
	}
	next := m.env.Post(t, "/v1/responses", continuation, session)
	if next.Status != http.StatusOK {
		t.Fatalf("Responses tool continuation status = %d, want 200 (body: %s)", next.Status, truncate(next.Body))
	}
	requireHeader(t, next, "X-9Router-Tier", "high")
	requireHeader(t, next, "X-9Router-Tier-Combo", mmChildCombo)
	if got := m.upB.Count(); got != 0 {
		t.Errorf("round-robin rotated the Responses continuation to %q (%d requests); the continuation must stay on %q, the member that emitted the function call",
			mmModelB, got, mmModelA)
	}
	if got := m.upA.Count(); got != 2 {
		t.Errorf("tool-call member received %d requests, want opening plus continuation", got)
	}
}

// Ordinary combo-level fallback inside a tier-selected turn: the selected
// child names a rescue combo that is NOT one of the tier's configured children
// and points at another model. Before tierFallbackAllowed rejected every
// fallback of a selected child, an ordinary combo was allowed through, so a
// failed member could escape the tier through it. The contract now is: no
// combo-level fallback of any kind while a tier child governs the turn, while
// model-level fallback inside the child and ordinary (non-tier) rescue keep
// working.

const (
	mmModelC      = "xai/grok-4.5"
	mmRescueCombo = "mm-tier-rescue"
)

type rescueTierEnv struct {
	env      *Env
	upA      *Upstream
	upD      *Upstream
	upRescue *Upstream
}

// newRescueTierEnv seeds a tier-auto parent whose high child holds childModels
// and whose fallbackCombos names an ordinary rescue combo pointed at a separate
// upstream. A, D and the rescue each have their own provider so a call is
// attributable to the member that made it.
func newRescueTierEnv(t *testing.T, childModels []string, responderA, responderD http.HandlerFunc) *rescueTierEnv {
	t.Helper()
	env := newEnv(t)
	classifier := env.NewUpstream(t, tierReplyResponder("high"))
	upA := env.NewUpstream(t, responderA)
	upD := env.NewUpstream(t, responderD)
	upRescue := env.NewUpstream(t, chatCompletionResponder())
	env.AddConnection(t, "conn-rs-classifier", "groq", "RS Classifier", classifier, "sk-rs-classifier")
	env.AddConnection(t, "conn-rs-a", "deepseek", "RS A", upA, "sk-rs-a")
	env.AddConnection(t, "conn-rs-d", "xai", "RS D", upD, "sk-rs-d")
	env.AddConnection(t, "conn-rs-rescue", "openrouter", "RS Rescue", upRescue, "sk-rs-rescue")
	env.AddCombo(t, "combo-rs-parent", mmParentCombo, []string{mmModelA})
	env.AddCombo(t, "combo-rs-child", mmChildCombo, childModels)
	env.AddCombo(t, "combo-rs-rescue", mmRescueCombo, []string{mmModelB})
	if err := env.Repo.UpdateSettingsRaw(map[string]any{
		"comboStrategies": map[string]any{
			mmParentCombo: map[string]any{
				"strategy":            "tier-auto",
				"tierClassifierModel": mmClassifierModel,
				"tierFallback":        "high",
				"tierChildren":        map[string]any{"high": mmChildCombo},
			},
			mmChildCombo: map[string]any{
				"strategy":       "fallback",
				"fallbackCombos": []string{mmRescueCombo},
			},
			mmRescueCombo: map[string]any{"strategy": "fallback"},
		},
	}); err != nil {
		t.Fatalf("seed rescue tier settings: %v", err)
	}
	return &rescueTierEnv{env: env, upA: upA, upD: upD, upRescue: upRescue}
}

// A pinned tool continuation whose emitter fails must not reach the ordinary
// rescue combo. The rescue is not a configured tier child, which is exactly the
// case the old selector allowed.
func TestTierAutoPinnedFailureDoesNotDispatchOrdinaryRescueFallback(t *testing.T) {
	var aCalls atomic.Int32
	a := func(w http.ResponseWriter, r *http.Request) {
		if aCalls.Add(1) == 1 {
			JSONResponder(http.StatusOK, mmToolReply)(w, r)
			return
		}
		JSONResponder(http.StatusServiceUnavailable, `{"error":{"message":"pinned member down"}}`)(w, r)
	}
	m := newRescueTierEnv(t, []string{mmModelA}, a, chatCompletionResponder())
	session := WithHeader("X-Session-ID", "mm-rescue-pin")
	const prompt = "Debug the race in main.go; read the file first"

	first := endpointBody("/v1/chat/completions", mmParentCombo, prompt)
	first["tools"] = mmTools()
	res := m.env.Post(t, "/v1/chat/completions", first, session)
	if res.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", mmChildCombo, "classifier")

	continuation := map[string]any{
		"model":  mmParentCombo,
		"stream": false,
		"tools":  first["tools"],
		"messages": []any{
			map[string]any{"role": "user", "content": prompt},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "call_mm_read", "type": "function", "function": map[string]any{
					"name": "read_file", "arguments": "{\"path\":\"main.go\"}",
				}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "call_mm_read", "content": "package main"},
		},
	}
	_ = m.env.Post(t, "/v1/chat/completions", continuation, session)
	if got := m.upRescue.Count(); got != 0 {
		t.Errorf("pinned continuation dispatched the ordinary rescue combo to %q (%d calls); a tier-selected child must not escape through any combo-level fallback",
			mmModelB, got)
	}
	if got := m.upA.Count(); got < 2 {
		t.Errorf("pinned member received %d requests, want opening plus at least one failed continuation attempt", got)
	}
}

// Fresh turn, every child model fails: the ordinary rescue must stay closed as
// well. tierFallbackAllowed rejects it for any selected child, not only pins.
func TestTierAutoFreshExhaustedChildDoesNotDispatchOrdinaryRescueFallback(t *testing.T) {
	m := newRescueTierEnv(t, []string{mmModelA},
		JSONResponder(http.StatusServiceUnavailable, `{"error":{"message":"child down"}}`), chatCompletionResponder())
	res := m.env.Post(t, "/v1/chat/completions",
		endpointBody("/v1/chat/completions", mmParentCombo, "route this fresh turn"))
	if res.Status < 400 {
		t.Fatalf("status = %d, want the exhausted selected child to surface an error (body: %s)", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", mmChildCombo, "classifier")
	if got := m.upA.Count(); got == 0 {
		t.Error("selected child member received no request; the child was never tried")
	}
	if got := m.upRescue.Count(); got != 0 {
		t.Errorf("fresh exhausted turn dispatched the ordinary rescue combo to %q (%d calls), want 0", mmModelB, got)
	}
}

// Model-level fallback inside the selected child stays available on a fresh
// turn: the fix closes combo-level rescue, not the child's own second member.
func TestTierAutoFreshTurnKeepsModelLevelFallback(t *testing.T) {
	m := newRescueTierEnv(t, []string{mmModelA, mmModelC},
		JSONResponder(http.StatusServiceUnavailable, `{"error":{"message":"first child member down"}}`),
		chatCompletionResponder())
	res := m.env.Post(t, "/v1/chat/completions",
		endpointBody("/v1/chat/completions", mmParentCombo, "route this fresh turn"))
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 from the child's second member (body: %s)", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", mmChildCombo, "classifier")
	if got := m.upD.Count(); got != 1 {
		t.Errorf("second child member received %d requests, want 1", got)
	}
	if got := m.upRescue.Count(); got != 0 {
		t.Errorf("ordinary rescue received %d requests while the child still had a member, want 0", got)
	}
}

// Control: outside a tier-selected turn the same rescue wiring must still fire,
// so a zero count above comes from the tier guard and not from a dead fallback.
func TestOrdinaryRescueFallbackStillWorksOutsideTierSelection(t *testing.T) {
	m := newRescueTierEnv(t, []string{mmModelA},
		JSONResponder(http.StatusServiceUnavailable, `{"error":{"message":"child down"}}`), chatCompletionResponder())
	res := m.env.Post(t, "/v1/chat/completions",
		endpointBody("/v1/chat/completions", mmChildCombo, "no tier selection here"))
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 from the rescue combo (body: %s)", res.Status, truncate(res.Body))
	}
	if got := m.upRescue.Count(); got != 1 {
		t.Errorf("ordinary rescue received %d requests, want 1: the fallback wiring must still work without tier selection", got)
	}
}
