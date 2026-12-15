package guardrails

import (
	"context"
	"sync"
	"testing"
)

// countingStore counts ListGuardrailPolicies calls per scope so a test can
// prove how many policy queries one request costs.
type countingStore struct {
	mu      sync.Mutex
	calls   map[string]int
	byScope map[string][]policy
}

func newCountingStore() *countingStore {
	return &countingStore{calls: map[string]int{}, byScope: map[string][]policy{}}
}

func (s *countingStore) ListGuardrailPolicies(scope, scopeID string) ([]policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[scope+"/"+scopeID]++
	return s.byScope[scope+"/"+scopeID], nil
}

func (s *countingStore) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		n += c
	}
	return n
}

// TestResolveForRequestMemoizesPerTarget pins the per-request resolution cost:
// the outbound tap resolves once per failover attempt, and the target does not
// change between attempts, so the memo must collapse repeated resolutions of
// the same target to one — including the nil-engine case (an install with no
// policies must not re-query on every attempt).
func TestResolveForRequestMemoizesPerTarget(t *testing.T) {
	store := newCountingStore()
	store.byScope["global/"] = []policy{{Config: `{"detectors":["pii"],"action":"block"}`}}
	target := Target{APIKeyID: "k1", Model: "m1"} // chain: global, model, apikey

	ctx := WithResolveMemo(context.Background())
	if again := WithResolveMemo(ctx); again.Value(resolveMemoKey{}) != ctx.Value(resolveMemoKey{}) {
		t.Fatal("WithResolveMemo is not idempotent: the second install replaced the memo")
	}

	engine, err := ResolveForRequest(ctx, store, target)
	if err != nil || engine == nil || !engine.Enabled() {
		t.Fatalf("first resolve: engine = %v, err = %v, want an enabled engine", engine, err)
	}
	if n := store.total(); n != 3 {
		t.Fatalf("first resolution queried %d scopes, want 3 (global, model, apikey)", n)
	}

	// Same target again (the next failover attempt): zero new queries, same engine.
	engine2, err := ResolveForRequest(ctx, store, target)
	if err != nil || engine2 == nil {
		t.Fatalf("memoized resolve: engine = %v, err = %v", engine2, err)
	}
	if n := store.total(); n != 3 {
		t.Errorf("second resolution of the same target queried again: total %d, want 3", n)
	}

	// A different target resolves afresh.
	if _, err := ResolveForRequest(ctx, store, Target{APIKeyID: "k2", Model: "m1"}); err != nil {
		t.Fatalf("resolve k2: %v", err)
	}
	if n := store.total(); n != 6 {
		t.Errorf("new target added %d queries, want 3 more (total 6)", n-3)
	}

	// A fresh request gets a fresh memo: the same target queries again.
	if _, err := ResolveForRequest(WithResolveMemo(context.Background()), store, target); err != nil {
		t.Fatalf("resolve on fresh ctx: %v", err)
	}
	if n := store.total(); n != 9 {
		t.Errorf("fresh request re-queried: total %d, want 9 — nothing may be stale across requests", n)
	}
}

// TestResolveForRequestConcurrentFanout pins the fusion-panel contract: every
// panel of one request shares the request context, so they share the resolve
// memo. Concurrent resolutions must be race-free, and each target must keep its
// own engine even while another panel resolves a different override.
func TestResolveForRequestConcurrentFanout(t *testing.T) {
	store := newCountingStore()
	store.byScope["model/m-pii"] = []policy{{Config: `{"detectors":["pii"],"action":"mask"}`}}
	store.byScope["model/m-injection"] = []policy{{Config: `{"detectors":["injection"],"action":"block"}`}}
	store.byScope["apikey/k-secrets"] = []policy{{Config: `{"detectors":["secrets"],"action":"block"}`}}

	exactly := func(e *Engine, group string) bool {
		if e == nil || !e.Enabled() {
			return false
		}
		for _, g := range []string{"pii", "injection", "secrets"} {
			if e.runs(g) != (g == group) {
				return false
			}
		}
		return true
	}

	cases := []struct {
		name   string
		target Target
		want   func(*Engine) bool
	}{
		{"model pii override", Target{Model: "m-pii"}, func(e *Engine) bool { return exactly(e, "pii") }},
		{"model injection override", Target{Model: "m-injection"}, func(e *Engine) bool { return exactly(e, "injection") }},
		{"api key secrets override", Target{APIKeyID: "k-secrets"}, func(e *Engine) bool { return exactly(e, "secrets") }},
		// The most specific scope wins even while both are resolved
		// concurrently: the apikey policy overrides the model one.
		{"apikey overrides model", Target{Model: "m-pii", APIKeyID: "k-secrets"}, func(e *Engine) bool { return exactly(e, "secrets") }},
		{"no policy", Target{Model: "m-none"}, func(e *Engine) bool { return e == nil }},
	}

	ctx := WithResolveMemo(context.Background())
	const goroutines = 64
	var wg sync.WaitGroup
	failures := make(chan string, goroutines)
	for g := 0; g < goroutines; g++ {
		c := cases[g%len(cases)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				engine, err := ResolveForRequest(ctx, store, c.target)
				if err != nil {
					failures <- c.name + ": " + err.Error()
					return
				}
				if !c.want(engine) {
					failures <- c.name + ": wrong engine for target"
					return
				}
			}
		}()
	}
	wg.Wait()
	close(failures)
	for msg := range failures {
		t.Error(msg)
	}

	// Every target the fanout touched is memoized: a later resolution must not
	// query the store again.
	before := store.total()
	for _, c := range cases {
		if _, err := ResolveForRequest(ctx, store, c.target); err != nil {
			t.Fatalf("%s: memoized resolve: %v", c.name, err)
		}
	}
	if after := store.total(); after != before {
		t.Errorf("memoized targets queried again after the fanout: %d new calls, want 0", after-before)
	}
}

// TestResolveForRequestMemoizesNilEngine proves the no-policy case is also
// memoized: without it, every failover attempt of every request re-runs the
// whole scope chain even when no policy exists anywhere.
func TestResolveForRequestMemoizesNilEngine(t *testing.T) {
	store := newCountingStore() // no policies at all
	target := Target{APIKeyID: "k1"}

	ctx := WithResolveMemo(context.Background())
	engine, err := ResolveForRequest(ctx, store, target)
	if err != nil || engine != nil {
		t.Fatalf("empty store: engine = %v, err = %v, want nil engine", engine, err)
	}
	if n := store.total(); n != 2 {
		t.Fatalf("first nil resolution queried %d scopes, want 2 (global, apikey)", n)
	}
	for i := 0; i < 5; i++ { // five failover attempts
		if engine, _ := ResolveForRequest(ctx, store, target); engine != nil {
			t.Fatal("nil result must stay nil on memo hit")
		}
	}
	if n := store.total(); n != 2 {
		t.Errorf("5 memo hits after one resolution: total %d, want 2", n)
	}

	// Without a memo on the context, behaviour is exactly Resolve's.
	if _, err := ResolveForRequest(context.Background(), store, target); err != nil {
		t.Fatalf("no-memo resolve: %v", err)
	}
	if n := store.total(); n != 4 {
		t.Errorf("context without memo must not reuse anything: total %d, want 4", n)
	}
}
