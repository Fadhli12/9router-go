//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	json "encoding/json/v2"

	"9router/proxy/internal/keikey"
	"9router/proxy/internal/middleware"
)

// Adaptive tool-boundary routing is an opt-in continuation policy of the
// tier-auto combo strategy. These tests drive the real router and the real
// SQLite settings row with fake upstreams only.
//
// The policy is configured as ordinary JSON (tierContinuationPolicy on the
// parent combo strategy), never through a new Go config type, so this file
// compiles on the base commit. On the base the unknown settings key is dropped
// and the strict pin answers the continuation, which is exactly the assertion
// the adaptive cases invert: they fail on the base because the classifier is
// not called again and the turn never moves off the pinned child.
const (
	taaPolicyKey        = "tierContinuationPolicy"
	taaPolicyReclassify = "reclassify-portable"

	taaParentCombo = "taa-tier-parent"
	taaLowCombo    = "taa-tier-low"
	taaMediumCombo = "taa-tier-medium"
	taaHighCombo   = "taa-tier-high"

	taaClassifierModel = "groq/llama-3.3-70b-versatile"
	taaLowModel        = "deepseek/deepseek-chat"
	taaMediumModel     = "openrouter/meta-llama/llama-3.3-70b-instruct"
	taaHighModel       = "together/meta-llama/Llama-3.3-70B-Instruct-Turbo"

	taaClaudeParentCombo = "taa-claude-parent"
	taaClaudeLowCombo    = "taa-claude-low"
	taaClaudeHighCombo   = "taa-claude-high"
	taaClaudeLowModel    = "anthropic/claude-sonnet-4-20250514"
	taaClaudeHighModel   = "claude/claude-sonnet-5"
)

// taaProbe is one adaptive deployment: a fake classifier and one fake upstream
// per OpenAI-chat child. Every model on both sides of a switch speaks the same
// effective wire (OpenAI Chat), which is the only shape the portable policy
// proves in v1.
type taaProbe struct {
	env        *Env
	classifier *Upstream
	low        *Upstream
	medium     *Upstream
	high       *Upstream
}

func newTaaProbe(t *testing.T, classifier http.HandlerFunc, policy string, responders map[string]http.HandlerFunc, overrides ...map[string]any) *taaProbe {
	t.Helper()
	env := newEnv(t)
	respond := func(name string) http.HandlerFunc {
		if handler, ok := responders[name]; ok {
			return handler
		}
		return chatCompletionResponder()
	}
	probe := &taaProbe{
		env:        env,
		classifier: env.NewUpstream(t, classifier),
		low:        env.NewUpstream(t, respond("low")),
		medium:     env.NewUpstream(t, respond("medium")),
		high:       env.NewUpstream(t, respond("high")),
	}
	env.AddConnection(t, "conn-taa-classifier", "groq", "TAA Classifier", probe.classifier, "sk-taa-classifier")
	env.AddConnection(t, "conn-taa-low", "deepseek", "TAA Low", probe.low, "sk-taa-low")
	env.AddConnection(t, "conn-taa-medium", "openrouter", "TAA Medium", probe.medium, "sk-taa-medium")
	env.AddConnection(t, "conn-taa-high", "together", "TAA High", probe.high, "sk-taa-high")

	// One member per child: the served model of a turn is the child's model,
	// so a low -> high -> low sequence is observable as an actual model
	// sequence instead of a rotation inside a tier.
	env.AddCombo(t, "combo-taa-parent", taaParentCombo, []string{taaLowModel, taaMediumModel, taaHighModel})
	env.AddCombo(t, "combo-taa-low", taaLowCombo, []string{taaLowModel})
	env.AddCombo(t, "combo-taa-medium", taaMediumCombo, []string{taaMediumModel})
	env.AddCombo(t, "combo-taa-high", taaHighCombo, []string{taaHighModel})

	parentStrategy := map[string]any{
		"strategy":            "tier-auto",
		"tierClassifierModel": taaClassifierModel,
		"tierFallback":        "medium",
		"tierChildren": map[string]any{
			"low": taaLowCombo, "medium": taaMediumCombo, "high": taaHighCombo,
		},
	}
	if policy != "" {
		parentStrategy[taaPolicyKey] = policy
	}
	for _, override := range overrides {
		for key, value := range override {
			parentStrategy[key] = value
		}
	}
	if err := env.Repo.UpdateSettingsRaw(map[string]any{
		"comboStrategies": map[string]any{
			taaParentCombo: parentStrategy,
			taaLowCombo:    map[string]any{"strategy": "fallback"},
			taaMediumCombo: map[string]any{"strategy": "fallback"},
			taaHighCombo:   map[string]any{"strategy": "fallback"},
		},
	}); err != nil {
		t.Fatalf("seed taa tier settings: %v", err)
	}
	return probe
}

func (p *taaProbe) requireNoAnswerCalls(t *testing.T) {
	t.Helper()
	for name, upstream := range map[string]*Upstream{"low": p.low, "medium": p.medium, "high": p.high} {
		if got := upstream.Count(); got != 0 {
			t.Errorf("%s upstream received %d requests, want 0 (models %v)", name, got, servedModels(upstream))
		}
	}
}

// taaSequenceClassifier answers each classifier call with the next label, then
// repeats the last one. The counter is the observable "was the continuation
// reclassified" signal.
func taaSequenceClassifier(labels ...string) (http.HandlerFunc, *atomic.Int32) {
	var calls atomic.Int32
	return func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1))
		label := labels[len(labels)-1]
		if n <= len(labels) {
			label = labels[n-1]
		}
		tierReplyResponder(label)(w, r)
	}, &calls
}

// taaFailingClassifier fails exactly one classifier call with an upstream 500,
// the operational failure that must keep the existing pin.
func taaFailingClassifier(failAt int, labels ...string) (http.HandlerFunc, *atomic.Int32) {
	var calls atomic.Int32
	return func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1))
		if n == failAt {
			tierStatusResponder(http.StatusInternalServerError)(w, r)
			return
		}
		label := labels[len(labels)-1]
		if n <= len(labels) {
			label = labels[n-1]
		}
		tierReplyResponder(label)(w, r)
	}, &calls
}

// taaSequenceResponder answers with the next canned body, then repeats the last
// one. It lets one fake serve the opening tool call and the final answer.
func taaSequenceResponder(replies ...string) http.HandlerFunc {
	var calls atomic.Int32
	return func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1))
		reply := replies[len(replies)-1]
		if n <= len(replies) {
			reply = replies[n-1]
		}
		JSONResponder(http.StatusOK, reply)(w, r)
	}
}

func taaToolReply(callID, arguments string) string {
	return fmt.Sprintf(`{"id":"chatcmpl-%s","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":"read_file","arguments":%q}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
		callID, callID, arguments)
}

// taaParallelToolReply emits two calls in one answer; a continuation carrying
// only one of their results is an incomplete batch.
const taaParallelToolReply = `{"id":"chatcmpl-taa-parallel","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[` +
	`{"id":"call_taa_p1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}},` +
	`{"id":"call_taa_p2","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"b.go\"}"}}` +
	`]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`

func taaFirstToolReply(reply string) http.HandlerFunc {
	var calls atomic.Int32
	return func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			JSONResponder(http.StatusOK, reply)(w, r)
			return
		}
		chatCompletionResponder()(w, r)
	}
}

func taaClaudeToolReply(toolID string) string {
	return fmt.Sprintf(`{"id":"msg_%s","type":"message","role":"assistant","model":"claude","content":[{"type":"tool_use","id":%q,"name":"read_file","input":{"path":"main.go"}}],"stop_reason":"tool_use","stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":5}}`, toolID, toolID)
}

const taaClaudeTextReply = `{"id":"msg_taa_done","type":"message","role":"assistant","model":"claude","content":[{"type":"text","text":"done"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":2}}`

func taaClaudeTools() []any {
	return []any{map[string]any{
		"name":        "read_file",
		"description": "read a file",
		"input_schema": map[string]any{
			"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}},
		},
	}}
}

// taaAssistantMessage decodes the assistant message of an OpenAI-wire answer
// and requires exactly wantCalls tool calls.
func taaAssistantMessage(t *testing.T, res *Result, wantCalls int) map[string]any {
	t.Helper()
	var answer struct {
		Choices []struct {
			Message map[string]any `json:"message"`
		} `json:"choices"`
	}
	res.Decode(t, &answer)
	if len(answer.Choices) == 0 {
		t.Fatalf("answer has no choices: %s", truncate(res.Body))
	}
	message := answer.Choices[0].Message
	calls, _ := message["tool_calls"].([]any)
	if len(calls) != wantCalls {
		t.Fatalf("answer exposed %d tool calls, want %d: %s", len(calls), wantCalls, truncate(res.Body))
	}
	return message
}

// taaClassifierUserContext returns the user-role context of classifier call
// index (0-based) and proves it stays within the configured character bound.
func taaClassifierUserContext(t *testing.T, up *Upstream, index, maxChars int) string {
	t.Helper()
	requests := up.Requests()
	if index >= len(requests) {
		t.Fatalf("classifier has %d requests, want index %d", len(requests), index)
	}
	var payload struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(requests[index].Body, &payload); err != nil {
		t.Fatalf("decode classifier request %d: %v", index, err)
	}
	for _, message := range payload.Messages {
		if message.Role != "user" {
			continue
		}
		if len(message.Content) > maxChars {
			t.Errorf("classifier context is %d chars, want <= %d: %q", len(message.Content), maxChars, message.Content)
		}
		return message.Content
	}
	t.Fatalf("classifier request %d carries no user context", index)
	return ""
}

// taaRequireChatToolHistory pins the forwarded answer request: the function
// schema survives, and every id in want is still an assistant call with its
// matching tool result. It reads the real outbound body, not the client input.
func taaRequireChatToolHistory(t *testing.T, up *Upstream, want map[string]string) {
	t.Helper()
	last := up.Last(t)
	var payload struct {
		Tools    []any `json:"tools"`
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			Content    any    `json:"content"`
			ToolCalls  []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(last.Body, &payload); err != nil {
		t.Fatalf("decode forwarded answer request: %v (%s)", err, truncate(last.Body))
	}
	if !taaToolsHaveReadFileSchema(payload.Tools) {
		t.Errorf("forwarded tools lost the read_file path schema: %s", truncate(last.Body))
	}
	callIDs := map[string]bool{}
	results := map[string]string{}
	for _, message := range payload.Messages {
		for _, call := range message.ToolCalls {
			callIDs[call.ID] = true
		}
		if message.Role == "tool" {
			if text, ok := message.Content.(string); ok {
				results[message.ToolCallID] = text
			}
		}
	}
	for id, content := range want {
		if !callIDs[id] {
			t.Errorf("forwarded history lost assistant tool call %q: %s", id, truncate(last.Body))
		}
		if results[id] != content {
			t.Errorf("forwarded tool result %q = %q, want %q", id, results[id], content)
		}
	}
}

func taaToolsHaveReadFileSchema(tools []any) bool {
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		function, _ := tool["function"].(map[string]any)
		if function["name"] != "read_file" {
			continue
		}
		parameters, _ := function["parameters"].(map[string]any)
		properties, _ := parameters["properties"].(map[string]any)
		path, _ := properties["path"].(map[string]any)
		return path["type"] == "string"
	}
	return false
}

func taaChatOpening(prompt string, tools []any) map[string]any {
	return map[string]any{"model": taaParentCombo, "stream": false, "tools": tools,
		"messages": []any{map[string]any{"role": "user", "content": prompt}}}
}

func taaChatContinuation(prompt string, tools []any, history ...any) map[string]any {
	messages := []any{map[string]any{"role": "user", "content": prompt}}
	messages = append(messages, history...)
	return map[string]any{"model": taaParentCombo, "stream": false, "tools": tools, "messages": messages}
}

func taaToolResult(callID, content string) map[string]any {
	return map[string]any{"role": "tool", "tool_call_id": callID, "content": content}
}

// TestTierAutoAdaptiveReclassifiesPortableChatToolBoundary is the primary
// contract: inside one original user prompt, two complete tool-result
// boundaries may move the turn low -> high -> low, each switch naming the
// destination child, the actual served model following it, and the forwarded
// tool ids/results/schema surviving unchanged.
func TestTierAutoAdaptiveReclassifiesPortableChatToolBoundary(t *testing.T) {
	const (
		prompt   = "Debug the race in main.go; read the file first"
		resultA  = "TAA_EVIDENCE_ALPHA shared map written without a lock"
		resultB  = "TAA_EVIDENCE_BETA reader observes a torn value"
		callA    = "call_taa_alpha"
		callB    = "call_taa_beta"
		maxChars = 512
	)
	classifier, classifierCalls := taaSequenceClassifier("low", "high", "low")
	probe := newTaaProbe(t, classifier, taaPolicyReclassify, map[string]http.HandlerFunc{
		"low":  taaFirstToolReply(taaToolReply(callA, `{"path":"main.go"}`)),
		"high": taaFirstToolReply(taaToolReply(callB, `{"path":"main.go"}`)),
	}, map[string]any{"tierClassifierMaxChars": maxChars})
	session := WithHeader("X-Session-ID", "taa-adaptive-chat")
	tools := mmTools()

	opening := probe.env.Post(t, "/v1/chat/completions", taaChatOpening(prompt, tools), session)
	if opening.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
	}
	requireTier(t, opening, "low", taaLowCombo, "classifier")
	assistantA := taaAssistantMessage(t, opening, 1)

	first := probe.env.Post(t, "/v1/chat/completions",
		taaChatContinuation(prompt, tools, assistantA, taaToolResult(callA, resultA)), session)
	if first.Status != http.StatusOK {
		t.Fatalf("first continuation status = %d: %s", first.Status, truncate(first.Body))
	}
	requireHeader(t, first, "X-9Router-Tier", "high")
	requireHeader(t, first, "X-9Router-Tier-Combo", taaHighCombo)
	requireHeader(t, first, "X-9Router-Tier-Reason", "adaptive-tool-boundary")
	assistantB := taaAssistantMessage(t, first, 1)
	if got := classifierCalls.Load(); got != 2 {
		t.Errorf("classifier calls after first tool boundary = %d, want 2", got)
	}
	if evidence := taaClassifierUserContext(t, probe.classifier, 1, maxChars); !strings.Contains(evidence, "TAA_EVIDENCE_ALPHA") {
		t.Errorf("classifier at first boundary did not see the tool evidence: %q", evidence)
	}
	taaRequireChatToolHistory(t, probe.high, map[string]string{callA: resultA})

	second := probe.env.Post(t, "/v1/chat/completions",
		taaChatContinuation(prompt, tools, assistantA, taaToolResult(callA, resultA),
			assistantB, taaToolResult(callB, resultB)), session)
	if second.Status != http.StatusOK {
		t.Fatalf("second continuation status = %d: %s", second.Status, truncate(second.Body))
	}
	requireHeader(t, second, "X-9Router-Tier", "low")
	requireHeader(t, second, "X-9Router-Tier-Combo", taaLowCombo)
	requireHeader(t, second, "X-9Router-Tier-Reason", "adaptive-tool-boundary")
	if got := classifierCalls.Load(); got != 3 {
		t.Errorf("classifier calls after second tool boundary = %d, want 3", got)
	}
	if evidence := taaClassifierUserContext(t, probe.classifier, 2, maxChars); !strings.Contains(evidence, "TAA_EVIDENCE_BETA") {
		t.Errorf("classifier at second boundary did not see the latest tool evidence: %q", evidence)
	}
	taaRequireChatToolHistory(t, probe.low, map[string]string{callA: resultA, callB: resultB})

	lowModels := servedModels(probe.low)
	highModels := servedModels(probe.high)
	if len(lowModels) != 2 || len(highModels) != 1 {
		t.Fatalf("served models = low %v, high %v; want two low turns and one high turn", lowModels, highModels)
	}
	if lowModels[0] != lowModels[1] {
		t.Errorf("low tier served different models across its two turns: %v", lowModels)
	}
	if !strings.Contains(strings.ToLower(lowModels[0]), "deepseek-chat") {
		t.Errorf("low turn served model %q, want the low child member", lowModels[0])
	}
	if !strings.Contains(strings.ToLower(highModels[0]), "llama-3.3-70b") {
		t.Errorf("high turn served model %q, want the high child member", highModels[0])
	}
	if lowModels[0] == highModels[0] {
		t.Errorf("adaptive switch kept the same actual model %q across tiers", lowModels[0])
	}
	if got := probe.medium.Count(); got != 0 {
		t.Errorf("medium upstream received %d requests, want 0", got)
	}
}

// TestTierAutoAdaptiveReclassifiesPortableClaudeToolBoundary is the Claude
// Messages half of the same contract: the client speaks Messages and both the
// pinned emitter and the destination seats are Claude-wire, so the transcript
// is portable. It asserts the model sequence, not per-tier pools, because one
// fake provider serves every Claude seat here.
func TestTierAutoAdaptiveReclassifiesPortableClaudeToolBoundary(t *testing.T) {
	const (
		prompt  = "Debug the race in main.go; read the file first"
		resultA = "TAA_CLAUDE_RESULT_ALPHA shared map"
		resultB = "TAA_CLAUDE_RESULT_BETA torn read"
		toolA   = "toolu_taa_alpha"
		toolB   = "toolu_taa_beta"
	)
	classifier, classifierCalls := taaSequenceClassifier("low", "high", "low")
	env := newEnv(t)
	classifierUp := env.NewUpstream(t, classifier)
	lowUp := env.NewUpstream(t, taaSequenceResponder(taaClaudeToolReply(toolA), taaClaudeTextReply))
	highUp := env.NewUpstream(t, taaSequenceResponder(taaClaudeToolReply(toolB), taaClaudeTextReply))
	env.AddConnection(t, "conn-taa-claude-classifier", "groq", "TAA Claude Classifier", classifierUp, "sk-taa-claude-classifier")
	env.AddConnection(t, "conn-taa-claude-low", "anthropic", "TAA Claude Low", lowUp, "sk-taa-claude-low")
	env.AddConnection(t, "conn-taa-claude-high", "claude", "TAA Claude High", highUp, "sk-taa-claude-high")
	env.AddCombo(t, "combo-taa-claude-parent", taaClaudeParentCombo, []string{taaClaudeLowModel, taaClaudeHighModel})
	env.AddCombo(t, "combo-taa-claude-low", taaClaudeLowCombo, []string{taaClaudeLowModel})
	env.AddCombo(t, "combo-taa-claude-high", taaClaudeHighCombo, []string{taaClaudeHighModel})
	if err := env.Repo.UpdateSettingsRaw(map[string]any{
		"comboStrategies": map[string]any{
			taaClaudeParentCombo: map[string]any{
				"strategy":            "tier-auto",
				"tierClassifierModel": taaClassifierModel,
				"tierFallback":        "low",
				"tierChildren":        map[string]any{"low": taaClaudeLowCombo, "high": taaClaudeHighCombo},
				taaPolicyKey:          taaPolicyReclassify,
			},
			taaClaudeLowCombo:  map[string]any{"strategy": "fallback"},
			taaClaudeHighCombo: map[string]any{"strategy": "fallback"},
		},
	}); err != nil {
		t.Fatalf("seed claude adaptive settings: %v", err)
	}
	session := WithHeader("X-Session-ID", "taa-adaptive-claude")
	tools := taaClaudeTools()

	opening := env.Post(t, "/v1/messages", map[string]any{
		"model": taaClaudeParentCombo, "max_tokens": 64, "stream": false, "tools": tools,
		"messages": []any{map[string]any{"role": "user", "content": prompt}},
	}, session)
	if opening.Status != http.StatusOK {
		t.Fatalf("opening Messages turn status = %d: %s", opening.Status, truncate(opening.Body))
	}
	requireTier(t, opening, "low", taaClaudeLowCombo, "classifier")

	first := env.Post(t, "/v1/messages", map[string]any{
		"model": taaClaudeParentCombo, "max_tokens": 64, "stream": false, "tools": tools,
		"messages": []any{
			map[string]any{"role": "user", "content": prompt},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": toolA, "name": "read_file", "input": map[string]any{"path": "main.go"}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": toolA, "content": resultA},
			}},
		},
	}, session)
	if first.Status != http.StatusOK {
		t.Fatalf("first Messages continuation status = %d: %s", first.Status, truncate(first.Body))
	}
	requireHeader(t, first, "X-9Router-Tier", "high")
	requireHeader(t, first, "X-9Router-Tier-Combo", taaClaudeHighCombo)
	requireHeader(t, first, "X-9Router-Tier-Reason", "adaptive-tool-boundary")

	second := env.Post(t, "/v1/messages", map[string]any{
		"model": taaClaudeParentCombo, "max_tokens": 64, "stream": false, "tools": tools,
		"messages": []any{
			map[string]any{"role": "user", "content": prompt},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": toolA, "name": "read_file", "input": map[string]any{"path": "main.go"}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": toolA, "content": resultA},
			}},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": toolB, "name": "read_file", "input": map[string]any{"path": "main.go"}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": toolB, "content": resultB},
			}},
		},
	}, session)
	if second.Status != http.StatusOK {
		t.Fatalf("second Messages continuation status = %d: %s", second.Status, truncate(second.Body))
	}
	requireHeader(t, second, "X-9Router-Tier", "low")
	requireHeader(t, second, "X-9Router-Tier-Combo", taaClaudeLowCombo)
	requireHeader(t, second, "X-9Router-Tier-Reason", "adaptive-tool-boundary")
	if got := classifierCalls.Load(); got != 3 {
		t.Errorf("classifier calls = %d, want one per portable boundary plus the opening", got)
	}

	lowModels := servedModels(lowUp)
	highModels := servedModels(highUp)
	if len(lowModels) != 2 || len(highModels) != 1 {
		t.Fatalf("Claude served models = low %v, high %v; want low-high-low", lowModels, highModels)
	}
	if lowModels[0] != lowModels[1] {
		t.Errorf("Claude low tier served different models: %v", lowModels)
	}
	if !strings.Contains(strings.ToLower(highModels[0]), "sonnet-5") {
		t.Errorf("Claude high turn served model %q, want the high child member", highModels[0])
	}
	if !strings.Contains(string(lowUp.Requests()[1].Body), "TAA_CLAUDE_RESULT_ALPHA") {
		t.Errorf("Claude emitter did not receive the first tool result: %s", truncate(lowUp.Requests()[1].Body))
	}
}

// TestTierAutoAdaptiveStrictDefaultPinUnchanged is the default-policy
// regression: without tierContinuationPolicy the continuation must reuse the
// opening child and model and must not call the classifier again.
func TestTierAutoAdaptiveStrictDefaultPinUnchanged(t *testing.T) {
	const (
		prompt = "Debug the race in main.go; read the file first"
		callA  = "call_taa_default"
	)
	classifier, classifierCalls := taaSequenceClassifier("low", "high")
	probe := newTaaProbe(t, classifier, "", map[string]http.HandlerFunc{
		"low": taaFirstToolReply(taaToolReply(callA, `{"path":"main.go"}`)),
	})
	session := WithHeader("X-Session-ID", "taa-default-pin")
	tools := mmTools()

	opening := probe.env.Post(t, "/v1/chat/completions", taaChatOpening(prompt, tools), session)
	if opening.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
	}
	requireTier(t, opening, "low", taaLowCombo, "classifier")
	assistant := taaAssistantMessage(t, opening, 1)

	next := probe.env.Post(t, "/v1/chat/completions",
		taaChatContinuation(prompt, tools, assistant, taaToolResult(callA, "package main")), session)
	if next.Status != http.StatusOK {
		t.Fatalf("continuation status = %d: %s", next.Status, truncate(next.Body))
	}
	requireTier(t, next, "low", taaLowCombo, "pinned-tool")
	if got := classifierCalls.Load(); got != 1 {
		t.Errorf("classifier calls = %d, want 1: the default policy must not reclassify", got)
	}
	if got := probe.low.Count(); got != 2 {
		t.Errorf("low upstream received %d requests, want opening plus pinned continuation", got)
	}
	for name, upstream := range map[string]*Upstream{"medium": probe.medium, "high": probe.high} {
		if got := upstream.Count(); got != 0 {
			t.Errorf("%s upstream received %d requests on a default-pin continuation, want 0", name, got)
		}
	}
}

// TestTierAutoAdaptiveClassifierFailureKeepsPin: an operational classifier
// failure is not a tier decision. The continuation stays on the opening child
// and model instead of taking the named fallback.
func TestTierAutoAdaptiveClassifierFailureKeepsPin(t *testing.T) {
	const (
		prompt = "Debug the race in main.go; read the file first"
		callA  = "call_taa_failure"
	)
	classifier, classifierCalls := taaFailingClassifier(2, "low")
	probe := newTaaProbe(t, classifier, taaPolicyReclassify, map[string]http.HandlerFunc{
		"low": taaFirstToolReply(taaToolReply(callA, `{"path":"main.go"}`)),
	})
	session := WithHeader("X-Session-ID", "taa-classifier-failure")
	tools := mmTools()

	opening := probe.env.Post(t, "/v1/chat/completions", taaChatOpening(prompt, tools), session)
	if opening.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
	}
	requireTier(t, opening, "low", taaLowCombo, "classifier")
	assistant := taaAssistantMessage(t, opening, 1)

	next := probe.env.Post(t, "/v1/chat/completions",
		taaChatContinuation(prompt, tools, assistant, taaToolResult(callA, "package main")), session)
	if next.Status != http.StatusOK {
		t.Fatalf("continuation status = %d: %s", next.Status, truncate(next.Body))
	}
	requireTier(t, next, "low", taaLowCombo, "pinned-tool")
	if got := classifierCalls.Load(); got != 2 {
		t.Errorf("classifier calls = %d, want opening plus one failed attempt", got)
	}
	if got := probe.low.Count(); got != 2 {
		t.Errorf("low upstream received %d requests, want opening plus pinned continuation", got)
	}
	for name, upstream := range map[string]*Upstream{"medium": probe.medium, "high": probe.high} {
		if got := upstream.Count(); got != 0 {
			t.Errorf("%s upstream received %d requests after a classifier failure, want 0", name, got)
		}
	}
}

// TestTierAutoAdaptiveMissingPinIs409 keeps the fail-closed contract on every
// entry point: a tool continuation with no usable pin is exactly 409 and never
// a fresh classification, even when the adaptive policy is on.
func TestTierAutoAdaptiveMissingPinIs409(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		body     map[string]any
	}{
		{"chat completions", "/v1/chat/completions", auditTierChatToolContinuation(tierParentCombo, "start this task")},
		{"messages", "/v1/messages", auditTierMessagesToolContinuation("start this task")},
		{"responses", "/v1/responses", auditTierResponsesToolContinuation("start this task")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			probe := newTierProbe(t, tierReplyResponder("high"),
				map[string]any{taaPolicyKey: taaPolicyReclassify})
			res := probe.env.Post(t, tt.endpoint, tt.body)
			if res.Status != http.StatusConflict {
				t.Fatalf("status = %d, want exactly 409 (body: %s)", res.Status, truncate(res.Body))
			}
			envelope := auditTierDecodeError(t, res)
			code, _ := envelope.Error.Code.(string)
			if envelope.Error.Type != "tool_continuity_lost" || code != "tool_continuity_lost" {
				t.Errorf("error type/code = %q/%v, want tool_continuity_lost/tool_continuity_lost",
					envelope.Error.Type, envelope.Error.Code)
			}
			if got := probe.classifier.Count(); got != 0 {
				t.Errorf("classifier calls = %d, want 0: a missing pin must not reclassify", got)
			}
			requireNoAnswerCalls(t, probe)
		})
	}
}

// TestTierAutoAdaptiveNonPortableTranscriptStaysPinned collects the transcripts
// the narrow policy deliberately refuses. Each case keeps the opening pin and
// makes no second classifier call.
func TestTierAutoAdaptiveNonPortableTranscriptStaysPinned(t *testing.T) {
	t.Run("incomplete parallel tool results", func(t *testing.T) {
		classifier, classifierCalls := taaSequenceClassifier("high")
		probe := newTaaProbe(t, classifier, taaPolicyReclassify, map[string]http.HandlerFunc{
			"high": taaFirstToolReply(taaParallelToolReply),
		})
		session := WithHeader("X-Session-ID", "taa-partial-parallel")
		tools := mmTools()
		opening := probe.env.Post(t, "/v1/chat/completions", taaChatOpening("read both files", tools), session)
		if opening.Status != http.StatusOK {
			t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
		}
		requireTier(t, opening, "high", taaHighCombo, "classifier")
		assistant := taaAssistantMessage(t, opening, 2)

		next := probe.env.Post(t, "/v1/chat/completions",
			taaChatContinuation("read both files", tools, assistant,
				taaToolResult("call_taa_p1", "a.go contents")), session)
		if next.Status != http.StatusOK {
			t.Fatalf("continuation status = %d: %s", next.Status, truncate(next.Body))
		}
		requireTier(t, next, "high", taaHighCombo, "pinned-tool")
		if got := classifierCalls.Load(); got != 1 {
			t.Errorf("classifier calls = %d, want 1: an incomplete parallel batch is not a boundary", got)
		}
		if got := probe.high.Count(); got != 2 {
			t.Errorf("high upstream received %d requests, want opening plus pinned continuation", got)
		}
	})

	t.Run("opaque tool content", func(t *testing.T) {
		classifier, classifierCalls := taaSequenceClassifier("high")
		const callA = "call_taa_opaque"
		probe := newTaaProbe(t, classifier, taaPolicyReclassify, map[string]http.HandlerFunc{
			"high": taaFirstToolReply(taaToolReply(callA, `{"path":"main.go"}`)),
		})
		session := WithHeader("X-Session-ID", "taa-opaque-content")
		tools := mmTools()
		opening := probe.env.Post(t, "/v1/chat/completions", taaChatOpening("inspect the screenshot", tools), session)
		if opening.Status != http.StatusOK {
			t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
		}
		requireTier(t, opening, "high", taaHighCombo, "classifier")
		assistant := taaAssistantMessage(t, opening, 1)

		// An opaque, non-text tool block: not a media capability, so the
		// capability filter cannot turn this into a 400, but not replayable
		// text either, so the portable policy must keep the pin.
		opaque := map[string]any{"role": "tool", "tool_call_id": callA, "content": []any{
			map[string]any{"type": "opaque_blob", "data": "AAECAwQ="},
		}}
		next := probe.env.Post(t, "/v1/chat/completions",
			taaChatContinuation("inspect the screenshot", tools, assistant, opaque), session)
		if next.Status != http.StatusOK {
			t.Fatalf("continuation status = %d: %s", next.Status, truncate(next.Body))
		}
		requireTier(t, next, "high", taaHighCombo, "pinned-tool")
		if got := classifierCalls.Load(); got != 1 {
			t.Errorf("classifier calls = %d, want 1: opaque tool content is not portable", got)
		}
	})

	t.Run("responses full history stays pinned", func(t *testing.T) {
		probe := newTierProbe(t, tierReplyResponder("high"),
			map[string]any{taaPolicyKey: taaPolicyReclassify})
		const prompt = "Debug the race in main.go; read the file first"
		session := WithHeader("X-Session-ID", "taa-responses-pinned")
		opening := endpointBody("/v1/responses", tierParentCombo, prompt)
		opening["tools"] = []any{map[string]any{
			"type": "function", "name": "read_file",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
		}}
		res := probe.env.Post(t, "/v1/responses", opening, session)
		if res.Status != http.StatusOK {
			t.Fatalf("opening Responses turn status = %d: %s", res.Status, truncate(res.Body))
		}
		requireTier(t, res, "high", tierHighCombo, "classifier")

		continuation := map[string]any{"model": tierParentCombo, "stream": false, "tools": opening["tools"], "input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": prompt},
			}},
			map[string]any{"type": "function_call", "call_id": "call_taa_responses", "name": "read_file", "arguments": `{"path":"main.go"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_taa_responses", "output": "package main"},
		}}
		next := probe.env.Post(t, "/v1/responses", continuation, session)
		if next.Status != http.StatusOK {
			t.Fatalf("Responses continuation status = %d: %s", next.Status, truncate(next.Body))
		}
		requireTier(t, next, "high", tierHighCombo, "pinned-tool")
		if got := probe.classifier.Count(); got != 1 {
			t.Errorf("classifier calls = %d, want 1: Responses clients stay pinned in v1", got)
		}
	})

	t.Run("responses previous response id stays pinned or fails closed", func(t *testing.T) {
		probe := newTierProbe(t, tierReplyResponder("high"),
			map[string]any{taaPolicyKey: taaPolicyReclassify})
		const prompt = "Debug the race in main.go; read the file first"
		session := WithHeader("X-Session-ID", "taa-responses-prevref")
		opening := endpointBody("/v1/responses", tierParentCombo, prompt)
		opening["tools"] = []any{map[string]any{
			"type": "function", "name": "read_file",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
		}}
		res := probe.env.Post(t, "/v1/responses", opening, session)
		if res.Status != http.StatusOK {
			t.Fatalf("opening Responses turn status = %d: %s", res.Status, truncate(res.Body))
		}
		requireTier(t, res, "high", tierHighCombo, "classifier")
		var answer struct {
			ID string `json:"id"`
		}
		res.Decode(t, &answer)
		if answer.ID == "" {
			t.Fatalf("opening Responses turn has no id: %s", truncate(res.Body))
		}

		continuation := map[string]any{
			"model": tierParentCombo, "stream": false,
			"previous_response_id": answer.ID,
			"input": []any{map[string]any{
				"type": "function_call_output", "call_id": "call_taa_prevref", "output": "package main",
			}},
		}
		next := probe.env.Post(t, "/v1/responses", continuation, session)
		switch next.Status {
		case http.StatusOK:
			requireHeader(t, next, "X-9Router-Tier", "high")
			requireHeader(t, next, "X-9Router-Tier-Combo", tierHighCombo)
		case http.StatusConflict:
			envelope := auditTierDecodeError(t, next)
			code, _ := envelope.Error.Code.(string)
			if envelope.Error.Type != "tool_continuity_lost" || code != "tool_continuity_lost" {
				t.Errorf("409 error type/code = %q/%v, want tool_continuity_lost/tool_continuity_lost",
					envelope.Error.Type, envelope.Error.Code)
			}
		default:
			t.Errorf("previous_response_id continuation status = %d, want same high route or explicit 409: %s",
				next.Status, truncate(next.Body))
		}
		if got := probe.classifier.Count(); got != 1 {
			t.Errorf("classifier calls = %d, want 1: a native reference is never reclassified", got)
		}
	})

	t.Run("messages client with openai wire source stays pinned", func(t *testing.T) {
		classifier, classifierCalls := taaSequenceClassifier("low")
		const callA = "call_taa_messages"
		probe := newTaaProbe(t, classifier, taaPolicyReclassify, map[string]http.HandlerFunc{
			"low": taaFirstToolReply(taaToolReply(callA, `{"path":"main.go"}`)),
		})
		session := WithHeader("X-Session-ID", "taa-messages-cross-wire")
		const prompt = "Debug the race in main.go; read the file first"
		opening := map[string]any{"model": taaParentCombo, "max_tokens": 64, "stream": false,
			"messages": []any{map[string]any{"role": "user", "content": prompt}}}
		if res := probe.env.Post(t, "/v1/messages", opening, session); res.Status != http.StatusOK {
			t.Fatalf("opening Messages turn status = %d: %s", res.Status, truncate(res.Body))
		}
		continuation := map[string]any{"model": taaParentCombo, "max_tokens": 64, "stream": false,
			"messages": []any{
				map[string]any{"role": "user", "content": prompt},
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "tool_use", "id": "toolu_taa_cross", "name": "read_file", "input": map[string]any{"path": "main.go"}},
				}},
				map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "toolu_taa_cross", "content": "package main"},
				}},
			}}
		next := probe.env.Post(t, "/v1/messages", continuation, session)
		if next.Status != http.StatusOK {
			t.Fatalf("Messages continuation status = %d: %s", next.Status, truncate(next.Body))
		}
		requireTier(t, next, "low", taaLowCombo, "pinned-tool")
		if got := classifierCalls.Load(); got != 1 {
			t.Errorf("classifier calls = %d, want 1: a cross-wire pair is not portable", got)
		}
	})
}

// TestTierAutoAdaptiveAuthRefusalIsTerminal: a reclassified destination the key
// may not call is a 403 permission decision. It must not fall back to the old
// pin or to another tier.
func TestTierAutoAdaptiveAuthRefusalIsTerminal(t *testing.T) {
	const (
		prompt = "Debug the race in main.go; read the file first"
		callA  = "call_taa_auth"
	)
	classifier, classifierCalls := taaSequenceClassifier("low", "high")
	probe := newTaaProbe(t, classifier, taaPolicyReclassify, map[string]http.HandlerFunc{
		"low": taaFirstToolReply(taaToolReply(callA, `{"path":"main.go"}`)),
	})
	if err := probe.env.Repo.SetAllowedModels(seededKeyID(t, probe.env),
		[]string{taaParentCombo, taaClassifierModel, taaLowCombo, taaLowModel}); err != nil {
		t.Fatalf("SetAllowedModels: %v", err)
	}
	session := WithHeader("X-Session-ID", "taa-auth-terminal")
	tools := mmTools()
	opening := probe.env.Post(t, "/v1/chat/completions", taaChatOpening(prompt, tools), session)
	if opening.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
	}
	requireTier(t, opening, "low", taaLowCombo, "classifier")
	assistant := taaAssistantMessage(t, opening, 1)

	next := probe.env.Post(t, "/v1/chat/completions",
		taaChatContinuation(prompt, tools, assistant, taaToolResult(callA, "package main")), session)
	if next.Status != http.StatusForbidden {
		t.Fatalf("continuation status = %d, want 403 (body: %s)", next.Status, truncate(next.Body))
	}
	if got := classifierCalls.Load(); got != 2 {
		t.Errorf("classifier calls = %d, want opening plus adaptive attempt", got)
	}
	if got := probe.low.Count(); got != 1 {
		t.Errorf("low upstream received %d requests, want only the opening turn", got)
	}
	if got := probe.high.Count(); got != 0 {
		t.Errorf("high upstream received %d requests under an access denial, want 0", got)
	}
}

// TestTierAutoAdaptiveBudgetRefusalIsTerminal: once the caller's hard budget is
// exhausted, the continuation is refused with a budget status and never
// dispatched to a tier. The classifier count is deliberately not asserted: the
// admission middleware may refuse before or after the classifier runs, and
// both are terminal.
func TestTierAutoAdaptiveBudgetRefusalIsTerminal(t *testing.T) {
	const (
		prompt = "Debug the race in main.go; read the file first"
		callA  = "call_taa_budget"
	)
	classifier, _ := taaSequenceClassifier("low", "high")
	probe := newTaaProbe(t, classifier, taaPolicyReclassify, map[string]http.HandlerFunc{
		"low": taaFirstToolReply(taaToolReply(callA, `{"path":"main.go"}`)),
	})
	session := WithHeader("X-Session-ID", "taa-budget-terminal")
	tools := mmTools()
	opening := probe.env.Post(t, "/v1/chat/completions", taaChatOpening(prompt, tools), session)
	if opening.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d: %s", opening.Status, truncate(opening.Body))
	}
	requireTier(t, opening, "low", taaLowCombo, "classifier")
	assistant := taaAssistantMessage(t, opening, 1)

	if err := probe.env.Repo.SetApiKeyPeriodBudget(seededKeyID(t, probe.env), 0, 1, "monthly", 0, true); err != nil {
		t.Fatalf("SetApiKeyPeriodBudget: %v", err)
	}
	// The API key is cached for a few seconds after the opening request (both
	// the policy cache and the verification cache), so a continuation would
	// authenticate with the pre-budget copy and the whole ceiling would be
	// invisible. Invalidate exactly as a dashboard mutation does, otherwise
	// this test passes for the wrong reason.
	middleware.InvalidateApiKeyCache()
	keikey.DefaultAuthCache().InvalidateByID(seededKeyID(t, probe.env))
	next := probe.env.Post(t, "/v1/chat/completions",
		taaChatContinuation(prompt, tools, assistant, taaToolResult(callA, "package main")), session)
	if next.Status != http.StatusPaymentRequired && next.Status != http.StatusTooManyRequests {
		t.Fatalf("continuation status = %d, want a terminal budget refusal (402/429): %s",
			next.Status, truncate(next.Body))
	}
	if got := probe.high.Count(); got != 0 {
		t.Errorf("high upstream received %d requests after a budget refusal, want 0", got)
	}
	if got := probe.medium.Count(); got != 0 {
		t.Errorf("medium upstream received %d requests after a budget refusal, want 0", got)
	}
}
