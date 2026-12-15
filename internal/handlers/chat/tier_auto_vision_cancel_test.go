package chat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlers/shared"
	"9router/proxy/internal/models"
)

// TestTierAutoVisionColdFeedCancellation pins the cold-feed cancellation
// contract tierLiveFeed depends on (tier_auto_vision.go: cancelled request ctx
// aborts inside resolveLiveCatalog):
//
//   - the caller that started the shared flight unwinds on its own ctx.Done
//     immediately, without waiting for the upstream /models response;
//   - the fetch itself runs detached (context.WithoutCancel), so a second,
//     non-cancelled waiter on the same connection still receives the catalog;
//   - exactly one upstream call is made: cancellation must not split the
//     singleflight into a second fetch.
//
// The fake /models handler blocks on a channel until the test releases it, so
// every ordering below is asserted through channels and bounded deadlines, not
// sleeps. A unique connection id keeps the process-wide cache key unique, so
// an entry cached by another test can never satisfy this one.
func TestTierAutoVisionColdFeedCancellation(t *testing.T) {
	resetLiveCatalog(t)

	var calls atomic.Int32
	entered := make(chan string, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			entered <- r.URL.Path
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"m-shared","context_length":128000}]}`))
			return
		}
		// A second upstream call means the cancelled leader tore the flight
		// down and the follower started its own fetch.
		http.Error(w, "duplicate catalog fetch: flight was not shared", http.StatusInternalServerError)
	}))
	// Cleanup order is load-bearing: release the blocked handler before
	// srv.Close waits for outstanding requests, or cleanup deadlocks.
	t.Cleanup(func() {
		unblock()
		srv.Close()
	})

	database, cleanup := setupChatTestDB(t)
	t.Cleanup(cleanup)
	h := NewChatHandler(db.NewRepo(database))
	h.Client = srv.Client()

	conn := &models.ProviderConnection{
		ID:       "conn-tier-auto-vision-cancel",
		Provider: "openai-compatible-tier-auto-cancel",
		IsActive: 1,
	}
	connData := &shared.ConnectionData{
		APIKey:               "sk-tier-auto-cancel",
		ProviderSpecificData: map[string]any{"baseUrl": srv.URL},
	}
	const providerID = "openai-compatible-tier-auto-cancel"

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	t.Cleanup(cancelLeader)
	leaderDone := make(chan []LiveModel, 1)
	go func() {
		leaderDone <- h.resolveLiveCatalog(leaderCtx, conn, connData, providerID)
	}()

	select {
	case path := <-entered:
		if path != "/v1/models" {
			t.Fatalf("catalog path = %q, want /v1/models", path)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("upstream /models request never arrived")
	}

	// A second waiter joins the same cold flight while the leader is still
	// blocked upstream.
	followerDone := make(chan []LiveModel, 1)
	go func() {
		followerDone <- h.resolveLiveCatalog(context.Background(), conn, connData, providerID)
	}()

	// The leader's client disconnects. It must return before the upstream is
	// released: its select is on ctx.Done, not on the shared flight channel.
	cancelLeader()
	select {
	case got := <-leaderDone:
		if len(got) != 0 {
			t.Fatalf("cancelled caller got %v, want nil", idsOf(got))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled caller blocked on the shared flight instead of selecting its own ctx")
	}

	// The follower must still be waiting: nothing has answered it yet.
	select {
	case got := <-followerDone:
		t.Fatalf("follower returned before the upstream was released: %v", idsOf(got))
	default:
	}

	// Now let the upstream answer. The detached fetch must complete and serve
	// the follower even though the caller that started it is gone.
	unblock()
	select {
	case got := <-followerDone:
		if len(got) != 1 || got[0].ID != "m-shared" {
			t.Fatalf("follower got %v, want the shared result [m-shared]", idsOf(got))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follower never received the shared catalog")
	}

	if n := calls.Load(); n != 1 {
		t.Errorf("upstream calls = %d, want 1: cancellation must not split the flight", n)
	}
}
