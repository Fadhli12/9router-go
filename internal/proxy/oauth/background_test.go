package oauth

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"9router/proxy/internal/db"
	"9router/proxy/internal/models"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/resilience"
)

func TestSelectConnectionsNeedingRefresh(t *testing.T) {
	now := time.Now()
	mk := func(id, authType, data string) *models.ProviderConnection {
		return &models.ProviderConnection{ID: id, Provider: "kiro", AuthType: authType, Data: data}
	}

	tests := []struct {
		name    string
		conn    *models.ProviderConnection
		suspend bool
		want    bool
	}{
		{
			name: "expiring oauth connection is due",
			conn: mk("c1", "oauth", `{"refreshToken":"rt","expiresAt":"`+now.Add(10*time.Minute).UTC().Format(time.RFC3339)+`"}`),
			want: true,
		},
		{
			name: "fresh oauth connection is not due",
			conn: mk("c2", "oauth", `{"refreshToken":"rt","expiresAt":"`+now.Add(2*time.Hour).UTC().Format(time.RFC3339)+`"}`),
			want: false,
		},
		{
			name: "apikey connection is not due",
			conn: mk("c3", "apikey", `{"apiKey":"sk","expiresAt":"`+now.Add(time.Minute).UTC().Format(time.RFC3339)+`"}`),
			want: false,
		},
		{
			name: "missing refresh token is not due",
			conn: mk("c4", "oauth", `{"expiresAt":"`+now.Add(time.Minute).UTC().Format(time.RFC3339)+`"}`),
			want: false,
		},
		{
			name: "missing expiry is not due",
			conn: mk("c5", "oauth", `{"refreshToken":"rt"}`),
			want: false,
		},
		{
			name: "parked connection is not retried on every tick",
			conn: mk("c6", "oauth", `{"refreshToken":"rt","expiresAt":"`+now.Add(time.Minute).UTC().Format(time.RFC3339)+`","oauthLockedUntil":"`+now.Add(20*time.Minute).UTC().Format(time.RFC3339)+`"}`),
			want: false,
		},
		{
			name: "expired park lets the connection back in",
			conn: mk("c7", "oauth", `{"refreshToken":"rt","expiresAt":"`+now.Add(time.Minute).UTC().Format(time.RFC3339)+`","oauthLockedUntil":"`+now.Add(-time.Minute).UTC().Format(time.RFC3339)+`"}`),
			want: true,
		},
		{
			name: "malformed park is not due-blocking",
			conn: mk("c8", "oauth", `{"refreshToken":"rt","expiresAt":"`+now.Add(time.Minute).UTC().Format(time.RFC3339)+`","oauthLockedUntil":"soon"}`),
			want: true,
		},
		{
			name: "active rateLimitedUntil skips background refresh",
			conn: mk("c9", "oauth", `{"refreshToken":"rt","expiresAt":"`+now.Add(time.Minute).UTC().Format(time.RFC3339)+`","rateLimitedUntil":"`+now.Add(24*time.Hour).UTC().Format(time.RFC3339)+`"}`),
			want: false,
		},
		{
			name: "suspended lastError skips background refresh",
			conn: mk("c10", "oauth", `{"refreshToken":"rt","expiresAt":"`+now.Add(time.Minute).UTC().Format(time.RFC3339)+`","lastError":{"status":403,"message":"Your User ID is temporarily suspended. We detected unusual user activity and locked it as a security precaution. kiro:temporarily_suspended"}}`),
			want: false,
		},
		{
			name:    "suspended provider is not refreshed",
			conn:    mk("c9", "oauth", `{"refreshToken":"rt","expiresAt":"`+now.Add(time.Minute).UTC().Format(time.RFC3339)+`"}`),
			suspend: true,
			want:    false,
		},
		{
			name: "suspended provider is not refreshed through an alias",
			conn: &models.ProviderConnection{
				ID: "c10", Provider: "kr", AuthType: "oauth",
				Data: `{"refreshToken":"rt","expiresAt":"` + now.Add(time.Minute).UTC().Format(time.RFC3339) + `"}`,
			},
			suspend: true,
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.suspend {
				resilience.RecordAccountSuspension("kiro", "acct-1", http.StatusForbidden, "suspended")
				t.Cleanup(resilience.ResetSuspensions)
			}
			got := SelectConnectionsNeedingRefresh([]*models.ProviderConnection{tt.conn}, now)
			if (len(got) > 0) != tt.want {
				t.Errorf("due = %v, want %v", len(got) > 0, tt.want)
			}
		})
	}
}

func TestRefreshKiroRegistered(t *testing.T) {
	if Get("kiro") == nil {
		t.Fatal("kiro refresher not registered")
	}
}

func TestRefreshKiroRejectsInvalidRegion(t *testing.T) {
	_, err := refreshKiro(context.Background(), &Params{
		RefreshToken:         "rt",
		ProviderSpecificData: map[string]string{"clientId": "cid", "clientSecret": "cs", "region": "evil;region"},
	})
	if err == nil || !strings.Contains(err.Error(), "invalid region") {
		t.Errorf("expected invalid region error, got %v", err)
	}
}

func setupBackgroundRepo(t *testing.T) *db.Repo {
	t.Helper()
	database, err := db.OpenDatabase(filepath.Join(t.TempDir(), "bg_oauth.sqlite"))
	if err != nil {
		t.Fatalf("OpenDatabase failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	const schema = `
	CREATE TABLE IF NOT EXISTS providerConnections (
		id TEXT PRIMARY KEY,
		provider TEXT NOT NULL,
		authType TEXT NOT NULL,
		name TEXT,
		email TEXT,
		priority INTEGER,
		isActive INTEGER DEFAULT 1,
		data TEXT NOT NULL DEFAULT '{}',
		createdAt TEXT NOT NULL DEFAULT (datetime('now')),
		updatedAt TEXT NOT NULL DEFAULT (datetime('now'))
	);`
	if _, err := database.Exec(schema); err != nil {
		t.Fatalf("exec schema failed: %v", err)
	}
	if err := db.EnsureAdditiveColumns(database); err != nil {
		t.Fatalf("EnsureAdditiveColumns failed: %v", err)
	}
	return db.NewRepo(database)
}

func TestRefreshBackgroundConnection_SkipsAlreadyRefreshedRow(t *testing.T) {
	ResetRefreshSlots()
	ResetRefreshCache()
	const prov = "bg-lock-skip-test"
	var calls atomic.Int32
	Register(prov, func(ctx context.Context, p *Params) (*TokenResult, error) {
		calls.Add(1)
		return nil, &providers.OAuthRefreshError{Status: http.StatusUnauthorized, Body: "invalid_grant"}
	})
	t.Cleanup(func() {
		Unregister(prov)
		ResetRefreshSlots()
		ResetRefreshCache()
	})

	repo := setupBackgroundRepo(t)
	freshPayload, _ := json.Marshal(map[string]any{
		"accessToken":  "fresh-at",
		"refreshToken": "fresh-rt",
		"expiresAt":    time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339),
	})
	prio := 1
	if err := repo.CreateProviderConnectionFull(context.Background(), "conn-bg-skip", prov, "oauth", "Fresh", &prio, string(freshPayload)); err != nil {
		t.Fatalf("seed connection: %v", err)
	}

	refreshBackgroundConnection(context.Background(), repo, ConnectionNeedingRefresh{
		ID:           "conn-bg-skip",
		Provider:     prov,
		RefreshToken: "stale-rt",
		AccessToken:  "stale-at",
	})

	if got := calls.Load(); got != 0 {
		t.Fatalf("refresher called %d times on already-fresh row, want 0", got)
	}
	conn, err := repo.GetProviderConnectionByID("conn-bg-skip")
	if err != nil {
		t.Fatalf("read connection: %v", err)
	}
	if _, locked := db.ConnectionOAuthLockUntil(conn.Data); locked {
		t.Fatal("healthy refreshed connection was wrongly parked for OAuth failure")
	}
}

func TestRefreshBackgroundConnection_SerializesWithRefreshLock(t *testing.T) {
	ResetRefreshSlots()
	ResetRefreshCache()
	const prov = "bg-lock-race-test"
	var calls atomic.Int32
	Register(prov, func(ctx context.Context, p *Params) (*TokenResult, error) {
		calls.Add(1)
		return nil, &providers.OAuthRefreshError{Status: http.StatusUnauthorized, Body: "invalid_grant"}
	})
	t.Cleanup(func() {
		Unregister(prov)
		ResetRefreshSlots()
		ResetRefreshCache()
	})

	repo := setupBackgroundRepo(t)
	expiringPayload, _ := json.Marshal(map[string]any{
		"accessToken":  "initial-at",
		"refreshToken": "initial-rt",
		"expiresAt":    time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339),
	})
	prio := 1
	if err := repo.CreateProviderConnectionFull(context.Background(), "conn-bg-race", prov, "oauth", "Race", &prio, string(expiringPayload)); err != nil {
		t.Fatalf("seed connection: %v", err)
	}

	inLock := make(chan struct{})
	releaseLock := make(chan struct{})
	var lockWG sync.WaitGroup
	lockWG.Add(1)
	go func() {
		defer lockWG.Done()
		_ = WithRefreshLock("conn-bg-race", func() error {
			close(inLock)
			<-releaseLock
			rotated, _ := json.Marshal(map[string]any{
				"accessToken":  "chat-at",
				"refreshToken": "chat-rt",
				"expiresAt":    time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339),
			})
			return repo.UpdateConnectionData(context.Background(), "conn-bg-race", string(rotated))
		})
	}()

	<-inLock
	bgDone := make(chan struct{})
	go func() {
		defer close(bgDone)
		refreshBackgroundConnection(context.Background(), repo, ConnectionNeedingRefresh{
			ID:           "conn-bg-race",
			Provider:     prov,
			RefreshToken: "initial-rt",
			AccessToken:  "initial-at",
		})
	}()

	// Keep the lock held long enough for an unlocked caller to enter Refresh.
	time.Sleep(40 * time.Millisecond)
	close(releaseLock)
	lockWG.Wait()
	<-bgDone

	if got := calls.Load(); got != 0 {
		t.Fatalf("background refresh ran %d times despite concurrent lock owner refreshing row, want 0", got)
	}
	conn, err := repo.GetProviderConnectionByID("conn-bg-race")
	if err != nil {
		t.Fatalf("read connection: %v", err)
	}
	if _, locked := db.ConnectionOAuthLockUntil(conn.Data); locked {
		t.Fatal("connection wrongly parked after lock owner rotated grant")
	}
	if !strings.Contains(conn.Data, "chat-rt") {
		t.Fatal("concurrent rotated refresh token was not preserved")
	}
}

func TestBackgroundRefreshShouldPark(t *testing.T) {
	transportErr := &url.Error{Op: "Post", URL: "https://oidc.us-east-1.amazonaws.com/token", Err: errors.New("connection reset by peer")}
	tests := []struct {
		name        string
		provider    string
		err         error
		ctxErr      error
		emptyResult bool
		want        bool
	}{
		{name: "kiro 403 is parked", provider: "kiro", err: &providers.OAuthRefreshError{Status: http.StatusForbidden}, want: true},
		{name: "kiro 429 is parked", provider: "kiro", err: &providers.OAuthRefreshError{Status: http.StatusTooManyRequests}, want: true},
		{name: "kiro 500 is parked", provider: "kiro", err: &providers.OAuthRefreshError{Status: http.StatusInternalServerError}, want: true},
		{name: "kiro 503 is parked", provider: "kiro", err: &providers.OAuthRefreshError{Status: http.StatusServiceUnavailable}, want: true},
		{name: "kiro failed transport is parked", provider: "kiro", err: transportErr, want: true},
		{name: "kiro empty result is parked", provider: "kiro", emptyResult: true, want: true},
		{name: "kiro dead 401 is parked", provider: "kiro", err: &providers.OAuthRefreshError{Status: http.StatusUnauthorized}, want: true},
		{name: "kiro dead 400 invalid_grant is parked", provider: "kiro", err: &providers.OAuthRefreshError{Status: http.StatusBadRequest, Body: "invalid_grant"}, want: true},
		{name: "kiro non-dead 400 is not parked", provider: "kiro", err: &providers.OAuthRefreshError{Status: http.StatusBadRequest, Body: "bad request"}, want: false},
		{name: "kiro context canceled is not parked", provider: "kiro", err: context.Canceled, want: false},
		{name: "kiro deadline exceeded is not parked", provider: "kiro", err: context.DeadlineExceeded, want: false},
		{name: "kiro empty result with canceled context is not parked", provider: "kiro", ctxErr: context.Canceled, emptyResult: true, want: false},
		{name: "kiro 403 with canceled context is not parked", provider: "kiro", err: &providers.OAuthRefreshError{Status: http.StatusForbidden}, ctxErr: context.Canceled, want: false},
		{name: "kiro alias 403 is parked", provider: "kr", err: &providers.OAuthRefreshError{Status: http.StatusForbidden}, want: true},
		{name: "non-kiro 500 is not parked", provider: "openai", err: &providers.OAuthRefreshError{Status: http.StatusInternalServerError}, want: false},
		{name: "non-kiro transport is not parked", provider: "openai", err: transportErr, want: false},
		{name: "non-kiro dead 401 is parked", provider: "openai", err: &providers.OAuthRefreshError{Status: http.StatusUnauthorized}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := backgroundRefreshShouldPark(tt.provider, tt.err, tt.ctxErr, tt.emptyResult); got != tt.want {
				t.Errorf("backgroundRefreshShouldPark() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSensitiveProvidersIncludesKiro(t *testing.T) {
	tests := []struct {
		provider string
		want     bool
	}{
		{provider: "kiro", want: true},
		{provider: "antigravity", want: true},
		{provider: "gemini-cli", want: true},
		{provider: "openai", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.provider, func(t *testing.T) {
			if got := sensitiveProviders[tt.provider]; got != tt.want {
				t.Errorf("sensitiveProviders[%q] = %v, want %v", tt.provider, got, tt.want)
			}
		})
	}
}

func TestRefreshBackgroundConnection_ParksKiroTransientFailures(t *testing.T) {
	transportErr := &url.Error{Op: "Post", URL: "https://oidc.us-east-1.amazonaws.com/token", Err: errors.New("connection reset by peer")}
	tests := []struct {
		name     string
		result   *TokenResult
		err      error
		wantPark bool
	}{
		{name: "403 OAuth error parks", err: &providers.OAuthRefreshError{Status: http.StatusForbidden, Body: "temporarily suspended"}, wantPark: true},
		{name: "429 OAuth error parks", err: &providers.OAuthRefreshError{Status: http.StatusTooManyRequests}, wantPark: true},
		{name: "500 OAuth error parks", err: &providers.OAuthRefreshError{Status: http.StatusInternalServerError}, wantPark: true},
		{name: "transport error parks", err: transportErr, wantPark: true},
		{name: "empty result parks", result: &TokenResult{}, wantPark: true},
		{name: "non-dead 400 does not park", err: &providers.OAuthRefreshError{Status: http.StatusBadRequest, Body: "bad request"}, wantPark: false},
		{name: "context cancellation does not park", err: context.Canceled, wantPark: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ResetRefreshSlots()
			ResetRefreshCache()
			resilience.ResetSuspensions()
			original := Get("kiro")
			var calls atomic.Int32
			Register("kiro", func(ctx context.Context, p *Params) (*TokenResult, error) {
				calls.Add(1)
				return tt.result, tt.err
			})
			t.Cleanup(func() {
				Register("kiro", original)
				ResetRefreshSlots()
				ResetRefreshCache()
				resilience.ResetSuspensions()
			})

			repo := setupBackgroundRepo(t)
			payload, _ := json.Marshal(map[string]any{
				"accessToken":  "at",
				"refreshToken": "rt",
				"expiresAt":    time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339),
			})
			prio := 1
			const connID = "conn-bg-kiro-park"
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
			until, parked := db.ConnectionOAuthLockUntil(conn.Data)
			if parked != tt.wantPark {
				t.Fatalf("parked = %v, want %v (data=%s)", parked, tt.wantPark, conn.Data)
			}
			if !tt.wantPark {
				return
			}
			if !until.After(time.Now()) {
				t.Fatalf("park expires at %s, want a future window", until.Format(time.RFC3339))
			}
			// The next tick must be stopped by the persisted park, not call again.
			refreshBackgroundConnection(context.Background(), repo, due)
			if got := calls.Load(); got != 1 {
				t.Fatalf("refresher called %d times after the park, want 1", got)
			}
		})
	}
}
