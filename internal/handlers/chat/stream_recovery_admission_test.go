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

	// The explicit block is still active, but no slot or waiter should leak.
	key := resilience.SemaphoreKey(providers.ResolveAlias(provider), account, proxy)
	for _, st := range resilience.SemaphoreStats() {
		if st.Key == key {
			if st.Running != 0 || st.Queued != 0 || st.BlockedUntil == "" {
				t.Errorf("account gate after forwardRequest: %+v, want blocked with no running or queued requests", st)
			}
			return
		}
	}
	t.Fatal("blocked account gate disappeared")
}

// TestForwardRequest_StreamRecoveryReopenBehindQueuedCaller pins upstream #3026:
// releasing a truncated attempt hands the slot to an already queued caller,
// so recovery cannot bypass the semaphore by dialing behind its back.
func TestForwardRequest_StreamRecoveryReopenBehindQueuedCaller(t *testing.T) {
	t.Setenv("STREAM_RECOVERY_ENABLED", "1")
	h, cleanup := setupHandlerForForward(t)
	defer cleanup()
	h.Resilience = resilience.NewController(
		resilience.BreakerOptions{},
		resilience.SemaphoreOptions{MaxConcurrency: 1, Timeout: 200 * time.Millisecond},
	)
	t.Cleanup(func() {
		resilience.ResetAllBreakers()
		resilience.ResetSemaphores()
	})

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	var hits atomic.Int32
	frameWritten := make(chan struct{})
	allowTruncate := make(chan struct{})
	srv := reopenTruncatingServer(t, &hits, func() {
		close(frameWritten)
		select {
		case <-allowTruncate:
		case <-ctx.Done():
		}
	})
	defer srv.Close()
	cfg := &providers.ProviderConfig{BaseURL: srv.URL, AuthHeader: constants.HeaderAuthorization, StaticHeaders: map[string]string{}}
	provider := "test-" + t.Name()
	body := []byte(`{"model":"x","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	var forwardErr error
	go func() {
		defer close(done)
		forwardErr = h.forwardRequest(ctx, rec, cfg, "k", body, true, false, &streamMetrics{}, nil, provider, false, false)
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-frameWritten:
	case <-ctx.Done():
		t.Fatal("initial stream did not write a frame")
	}

	competing := make(chan func(), 1)
	go func() {
		hold, _ := h.resilienceAdmit(ctx, provider, cfg)
		competing <- hold
	}()
	key := resilience.SemaphoreKey(providers.ResolveAlias(provider), resilienceAccountKey(cfg, h.apiKeyForResilience(cfg)), resilienceProxyKey(cfg))
	queued := false
	for !queued && ctx.Err() == nil {
		for _, st := range resilience.SemaphoreStats() {
			if st.Key == key && st.Queued > 0 {
				queued = true
				break
			}
		}
		if !queued {
			time.Sleep(time.Millisecond)
		}
	}
	if !queued {
		t.Fatal("competing caller did not queue")
	}
	close(allowTruncate)
	hold := <-competing
	if hold == nil {
		t.Fatal("competing caller was not granted the released slot")
	}
	defer hold()
	<-done
	if forwardErr != nil {
		t.Fatalf("forwardRequest: %v", forwardErr)
	}
	if hits.Load() != 1 || strings.Contains(rec.Body.String(), "recovered") {
		t.Fatalf("recovery bypassed queued caller: hits=%d body=%s", hits.Load(), rec.Body.String())
	}
	hold()
	release, ok := h.resilienceAdmit(ctx, provider, cfg)
	if !ok {
		t.Fatal("account slot leaked after recovery and competing caller finished")
	}
	release()
}

// TestForwardRequest_StreamRecoveryReopenRecordsAttempt pins the observability
// half: a successful reopen shows up in the request's fallback attempt log,
// and its slot is released once the relay has returned.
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

	// The reopened stream holds the slot through relay cleanup; it must be free now.
	hold, ok := h.resilienceAdmit(context.Background(), provider, cfg)
	if !ok {
		t.Fatal("account slot still held after the reopen's body was closed")
	}
	hold()
}

// TestForwardRequest_StreamRecoveryMultiReopenDoesNotSelfDeadlock pins that
// consecutive truncations on a MaxConcurrency == 1 account release each dead
// stream's slot before re-admitting the next reopen attempt.
func TestForwardRequest_StreamRecoveryMultiReopenDoesNotSelfDeadlock(t *testing.T) {
	t.Setenv("STREAM_RECOVERY_ENABLED", "1")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(constants.HeaderContentType, constants.ContentTypeEventStream)
		w.WriteHeader(http.StatusOK)
		if hits.Add(1) <= 2 {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"par\"}}]}\n\n"))
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"recovered\"}}]}\n\n" +
			"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: [DONE]\n\n"))
	}))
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
	if got := hits.Load(); got != 3 {
		t.Fatalf("upstream hits = %d, want 3 (initial truncated + 2 reopens)", got)
	}
	if out := rec.Body.String(); !strings.Contains(out, "recovered") {
		t.Errorf("multi-reopen stream missing recovered content:\n%s", out)
	}
	if attempts := recorder.Snapshot(); len(attempts) != 2 {
		t.Fatalf("attempt log has %d entries, want 2 reopens recorded", len(attempts))
	}

	hold, ok := h.resilienceAdmit(context.Background(), provider, cfg)
	if !ok {
		t.Fatal("account slot still held after multi-reopen stream completed")
	}
	hold()
}
