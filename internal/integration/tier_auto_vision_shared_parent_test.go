//go:build integration

package integration

import (
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"testing"
)

func TestTierAutoVisionSharedChildKeepsStoredTierAndEffort(t *testing.T) {
	probe := newVisionProbe(t, func(cfg *visionProbeConfig) {
		cfg.children = map[string]any{"vision": visionChildCombo, "medium": visionChildCombo}
		cfg.visionModels = []string{"openai/o3"}
		cfg.capable = JSONResponder(http.StatusOK, visionToolReply)
	})
	settings, err := probe.env.Repo.GetSettingsRaw()
	if err != nil {
		t.Fatal(err)
	}
	strategies := settings["comboStrategies"].(map[string]any)
	parent := strategies[visionParentCombo].(map[string]any)
	parent["tierReasoning"] = map[string]any{"vision": "medium", "medium": "low"}
	if err := probe.env.Repo.UpdateSettingsRaw(map[string]any{"comboStrategies": strategies}); err != nil {
		t.Fatal(err)
	}
	session := WithHeader("X-Session-ID", "shared-vision-parent-pin")
	first := visionBody("/v1/chat/completions", visionParentCombo, false)
	first["tools"] = visionTools()
	response := probe.env.Post(t, "/v1/chat/completions", first, session)
	if response.Status != http.StatusOK {
		t.Fatalf("opening status=%d body=%s", response.Status, truncate(response.Body))
	}
	requireHeader(t, response, "X-9Router-Tier", "vision")
	requireHeader(t, response, "X-9Router-Tier-Reason", "vision-capability")
	assertSharedVisionEffort(t, probe, "medium")

	// Change the policy while the tool turn is active. Continuations must use
	// the opening tier and effort, not reverse-map the shared child or reload
	// the newly configured effort.
	parent["tierReasoning"] = map[string]any{"vision": "high", "medium": "low"}
	if err := probe.env.Repo.UpdateSettingsRaw(map[string]any{"comboStrategies": strategies}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		t.Run(fmt.Sprintf("continuation-%02d", i), func(t *testing.T) {
			continuation := map[string]any{
				"model": visionParentCombo, "stream": false, "tools": visionTools(),
				"messages": []any{
					map[string]any{"role": "user", "content": []any{
						map[string]any{"type": "text", "text": "Describe the attached image."},
						map[string]any{"type": "image_url", "image_url": map[string]any{"url": tinyPNGDataURI}},
					}},
					map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
						map[string]any{"id": "call_vision_read", "type": "function", "function": map[string]any{"name": "read_file", "arguments": `{"path":"main.go"}`}},
					}},
					map[string]any{"role": "tool", "tool_call_id": "call_vision_read", "content": "package main"},
				},
			}
			response := probe.env.Post(t, "/v1/chat/completions", continuation, session)
			if response.Status != http.StatusOK {
				t.Fatalf("continuation status=%d body=%s", response.Status, truncate(response.Body))
			}
			requireHeader(t, response, "X-9Router-Tier", "vision")
			requireHeader(t, response, "X-9Router-Tier-Reason", "pinned-tool")
			requireHeader(t, response, "X-9Router-Tier-Combo", visionChildCombo)
			assertSharedVisionEffort(t, probe, "medium")
		})
	}
	requireVisionClassifierSilent(t, probe)
	if probe.capable.Count() != 21 || probe.incapable.Count() != 0 || probe.text.Count() != 0 {
		t.Fatalf("unexpected dispatch counts: capable=%d incapable=%d text=%d", probe.capable.Count(), probe.incapable.Count(), probe.text.Count())
	}
}

func assertSharedVisionEffort(t *testing.T, probe *visionProbe, expected string) {
	t.Helper()
	var body struct {
		ReasoningEffort string `json:"reasoning_effort"`
	}
	if err := json.Unmarshal(probe.capable.Last(t).Body, &body); err != nil {
		t.Fatal(err)
	}
	if body.ReasoningEffort != expected {
		t.Fatalf("upstream effort=%q want %q; body=%s", body.ReasoningEffort, expected, probe.capable.Last(t).Body)
	}
}
