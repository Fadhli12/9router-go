//go:build integration

package integration

import (
	"net/http"
	"sync/atomic"
	"testing"

	"encoding/json/jsontext"
	json "encoding/json/v2"
)

// A tool result continues the same user turn. A fresh classifier answer must
// not move that continuation to another child or another model.
func TestTierAutoToolContinuationKeepsSelectedChild(t *testing.T) {
	var classifierCalls atomic.Int32
	classifier := func(w http.ResponseWriter, r *http.Request) {
		label := "low"
		if classifierCalls.Add(1) == 1 {
			label = "high"
		}
		tierReplyResponder(label)(w, r)
	}
	const toolReply = `{"id":"chatcmpl-tier-tool","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_tier_read","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"main.go\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
	var highCalls atomic.Int32
	high := func(w http.ResponseWriter, r *http.Request) {
		if highCalls.Add(1) == 1 {
			JSONResponder(http.StatusOK, toolReply)(w, r)
			return
		}
		chatCompletionResponder()(w, r)
	}
	probe := newTierProbeWithResponders(t, classifier, map[string]http.HandlerFunc{"high": high})
	const endpoint = "/v1/chat/completions"
	first := endpointBody(endpoint, tierParentCombo, "Debug the race in main.go; read the file first")
	first["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "read_file", "parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}}}}
	session := WithHeader("X-Session-ID", "tier-tool-continuity-session")
	res := probe.env.Post(t, endpoint, first, session)
	if res.Status != http.StatusOK {
		t.Fatalf("first turn status = %d: %s", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", tierHighCombo, "classifier")
	var answer struct {
		Choices []struct {
			Message jsontext.Value `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(res.Body, &answer); err != nil || len(answer.Choices) == 0 {
		t.Fatalf("decode tool answer: %v: %s", err, truncate(res.Body))
	}
	var assistant map[string]any
	if err := json.Unmarshal(answer.Choices[0].Message, &assistant); err != nil {
		t.Fatalf("decode assistant tool call: %v", err)
	}
	if calls, ok := assistant["tool_calls"].([]any); !ok || len(calls) != 1 {
		t.Fatalf("first answer did not expose one tool call: %s", res.Body)
	}
	continuation := map[string]any{"model": tierParentCombo, "stream": false, "tools": first["tools"], "messages": []any{
		map[string]any{"role": "user", "content": "Debug the race in main.go; read the file first"},
		assistant,
		map[string]any{"role": "tool", "tool_call_id": "call_tier_read", "content": "package main\nvar shared = map[string]int{}"},
	}}
	next := probe.env.Post(t, endpoint, continuation, session)
	if next.Status != http.StatusOK {
		t.Fatalf("tool continuation status = %d: %s", next.Status, truncate(next.Body))
	}
	requireHeader(t, next, "X-9Router-Tier", "high")
	requireHeader(t, next, "X-9Router-Tier-Combo", tierHighCombo)
	if got := classifierCalls.Load(); got != 1 {
		t.Errorf("classifier called %d times within one tool turn, want 1", got)
	}
	if got := probe.high.Count(); got != 2 {
		t.Errorf("high child received %d calls, want initial plus continuation", got)
	}
	for name, up := range map[string]*Upstream{"low": probe.low, "medium": probe.medium, "research": probe.research} {
		if up.Count() != 0 {
			t.Errorf("%s received %d calls during high tool turn", name, up.Count())
		}
	}
	models := servedModels(probe.high)
	if len(models) == 2 && models[0] != models[1] {
		t.Errorf("tool continuation switched models: %v", models)
	}
}

// A Responses client can send only the function result and previous response
// id. Missing user history must never reclassify the active turn or silently
// choose the default medium child. A missing usable pin must fail closed.
func TestTierAutoResponsesHistoryFreeToolContinuation(t *testing.T) {
	var classifierCalls atomic.Int32
	classifier := func(w http.ResponseWriter, r *http.Request) {
		label := "medium"
		if classifierCalls.Add(1) == 1 {
			label = "high"
		}
		tierReplyResponder(label)(w, r)
	}
	const toolReply = `{"id":"chatcmpl-tier-response-tool","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_tier_history_free","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"main.go\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
	var highCalls atomic.Int32
	high := func(w http.ResponseWriter, r *http.Request) {
		if highCalls.Add(1) == 1 {
			JSONResponder(http.StatusOK, toolReply)(w, r)
			return
		}
		chatCompletionResponder()(w, r)
	}
	probe := newTierProbeWithResponders(t, classifier, map[string]http.HandlerFunc{"high": high})
	const endpoint = "/v1/responses"
	first := endpointBody(endpoint, tierParentCombo, "Debug the race in main.go; read the file first")
	first["tools"] = []any{map[string]any{
		"type": "function", "name": "read_file",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
	}}
	session := WithHeader("X-Session-ID", "tier-history-free-responses-session")
	res := probe.env.Post(t, endpoint, first, session)
	if res.Status != http.StatusOK {
		t.Fatalf("first Responses turn status = %d: %s", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", tierHighCombo, "classifier")
	var answer struct {
		ID     string `json:"id"`
		Output []struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
		} `json:"output"`
	}
	if err := json.Unmarshal(res.Body, &answer); err != nil {
		t.Fatalf("decode initial Responses tool call: %v: %s", err, truncate(res.Body))
	}
	callID := ""
	for _, item := range answer.Output {
		if item.Type == "function_call" {
			callID = item.CallID
		}
	}
	if answer.ID == "" || callID == "" {
		t.Fatalf("initial response needs response id and function call: %s", truncate(res.Body))
	}
	continuation := map[string]any{
		"model": tierParentCombo, "stream": false,
		"previous_response_id": answer.ID,
		"input": []any{map[string]any{
			"type": "function_call_output", "call_id": callID,
			"output": "package main\nvar shared = map[string]int{}",
		}},
	}
	next := probe.env.Post(t, endpoint, continuation, session)
	switch next.Status {
	case http.StatusOK:
		if got := next.Header.Get("X-9Router-Tier"); got != "high" {
			t.Errorf("continuation tier = %q, want high", got)
		}
		if got := next.Header.Get("X-9Router-Tier-Combo"); got != tierHighCombo {
			t.Errorf("continuation child = %q, want %q", got, tierHighCombo)
		}
		if got := probe.high.Count(); got != 2 {
			t.Errorf("successful continuation needs two high calls, got %d", got)
		}
	case http.StatusConflict:
		if got := probe.high.Count(); got != 1 {
			t.Errorf("rejected continuation must not dispatch: high calls = %d", got)
		}
	default:
		t.Errorf("history-free continuation status = %d, want same high route or explicit 409: %s", next.Status, truncate(next.Body))
	}
	if got := classifierCalls.Load(); got != 1 {
		t.Errorf("classifier called %d times, want no reclassification after initial high turn", got)
	}
	for name, up := range map[string]*Upstream{"low": probe.low, "medium": probe.medium, "research": probe.research} {
		if got := up.Count(); got != 0 {
			t.Errorf("%s received %d calls during history-free high continuation", name, got)
		}
	}
}
