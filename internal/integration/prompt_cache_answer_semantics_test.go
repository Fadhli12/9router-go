//go:build integration

package integration

import (
	"bytes"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlers"
)

// TestExactPromptCacheSeparatesAnswerSemanticFields pins the exact-prompt
// cache against cross-answer replay. Two requests that differ only in a field
// the model's answer depends on must dispatch separately; repeating one of
// them byte for byte must hit its own entry.
//
// The old hash read messages/system/tools/temperature/top_p/max_tokens only,
// so tool_choice, response_format and reasoning_effort were invisible to it:
// the second request replayed the first answer without reaching a provider.
func TestExactPromptCacheSeparatesAnswerSemanticFields(t *testing.T) {
	env := newEnvWithTokenSaver(t, func(*db.Repo) *handlers.TokenSaverConfig {
		ts := handlers.NewTokenSaverConfig(false, false, false)
		ts.SetPromptCache(true)
		return ts
	})

	var calls atomic.Int32
	upstream := env.NewUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"chatcmpl-sem-%d","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"answer-%d"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, n, n)
	})
	env.AddConnection(t, "conn-cache-sem", "openai", "CacheSem", upstream, "sk-cache-sem")
	env.AddCombo(t, "combo-cache-sem", "cache-sem", []string{"openai/o3"})

	// The body is built as a raw string on purpose: the exact layer keeps the
	// client's bytes, and re-marshalling a map can reorder members between two
	// requests that must hit the same entry.
	body := func(extra string) string {
		return `{"model":"cache-sem","stream":false,` +
			`"messages":[{"role":"user","content":"identical prompt"}],` + extra + `}`
	}

	tests := []struct {
		name string
		a    string
		b    string
	}{
		{
			name: "reasoning_effort",
			a:    `"reasoning_effort":"low"`,
			b:    `"reasoning_effort":"high"`,
		},
		{
			name: "tool_choice",
			a:    `"tool_choice":"auto"`,
			b:    `"tool_choice":{"type":"function","function":{"name":"lookup"}}`,
		},
		{
			name: "response_format",
			a:    `"response_format":{"type":"json_object"}`,
			b:    `"response_format":{"type":"json_schema","json_schema":{"name":"out","schema":{"type":"object"}}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := calls.Load()

			first := env.Post(t, "/v1/chat/completions", body(tt.a))
			if first.Status != http.StatusOK {
				t.Fatalf("first = %d, want 200: %s", first.Status, truncate(first.Body))
			}
			if got := calls.Load(); got != before+1 {
				t.Fatalf("first upstream calls = %d, want %d", got, before+1)
			}

			// A different value of the same field is a different question: it
			// must not be answered from the first request's entry.
			second := env.Post(t, "/v1/chat/completions", body(tt.b))
			if second.Status != http.StatusOK {
				t.Fatalf("second = %d, want 200: %s", second.Status, truncate(second.Body))
			}
			if got := calls.Load(); got != before+2 {
				t.Fatalf("second upstream calls = %d, want %d: %s was served from the %s entry",
					got, before+2, tt.b, tt.a)
			}

			// Identical bytes must hit the entry the first request stored.
			repeat := env.Post(t, "/v1/chat/completions", body(tt.a))
			if repeat.Status != http.StatusOK {
				t.Fatalf("repeat = %d, want 200: %s", repeat.Status, truncate(repeat.Body))
			}
			if got := calls.Load(); got != before+2 {
				t.Fatalf("repeat upstream calls = %d, want %d: identical bytes missed the cache", got, before+2)
			}
			if got := repeat.Header.Get("X-Prompt-Cache"); got != "exact" {
				t.Errorf("X-Prompt-Cache = %q, want exact", got)
			}
			if !bytes.Equal(repeat.Body, first.Body) {
				t.Errorf("repeat body = %s, want the cached answer %s", truncate(repeat.Body), truncate(first.Body))
			}
		})
	}
}
