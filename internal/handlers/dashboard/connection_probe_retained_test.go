package dashboard

import (
	"context"
	"testing"
	"time"

	"9router/proxy/internal/proxy/oauth"
)

// A Kiro fail-soft refresh is not a successful test: the probe must not stamp
// a new expiry, must not clear the OAuth park, and must not report refreshed.
func TestTestConnection_OAuthRetainedTokenDoesNotPersistOrClearPark(t *testing.T) {
	repo, cleanup := setupProbeTestDB(t)
	defer cleanup()

	const provider = "probe-retained-provider"
	original := oauth.Get(provider)
	oauth.Register(provider, func(_ context.Context, _ *oauth.Params) (*oauth.TokenResult, error) {
		return &oauth.TokenResult{AccessToken: "old", RetainedToken: true}, nil
	})
	t.Cleanup(func() {
		if original != nil {
			oauth.Register(provider, original)
			return
		}
		oauth.Unregister(provider)
	})

	expired := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	park := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	payload := `{"accessToken":"old","refreshToken":"rt","expiresAt":"` + expired + `","oauthLockedUntil":"` + park + `","oauthFailureCount":2}`
	const connID = "conn-retained-probe"
	if err := repo.CreateProviderConnectionFull(context.Background(), connID, provider, "oauth", "Retained", nil, payload); err != nil {
		t.Fatalf("create connection: %v", err)
	}

	oauthProbeConfigs[provider] = oauthProbeConfig{checkExpiry: true, refreshable: true}
	t.Cleanup(func() { delete(oauthProbeConfigs, provider) })

	_, body := postTestConnection(t, repo, connID)
	if body["valid"] != false {
		t.Fatalf("a retained token is not a successful refresh: %v", body)
	}
	if body["refreshed"] != false {
		t.Fatalf("refreshed must stay false: %v", body)
	}

	data := readConnectionData(t, repo, connID)
	if data["accessToken"] != "old" {
		t.Errorf("accessToken = %v, want the unchanged credential", data["accessToken"])
	}
	if data["expiresAt"] != expired {
		t.Errorf("expiresAt = %v, want the unchanged %q", data["expiresAt"], expired)
	}
	if data["oauthLockedUntil"] != park {
		t.Errorf("oauthLockedUntil = %v, want the preserved park %q", data["oauthLockedUntil"], park)
	}
	if _, ok := data["testStatus"]; ok {
		t.Errorf("testStatus = %v, want untouched", data["testStatus"])
	}
	if _, ok := data["lastError"]; ok {
		t.Errorf("lastError = %v, want untouched", data["lastError"])
	}
}

// Import validation can cache an empty retained result under the same
// provider+refresh-token key the probe uses. The probe must accept that marker
// instead of reading the empty token as a hard refresh failure and persisting
// an error status.
func TestTestConnection_OAuthEmptyRetainedTokenIsNotPersisted(t *testing.T) {
	repo, cleanup := setupProbeTestDB(t)
	defer cleanup()

	const provider = "kiro"
	original := oauth.Get(provider)
	oauth.ResetRefreshCache()
	oauth.ResetRefreshSlots()
	calls := 0
	oauth.Register(provider, func(_ context.Context, _ *oauth.Params) (*oauth.TokenResult, error) {
		calls++
		return &oauth.TokenResult{RetainedToken: true}, nil
	})
	t.Cleanup(func() {
		if original != nil {
			oauth.Register(provider, original)
		} else {
			oauth.Unregister(provider)
		}
		oauth.ResetRefreshCache()
		oauth.ResetRefreshSlots()
	})

	// Prime exactly like import validation: same provider and refresh token,
	// no current access token, so the cached result is an empty retained one.
	if _, err := oauth.Refresh(context.Background(), &oauth.Params{Provider: provider, RefreshToken: "rt"}); err != nil {
		t.Fatalf("prime retained cache: %v", err)
	}

	expired := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	park := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	payload := `{"accessToken":"old","refreshToken":"rt","expiresAt":"` + expired + `","oauthLockedUntil":"` + park + `","oauthFailureCount":2}`
	const connID = "conn-empty-retained-probe"
	if err := repo.CreateProviderConnectionFull(context.Background(), connID, provider, "oauth", "Retained", nil, payload); err != nil {
		t.Fatalf("create connection: %v", err)
	}
	before, err := repo.GetProviderConnectionByID(connID)
	if err != nil || before == nil {
		t.Fatalf("read connection: %v", err)
	}

	_, body := postTestConnection(t, repo, connID)
	if body["valid"] != false {
		t.Fatalf("an empty retained token must not be a success: %v", body)
	}
	if body["refreshed"] != false {
		t.Fatalf("refreshed must stay false: %v", body)
	}

	after, err := repo.GetProviderConnectionByID(connID)
	if err != nil || after == nil {
		t.Fatalf("read connection after probe: %v", err)
	}
	if after.Data != before.Data {
		t.Fatalf("connection data changed on an empty retained token:\nbefore=%s\nafter=%s", before.Data, after.Data)
	}
	if calls != 1 {
		t.Fatalf("refresher calls = %d, want 1 (the primed cache must answer the probe)", calls)
	}
}
