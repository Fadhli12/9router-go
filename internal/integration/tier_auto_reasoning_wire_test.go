//go:build integration

package integration

import (
	json "encoding/json/v2"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestTierAutoReasoningWireMovesLowHighLow(t *testing.T) {
	for _, endpoint := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"} {
		t.Run(endpoint, func(t *testing.T) {
			var calls atomic.Int32
			classifier := func(w http.ResponseWriter, r *http.Request) {
				choices := []string{"low", "high", "low"}
				index := int(calls.Add(1)) - 1
				if index >= len(choices) {
					t.Errorf("unexpected classifier call %d", index+1)
					index = len(choices) - 1
				}
				tierReplyResponder(choices[index])(w, r)
			}
			probe := newTierProbe(t, classifier, map[string]any{
				"tierReasoning": map[string]any{"low": "low", "medium": "medium", "high": "high", "research": "high"},
			})
			answer := probe.env.NewUpstream(t, chatCompletionResponder())
			probe.env.AddConnection(t, "reasoning-wire-openai", "openai", "Reasoning Wire", answer, "sk-reasoning")
			for _, id := range []string{"combo-low", "combo-high"} {
				name := tierLowCombo
				if id == "combo-high" {
					name = tierHighCombo
				}
				if err := probe.env.Repo.UpdateCombo(id, name, "llm", `["openai/o3"]`, "fallback", ""); err != nil {
					t.Fatalf("replace child: %v", err)
				}
			}
			var history []any
			for index, effort := range []string{"low", "high", "low"} {
				prompt := "quick code lookup"
				if effort == "high" {
					prompt = "complex concurrency refactor"
				}
				body := endpointBody(endpoint, tierParentCombo, prompt)
				history = append(history, map[string]any{"role": "user", "content": prompt})
				if endpoint == "/v1/responses" {
					body["input"] = history
				} else {
					body["messages"] = history
				}
				response := probe.env.Post(t, endpoint, body)
				if response.Status != http.StatusOK {
					t.Fatalf("turn %d status=%d body=%s", index+1, response.Status, truncate(response.Body))
				}
				last := answer.Last(t)
				var wire struct {
					ReasoningEffort string `json:"reasoning_effort"`
					Reasoning       struct {
						Effort string `json:"effort"`
					} `json:"reasoning"`
				}
				if err := json.Unmarshal(last.Body, &wire); err != nil {
					t.Fatal(err)
				}
				actual := wire.ReasoningEffort
				if actual == "" {
					actual = wire.Reasoning.Effort
				}
				if actual != effort {
					t.Errorf("turn %d upstream effort=%q, want %q; wire=%s", index+1, actual, effort, last.Body)
				}
				history = append(history, map[string]any{"role": "assistant", "content": "previous answer"})
			}
			if calls.Load() != 3 {
				t.Errorf("classifier calls=%d, want 3 new user turns", calls.Load())
			}
		})
	}
}
