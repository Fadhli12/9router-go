package oauth

import (
	"context"
	json "encoding/json/v2"
	"sync/atomic"
	"testing"
	"time"

	"9router/proxy/internal/db"
	"9router/proxy/internal/resilience"
)

// A fail-soft refresh reports the old token with a nil error and ExpiresIn 0.
// Background refresh must not mistake that for a rotation: no fake 3600s
// expiry is stamped, the credential is untouched, and the park a transient
// failure earns is kept (so the two-minute tick does not hammer the endpoint).
func TestRefreshBackgroundConnection_RetainedTokenLeavesCredentialAndExpiry(t *testing.T) {
	ResetRefreshSlots()
	ResetRefreshCache()
	resilience.ResetSuspensions()
	t.Cleanup(resilience.ResetSuspensions)

	original := Get("kiro")
	var calls atomic.Int32
	Register("kiro", func(context.Context, *Params) (*TokenResult, error) {
		calls.Add(1)
		return &TokenResult{AccessToken: "at", RetainedToken: true}, nil
	})
	t.Cleanup(func() {
		Register("kiro", original)
		ResetRefreshSlots()
		ResetRefreshCache()
	})

	repo := setupBackgroundRepo(t)
	expiresAt := time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
	payload, err := json.Marshal(map[string]any{
		"accessToken":  "at",
		"refreshToken": "rt",
		"expiresAt":    expiresAt,
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	prio := 1
	const connID = "conn-bg-retained"
	if err := repo.CreateProviderConnectionFull(context.Background(), connID, "kiro", "oauth", "Kiro", &prio, string(payload)); err != nil {
		t.Fatalf("seed connection: %v", err)
	}

	due := ConnectionNeedingRefresh{ID: connID, Provider: "kiro", RefreshToken: "rt", AccessToken: "at"}
	refreshBackgroundConnection(context.Background(), repo, due)

	if got := calls.Load(); got != 1 {
		t.Fatalf("refresher called %d times, want 1", got)
	}
	conn, err := repo.GetProviderConnectionByID(connID)
	if err != nil {
		t.Fatalf("read connection: %v", err)
	}
	var stored map[string]any
	if err := json.Unmarshal([]byte(conn.Data), &stored); err != nil {
		t.Fatalf("unmarshal stored data: %v", err)
	}
	if got, _ := stored["accessToken"].(string); got != "at" {
		t.Errorf("accessToken = %q, want the unchanged credential", got)
	}
	if got, _ := stored["expiresAt"].(string); got != expiresAt {
		t.Errorf("expiresAt = %q, want the unchanged expiry %q (no 3600s substitution)", got, expiresAt)
	}
	until, parked := db.ConnectionOAuthLockUntil(conn.Data)
	if !parked || !until.After(time.Now()) {
		t.Fatalf("oauth park = %v (until %v), want a future one", parked, until)
	}

	// The park, not just the dedup cache, must stop the next tick.
	refreshBackgroundConnection(context.Background(), repo, due)
	if got := calls.Load(); got != 1 {
		t.Fatalf("refresher called %d times after the park, want 1", got)
	}
}
