//go:build integration

package integration

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"

	"9router/proxy/internal/keikey"
	"9router/proxy/internal/middleware"
)

// tierAuditSessionClassifier answers low unless the bounded classifier context
// carries the second session's marker. The two openings share one first user
// prompt, so only the session id can separate their pins.
func tierAuditSessionClassifier(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	label := "low"
	if bytes.Contains(raw, []byte("classify high")) {
		label = "high"
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"` + label + `"}}]}`))
}

// TestTierAutoResponsesPinIsScopedToSession proves the Responses entry point
// installs the client session before tier selection. Session B reuses session
// A's first prompt and moves the pin to high; A's tool continuation must stay
// on A's low child. Before the session was installed before routing, B and A
// shared one pin key and the continuation followed B to high.
func TestTierAutoResponsesPinIsScopedToSession(t *testing.T) {
	probe := newTierProbe(t, tierAuditSessionClassifier)
	const prompt = "shared first user turn"
	sessionA := WithHeader("X-Session-ID", "audit-responses-session-a")
	sessionB := WithHeader("X-Session-ID", "audit-responses-session-b")

	openingA := endpointBody("/v1/responses", tierParentCombo, prompt)
	resA := probe.env.Post(t, "/v1/responses", openingA, sessionA)
	if resA.Status != http.StatusOK {
		t.Fatalf("session A opening = %d, want 200: %s", resA.Status, truncate(resA.Body))
	}
	requireTier(t, resA, "low", tierLowCombo, "classifier")

	openingB := map[string]any{"model": tierParentCombo, "stream": false, "input": []any{
		map[string]any{"type": "message", "role": "user", "content": prompt},
		map[string]any{"type": "message", "role": "user", "content": "classify high"},
	}}
	resB := probe.env.Post(t, "/v1/responses", openingB, sessionB)
	if resB.Status != http.StatusOK {
		t.Fatalf("session B opening = %d, want 200: %s", resB.Status, truncate(resB.Body))
	}
	// Fixture premise: the classifier must actually see B's second user turn.
	// If it does not, the low answer says nothing about session isolation.
	requireClassifierRequest(t, probe, "classify high")
	requireTier(t, resB, "high", tierHighCombo, "classifier")

	continuation := probe.env.Post(t, "/v1/responses", auditTierResponsesToolContinuation(prompt), sessionA)
	if continuation.Status != http.StatusOK {
		t.Fatalf("session A continuation = %d, want 200: %s", continuation.Status, truncate(continuation.Body))
	}
	requireTier(t, continuation, "low", tierLowCombo, "pinned-tool")
	if got := probe.high.Count(); got != 1 {
		t.Errorf("high upstream received %d requests, want only session B's opening", got)
	}
}

// TestTierAutoComboBudgetAppliesOnEveryEndpoint proves the child call budget is
// admitted once on all three entry points, and that a tier-selected child at its
// ceiling is terminal. The child combo injects a marker via its custom prompt;
// the first turn runs it, and the second must be refused with the quota error
// instead of degrading to the child's first member (which would serve a model
// the tier never selected and leak the parent's stored provider into the
// answer). Ordinary combos keep their documented degrade behavior.
func TestTierAutoComboBudgetAppliesOnEveryEndpoint(t *testing.T) {
	const marker = "CHILD-ADMISSION-PROMPT"
	modelForms := []struct {
		name string
		id   string
	}{
		// The raw header spelling is what the handler used to hand the budget:
		// a "(level)" suffix is stripped for routing but was not stripped for
		// the budget key, so the parent (usually unbudgeted) was charged and
		// the child dispatched without ever spending its ceiling.
		{"plain parent", tierParentCombo},
		{"parent with level suffix", tierParentCombo + "(low)"},
	}
	for _, endpoint := range admitTierEndpoints {
		for _, form := range modelForms {
			t.Run(endpoint+"/"+form.name, func(t *testing.T) {
				probe := newTierProbe(t, tierReplyResponder("low"))
				probe.setComboStrategy(t, tierLowCombo, map[string]any{"budgetCalls": 1})
				if err := probe.env.Repo.UpdateCombo("combo-low", tierLowCombo, "llm",
					`["deepseek/deepseek-chat","deepseek/deepseek-reasoner"]`, "round-robin", marker); err != nil {
					t.Fatalf("UpdateCombo: %v", err)
				}
				body := endpointBody(endpoint, form.id, "budget this child")

				first := probe.env.Post(t, endpoint, body)
				if first.Status != http.StatusOK {
					t.Fatalf("first = %d, want 200: %s", first.Status, truncate(first.Body))
				}
				if !bytes.Contains(probe.low.Last(t).Body, []byte(marker)) {
					t.Fatalf("first dispatch did not run the child combo: %s", truncate(probe.low.Last(t).Body))
				}

				before := map[string]int{}
				for name, upstream := range probe.answerUpstreams() {
					before[name] = upstream.Count()
				}

				second := probe.env.Post(t, endpoint, body)
				if second.Status != http.StatusTooManyRequests {
					t.Fatalf("second = %d, want 429 quota refusal at the child ceiling: %s",
						second.Status, truncate(second.Body))
				}
				if msg := second.ErrorMessage(t); !strings.Contains(msg, "budget") {
					t.Errorf("error message = %q, want it to name the exhausted budget", msg)
				}
				for name, upstream := range probe.answerUpstreams() {
					if got := upstream.Count(); got != before[name] {
						t.Errorf("%s upstream received %d requests after the withheld child, want no new dispatch (%d): %s",
							name, got, before[name], truncate(upstream.Last(t).Body))
					}
				}
			})
		}
	}
}

// TestTierAutoSelectedFusionChildIsRefused proves a fusion child chosen by
// tier-auto is refused explicitly instead of running fusion without the child's
// custom prompt, timeout and budget. Ordinary fusion has no RoutingCombo and is
// covered by the unit boundary test.
func TestTierAutoSelectedFusionChildIsRefused(t *testing.T) {
	for _, endpoint := range admitTierEndpoints {
		t.Run(endpoint, func(t *testing.T) {
			probe := newTierProbe(t, tierReplyResponder("low"))
			probe.setComboStrategy(t, tierLowCombo, map[string]any{"strategy": "fusion"})

			res := probe.env.Post(t, endpoint, endpointBody(endpoint, tierParentCombo, "fuse this turn"))
			if res.Status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 explicit refusal: %s", res.Status, truncate(res.Body))
			}
			requireNoAnswerCalls(t, probe)
		})
	}
}

// tierOversizedCapabilityBody nests an image deeper than the bounded
// capability walk follows, so the scan cannot prove the request text-only.
// The media is real: admitting the partial report would route a hidden image
// to a text-only seat.
func tierOversizedCapabilityBody(endpoint, model string) map[string]any {
	nested := map[string]any{
		"type":      "image_url",
		"image_url": map[string]any{"url": "data:image/png;base64,AAAA"},
	}
	for range 200 {
		nested = map[string]any{"type": "tool_result", "content": []any{nested}}
	}
	content := []any{nested}

	if endpoint == "/v1/responses" {
		return map[string]any{
			"model":  model,
			"stream": false,
			"input": []any{
				map[string]any{"type": "message", "role": "user", "content": content},
			},
		}
	}
	body := map[string]any{
		"model":  model,
		"stream": false,
		"messages": []any{
			map[string]any{"role": "user", "content": content},
		},
	}
	if endpoint == "/v1/messages" {
		body["max_tokens"] = 64
	}
	return body
}

// TestTierAutoIncompleteCapabilityScanIsRefusedOnEveryEndpoint proves the
// capability scan is validated before the classifier or any dispatch on all
// three entry points. The bounded walk stops at its depth cap with the image
// still unseen, and the partial report must not be treated as "no media":
// every endpoint answers a typed 400 and neither the classifier nor a tier
// upstream receives the request. Without the boundary call the turn was
// admitted and classified.
func TestTierAutoIncompleteCapabilityScanIsRefusedOnEveryEndpoint(t *testing.T) {
	for _, endpoint := range admitTierEndpoints {
		t.Run(endpoint, func(t *testing.T) {
			probe := newTierProbe(t, tierReplyResponder("low"))

			res := probe.env.Post(t, endpoint, tierOversizedCapabilityBody(endpoint, tierParentCombo))
			if res.Status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 for an incomplete capability scan: %s",
					res.Status, truncate(res.Body))
			}
			if msg := res.ErrorMessage(t); !strings.Contains(msg, "capability scan incomplete") {
				t.Errorf("error message = %q, want the capability scan refusal", msg)
			}
			if got := probe.classifier.Count(); got != 0 {
				t.Errorf("classifier upstream received %d requests, want 0: the scan is validated before classification", got)
			}
			requireNoAnswerCalls(t, probe)
		})
	}
}

// TestTierAutoMessagesDefersProviderSeatGateToSelectedChild proves the Messages
// entry point does not reject a tier-auto request on the parent's stored pool.
// The key may use the classifier (groq) and the selected child (openrouter),
// while the parent's only stored seat is deepseek. The eager parent gate
// answered 403 before the child was ever resolved.
func TestTierAutoMessagesDefersProviderSeatGateToSelectedChild(t *testing.T) {
	probe := newTierProbe(t, tierReplyResponder("low"))
	// Change the parent pool without replacing its configured tier-auto strategy.
	if err := probe.env.Repo.UpdateCombo("combo-parent", tierParentCombo, "llm",
		`["deepseek/deepseek-chat"]`, "", ""); err != nil {
		t.Fatalf("UpdateCombo parent: %v", err)
	}
	if err := probe.env.Repo.UpdateCombo("combo-low", tierLowCombo, "llm",
		`["`+tierMediumModel+`"]`, "round-robin", ""); err != nil {
		t.Fatalf("UpdateCombo child: %v", err)
	}

	keyID := seededKeyID(t, probe.env)
	original := ""
	if key, err := probe.env.Repo.GetApiKeyByKey(probe.env.APIKey); err == nil && key != nil && key.AllowedProviders != nil {
		original = *key.AllowedProviders
	}
	if err := probe.env.Repo.UpdateApiKeyAllowedProviders(keyID, "groq,openrouter"); err != nil {
		t.Fatalf("UpdateApiKeyAllowedProviders: %v", err)
	}
	keikey.DefaultAuthCache().InvalidateByID(keyID)
	middleware.InvalidateApiKeyCache()
	t.Cleanup(func() {
		if err := probe.env.Repo.UpdateApiKeyAllowedProviders(keyID, original); err != nil {
			t.Errorf("restore allowedProviders: %v", err)
		}
		keikey.DefaultAuthCache().InvalidateByID(keyID)
		middleware.InvalidateApiKeyCache()
	})

	res := probe.env.Post(t, "/v1/messages", endpointBody("/v1/messages", tierParentCombo, "route to the allowed child"))
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 once the selected child is the gated pool: %s", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "low", tierLowCombo, "classifier")
	if got := probe.medium.Count(); got != 1 {
		t.Errorf("selected child upstream received %d requests, want 1", got)
	}
}

// TestOrdinaryFusionIsBudgetedLikeAnyCombo records the explicit decision that
// the call ceiling also governs fusion. Before admission ran ahead of the
// strategy branch, a fusion combo returned first and served unbounded turns
// while its budget counter stayed at zero: an operator's cap was bypassed by
// one strategy. Fusion is one served request (the panel is internal fan-out),
// so it is charged once, and at the ceiling the ordinary combo contract applies
//: degrade to the first member, not run the panel again.
func TestOrdinaryFusionIsBudgetedLikeAnyCombo(t *testing.T) {
	probe := newTierProbe(t, tierReplyResponder("low"))
	const fusionCombo = "plain-fusion"
	probe.env.AddCombo(t, "combo-plain-fusion", fusionCombo, []string{tierLowModelA, tierMediumModel})
	probe.setComboStrategy(t, fusionCombo, map[string]any{"strategy": "fusion", "budgetCalls": 1})

	body := endpointBody("/v1/chat/completions", fusionCombo, "fuse this turn")
	first := probe.env.Post(t, "/v1/chat/completions", body)
	if first.Status != http.StatusOK {
		t.Fatalf("first = %d, want 200 from the fusion panel: %s", first.Status, truncate(first.Body))
	}
	if got := probe.medium.Count(); got == 0 {
		t.Fatalf("fusion panel never reached the second member: the test would not observe fusion")
	}

	lowBefore, mediumBefore := probe.low.Count(), probe.medium.Count()
	second := probe.env.Post(t, "/v1/chat/completions", body)
	if second.Status != http.StatusOK {
		t.Fatalf("second = %d, want the ordinary degrade to 200: %s", second.Status, truncate(second.Body))
	}
	if got := probe.medium.Count(); got != mediumBefore {
		t.Errorf("medium upstream %d -> %d after the ceiling: the fusion panel ran again", mediumBefore, got)
	}
	if got := probe.low.Count(); got != lowBefore+1 {
		t.Errorf("low upstream %d -> %d, want exactly the one degraded member", lowBefore, got)
	}
}
