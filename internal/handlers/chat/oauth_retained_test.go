package chat

import (
	"context"
	json "encoding/json/v2"
	"testing"
	"time"

	"9router/proxy/internal/db"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/proxy/oauth"
)

// retainedOAuthData is an expired connection that is also parked: a fail-soft
// refresh must leave both the credential/expiry and the park exactly as they are.
func retainedOAuthData(t *testing.T) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"accessToken":       "stale-token",
		"refreshToken":      "rt-retained",
		"expiresAt":         time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
		"oauthLockedUntil":  time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"oauthFailureCount": 2,
		"testStatus":        providers.StatusReauthRequired,
		"projectId":         "project-1",
	})
	if err != nil {
		t.Fatalf("marshal connection data: %v", err)
	}
	return string(raw)
}

func installRetainedRefresher(t *testing.T, token string) {
	t.Helper()
	oauth.ResetRefreshCache()
	oauth.ResetRefreshSlots()
	previous := oauth.Get(oauthLockTestProvider)
	oauth.Register(oauthLockTestProvider, func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
		return &oauth.TokenResult{AccessToken: token, RetainedToken: true}, nil
	})
	t.Cleanup(func() {
		oauth.Register(oauthLockTestProvider, previous)
		oauth.ResetRefreshCache()
		oauth.ResetRefreshSlots()
	})
}

func TestLazyOAuthRefreshRetainedTokenKeepsCredentialAndPark(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	dropSeededConn(t, database)
	installRetainedRefresher(t, "stale-token")
	insertOAuthConn(t, database, "conn-retained-lazy", 1, retainedOAuthData(t))

	h := NewChatHandler(db.NewRepo(database))
	before := string(mustConnData(t, database, "conn-retained-lazy"))
	got, _, err := h.RefreshOAuthTokenIfExpired("conn-retained-lazy", "stale-token")
	if err != nil {
		t.Fatalf("RefreshOAuthTokenIfExpired error: %v", err)
	}
	if got != "stale-token" {
		t.Fatalf("token = %q, want the unchanged credential", got)
	}
	after := string(mustConnData(t, database, "conn-retained-lazy"))
	if after != before {
		t.Fatalf("connection data changed on a retained token:\nbefore=%s\nafter=%s", before, after)
	}
	if _, parked := db.ConnectionOAuthLockUntil(after); !parked {
		t.Fatal("the OAuth park was cleared by a refresh that never happened")
	}
}

func TestForcedOAuthRefreshRetainedTokenKeepsCredentialAndPark(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	dropSeededConn(t, database)
	installRetainedRefresher(t, "stale-token")
	insertOAuthConn(t, database, "conn-retained-force", 1, retainedOAuthData(t))

	h := NewChatHandler(db.NewRepo(database))
	before := string(mustConnData(t, database, "conn-retained-force"))
	got, _, err := h.ForceRefreshOAuthToken("conn-retained-force")
	if err != nil {
		t.Fatalf("ForceRefreshOAuthToken error: %v", err)
	}
	if got != "stale-token" {
		t.Fatalf("token = %q, want the unchanged credential", got)
	}
	after := string(mustConnData(t, database, "conn-retained-force"))
	if after != before {
		t.Fatalf("connection data changed on a retained token:\nbefore=%s\nafter=%s", before, after)
	}
	if _, parked := db.ConnectionOAuthLockUntil(after); !parked {
		t.Fatal("the OAuth park was cleared by a refresh that never happened")
	}
}

func TestForcedOAuthRefreshRetainedTokenNeverReturnsEmpty(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	dropSeededConn(t, database)
	installRetainedRefresher(t, "")
	raw, err := json.Marshal(map[string]any{
		"refreshToken": "rt-retained",
		"apiKey":       "api-key-token",
		"expiresAt":    time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("marshal connection data: %v", err)
	}
	insertOAuthConn(t, database, "conn-retained-apikey", 1, string(raw))

	h := NewChatHandler(db.NewRepo(database))
	got, _, err := h.ForceRefreshOAuthToken("conn-retained-apikey")
	if err != nil {
		t.Fatalf("ForceRefreshOAuthToken error: %v", err)
	}
	if got != "api-key-token" {
		t.Fatalf("token = %q, want the stored apiKey fallback (never empty)", got)
	}
}
