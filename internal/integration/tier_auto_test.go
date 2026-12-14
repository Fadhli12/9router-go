//go:build integration

package integration

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	json "encoding/json/v2"
)

// tierProbe is one tier-auto deployment with a fake classifier and one fake
// upstream per tier. Every provider call is intercepted; nothing reaches the
// network. The classifier is an ordinary model on its own connection, so the
// production forwarding path builds the classifier request and the fake
// upstream can assert its system prompt and token bound.
type tierProbe struct {
	env        *Env
	classifier *Upstream
	low        *Upstream
	medium     *Upstream
	high       *Upstream
	research   *Upstream
}

const (
	tierParentCombo = "tier-parent"
	tierLowCombo    = "tier-low"
	tierMediumCombo = "tier-medium"
	tierHighCombo   = "tier-high"
	tierResearch    = "tier-research"

	tierClassifierModel = "groq/llama-3.3-70b-versatile"
	tierLowModelA       = "deepseek/deepseek-chat"
	tierLowModelB       = "deepseek/deepseek-reasoner"
	tierMediumModel     = "openrouter/meta-llama/llama-3.3-70b-instruct"
	tierHighModel       = "together/meta-llama/Llama-3.3-70B-Instruct-Turbo"
	tierResearchModel   = "xai/grok-4.5"
)

// tierReplyResponder answers every classifier call with one tier label in the
// OpenAI chat shape production parses.
func tierReplyResponder(label string) http.HandlerFunc {
	return JSONResponder(http.StatusOK, `{"choices":[{"message":{"content":"`+label+`"}}]}`)
}

// tierStatusResponder makes the classifier fail with an upstream status.
func tierStatusResponder(status int) http.HandlerFunc {
	return JSONResponder(status, `{"error":{"message":"classifier unavailable"}}`)
}

// tierRawResponder returns an arbitrary classifier body, for the replies whose
// point is the envelope or the exact wording rather than a clean label.
func tierRawResponder(body string) http.HandlerFunc {
	return JSONResponder(http.StatusOK, body)
}

// tierReplyWithUsage is a classifier answer carrying canonical usage, so the
// accounting path reads a real total_tokens instead of the capture estimate.
func tierReplyWithUsage(label string, totalTokens int) http.HandlerFunc {
	return tierRawResponder(fmt.Sprintf(
		`{"choices":[{"message":{"content":%q}}],"usage":{"total_tokens":%d}}`,
		label, totalTokens))
}

// newTierProbe seeds the tier tree and the settings row that opts the parent
// combo into tier-auto. Child combo strategies come from the settings map, the
// same path production reads.
func newTierProbe(t *testing.T, classifier http.HandlerFunc, overrides ...map[string]any) *tierProbe {
	t.Helper()
	return newTierProbeWithResponders(t, classifier, nil, overrides...)
}

// newTierProbeWithResponders is newTierProbe with per-tier upstream handlers,
// for the streaming and exhaustion cases. A missing entry keeps the canned
// non-streaming completion.
func newTierProbeWithResponders(t *testing.T, classifier http.HandlerFunc, responders map[string]http.HandlerFunc, overrides ...map[string]any) *tierProbe {
	t.Helper()
	env := newEnv(t)
	respond := func(name string) http.HandlerFunc {
		if handler, ok := responders[name]; ok {
			return handler
		}
		return chatCompletionResponder()
	}
	probe := &tierProbe{
		env:        env,
		classifier: env.NewUpstream(t, classifier),
		low:        env.NewUpstream(t, respond("low")),
		medium:     env.NewUpstream(t, respond("medium")),
		high:       env.NewUpstream(t, respond("high")),
		research:   env.NewUpstream(t, respond("research")),
	}
	env.AddConnection(t, "conn-classifier", "groq", "Tier Classifier", probe.classifier, "sk-classifier")
	env.AddConnection(t, "conn-low", "deepseek", "Tier Low", probe.low, "sk-low")
	env.AddConnection(t, "conn-medium", "openrouter", "Tier Medium", probe.medium, "sk-medium")
	env.AddConnection(t, "conn-high", "together", "Tier High", probe.high, "sk-high")
	env.AddConnection(t, "conn-research", "xai", "Tier Research", probe.research, "sk-research")

	// The parent's own pool deliberately carries every tier: a selector that
	// flattened it would serve a research member on a low turn, which the
	// assertions below would catch.
	env.AddCombo(t, "combo-parent", tierParentCombo, []string{
		tierLowModelA, tierMediumModel, tierHighModel, tierResearchModel,
	})
	env.AddCombo(t, "combo-low", tierLowCombo, []string{tierLowModelA, tierLowModelB})
	env.AddCombo(t, "combo-medium", tierMediumCombo, []string{tierMediumModel})
	env.AddCombo(t, "combo-high", tierHighCombo, []string{tierHighModel})
	env.AddCombo(t, "combo-research", tierResearch, []string{tierResearchModel})

	parentStrategy := map[string]any{
		"strategy":            "tier-auto",
		"tierClassifierModel": tierClassifierModel,
		"tierFallback":        "medium",
		"tierChildren": map[string]any{
			"low":      tierLowCombo,
			"medium":   tierMediumCombo,
			"high":     tierHighCombo,
			"research": tierResearch,
		},
	}
	for _, override := range overrides {
		for key, value := range override {
			parentStrategy[key] = value
		}
	}
	if err := env.Repo.UpdateSettingsRaw(map[string]any{
		"comboStrategies": map[string]any{
			tierParentCombo: parentStrategy,
			// round-robin with the smallest sticky window: two identical turns
			// must visibly rotate inside the chosen child.
			tierLowCombo:    map[string]any{"strategy": "round-robin", "stickyLimit": 1},
			tierMediumCombo: map[string]any{"strategy": "fallback"},
			tierHighCombo:   map[string]any{"strategy": "fallback"},
			tierResearch:    map[string]any{"strategy": "fallback"},
		},
	}); err != nil {
		t.Fatalf("seed tier settings: %v", err)
	}
	return probe
}

// endpointBody builds the smallest valid request for each of the three entry
// points tier-auto is wired into.
func endpointBody(endpoint, model, prompt string) map[string]any {
	switch endpoint {
	case "/v1/messages":
		return map[string]any{
			"model":      model,
			"max_tokens": 64,
			"stream":     false,
			"messages": []any{
				map[string]any{"role": "user", "content": prompt},
			},
		}
	case "/v1/responses":
		return map[string]any{"model": model, "stream": false, "input": prompt}
	default:
		return map[string]any{
			"model":  model,
			"stream": false,
			"messages": []any{
				map[string]any{"role": "user", "content": prompt},
			},
		}
	}
}

// servedModels reports the "model" field of every request an upstream saw.
func servedModels(u *Upstream) []string {
	var out []string
	for _, req := range u.Requests() {
		var payload struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(req.Body, &payload); err == nil && payload.Model != "" {
			out = append(out, payload.Model)
		}
	}
	return out
}

// doRaw sends one authenticated request without the harness's t.Fatalf, so it
// can be called from a goroutine. The caller owns the context and decides how a
// transport error is reported.
func (p *tierProbe) doRaw(ctx context.Context, path string, body any) (*Result, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode request body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.env.BaseURL+path, bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.env.APIKey)
	resp, err := p.env.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}
	return &Result{Status: resp.StatusCode, Header: resp.Header, Body: raw}, nil
}

// answerUpstreams is every upstream that can serve a final answer, keyed by
// tier. The classifier is deliberately excluded: it is expected to be called.
func (p *tierProbe) answerUpstreams() map[string]*Upstream {
	return map[string]*Upstream{
		"low": p.low, "medium": p.medium, "high": p.high, "research": p.research,
	}
}

// requireNoAnswerCalls fails when any tier upstream received a request.
func requireNoAnswerCalls(t *testing.T, p *tierProbe) {
	t.Helper()
	for name, upstream := range p.answerUpstreams() {
		if got := upstream.Count(); got != 0 {
			t.Errorf("%s upstream received %d requests, want 0 (models %v)", name, got, servedModels(upstream))
		}
	}
}

// requireHeader fails when a routing header is not exactly want.
func requireHeader(t *testing.T, res *Result, name, want string) {
	t.Helper()
	if got := res.Header.Get(name); got != want {
		t.Fatalf("%s = %q, want %q (status %d, body %s)", name, got, want, res.Status, truncate(res.Body))
	}
}

// requireTier pins the tier decision headers.
func requireTier(t *testing.T, res *Result, tier, child, reason string) {
	t.Helper()
	requireHeader(t, res, "X-9Router-Tier", tier)
	requireHeader(t, res, "X-9Router-Tier-Combo", child)
	requireHeader(t, res, "X-9Router-Tier-Reason", reason)
}

// requireClassifierRequest asserts the outbound classifier envelope: the
// routing system prompt, the bounded user context and the 32-token ceiling.
func requireClassifierRequest(t *testing.T, probe *tierProbe, wants ...string) {
	t.Helper()
	last := probe.classifier.Last(t)
	var payload struct {
		Model     string `json:"model"`
		MaxTokens int    `json:"max_tokens"`
		Messages  []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(last.Body, &payload); err != nil {
		t.Fatalf("decode classifier request: %v (body %s)", err, truncate(last.Body))
	}
	if payload.MaxTokens != 32 {
		t.Errorf("classifier max_tokens = %d, want 32", payload.MaxTokens)
	}
	if len(payload.Messages) < 2 {
		t.Fatalf("classifier messages = %d, want system + user", len(payload.Messages))
	}
	if payload.Messages[0].Role != "system" || !strings.Contains(payload.Messages[0].Content, "routing classifier") {
		t.Errorf("classifier system message = %q, want the routing classifier prompt", truncate([]byte(payload.Messages[0].Content)))
	}
	if payload.Messages[1].Role != "user" {
		t.Errorf("classifier context role = %q, want user", payload.Messages[1].Role)
	}
	for _, want := range wants {
		if !strings.Contains(payload.Messages[1].Content, want) {
			t.Errorf("classifier context %q lacks %q", truncate([]byte(payload.Messages[1].Content)), want)
		}
	}
}

// TestTierAutoRoutesChosenChildOnEveryEndpoint is the production contract for
// all three entry points: the classifier decides, exactly one child serves, and
// the tier headers name it. A 200 alone would pass even if the parent pool had
// been flattened, so each assertion is against the child that received traffic.
func TestTierAutoRoutesChosenChildOnEveryEndpoint(t *testing.T) {
	for _, endpoint := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"} {
		t.Run(endpoint, func(t *testing.T) {
			probe := newTierProbe(t, tierReplyResponder("high"))
			const marker = "TIER MARKER: plan a careful refactor"
			res := probe.env.Post(t, endpoint, endpointBody(endpoint, tierParentCombo, marker))
			if res.Status != http.StatusOK {
				t.Fatalf("POST %s = %d, want 200 (body: %s)", endpoint, res.Status, truncate(res.Body))
			}
			requireTier(t, res, "high", tierHighCombo, "classifier")
			requireClassifierRequest(t, probe, marker)

			if got := probe.high.Count(); got != 1 {
				t.Errorf("high upstream received %d requests, want 1", got)
			}
			for name, upstream := range map[string]*Upstream{
				"low": probe.low, "medium": probe.medium, "research": probe.research,
			} {
				if got := upstream.Count(); got != 0 {
					t.Errorf("%s upstream received %d requests on a high turn, want 0 (models %v)",
						name, got, servedModels(upstream))
				}
			}
			if models := servedModels(probe.high); len(models) != 1 || !strings.Contains(strings.ToLower(models[0]), "llama-3.3-70b") {
				t.Errorf("high upstream models = %v, want the tier-high member", models)
			}
		})
	}
}

// TestTierAutoPreservesChildRoundRobin proves the selector hands the child's
// own strategy the rotation state: two identical turns must alternate between
// the two low members instead of sticking to the first.
func TestTierAutoPreservesChildRoundRobin(t *testing.T) {
	probe := newTierProbe(t, tierReplyResponder("low"))
	body := endpointBody("/v1/chat/completions", tierParentCombo, "quick lookup please")
	for i := 0; i < 2; i++ {
		res := probe.env.Post(t, "/v1/chat/completions", body)
		if res.Status != http.StatusOK {
			t.Fatalf("turn %d = %d, want 200 (body: %s)", i+1, res.Status, truncate(res.Body))
		}
		requireTier(t, res, "low", tierLowCombo, "classifier")
	}
	models := servedModels(probe.low)
	if len(models) != 2 {
		t.Fatalf("low upstream models = %v, want two served turns", models)
	}
	if models[0] == models[1] {
		t.Fatalf("low round-robin did not rotate: both turns served %q", models[0])
	}
	if !slices.ContainsFunc(models, func(m string) bool { return strings.Contains(m, "deepseek-chat") }) ||
		!slices.ContainsFunc(models, func(m string) bool { return strings.Contains(m, "deepseek-reasoner") }) {
		t.Errorf("low upstream models = %v, want both configured members", models)
	}
	for name, upstream := range map[string]*Upstream{
		"medium": probe.medium, "high": probe.high, "research": probe.research,
	} {
		if got := upstream.Count(); got != 0 {
			t.Errorf("%s upstream received %d requests on a low turn, want 0", name, got)
		}
	}
}

// TestTierAutoNamedFallback pins the failure policy: a classifier error or an
// out-of-vocabulary answer selects the configured fallback child, and the
// reason header says which happened. It must never flatten the parent pool.
func TestTierAutoNamedFallback(t *testing.T) {
	tests := []struct {
		name       string
		classifier http.HandlerFunc
		overrides  map[string]any
		wantReason string
	}{
		// The real upstream classifier turns an out-of-vocabulary reply into
		// an error, so the observable reason is classifier-error. The
		// unknown-tier label belongs to the classifier seam, covered by the
		// package unit test.
		{"upstream error", tierStatusResponder(http.StatusInternalServerError), nil, "classifier-error"},
		{"outside allowlist", tierReplyResponder("warp-speed"), nil, "classifier-error"},
		// An ambiguous answer is not a decision: neither word may be read out
		// of the prose.
		{"ambiguous reply", tierReplyResponder("low or research"), nil, "classifier-error"},
		// A tier-shaped word in metadata (model id, finish_reason, logprobs)
		// must never choose a tier; only the assistant text is read.
		{"metadata-only tier word", tierRawResponder(
			`{"model":"research","choices":[{"message":{"content":"not sure"},"finish_reason":"high","logprobs":{"low":1}}]}`,
		), nil, "classifier-error"},
		{"classifier unconfigured", tierReplyResponder("low"), map[string]any{"tierClassifierModel": ""}, "classifier-unconfigured"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			probe := newTierProbe(t, tt.classifier, tt.overrides)
			res := probe.env.Post(t, "/v1/chat/completions",
				endpointBody("/v1/chat/completions", tierParentCombo, "route this turn"))
			if res.Status != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
			}
			requireTier(t, res, "medium", tierMediumCombo, tt.wantReason)
			if got := probe.medium.Count(); got != 1 {
				t.Errorf("medium fallback upstream received %d requests, want 1", got)
			}
			for name, upstream := range map[string]*Upstream{
				"low": probe.low, "high": probe.high, "research": probe.research,
			} {
				if got := upstream.Count(); got != 0 {
					t.Errorf("%s upstream received %d requests during fallback, want 0", name, got)
				}
			}
		})
	}
}

// TestTierAutoResearchSpillIsBidirectional pins both directions of the cost
// boundary: a low turn never serves a research model, and a research turn never
// serves a coding model.
func TestTierAutoResearchSpillIsBidirectional(t *testing.T) {
	t.Run("low never serves research", func(t *testing.T) {
		probe := newTierProbe(t, tierReplyResponder("low"))
		res := probe.env.Post(t, "/v1/chat/completions",
			endpointBody("/v1/chat/completions", tierParentCombo, "say hi"))
		if res.Status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
		}
		requireTier(t, res, "low", tierLowCombo, "classifier")
		if got := probe.research.Count(); got != 0 {
			t.Errorf("research upstream received %d requests on a low turn, want 0", got)
		}
		for _, model := range servedModels(probe.low) {
			if strings.Contains(strings.ToLower(model), "grok") {
				t.Errorf("low turn served a research model: %q", model)
			}
		}
	})
	t.Run("research never serves coding", func(t *testing.T) {
		probe := newTierProbe(t, tierReplyResponder("research"))
		res := probe.env.Post(t, "/v1/chat/completions",
			endpointBody("/v1/chat/completions", tierParentCombo, "design the migration"))
		if res.Status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
		}
		requireTier(t, res, "research", tierResearch, "classifier")
		if got := probe.research.Count(); got != 1 {
			t.Errorf("research upstream received %d requests, want 1", got)
		}
		for name, upstream := range map[string]*Upstream{
			"low": probe.low, "medium": probe.medium, "high": probe.high,
		} {
			if got := upstream.Count(); got != 0 {
				t.Errorf("%s upstream received %d requests on a research turn, want 0 (models %v)",
					name, got, servedModels(upstream))
			}
		}
	})
}

// TestTierAutoClassifierContextIsBounded proves the configured character bound
// reaches the real classifier request, not just the helper.
func TestTierAutoClassifierContextIsBounded(t *testing.T) {
	probe := newTierProbe(t, tierReplyResponder("low"), map[string]any{"tierClassifierMaxChars": 128})
	prompt := "LATEST_INTENT " + strings.Repeat("context ", 400)
	res := probe.env.Post(t, "/v1/chat/completions",
		endpointBody("/v1/chat/completions", tierParentCombo, prompt))
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	last := probe.classifier.Last(t)
	var payload struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(last.Body, &payload); err != nil {
		t.Fatalf("decode classifier request: %v", err)
	}
	if len(payload.Messages) < 2 {
		t.Fatalf("classifier messages = %d, want at least 2", len(payload.Messages))
	}
	if got := len(payload.Messages[1].Content); got > 128 {
		t.Errorf("classifier context is %d chars, want <= 128", got)
	}
	if !strings.Contains(payload.Messages[1].Content, "LATEST_INTENT") {
		t.Errorf("classifier context dropped the latest intent: %q", payload.Messages[1].Content)
	}
}

// TestTierAutoClassifierContextKeepsHeadAndTail pins the two-ended bound: a
// long latest turn keeps an opening marker and a closing ask inside the budget.
func TestTierAutoClassifierContextKeepsHeadAndTail(t *testing.T) {
	probe := newTierProbe(t, tierReplyResponder("low"), map[string]any{"tierClassifierMaxChars": 128})
	prompt := "HEAD_MARKER " + strings.Repeat("filler ", 200) + "TAIL_MARKER"
	res := probe.env.Post(t, "/v1/chat/completions",
		endpointBody("/v1/chat/completions", tierParentCombo, prompt))
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	last := probe.classifier.Last(t)
	var payload struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(last.Body, &payload); err != nil {
		t.Fatalf("decode classifier request: %v", err)
	}
	contextText := payload.Messages[1].Content
	if len(contextText) > 128 {
		t.Errorf("classifier context is %d chars, want <= 128", len(contextText))
	}
	for _, want := range []string{"HEAD_MARKER", "TAIL_MARKER"} {
		if !strings.Contains(contextText, want) {
			t.Errorf("classifier context dropped %q: %q", want, contextText)
		}
	}
}

// TestTierAutoClassifierTimeoutFallsBack proves the 100ms floor is a real
// deadline on the wire: the fake classifier waits for cancellation, and the
// turn still ends on the named medium child with no hanging handler.
func TestTierAutoClassifierTimeoutFallsBack(t *testing.T) {
	classifier := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}
	probe := newTierProbe(t, classifier, map[string]any{"tierClassifierTimeoutMs": 100})
	start := time.Now()
	res := probe.env.Post(t, "/v1/chat/completions",
		endpointBody("/v1/chat/completions", tierParentCombo, "classify quickly"))
	elapsed := time.Since(start)
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "medium", tierMediumCombo, "classifier-error")
	if elapsed > 3*time.Second {
		t.Errorf("request took %s, want the bounded classifier timeout", elapsed)
	}
	if got := probe.medium.Count(); got != 1 {
		t.Errorf("medium fallback upstream received %d requests, want 1", got)
	}
	for name, upstream := range map[string]*Upstream{"low": probe.low, "high": probe.high, "research": probe.research} {
		if got := upstream.Count(); got != 0 {
			t.Errorf("%s upstream received %d requests after a classifier timeout, want 0", name, got)
		}
	}
}

// TestTierAutoChildMisconfigurationIsExplicit proves a selected tier with no
// usable child fails loudly and never falls through to another answer pool.
func TestTierAutoChildMisconfigurationIsExplicit(t *testing.T) {
	missingTier := map[string]any{"low": tierLowCombo, "medium": tierMediumCombo, "research": tierResearch}
	absentCombo := map[string]any{
		"low": tierLowCombo, "medium": tierMediumCombo, "high": "tier-does-not-exist", "research": tierResearch,
	}
	tests := []struct {
		name     string
		children map[string]any
	}{
		{"no child mapped for selected tier", missingTier},
		{"mapped child combo absent", absentCombo},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			probe := newTierProbe(t, tierReplyResponder("high"),
				map[string]any{"tierChildren": tt.children})
			res := probe.env.Post(t, "/v1/chat/completions",
				endpointBody("/v1/chat/completions", tierParentCombo, "route to a broken child"))
			if res.Status == http.StatusOK {
				t.Fatalf("status = 200, want an explicit error (body: %s)", truncate(res.Body))
			}
			if res.Status != http.StatusBadGateway {
				t.Errorf("status = %d, want 502 (body: %s)", res.Status, truncate(res.Body))
			}
			requireNoAnswerCalls(t, probe)
		})
	}
}

// TestTierAutoIsOptIn proves a combo without the strategy never calls the
// classifier and never emits tier headers.
func TestTierAutoIsOptIn(t *testing.T) {
	env := newEnv(t)
	upstream := env.NewUpstream(t, chatCompletionResponder())
	env.AddConnection(t, "conn-plain", "deepseek", "Plain", upstream, "sk-plain")
	env.AddCombo(t, "combo-plain", "plain-combo", []string{tierLowModelA})

	res := env.Post(t, "/v1/chat/completions", endpointBody("/v1/chat/completions", "plain-combo", "hello"))
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	if got := res.Header.Get("X-9Router-Tier"); got != "" {
		t.Errorf("X-9Router-Tier = %q, want empty for a non-tier combo", got)
	}
	if got := upstream.Count(); got != 1 {
		t.Errorf("plain upstream received %d requests, want 1", got)
	}
}

// setComboStrategy merges fields into one combo's settings entry. The write
// goes through the same repository the dashboard uses, so the routing code
// reads it exactly as it would read an operator's save.
func (p *tierProbe) setComboStrategy(t *testing.T, combo string, fields map[string]any) {
	t.Helper()
	raw, err := p.env.Repo.GetSettingsRaw()
	if err != nil {
		t.Fatalf("GetSettingsRaw: %v", err)
	}
	strategies, _ := raw["comboStrategies"].(map[string]any)
	if strategies == nil {
		strategies = map[string]any{}
	}
	entry, _ := strategies[combo].(map[string]any)
	if entry == nil {
		entry = map[string]any{}
	}
	for key, value := range fields {
		entry[key] = value
	}
	strategies[combo] = entry
	if err := p.env.Repo.UpdateSettingsRaw(map[string]any{"comboStrategies": strategies}); err != nil {
		t.Fatalf("UpdateSettingsRaw combo strategy: %v", err)
	}
}

// TestTierAutoStreamingChildKeepsSSEContract proves the selected child's SSE
// body reaches the client intact with the tier headers already set.
func TestTierAutoStreamingChildKeepsSSEContract(t *testing.T) {
	probe := newTierProbeWithResponders(t, tierReplyResponder("high"),
		map[string]http.HandlerFunc{"high": streamResponder()})
	body := endpointBody("/v1/chat/completions", tierParentCombo, "stream this")
	body["stream"] = true
	res := probe.env.Post(t, "/v1/chat/completions", body)
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "high", tierHighCombo, "classifier")
	if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	if !strings.Contains(string(res.Body), "data:") || !strings.Contains(string(res.Body), "[DONE]") {
		t.Errorf("stream body is not a complete SSE stream: %s", truncate(res.Body))
	}
	last := probe.high.Last(t)
	var payload struct {
		Stream bool `json:"stream"`
	}
	if err := json.Unmarshal(last.Body, &payload); err != nil {
		t.Fatalf("decode child request: %v", err)
	}
	if !payload.Stream {
		t.Error("child upstream did not receive stream:true")
	}
}

// TestTierAutoExhaustedChildDoesNotSpill proves a selected child that runs out
// of members ends on its own error, not on the parent's other tiers.
func TestTierAutoExhaustedChildDoesNotSpill(t *testing.T) {
	probe := newTierProbeWithResponders(t, tierReplyResponder("low"), map[string]http.HandlerFunc{
		"low": JSONResponder(http.StatusInternalServerError, `{"error":{"message":"pool exhausted"}}`),
	})
	res := probe.env.Post(t, "/v1/chat/completions",
		endpointBody("/v1/chat/completions", tierParentCombo, "exhaust the low pool"))
	if res.Status < 400 {
		t.Fatalf("status = %d, want an error once the selected pool is exhausted (body: %s)",
			res.Status, truncate(res.Body))
	}
	if got := probe.low.Count(); got == 0 {
		t.Error("low upstream received no request; the selected pool was never tried")
	}
	for name, upstream := range map[string]*Upstream{
		"medium": probe.medium, "high": probe.high, "research": probe.research,
	} {
		if got := upstream.Count(); got != 0 {
			t.Errorf("%s upstream received %d requests after low exhaustion, want 0 (models %v)",
				name, got, servedModels(upstream))
		}
	}
}

// TestTierAutoConcurrentTurnsStayOnSelectedTier sends several turns at once:
// every one must serve from the low child and none from another tier.
func TestTierAutoConcurrentTurnsStayOnSelectedTier(t *testing.T) {
	probe := newTierProbe(t, tierReplyResponder("low"))
	const turns = 4
	type outcome struct {
		status int
		tier   string
		err    error
	}
	results := make(chan outcome, turns)
	var wg sync.WaitGroup
	for i := 0; i < turns; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := probe.doRaw(t.Context(), "/v1/chat/completions",
				endpointBody("/v1/chat/completions", tierParentCombo, fmt.Sprintf("concurrent turn %d", i)))
			if err != nil {
				results <- outcome{err: err}
				return
			}
			results <- outcome{status: res.Status, tier: res.Header.Get("X-9Router-Tier")}
		}(i)
	}
	wg.Wait()
	close(results)
	for out := range results {
		if out.err != nil {
			t.Errorf("concurrent request failed: %v", out.err)
			continue
		}
		if out.status != http.StatusOK || out.tier != "low" {
			t.Errorf("concurrent outcome = status %d tier %q, want 200/low", out.status, out.tier)
		}
	}
	if got := probe.low.Count(); got != turns {
		t.Errorf("low upstream received %d requests, want %d", got, turns)
	}
	for name, upstream := range map[string]*Upstream{
		"medium": probe.medium, "high": probe.high, "research": probe.research,
	} {
		if got := upstream.Count(); got != 0 {
			t.Errorf("%s upstream received %d concurrent requests, want 0", name, got)
		}
	}
}

// TestTierAutoClassifierCancellationDoesNotRoute cancels the client mid-classify:
// the handler must unwind, not start a fallback tier.
func TestTierAutoClassifierCancellationDoesNotRoute(t *testing.T) {
	started := make(chan struct{})
	finished := make(chan struct{})
	var startOnce, finishOnce sync.Once
	classifier := func(w http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		finishOnce.Do(func() { close(finished) })
	}
	probe := newTierProbe(t, classifier)
	ctx, cancel := context.WithCancel(t.Context())
	requestDone := make(chan error, 1)
	toolTurn := map[string]any{
		"model":  tierParentCombo,
		"stream": false,
		"messages": []any{
			// A fresh user turn reaches classification. A tool-result-only turn
			// without a prior pin must return 409 before classification instead.
			map[string]any{"role": "user", "content": "start this tool-enabled task"},
		},
		"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{
				"name": "lookup", "parameters": map[string]any{"type": "object"},
			}},
		},
	}
	go func() {
		_, err := probe.doRaw(ctx, "/v1/chat/completions", toolTurn)
		requestDone <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("classifier request never started")
	}
	cancel()
	select {
	case err := <-requestDone:
		if err == nil {
			t.Fatal("request succeeded after cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled request hung")
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("classifier handler hung after cancellation")
	}
	requireNoAnswerCalls(t, probe)
}

// TestTierAutoClassifierUsageQuota covers real route admission: the key's
// lifetime quota has room for the classifier alone, and the canonical
// total_tokens in its reply closes the gap. The answer provider must never run.
func TestTierAutoClassifierUsageQuota(t *testing.T) {
	probe := newTierProbe(t, tierReplyWithUsage("high", 100),
		map[string]any{"tierClassifierMaxChars": 128})
	if err := probe.env.Repo.CreateApiKey("quota-key", "sk-tier-quota", "Tier Quota", ""); err != nil {
		t.Fatalf("CreateApiKey: %v", err)
	}
	if err := probe.env.Repo.SetApiKeyBudget("quota-key", 95, 0); err != nil {
		t.Fatalf("SetApiKeyBudget: %v", err)
	}
	res := probe.env.Post(t, "/v1/chat/completions",
		endpointBody("/v1/chat/completions", tierParentCombo, "classify then answer"),
		WithAPIKey("sk-tier-quota"))
	if res.Status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 (body: %s)", res.Status, truncate(res.Body))
	}
	requireNoAnswerCalls(t, probe)
}

// TestTierAutoHardBudgetRefuses is the 402 half of the same admission: a hard
// per-period budget is a typed refusal, not a silent medium fallback.
func TestTierAutoHardBudgetRefuses(t *testing.T) {
	probe := newTierProbe(t, tierReplyWithUsage("high", 100),
		map[string]any{"tierClassifierMaxChars": 128})
	if err := probe.env.Repo.CreateApiKey("hard-budget-key", "sk-tier-hard-budget", "Tier Hard Budget", ""); err != nil {
		t.Fatalf("CreateApiKey: %v", err)
	}
	if err := probe.env.Repo.SetApiKeyPeriodBudget("hard-budget-key", 0, 100, "monthly", 0, true); err != nil {
		t.Fatalf("SetApiKeyPeriodBudget: %v", err)
	}
	res := probe.env.Post(t, "/v1/chat/completions",
		endpointBody("/v1/chat/completions", tierParentCombo, "classify then answer"),
		WithAPIKey("sk-tier-hard-budget"))
	if res.Status != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402 (body: %s)", res.Status, truncate(res.Body))
	}
	requireNoAnswerCalls(t, probe)
}

// TestTierAutoSoftBudgetStillServes is the other direction: a soft budget
// alerts, it must not hard-refuse the answer after the classifier spent tokens.
func TestTierAutoSoftBudgetStillServes(t *testing.T) {
	probe := newTierProbe(t, tierReplyWithUsage("high", 100),
		map[string]any{"tierClassifierMaxChars": 128})
	if err := probe.env.Repo.CreateApiKey("soft-budget-key", "sk-tier-soft-budget", "Tier Soft Budget", ""); err != nil {
		t.Fatalf("CreateApiKey: %v", err)
	}
	if err := probe.env.Repo.SetApiKeyPeriodBudget("soft-budget-key", 0, 100, "monthly", 80, false); err != nil {
		t.Fatalf("SetApiKeyPeriodBudget: %v", err)
	}
	res := probe.env.Post(t, "/v1/chat/completions",
		endpointBody("/v1/chat/completions", tierParentCombo, "classify then answer"),
		WithAPIKey("sk-tier-soft-budget"))
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200: a soft budget alerts, it does not refuse (body: %s)",
			res.Status, truncate(res.Body))
	}
	if got := probe.high.Count(); got != 1 {
		t.Errorf("high upstream received %d requests, want 1 under a soft budget", got)
	}
}

// TestTierAutoCapacityAdapterCannotEscapeChild arms the global vision pool with
// a research model and sends an image turn classified low: the adapter may help
// the low pool, but it must not hand the turn to research.
func TestTierAutoCapacityAdapterCannotEscapeChild(t *testing.T) {
	probe := newTierProbe(t, tierReplyResponder("low"))
	if err := probe.env.Repo.UpdateSettingsRaw(map[string]any{
		"capacityAdapter": map[string]any{
			"vision": map[string]any{"enabled": true, "models": []string{tierResearchModel}},
		},
	}); err != nil {
		t.Fatalf("arm capacity adapter: %v", err)
	}
	res := probe.env.Post(t, "/v1/chat/completions", imageBody(tierParentCombo))
	if got := probe.research.Count(); got != 0 {
		t.Errorf("research upstream received %d requests on a low image turn, want 0 (status %d, models %v)",
			got, res.Status, servedModels(probe.research))
	}
	for _, model := range servedModels(probe.low) {
		if strings.Contains(strings.ToLower(model), "grok") {
			t.Errorf("low turn served the research pool model %q", model)
		}
	}
}

// TestTierAutoChildFallbackCombosCannotSpill pins the fallback chain to the
// selected tier: a child that points at research, or back at the tier-auto
// parent, must not dispatch either pool after the child fails.
func TestTierAutoChildFallbackCombosCannotSpill(t *testing.T) {
	failing := map[string]http.HandlerFunc{
		"low": JSONResponder(http.StatusInternalServerError, `{"error":{"message":"low pool down"}}`),
	}
	tests := []struct {
		name    string
		targets []string
	}{
		{"child falls back to research", []string{tierResearch}},
		{"child falls back to the tier-auto parent", []string{tierParentCombo}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			probe := newTierProbeWithResponders(t, tierReplyResponder("low"), failing)
			probe.setComboStrategy(t, tierLowCombo, map[string]any{"fallbackCombos": tt.targets})
			res := probe.env.Post(t, "/v1/chat/completions",
				endpointBody("/v1/chat/completions", tierParentCombo, "force the child fallback"))
			if res.Status == http.StatusOK {
				t.Errorf("status = 200, want the exhausted selected tier to surface an error (body: %s)",
					truncate(res.Body))
			}
			for name, upstream := range map[string]*Upstream{
				"medium": probe.medium, "high": probe.high, "research": probe.research,
			} {
				if got := upstream.Count(); got != 0 {
					t.Errorf("%s upstream received %d requests through the child fallback, want 0 (models %v)",
						name, got, servedModels(upstream))
				}
			}
		})
	}
}

// TestTierAutoChildAccessDeniedIs403 proves a key allowed the parent and the
// classifier but not the selected child is refused as a permission error, with
// no provider call. A generic 502 would hide an authorization decision as an
// upstream failure.
func TestTierAutoChildAccessDeniedIs403(t *testing.T) {
	probe := newTierProbe(t, tierReplyResponder("low"))
	if err := probe.env.Repo.SetAllowedModels(seededKeyID(t, probe.env),
		[]string{tierParentCombo, tierClassifierModel}); err != nil {
		t.Fatalf("SetAllowedModels: %v", err)
	}
	res := probe.env.Post(t, "/v1/chat/completions",
		endpointBody("/v1/chat/completions", tierParentCombo, "deny the child"))
	if res.Status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body: %s)", res.Status, truncate(res.Body))
	}
	if got := probe.classifier.Count(); got != 1 {
		t.Errorf("classifier upstream received %d requests, want 1 (the deny is the child's)", got)
	}
	requireNoAnswerCalls(t, probe)
}
