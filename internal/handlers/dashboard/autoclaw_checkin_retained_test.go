package dashboard

import (
	"context"
	"testing"

	"9router/proxy/internal/autoclawcheckin"
	"9router/proxy/internal/proxy/oauth"
)

// AutoClaw's own refresher never sets the marker, but the persist helper is
// shared generic code: a retained result must be refused rather than written
// back as a rotation.
func TestPersistAutoClawCheckinTokensRefusesRetainedToken(t *testing.T) {
	repo, cleanup := setupTestDB(t)
	t.Cleanup(cleanup)

	const connID = "conn-autoclaw-retained"
	payload := `{"accessToken":"old","refreshToken":"old-rt","apiKey":"old-rt|dev|key"}`
	if err := repo.CreateProviderConnectionFull(context.Background(), connID, "autoclaw", "oauth", "AutoClaw", nil, payload); err != nil {
		t.Fatalf("create connection: %v", err)
	}
	conn, err := repo.GetProviderConnectionByID(connID)
	if err != nil || conn == nil {
		t.Fatalf("read connection: %v", err)
	}

	raw := map[string]any{"accessToken": "old", "refreshToken": "old-rt", "apiKey": "old-rt|dev|key"}
	h := &DashboardHandler{Repo: repo}
	h.persistAutoClawCheckinTokens(t.Context(), conn, raw,
		&oauth.TokenResult{AccessToken: "SHOULD-NOT-WRITE", RetainedToken: true}, autoclawcheckin.Account{})

	if raw["accessToken"] != "old" {
		t.Errorf("in-memory accessToken = %v, want old", raw["accessToken"])
	}
	stored := readConnectionData(t, repo, connID)
	if stored["accessToken"] != "old" {
		t.Errorf("stored accessToken = %v, want old", stored["accessToken"])
	}
}
