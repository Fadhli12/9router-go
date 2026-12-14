//go:build integration

package integration

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// Selective fallback (tierSelectiveFallback="compatible-only") is an opt-in
// narrowing of the adaptive tool-boundary continuation. It applies ONLY to the
// destination child the classifier selected and to connection rotation inside
// that child's pool:
//
//   - an incompatible destination seat is dropped from the child pool instead
//     of rejecting the whole child; when no seat survives, the pin is kept;
//   - an actual connection that cannot replay the turn is skipped before it is
//     forwarded, so rotation never lands on it;
//   - the selected child's own strategy and call budget still govern the turn;
//   - it never turns a pinned-source failure into a switch to another child;
//   - it never loosens the existing source authorization (canonical reasoning
//     from an unapproved emitter stays a terminal 403).
//
// The policy is configured as ordinary JSON, so this file compiles on a base
// tree that does not know the key: the unknown setting is dropped and the
// strict pin answers, which is exactly what the fail-old assertions invert.
const (
	tsfParentCombo = "tsf-tier-parent"
	tsfLowCombo    = "tsf-tier-low"
	tsfHighCombo   = "tsf-tier-high"

	tsfClassifierModel = "groq/llama-3.3-70b-versatile"
	tsfLowModel        = "deepseek/deepseek-chat"
	tsfSafeModel       = "minimax/MiniMax-M3"
	tsfUnsafeModel     = "anthropic/claude-sonnet-4-20250514"

	tsfPolicyKey            = "tierSelectiveFallback"
	tsfPolicyCompatibleOnly = "compatible-only"

	tsfCallID = "call_tsf_read"
	tsfPrompt = "Debug the race in main.go; read the file first"
	tsfReason = "TSF_SYNTHETIC_REASONING"
)

// tsfOptions configures one selective-fallback deployment. extra runs before
// the combos are written, so a case owns exactly the destination connections it
// needs; the shared safe/unsafe upstreams are handed to it rather than reached
// through the not-yet-assigned probe.
type tsfOptions struct {
	classifier   http.HandlerFunc
	low          http.HandlerFunc
	highModels   []string
	highStrategy map[string]any
	overrides    map[string]any
	extra        func(t *testing.T, env *Env, safe, unsafe *Upstream)
}

type tsfProbe struct {
	env        *Env
	classifier *Upstream
	low        *Upstream
	safe       *Upstream
	unsafe     *Upstream
	session    RequestOpt
}

func newTsfProbe(t *testing.T, opts tsfOptions) *tsfProbe {
	t.Helper()
	env := newEnv(t)
	lowReply := opts.low
	if lowReply == nil {
		// The opening turn must produce a real tool call; the continuation is
		// then a plain answer on the pinned path.
		lowReply = taaFirstToolReply(taaToolReply(tsfCallID, `{"path":"main.go"}`))
	}
	probe := &tsfProbe{
		env:        env,
		classifier: env.NewUpstream(t, opts.classifier),
		low:        env.NewUpstream(t, lowReply),
		safe:       env.NewUpstream(t, chatCompletionResponder()),
		unsafe:     env.NewUpstream(t, chatCompletionResponder()),
	}
	env.AddConnection(t, "conn-tsf-classifier", "groq", "TSF Classifier", probe.classifier, "sk-tsf-classifier")
	env.AddConnection(t, "conn-tsf-low", "deepseek", "TSF Low", probe.low, "sk-tsf-low")
	if opts.extra != nil {
		opts.extra(t, env, probe.safe, probe.unsafe)
	}

	highModels := opts.highModels
	if len(highModels) == 0 {
		highModels = []string{tsfSafeModel}
	}
	env.AddCombo(t, "combo-tsf-parent", tsfParentCombo, append([]string{tsfLowModel}, highModels...))
	env.AddCombo(t, "combo-tsf-low", tsfLowCombo, []string{tsfLowModel})
	env.AddCombo(t, "combo-tsf-high", tsfHighCombo, highModels)

	parent := map[string]any{
		"strategy":               "tier-auto",
		"tierClassifierModel":    tsfClassifierModel,
		"tierFallback":           "low",
		"tierContinuationPolicy": "reclassify-portable",
		"tierChildren":           map[string]any{"low": tsfLowCombo, "high": tsfHighCombo},
		tsfPolicyKey:             tsfPolicyCompatibleOnly,
	}
	for key, value := range opts.overrides {
		parent[key] = value
	}
	highStrategy := map[string]any{"strategy": "fallback"}
	for key, value := range opts.highStrategy {
		highStrategy[key] = value
	}
	if err := env.Repo.UpdateSettingsRaw(map[string]any{
		"comboStrategies": map[string]any{
			tsfParentCombo: parent,
			tsfLowCombo:    map[string]any{"strategy": "fallback"},
			tsfHighCombo:   highStrategy,
		},
	}); err != nil {
		t.Fatalf("seed tsf tier settings: %v", err)
	}
	probe.session = WithHeader("X-Session-ID", "tsf-"+strings.NewReplacer("/", "-", " ", "-").Replace(t.Name()))
	return probe
}

func tsfOpening(prompt string, tools []any) map[string]any {
	return map[string]any{
		"model": tsfParentCombo, "stream": false, "tools": tools,
		"messages": []any{map[string]any{"role": "user", "content": prompt}},
	}
}

func tsfContinuation(prompt string, tools []any, history ...any) map[string]any {
	messages := []any{map[string]any{"role": "user", "content": prompt}}
	messages = append(messages, history...)
	return map[string]any{"model": tsfParentCombo, "stream": false, "tools": tools, "messages": messages}
}

// open sends the fresh turn and returns the assistant tool-call message the
// continuation echoes back. The opening is always the low child, so a later
// high header is the selective switch and not the classifier's first choice.
func (p *tsfProbe) open(t *testing.T, tools []any) map[string]any {
	t.Helper()
	res := p.env.Post(t, "/v1/chat/completions", tsfOpening(tsfPrompt, tools), p.session)
	if res.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d: %s", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "low", tsfLowCombo, "classifier")
	return taaAssistantMessage(t, res, 1)
}

func (p *tsfProbe) continueTurn(t *testing.T, tools []any, history ...any) *Result {
	t.Helper()
	return p.env.Post(t, "/v1/chat/completions", tsfContinuation(tsfPrompt, tools, history...), p.session)
}

func tsfRequireCount(t *testing.T, name string, up *Upstream, want int) {
	t.Helper()
	if got := up.Count(); got != want {
		t.Errorf("%s upstream received %d requests, want %d (models %v)", name, got, want, servedModels(up))
	}
}

// TestTierAutoSelectiveFallbackMixedChildServesCompatibleUpstream is the primary
// contract. The old behavior rejects the WHOLE destination child because one
// seat is Messages-wire, so the continuation stays pinned to low and the safe
// upstream is never called. Selective fallback drops only the incompatible
// seat and serves the safe Chat upstream.
func TestTierAutoSelectiveFallbackMixedChildServesCompatibleUpstream(t *testing.T) {
	classifier, _ := taaSequenceClassifier("low", "high")
	probe := newTsfProbe(t, tsfOptions{
		classifier: classifier,
		highModels: []string{tsfSafeModel, tsfUnsafeModel},
		extra: func(t *testing.T, env *Env, safe, unsafe *Upstream) {
			env.AddConnectionWithPriority(t, "conn-tsf-safe", "minimax", "TSF Safe", safe, "sk-tsf-safe", 1)
			env.AddConnectionWithPriority(t, "conn-tsf-unsafe", "anthropic", "TSF Unsafe", unsafe, "sk-tsf-unsafe", 2)
		},
	})
	tools := mmTools()
	assistant := probe.open(t, tools)

	res := probe.continueTurn(t, tools, assistant, taaToolResult(tsfCallID, "package main"))
	if res.Status != http.StatusOK {
		t.Fatalf("continuation status = %d, want 200: %s", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", tsfHighCombo, "adaptive-tool-boundary")
	tsfRequireCount(t, "safe", probe.safe, 1)
	tsfRequireCount(t, "unsafe", probe.unsafe, 0)
	tsfRequireCount(t, "low", probe.low, 1)
}

// TestTierAutoSelectiveFallbackAllIncompatibleKeepsPin is the zero-eligible
// guard: when every destination seat is incompatible, the pin is kept. It
// passes on the base tree too and is a limitation guard, not new-feature proof.
func TestTierAutoSelectiveFallbackAllIncompatibleKeepsPin(t *testing.T) {
	classifier, _ := taaSequenceClassifier("low", "high")
	probe := newTsfProbe(t, tsfOptions{
		classifier: classifier,
		highModels: []string{tsfUnsafeModel},
		extra: func(t *testing.T, env *Env, _, unsafe *Upstream) {
			env.AddConnectionWithPriority(t, "conn-tsf-unsafe", "anthropic", "TSF Unsafe", unsafe, "sk-tsf-unsafe", 1)
		},
	})
	tools := mmTools()
	assistant := probe.open(t, tools)

	res := probe.continueTurn(t, tools, assistant, taaToolResult(tsfCallID, "package main"))
	if res.Status != http.StatusOK {
		t.Fatalf("continuation status = %d, want the pinned answer: %s", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "low", tsfLowCombo, "pinned-tool")
	tsfRequireCount(t, "unsafe", probe.unsafe, 0)
	tsfRequireCount(t, "low", probe.low, 2)
}

// TestTierAutoSelectiveFallbackRotatesToApprovedConnection proves the two
// filters together: the wire-incompatible C seat is dropped from the selected
// child, then the approved A connection fails and rotation reaches approved B.
// On the base tree the whole child is rejected and the turn never reaches high.
func TestTierAutoSelectiveFallbackRotatesToApprovedConnection(t *testing.T) {
	var a, b *Upstream
	classifier, _ := taaSequenceClassifier("low", "high")
	probe := newTsfProbe(t, tsfOptions{
		classifier: classifier,
		highModels: []string{tsfSafeModel, tsfUnsafeModel},
		extra: func(t *testing.T, env *Env, _, unsafe *Upstream) {
			a = env.NewUpstream(t, JSONResponder(http.StatusTooManyRequests,
				`{"error":{"message":"rate limited for this member","type":"rate_limit_error"}}`))
			b = env.NewUpstream(t, chatCompletionResponder())
			env.AddConnectionWithPriority(t, "conn-tsf-a", "minimax", "TSF A", a, "sk-tsf-a", 1)
			env.AddConnectionWithPriority(t, "conn-tsf-b", "minimax", "TSF B", b, "sk-tsf-b", 3)
			env.AddConnectionWithPriority(t, "conn-tsf-unsafe", "anthropic", "TSF Unsafe", unsafe, "sk-tsf-unsafe", 2)
		},
	})
	tools := mmTools()
	assistant := probe.open(t, tools)

	res := probe.continueTurn(t, tools, assistant, taaToolResult(tsfCallID, "package main"))
	if res.Status != http.StatusOK {
		t.Fatalf("continuation status = %d, want 200: %s", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", tsfHighCombo, "adaptive-tool-boundary")
	tsfRequireCount(t, "approved A", a, 1)
	tsfRequireCount(t, "unsafe C", probe.unsafe, 0)
	tsfRequireCount(t, "approved B", b, 1)
}

// TestTierAutoSelectiveFallbackReasoningPairScopesCanonicalHistory is the
// canonical half: C is wire-compatible but was never approved for this model,
// so the reasoning-pair check must skip it. A plain continuation does not run
// that check (C would stay eligible), which is why this case carries
// reasoning_content and arms the existing replay allowlist.
func TestTierAutoSelectiveFallbackReasoningPairScopesCanonicalHistory(t *testing.T) {
	var a, b, c *Upstream
	classifier, _ := taaSequenceClassifier("low", "high")
	probe := newTsfProbe(t, tsfOptions{
		classifier: classifier,
		highModels: []string{tsfSafeModel},
		overrides: map[string]any{
			"tierPlaintextReasoningReplay":      "openai-reasoning-content",
			"tierPlaintextReasoningConnections": []any{"conn-tsf-low", "conn-tsf-a", "conn-tsf-b"},
			"tierPlaintextReasoningModels": map[string]any{
				"conn-tsf-low": []any{"deepseek-chat"},
				"conn-tsf-a":   []any{"MiniMax-M3"},
				"conn-tsf-b":   []any{"MiniMax-M3"},
			},
		},
		extra: func(t *testing.T, env *Env, _, _ *Upstream) {
			a = env.NewUpstream(t, JSONResponder(http.StatusTooManyRequests,
				`{"error":{"message":"rate limited for this member","type":"rate_limit_error"}}`))
			c = env.NewUpstream(t, chatCompletionResponder())
			b = env.NewUpstream(t, chatCompletionResponder())
			env.AddConnectionWithPriority(t, "conn-tsf-a", "minimax", "TSF A", a, "sk-tsf-a", 1)
			env.AddConnectionWithPriority(t, "conn-tsf-c", "minimax", "TSF C", c, "sk-tsf-c", 2)
			env.AddConnectionWithPriority(t, "conn-tsf-b", "minimax", "TSF B", b, "sk-tsf-b", 3)
		},
	})
	tools := mmTools()
	assistant := probe.open(t, tools)
	assistant["reasoning_content"] = tsfReason

	res := probe.continueTurn(t, tools, assistant, taaToolResult(tsfCallID, "package main"))
	if res.Status != http.StatusOK {
		t.Fatalf("continuation status = %d, want 200: %s", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", tsfHighCombo, "adaptive-tool-boundary")
	tsfRequireCount(t, "approved A", a, 1)
	tsfRequireCount(t, "unapproved C", c, 0)
	tsfRequireCount(t, "approved B", b, 1)
}

// TestTierAutoSelectiveFallbackKeepsSelectedChildBudget guards that a switch
// does not bypass the destination child's own call budget: one turn may serve,
// the next is the child's 429 quota refusal and no second upstream call. The
// destination is fully compatible, so this passes under strict policy too; it
// is a guard on the selective path, not fail-old proof.
func TestTierAutoSelectiveFallbackKeepsSelectedChildBudget(t *testing.T) {
	classifier, _ := taaSequenceClassifier("low", "high")
	probe := newTsfProbe(t, tsfOptions{
		classifier:   classifier,
		highModels:   []string{tsfSafeModel},
		highStrategy: map[string]any{"budgetCalls": 1},
		extra: func(t *testing.T, env *Env, safe, _ *Upstream) {
			env.AddConnectionWithPriority(t, "conn-tsf-safe", "minimax", "TSF Safe", safe, "sk-tsf-safe", 1)
		},
	})
	tools := mmTools()
	assistant := probe.open(t, tools)

	first := probe.continueTurn(t, tools, assistant, taaToolResult(tsfCallID, "package main"))
	if first.Status != http.StatusOK {
		t.Fatalf("first continuation status = %d, want 200: %s", first.Status, truncate(first.Body))
	}
	requireTier(t, first, "high", tsfHighCombo, "adaptive-tool-boundary")
	tsfRequireCount(t, "safe", probe.safe, 1)

	second := probe.continueTurn(t, tools, assistant, taaToolResult(tsfCallID, "package main"))
	if second.Status != http.StatusTooManyRequests {
		t.Fatalf("second continuation status = %d, want the child's 429 budget refusal: %s",
			second.Status, truncate(second.Body))
	}
	if msg := second.ErrorMessage(t); !strings.Contains(msg, "budget") {
		t.Errorf("error message = %q, want it to name the exhausted child budget", msg)
	}
	tsfRequireCount(t, "safe", probe.safe, 1)
}

// TestTierAutoSelectiveFallbackPinnedSourceFailureStaysPinned is the
// no-forced-fallback guard: an operational classifier failure keeps the pin,
// and a pinned emitter that then fails must NOT spill into another child. The
// known safe upstream stays at zero.
func TestTierAutoSelectiveFallbackPinnedSourceFailureStaysPinned(t *testing.T) {
	var lowCalls atomic.Int32
	low := func(w http.ResponseWriter, r *http.Request) {
		if lowCalls.Add(1) == 1 {
			JSONResponder(http.StatusOK, taaToolReply(tsfCallID, `{"path":"main.go"}`))(w, r)
			return
		}
		JSONResponder(http.StatusInternalServerError, `{"error":{"message":"pinned source down"}}`)(w, r)
	}
	classifier, _ := taaFailingClassifier(2, "low", "high")
	probe := newTsfProbe(t, tsfOptions{
		classifier: classifier,
		low:        low,
		highModels: []string{tsfSafeModel},
		extra: func(t *testing.T, env *Env, safe, _ *Upstream) {
			env.AddConnectionWithPriority(t, "conn-tsf-safe", "minimax", "TSF Safe", safe, "sk-tsf-safe", 1)
		},
	})
	tools := mmTools()
	assistant := probe.open(t, tools)

	res := probe.continueTurn(t, tools, assistant, taaToolResult(tsfCallID, "package main"))
	if res.Status < 400 {
		t.Fatalf("continuation status = %d, want the pinned source's failure: %s", res.Status, truncate(res.Body))
	}
	tsfRequireCount(t, "safe", probe.safe, 0)
	tsfRequireCount(t, "low", probe.low, 2)
}

// TestTierAutoSelectiveFallbackSourceReasoningRefusalIsTerminal pins that the
// new destination filter does not loosen the existing source authorization: a
// canonical reasoning replay from an unapproved emitter is 403, with no second
// classifier call and no destination attempt.
func TestTierAutoSelectiveFallbackSourceReasoningRefusalIsTerminal(t *testing.T) {
	classifier, classifierCalls := taaSequenceClassifier("low", "high")
	probe := newTsfProbe(t, tsfOptions{
		classifier: classifier,
		highModels: []string{tsfSafeModel},
		overrides: map[string]any{
			"tierPlaintextReasoningReplay":      "openai-reasoning-content",
			"tierPlaintextReasoningConnections": []any{"conn-tsf-safe"},
			"tierPlaintextReasoningModels":      map[string]any{"conn-tsf-safe": []any{"MiniMax-M3"}},
		},
		extra: func(t *testing.T, env *Env, safe, _ *Upstream) {
			env.AddConnectionWithPriority(t, "conn-tsf-safe", "minimax", "TSF Safe", safe, "sk-tsf-safe", 1)
		},
	})
	tools := mmTools()
	assistant := probe.open(t, tools)
	assistant["reasoning_content"] = tsfReason

	res := probe.continueTurn(t, tools, assistant, taaToolResult(tsfCallID, "package main"))
	if res.Status != http.StatusForbidden {
		t.Fatalf("continuation status = %d, want 403: %s", res.Status, truncate(res.Body))
	}
	if got := classifierCalls.Load(); got != 1 {
		t.Errorf("classifier calls = %d, want 1: the source refusal precedes classification", got)
	}
	tsfRequireCount(t, "safe", probe.safe, 0)
}

// TestTierAutoSelectiveFallbackResponsesClientStaysPinned is the explicit
// Responses limitation: the policy filters a destination child, it does not
// add a handoff for a Responses client. The continuation stays on the pin.
func TestTierAutoSelectiveFallbackResponsesClientStaysPinned(t *testing.T) {
	probe := newTierProbe(t, tierReplyResponder("low"),
		map[string]any{tsfPolicyKey: tsfPolicyCompatibleOnly})
	session := WithHeader("X-Session-ID", "tsf-responses-pinned")
	tools := []any{map[string]any{
		"type": "function", "name": "read_file",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
	}}
	opening := endpointBody("/v1/responses", tierParentCombo, tsfPrompt)
	opening["tools"] = tools
	if res := probe.env.Post(t, "/v1/responses", opening, session); res.Status != http.StatusOK {
		t.Fatalf("opening Responses turn status = %d: %s", res.Status, truncate(res.Body))
	}
	continuation := map[string]any{"model": tierParentCombo, "stream": false, "tools": tools, "input": []any{
		map[string]any{"type": "message", "role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": tsfPrompt},
		}},
		map[string]any{"type": "function_call", "call_id": "call_tsf_responses", "name": "read_file", "arguments": `{"path":"main.go"}`},
		map[string]any{"type": "function_call_output", "call_id": "call_tsf_responses", "output": "package main"},
	}}
	res := probe.env.Post(t, "/v1/responses", continuation, session)
	if res.Status != http.StatusOK {
		t.Fatalf("Responses continuation status = %d: %s", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "low", tierLowCombo, "pinned-tool")
	if got := probe.classifier.Count(); got != 1 {
		t.Errorf("classifier calls = %d, want 1: a Responses client is never reclassified", got)
	}
	for name, upstream := range map[string]*Upstream{
		"medium": probe.medium, "high": probe.high, "research": probe.research,
	} {
		tsfRequireCount(t, name, upstream, 0)
	}
}
