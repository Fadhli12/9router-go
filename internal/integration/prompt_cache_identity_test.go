//go:build integration

package integration

import (
	"bytes"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	json "encoding/json/v2"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlers"
)

// TestExactPromptCacheKeepsRawModelSuffixIdentity pins cache identity against
// routing normalization. The exact-prompt hash ignores the body's model and
// reasoning fields, so the only thing separating "cache-combo(low)" from
// "cache-combo(high)" is the RAW requested name handed to HashRequest. When the
// handler normalized that name first, the two levels shared one entry and the
// high request replayed the low answer without ever reaching a provider.
//
// The same test also proves the positive half: repeating one suffix must hit
// the exact entry instead of dispatching again.
func TestExactPromptCacheKeepsRawModelSuffixIdentity(t *testing.T) {
	env := newEnvWithTokenSaver(t, func(*db.Repo) *handlers.TokenSaverConfig {
		ts := handlers.NewTokenSaverConfig(false, false, false)
		ts.SetPromptCache(true)
		return ts
	})

	var calls atomic.Int32
	upstream := env.NewUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"chatcmpl-cache-%d","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"answer-%d"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, n, n)
	})
	env.AddConnection(t, "conn-cache", "openai", "Cache", upstream, "sk-cache")
	env.AddCombo(t, "combo-cache", "cache-combo", []string{"openai/o3"})

	body := func(level string) string {
		// A fixed raw body: the exact-prompt hash preserves the client's key
		// order, and re-marshalling a map can reorder it between requests,
		// turning a legitimate cache hit into a miss.
		return `{"model":"cache-combo(` + level + `)","stream":false,` +
			`"messages":[{"role":"user","content":"identical prompt"}]}`
	}

	first := env.Post(t, "/v1/chat/completions", body("low"))
	if first.Status != http.StatusOK {
		t.Fatalf("low = %d, want 200: %s", first.Status, truncate(first.Body))
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("low upstream calls = %d, want 1", got)
	}

	second := env.Post(t, "/v1/chat/completions", body("high"))
	if second.Status != http.StatusOK {
		t.Fatalf("high = %d, want 200: %s", second.Status, truncate(second.Body))
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("high upstream calls = %d, want 2: high was served from low's exact cache entry", got)
	}

	requests := upstream.Requests()
	if len(requests) != 2 {
		t.Fatalf("recorded upstream requests = %d, want 2", len(requests))
	}
	wireEffort := func(body []byte) string {
		var wire struct {
			ReasoningEffort string `json:"reasoning_effort"`
			Reasoning       struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
		}
		if err := json.Unmarshal(body, &wire); err != nil {
			t.Fatalf("decode upstream body %q: %v", truncate(body), err)
		}
		if wire.ReasoningEffort != "" {
			return wire.ReasoningEffort
		}
		return wire.Reasoning.Effort
	}
	if low, high := wireEffort(requests[0].Body), wireEffort(requests[1].Body); low != "low" || high != "high" {
		t.Fatalf("upstream effort = %q/%q, want low/high (bodies %s / %s)",
			low, high, truncate(requests[0].Body), truncate(requests[1].Body))
	}

	repeat := env.Post(t, "/v1/chat/completions", body("low"))
	if repeat.Status != http.StatusOK {
		t.Fatalf("repeat = %d, want 200: %s", repeat.Status, truncate(repeat.Body))
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("repeat upstream calls = %d, want 2: the identical low request must hit the exact cache", got)
	}
	if got := repeat.Header.Get("X-Prompt-Cache"); got != "exact" {
		t.Errorf("X-Prompt-Cache = %q, want exact", got)
	}
	if !bytes.Equal(repeat.Body, first.Body) {
		t.Errorf("repeat body = %s, want the cached low answer %s", truncate(repeat.Body), truncate(first.Body))
	}
}
