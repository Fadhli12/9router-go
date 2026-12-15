//go:build integration

package integration

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"testing"
	"time"

	json "encoding/json/v2"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlerutil"
)

// auditTierToolReply is an OpenAI-shaped tool call: the answer a child emits
// when the turn is not finished yet.
const auditTierToolReply = `{"id":"chatcmpl-audit-tool","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_audit_read","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"main.go\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`

// auditTierClassifierUsageReply answers the classifier with a tier label and a
// complete usage block, so the ledger row carries real prompt and completion
// counts instead of zeroes.
func auditTierClassifierUsageReply(label string, prompt, completion int) http.HandlerFunc {
	return tierRawResponder(fmt.Sprintf(
		`{"choices":[{"message":{"content":%q}}],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d}}`,
		label, prompt, completion, prompt+completion))
}

// auditTierToolMessage decodes the assistant message of a tool-call answer so a
// continuation can replay it as history.
func auditTierToolMessage(t *testing.T, res *Result) map[string]any {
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

// auditTierUsageRow returns the single ledger row written for one connection.
// Selecting by connection id, and failing when it is absent or duplicated,
// keeps the assertion from passing vacuously on an empty ledger.
func auditTierUsageRow(t *testing.T, rows []db.UsageHistoryRow, connectionID string) db.UsageHistoryRow {
	t.Helper()
	var matches []db.UsageHistoryRow
	for _, row := range rows {
		if row.ConnectionID == connectionID {
			matches = append(matches, row)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("usageHistory rows for connection %q = %d, want exactly 1 (all rows: %+v)",
			connectionID, len(matches), rows)
	}
	return matches[0]
}

// auditTierTokenTotal reads total_tokens back out of the stored tokens JSON.
func auditTierTokenTotal(t *testing.T, tokensJSON string) int {
	t.Helper()
	var tokens struct {
		TotalTokens int `json:"total_tokens"`
	}
	if err := json.Unmarshal([]byte(tokensJSON), &tokens); err != nil {
		t.Fatalf("decode tokens JSON %q: %v", tokensJSON, err)
	}
	return tokens.TotalTokens
}

// auditTierErrorEnvelope is the gateway's typed error payload.
type auditTierErrorEnvelope struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		// Code is a string on typed errors (tool_continuity_lost) and the HTTP
		// status number on the generic upstream error envelope.
		Code any `json:"code"`
	} `json:"error"`
}

func auditTierDecodeError(t *testing.T, res *Result) auditTierErrorEnvelope {
	t.Helper()
	var envelope auditTierErrorEnvelope
	if err := json.Unmarshal(res.Body, &envelope); err != nil {
		t.Fatalf("decode error envelope %q: %v", truncate(res.Body), err)
	}
	return envelope
}

// TestTierAutoAuditUsageLedgerAttribution pins the two canonical ledger rows of
// one tier-auto turn: the classifier sub-call and the final answer. Each row
// must name its own provider, model and upstream credential, both must carry the
// caller's client key, and the parent combo must survive in the request detail
// audit fields.
func TestTierAutoAuditUsageLedgerAttribution(t *testing.T) {
	const classifierPrompt, classifierCompletion = 20, 2
	probe := newTierProbe(t, auditTierClassifierUsageReply("high", classifierPrompt, classifierCompletion))
	// Observability is opted in explicitly: the detail row (and its combo /
	// requestedModel audit fields) is only written when the mode allows it.
	if err := probe.env.Repo.UpdateSettingsRaw(map[string]any{"observabilityMode": "all"}); err != nil {
		t.Fatalf("enable observability: %v", err)
	}

	res := probe.env.Post(t, "/v1/chat/completions",
		endpointBody("/v1/chat/completions", tierParentCombo, "route and answer this turn"))
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", tierHighCombo, "classifier")

	rows, err := probe.env.Repo.GetRecentUsageHistory(20)
	if err != nil {
		t.Fatalf("GetRecentUsageHistory: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("usageHistory rows = %d, want the classifier and the answer only: %+v", len(rows), rows)
	}

	classifier := auditTierUsageRow(t, rows, "conn-classifier")
	if classifier.Provider != "groq" || classifier.Model != "llama-3.3-70b-versatile" {
		t.Errorf("classifier row provider/model = %q/%q, want groq/llama-3.3-70b-versatile",
			classifier.Provider, classifier.Model)
	}
	if want := handlerutil.MaskAPIKey("sk-classifier"); classifier.APIKey != want {
		t.Errorf("classifier row apiKey = %q, want %q", classifier.APIKey, want)
	}
	if classifier.PromptTokens != classifierPrompt || classifier.CompletionTokens != classifierCompletion {
		t.Errorf("classifier row tokens = %d/%d, want %d/%d",
			classifier.PromptTokens, classifier.CompletionTokens, classifierPrompt, classifierCompletion)
	}
	if got := auditTierTokenTotal(t, classifier.Tokens); got != classifierPrompt+classifierCompletion {
		t.Errorf("classifier row tokens JSON total = %d, want %d", got, classifierPrompt+classifierCompletion)
	}

	answer := auditTierUsageRow(t, rows, "conn-high")
	if answer.Provider != "together" || answer.Model != "meta-llama/Llama-3.3-70B-Instruct-Turbo" {
		t.Errorf("answer row provider/model = %q/%q, want together/meta-llama/Llama-3.3-70B-Instruct-Turbo",
			answer.Provider, answer.Model)
	}
	if want := handlerutil.MaskAPIKey("sk-high"); answer.APIKey != want {
		t.Errorf("answer row apiKey = %q, want %q", answer.APIKey, want)
	}
	if answer.PromptTokens != 11 || answer.CompletionTokens != 7 {
		t.Errorf("answer row tokens = %d/%d, want 11/7",
			answer.PromptTokens, answer.CompletionTokens)
	}
	if got := auditTierTokenTotal(t, answer.Tokens); got != 18 {
		t.Errorf("answer row tokens JSON total = %d, want 18", got)
	}

	// Who caused the spend: both rows must be attributed to the caller's key,
	// aggregated as one group with the rows' own token and cost totals.
	since := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	keyGroups, err := probe.env.Repo.GetUsageGroupByClientKeySince(since)
	if err != nil {
		t.Fatalf("GetUsageGroupByClientKeySince: %v", err)
	}
	if len(keyGroups) != 1 {
		t.Fatalf("client-key groups = %d, want 1: %+v", len(keyGroups), keyGroups)
	}
	group := keyGroups[0]
	if want := handlerutil.MaskAPIKey(probe.env.APIKey); group.ClientKey != want {
		t.Errorf("client-key group = %q, want the masked caller key %q", group.ClientKey, want)
	}
	if group.Requests != 2 {
		t.Errorf("client-key group requests = %d, want 2", group.Requests)
	}
	wantPrompt := classifier.PromptTokens + answer.PromptTokens
	wantCompletion := classifier.CompletionTokens + answer.CompletionTokens
	if group.PromptTokens != wantPrompt || group.CompletionTokens != wantCompletion {
		t.Errorf("client-key group tokens = %d/%d, want %d/%d",
			group.PromptTokens, group.CompletionTokens, wantPrompt, wantCompletion)
	}
	wantCost := classifier.Cost + answer.Cost
	if math.Abs(group.Cost-wantCost) > 1e-9 {
		t.Errorf("client-key group cost = %v, want the ledger rows' sum %v", group.Cost, wantCost)
	}

	// Parent identity is an audit field on requestDetails, not a usageHistory
	// column: the child serves the request while the parent the client named
	// stays recorded.
	details, total, err := probe.env.Repo.GetRequestDetailsPaged(context.Background(), 20, 0, "")
	if err != nil {
		t.Fatalf("GetRequestDetailsPaged: %v", err)
	}
	if total != len(details) || total < 2 {
		t.Fatalf("requestDetails total = %d with %d rows, want the classifier and answer rows",
			total, len(details))
	}
	var answerDetail *db.RequestDetailListRow
	for i := range details {
		if details[i].ConnectionID == "conn-high" {
			answerDetail = &details[i]
		}
	}
	if answerDetail == nil {
		t.Fatalf("no requestDetails row for the answer connection: %+v", details)
	}
	if answerDetail.Combo != tierParentCombo {
		t.Errorf("answer detail combo = %q, want the requested parent %q", answerDetail.Combo, tierParentCombo)
	}
	payload, err := probe.env.Repo.GetRequestDetailByID(answerDetail.ID)
	if err != nil {
		t.Fatalf("GetRequestDetailByID: %v", err)
	}
	var audited struct {
		Combo          string `json:"combo"`
		RequestedModel string `json:"requestedModel"`
		Provider       string `json:"provider"`
		Model          string `json:"model"`
	}
	if err := json.Unmarshal([]byte(payload), &audited); err != nil {
		t.Fatalf("decode answer detail: %v", err)
	}
	if audited.Combo != tierParentCombo || audited.RequestedModel != tierParentCombo {
		t.Errorf("answer detail combo/requestedModel = %q/%q, want both %q",
			audited.Combo, audited.RequestedModel, tierParentCombo)
	}
	if audited.Provider != "together" || audited.Model != "meta-llama/Llama-3.3-70B-Instruct-Turbo" {
		t.Errorf("answer detail provider/model = %q/%q, want the high child member",
			audited.Provider, audited.Model)
	}
}
