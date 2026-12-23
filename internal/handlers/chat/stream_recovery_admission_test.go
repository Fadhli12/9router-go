package chat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"9router/proxy/internal/constants"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/resilience"
)

// Lane-level pins for issue #2936: a stream-recovery reopen is a fresh
// upstream dial, so it must pass the same admission control as the original
// request and be visible in the request's attempt log.

func reopenTruncatingServer(t *testing.T, hits *atomic.Int32, beforeTruncate func()) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(constants.HeaderContentType, constants.ContentTypeEventStream)
		w.WriteHeader(http.StatusOK)
		if hits.Add(1) == 1 {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"par\"}}]}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush() // headers + frame reach the client before the cut
			}
			if beforeTruncate != nil {
				beforeTruncate()
			}
			return // cut: EOF without a terminal marker
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"recovered\"}}]}\n\n" +
			"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: [DONE]\n\n"))
	}))
}

// TestForwardRequest_StreamRecoveryReopenAdmitsThroughSemaphore pins that a
// reopen cannot dial while the account's semaphore blocks admissions.
func TestForwardRequest_StreamRecoveryReopenAdmitsThroughSemaphore(t *testing.T) {
	t.Setenv("STREAM_RECOVERY_ENABLED", "1")
	h, cleanup := setupHandlerForForward(t)
	defer cleanup()
	h.Resilience = resilience.NewController(
		resilience.BreakerOptions{},
		resilience.SemaphoreOptions{MaxConcurrency: 1, Timeout: 50 * time.Millisecond},
	)
	t.Cleanup(func() {
		resilience.ResetAllBreakers()
		resilience.ResetSemaphores()
	})

	provider := "test-" + t.Name()
	var hits atomic.Int32
	cfg := &providers.ProviderConfig{DefaultAPIKey: "k", AuthHeader: constants.HeaderAuthorization, StaticHeaders: map[string]string{}}
	account, proxy := resilienceAccountKey(cfg, cfg.DefaultAPIKey), resilienceProxyKey(cfg)
	srv := reopenTruncatingServer(t, &hits, func() {
		// The initial stream still owns its slot. Block the account before
		// truncating, so even after that slot is released, reopening is refused.
		h.Resilience.BlockAccount(providers.ResolveAlias(provider), account, proxy, 5*time.Second)
	})
	defer srv.Close()
	cfg.BaseURL = srv.URL
	body := []byte(`{"model":"x","messages":[{"role":"user","content":"hi"}],"stream":true}`)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	rec := httptest.NewRecorder()
	if err := h.forwardRequest(ctx, rec, cfg, "k", body, true, false, &streamMetrics{}, nil, provider, false, false); err != nil {
		t.Fatalf("forwardRequest: %v", err)
	}

	if got := hits.Load(); got != 1 {
		t.Errorf("upstream hits = %d, want 1 (a reopen must not dial while the account is blocked)", got)
	}
	if out := rec.Body.String(); strings.Contains(out, "recovered") {
		t.Errorf("a semaphore-refused reopen still recovered from a hidden dial:\n%s", out)
	}
}

// TestForwardRequest_StreamRecoveryReopenRecordsAttempt pins the observability
// half: a successful reopen shows up in the request's fallback attempt log,
// and its slot is released once its body is closed.
func TestForwardRequest_StreamRecoveryReopenRecordsAttempt(t *testing.T) {
	t.Setenv("STREAM_RECOVERY_ENABLED", "1")
	var hits atomic.Int32
	srv := reopenTruncatingServer(t, &hits, nil)
	defer srv.Close()

	h, cleanup := setupHandlerForForward(t)
	defer cleanup()
	h.Resilience = resilience.NewController(
		resilience.BreakerOptions{},
		resilience.SemaphoreOptions{MaxConcurrency: 1, Timeout: 300 * time.Millisecond},
	)
	t.Cleanup(func() {
		resilience.ResetAllBreakers()
		resilience.ResetSemaphores()
	})

	cfg := &providers.ProviderConfig{BaseURL: srv.URL, AuthHeader: constants.HeaderAuthorization, StaticHeaders: map[string]string{}}
	provider := "test-" + t.Name()
	body := []byte(`{"model":"x","messages":[{"role":"user","content":"hi"}],"stream":true}`)

	rec := httptest.NewRecorder()
	recorder := NewFallbackAttemptRecorder()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	ctx = WithFallbackAttemptRecorder(ctx, recorder)
	if err := h.forwardRequest(ctx, rec, cfg, "k", body, true, false, &streamMetrics{}, nil, provider, false, false); err != nil {
		t.Fatalf("forwardRequest: %v", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2 (one invisible reopen with concurrency 1)", got)
	}
	if out := rec.Body.String(); !strings.Contains(out, `"content":"recovered"`) || strings.Contains(out, `"content":"par"`) {
		t.Errorf("client received wrong stream after reopening:\n%s", out)
	}

	attempts := recorder.Snapshot()
	if len(attempts) != 1 {
		t.Fatalf("attempt log has %d entries, want the reopen recorded", len(attempts))
	}
	a := attempts[0]
	if a.Provider != provider {
		t.Errorf("reopen attempt provider = %q, want %q", a.Provider, provider)
	}
	if a.Model != "x" {
		t.Errorf("reopen attempt model = %q, want x", a.Model)
	}
	if a.StatusCode != http.StatusOK {
		t.Errorf("reopen attempt status = %d, want 200", a.StatusCode)
	}
	if a.Error != "" {
		t.Errorf("reopen attempt error = %q, want none", a.Error)
	}

	// The reopen's slot rides the body close: it must be free again now.
	hold, ok := h.resilienceAdmit(context.Background(), provider, cfg)
	if !ok {
		t.Fatal("account slot still held after the reopen's body was closed")
	}
	hold()
}
