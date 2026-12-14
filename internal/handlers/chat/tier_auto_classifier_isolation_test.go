package chat

import (
	"context"
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"9router/proxy/internal/thinking"
)

// classifierWireCapture records the bodies a fake classifier upstream saw.
type classifierWireCapture struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (c *classifierWireCapture) add(body []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bodies = append(c.bodies, append([]byte(nil), body...))
}

func (c *classifierWireCapture) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.bodies)
}

func (c *classifierWireCapture) last(t *testing.T) []byte {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.bodies) == 0 {
		t.Fatal("classifier upstream received no request")
	}
	return c.bodies[len(c.bodies)-1]
}

// newClassifierWireUpstream is a plain OpenAI chat upstream that records every
// request body and answers a valid one-word completion.
func newClassifierWireUpstream(t *testing.T) (*httptest.Server, *classifierWireCapture) {
	t.Helper()
	capture := &classifierWireCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		capture.add(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-test","choices":[{"message":{"role":"assistant","content":"high"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, capture
}

// requireClassifierWireBound asserts the final upstream payload: at least one
// output budget, none above 32, and no reasoning control at all.
func requireClassifierWireBound(t *testing.T, body []byte) {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode classifier wire body: %v (%s)", err, body)
	}
	budgets := 0
	for _, field := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		raw, ok := payload[field]
		if !ok {
			continue
		}
		budgets++
		n, ok := raw.(float64)
		if !ok {
			t.Fatalf("%s = %#v, want a number", field, raw)
		}
		if n > 32 {
			t.Errorf("%s = %v, want <= 32 (body %s)", field, n, body)
		}
	}
	if budgets == 0 {
		t.Errorf("classifier wire body carries no output budget: %s", body)
	}
	for _, field := range []string{"reasoning_effort", "reasoning", "thinking", "thinkingConfig", "thinking_budget", "output_config", "enable_thinking"} {
		if _, ok := payload[field]; ok {
			t.Errorf("classifier wire body carries %s: %s", field, body)
		}
	}
}

// TestClassifierScopeMasksCallerReasoningAndBoundsWire reproduces the HIGH
// finding: a caller "(high)" suffix, a providerThinking high override, or a
// suffix on the configured classifier model used to reach the classifier
// sub-call and raise its 32-token budget to the reasoning floor (25600) while
// injecting reasoning_effort. Inside the classifier scope the final wire body
// must stay at <= 32 tokens with no reasoning budget.
func TestClassifierScopeMasksCallerReasoningAndBoundsWire(t *testing.T) {
	tests := []struct {
		name     string
		model    string
		decorate func(context.Context) context.Context
	}{
		{
			name:  "caller suffix high",
			model: "gpt-4o",
			decorate: func(ctx context.Context) context.Context {
				return thinking.WithSuffixIntent(ctx, &thinking.Intent{Mode: thinking.ModeLevel, Level: "high"})
			},
		},
		{
			name:  "provider thinking high",
			model: "gpt-4o",
			decorate: func(ctx context.Context) context.Context {
				return thinking.WithProviderThinkingModes(ctx, map[string]string{"openai": "high"})
			},
		},
		{
			name:     "classifier configured suffix high",
			model:    "gpt-4o(high)",
			decorate: func(ctx context.Context) context.Context { return ctx },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream, capture := newClassifierWireUpstream(t)
			h, cleanup := setupHandlerForForward(t)
			defer cleanup()

			ctx := thinking.WithClassifierScope(tt.decorate(context.Background()))
			rec := httptest.NewRecorder()
			err := h.tryForwardWithConnection(forwardRequestParams{
				Ctx:          ctx,
				W:            rec,
				Provider:     "openai",
				Model:        tt.model,
				StartedAt:    time.Now(),
				ConnectionID: "conn-test",
				ConnData:     &ConnectionData{APIKey: "sk-test", BaseURL: upstream.URL},
				Body: []byte(`{"model":"gpt-4o","messages":[` +
					`{"role":"system","content":"You are a routing classifier."},` +
					`{"role":"user","content":"classify this turn"}],` +
					`"stream":false,"temperature":0,"max_tokens":32}`),
				Endpoint: "/v1/chat/completions",
			})
			if err != nil {
				t.Fatalf("tryForwardWithConnection: %v", err)
			}
			if got := capture.count(); got != 1 {
				t.Fatalf("classifier upstream received %d requests, want 1", got)
			}
			requireClassifierWireBound(t, capture.last(t))
		})
	}
}

// TestClassifierScopeRefusesUnboundedExecutorLane pins the fail-closed half:
// a lane whose executor rewrites or deletes the output budget after this
// handler hands the body over (Codex deletes all three fields, OpenCode raises
// them to its reasoning floor) is refused as an explicit configuration error,
// never served with a ceiling the wire does not keep and never silently
// falling back to another tier.
func TestClassifierScopeRefusesUnboundedExecutorLane(t *testing.T) {
	tests := []struct {
		name     string
		provider string
		model    string
	}{
		{"codex deletes output limits", "codex", "gpt-5-codex"},
		{"opencode raises output floor", "opencode", "big-pickle"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream, capture := newClassifierWireUpstream(t)
			h, cleanup := setupHandlerForForward(t)
			defer cleanup()

			ctx := thinking.WithClassifierScope(context.Background())
			rec := httptest.NewRecorder()
			err := h.tryForwardWithConnection(forwardRequestParams{
				Ctx:       ctx,
				W:         rec,
				Provider:  tt.provider,
				Model:     tt.model,
				StartedAt: time.Now(),
				ConnData:  &ConnectionData{APIKey: "sk-test", BaseURL: upstream.URL},
				Body:      []byte(`{"model":"` + tt.model + `","messages":[{"role":"user","content":"x"}],"max_tokens":32}`),
				Endpoint:  "/v1/chat/completions",
			})
			if err == nil {
				t.Fatal("classifier on an unbounded executor lane was accepted")
			}
			if !IsPolicyUnavailable(err) {
				t.Fatalf("error = %T %v, want an explicit ErrPolicyUnavailable", err, err)
			}
			if got := capture.count(); got != 0 {
				t.Fatalf("classifier upstream received %d requests, want 0", got)
			}
		})
	}
}
