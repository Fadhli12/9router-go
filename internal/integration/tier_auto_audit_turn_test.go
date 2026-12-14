//go:build integration

package integration

import (
	"net/http"
	"sync/atomic"
	"testing"
)

// TestTierAutoAuditNewUserTurnAfterToolReclassifies pins the lifetime of a pin:
// the tool continuation reuses the high child without another classifier call,
// and the next genuine user ask is classified afresh and may move to low.
func TestTierAutoAuditNewUserTurnAfterToolReclassifies(t *testing.T) {
	var classifierCalls atomic.Int32
	classifier := func(w http.ResponseWriter, r *http.Request) {
		label := "low"
		if classifierCalls.Add(1) == 1 {
			label = "high"
		}
		tierReplyResponder(label)(w, r)
	}
	var highCalls atomic.Int32
	high := func(w http.ResponseWriter, r *http.Request) {
		if highCalls.Add(1) == 1 {
			JSONResponder(http.StatusOK, auditTierToolReply)(w, r)
			return
		}
		chatCompletionResponder()(w, r)
	}
	probe := newTierProbeWithResponders(t, classifier, map[string]http.HandlerFunc{"high": high})
	const endpoint = "/v1/chat/completions"
	const prompt = "Debug the race in main.go; read the file first"
	session := WithHeader("X-Session-ID", "audit-tier-reclassify")

	first := endpointBody(endpoint, tierParentCombo, prompt)
	first["tools"] = mmTools()
	res := probe.env.Post(t, endpoint, first, session)
	if res.Status != http.StatusOK {
		t.Fatalf("first turn status = %d: %s", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", tierHighCombo, "classifier")
	assistant := auditTierToolMessage(t, res)

	continuation := map[string]any{"model": tierParentCombo, "stream": false, "tools": mmTools(), "messages": []any{
		map[string]any{"role": "user", "content": prompt},
		assistant,
		map[string]any{"role": "tool", "tool_call_id": "call_audit_read", "content": "package main"},
	}}
	next := probe.env.Post(t, endpoint, continuation, session)
	if next.Status != http.StatusOK {
		t.Fatalf("tool continuation status = %d: %s", next.Status, truncate(next.Body))
	}
	requireTier(t, next, "high", tierHighCombo, "pinned-tool")
	if got := classifierCalls.Load(); got != 1 {
		t.Errorf("classifier calls after the tool continuation = %d, want 1", got)
	}
	if got := probe.high.Count(); got != 2 {
		t.Errorf("high upstream calls after the tool continuation = %d, want 2", got)
	}

	fresh := endpointBody(endpoint, tierParentCombo, "quick lookup: where is the retry helper?")
	fresh["messages"] = []any{
		map[string]any{"role": "user", "content": prompt},
		assistant,
		map[string]any{"role": "tool", "tool_call_id": "call_audit_read", "content": "package main"},
		map[string]any{"role": "assistant", "content": "The race is in the shared map."},
		map[string]any{"role": "user", "content": "quick lookup: where is the retry helper?"},
	}
	third := probe.env.Post(t, endpoint, fresh, session)
	if third.Status != http.StatusOK {
		t.Fatalf("fresh user turn status = %d: %s", third.Status, truncate(third.Body))
	}
	requireTier(t, third, "low", tierLowCombo, "classifier")
	if got := classifierCalls.Load(); got != 2 {
		t.Errorf("classifier calls after the fresh user turn = %d, want 2", got)
	}
	if got := probe.low.Count(); got != 1 {
		t.Errorf("low upstream calls = %d, want the fresh turn", got)
	}
	if got := probe.high.Count(); got != 2 {
		t.Errorf("high upstream calls after the fresh turn = %d, want no third call", got)
	}
}
