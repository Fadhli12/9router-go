package dashboard

import (
	"context"
	"testing"
	"time"

	"9router/proxy/internal/proxy/oauth"
)

// A fail-soft refresh reports the old token with a nil error. The usage path
// must neither persist it as a rotation nor release the OAuth park: it is a
// "keep the stored credential" outcome, exactly like a refused exchange.
func TestRunUsageRefresh_RetainedTokenDoesNotPersistOrClearPark(t *testing.T) {
	repo, cleanup := setupTestDB(t)
	t.Cleanup(cleanup)

	registerStubRefresher(t, "ollama", func(_ context.Context, _ *oauth.Params) (*oauth.TokenResult, error) {
		return &oauth.TokenResult{AccessToken: "stale", RetainedToken: true}, nil
	})
	t.Cleanup(oauth.ResetRefreshCache)

	expired := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	park := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	payload := `{"accessToken":"stale","apiKey":"stale","refreshToken":"rt","expiresAt":"` + expired + `","oauthLockedUntil":"` + park + `","oauthFailureCount":2}`
	const connID = "conn-retained-usage"
	if err := repo.CreateProviderConnectionFull(context.Background(), connID, "ollama", "oauth", "Retained", nil, payload); err != nil {
		t.Fatalf("create connection: %v", err)
	}
	conn, err := repo.GetProviderConnectionByID(connID)
	if err != nil || conn == nil {
		t.Fatalf("read connection: %v", err)
	}

	h := &DashboardHandler{Repo: repo}
	snapshot := map[string]any{"accessToken": "stale", "refreshToken": "rt", "expiresAt": expired}
	outcome := h.runUsageRefresh(t.Context(), conn, usageCredentials{raw: snapshot, provider: "ollama"})

	if outcome.err != nil {
		t.Fatalf("runUsageRefresh error: %v", outcome.err)
	}
	if !outcome.attempted {
		t.Fatal("refresh was not attempted")
	}
	if outcome.refreshed {
		t.Fatal("a retained token must not be reported as refreshed")
	}

	stored := readConnectionData(t, repo, connID)
	if stored["accessToken"] != "stale" {
		t.Errorf("accessToken = %v, want the unchanged credential", stored["accessToken"])
	}
	if stored["expiresAt"] != expired {
		t.Errorf("expiresAt = %v, want the unchanged %q", stored["expiresAt"], expired)
	}
	if stored["oauthLockedUntil"] != park {
		t.Errorf("oauthLockedUntil = %v, want the preserved park %q", stored["oauthLockedUntil"], park)
	}
}

// persistUsageTokens is shared generic persistence: even a direct call with a
// retained result must write nothing.
func TestPersistUsageTokensRefusesRetainedToken(t *testing.T) {
	repo, cleanup := setupTestDB(t)
	t.Cleanup(cleanup)

	const connID = "conn-retained-persist"
	payload := `{"accessToken":"old","refreshToken":"old-rt"}`
	if err := repo.CreateProviderConnectionFull(context.Background(), connID, "ollama", "oauth", "Retained", nil, payload); err != nil {
		t.Fatalf("create connection: %v", err)
	}
	conn, err := repo.GetProviderConnectionByID(connID)
	if err != nil || conn == nil {
		t.Fatalf("read connection: %v", err)
	}

	raw := map[string]any{"accessToken": "old", "refreshToken": "old-rt"}
	h := &DashboardHandler{Repo: repo}
	h.persistUsageTokens(t.Context(), conn, raw, &oauth.TokenResult{AccessToken: "SHOULD-NOT-WRITE", RetainedToken: true})

	if raw["accessToken"] != "old" {
		t.Errorf("in-memory accessToken = %v, want old", raw["accessToken"])
	}
	stored := readConnectionData(t, repo, connID)
	if stored["accessToken"] != "old" {
		t.Errorf("stored accessToken = %v, want old", stored["accessToken"])
	}
}
