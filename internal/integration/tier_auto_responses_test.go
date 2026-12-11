//go:build integration

package integration

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// A selector's first stored member must not choose the wire format of a
// different child. Codex uses native Responses; the selected DeepSeek child
// accepts Chat Completions. Both providers terminate at local fake servers.
func TestTierAutoResponsesNativeParentSelectsChatChild(t *testing.T) {
	probe := newTierProbe(t, tierReplyResponder("low"))
	native := probe.env.NewUpstream(t, JSONResponder(http.StatusInternalServerError, `{"error":{"message":"unselected native member must not run"}}`))
	priority := 1
	data := fmt.Sprintf(`{"apiKey":"sk-native-fake","baseUrl":%q}`, native.URL+"/responses")
	if err := probe.env.Repo.CreateProviderConnectionFull(context.Background(), "conn-tier-native", "codex", "apikey", "Tier Native", &priority, data); err != nil {
		t.Fatalf("seed native connection: %v", err)
	}
	stored, err := probe.env.Repo.GetProviderConnectionByID("conn-tier-native")
	if err != nil || stored == nil || !strings.Contains(stored.Data, native.URL+"/responses") {
		t.Fatalf("native fake URL not persisted: %v %+v", err, stored)
	}
	if err := probe.env.Repo.UpdateCombo("combo-parent", tierParentCombo, "llm", `["codex/gpt-5.1-codex","deepseek/deepseek-chat"]`, "fallback", ""); err != nil {
		t.Fatalf("put native member first: %v", err)
	}
	const marker = "NATIVE_PARENT_CHAT_CHILD_MARKER"
	res := probe.env.Post(t, "/v1/responses", endpointBody("/v1/responses", tierParentCombo, marker))
	if res.Status != http.StatusOK {
		t.Fatalf("responses status = %d, want 200: %s", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "low", tierLowCombo, "classifier")
	if native.Count() != 0 {
		t.Errorf("unselected native upstream received %d calls", native.Count())
	}
	if probe.low.Count() != 1 {
		t.Fatalf("selected chat child received %d calls, want 1", probe.low.Count())
	}
	var sent struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
		Input jsontext.Value `json:"input"`
	}
	last := probe.low.Last(t)
	if err := json.Unmarshal(last.Body, &sent); err != nil {
		t.Fatalf("decode chat child request: %v", err)
	}
	if len(sent.Messages) == 0 || !strings.Contains(string(last.Body), marker) || len(sent.Input) != 0 {
		t.Errorf("selected chat child needs converted messages, not native input: %s", last.Body)
	}
	var received struct {
		Object string `json:"object"`
		Output []struct {
			Type string `json:"type"`
		} `json:"output"`
	}
	if err := json.Unmarshal(res.Body, &received); err != nil {
		t.Fatalf("decode client Responses envelope: %v: %s", err, truncate(res.Body))
	}
	if received.Object != "response" || len(received.Output) == 0 {
		t.Errorf("client needs Responses envelope, got: %s", truncate(res.Body))
	}
}
