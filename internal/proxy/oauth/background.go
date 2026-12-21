package oauth

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"9router/proxy/internal/db"
	"9router/proxy/internal/models"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/resilience"
)

// Refresh when expiry is within 30 minutes (upstream BACKGROUND_REFRESH_LEAD_MS parity).
const (
	backgroundRefreshLead     = 30 * time.Minute
	backgroundRefreshInterval = 2 * time.Minute
	backgroundInitialDelay    = 10 * time.Second
	backgroundNormalDelay     = 1500 * time.Millisecond
	backgroundSensitiveDelay  = 12 * time.Second
	// defaultBackgroundExpiresIn is used when a token endpoint omits
	// expiresIn, so the refreshed token is not stamped as already-expired.
	defaultBackgroundExpiresIn = 3600
)

// sensitiveProviders mirrors upstream SENSITIVE_PROVIDERS: Google Cloud and Kiro
// accounts get a longer gap between refreshes to avoid bursting the token endpoint.
var sensitiveProviders = map[string]bool{
	"antigravity": true,
	"gemini-cli":  true,
	"agy-acp":     true,
	"kiro":        true,
}

var (
	bgMu      sync.Mutex
	bgStarted bool
)

// ConnectionNeedingRefresh mirrors upstream selectConnectionsNeedingRefresh:
// an active OAuth connection with a refreshToken whose access token expires
// within the lead window.
type ConnectionNeedingRefresh struct {
	ID                   string
	Provider             string
	RefreshToken         string
	AccessToken          string
	ExpiresAt            time.Time
	ProviderSpecificData map[string]string
}

// SelectConnectionsNeedingRefresh is the pure selection step, exported for tests.
func SelectConnectionsNeedingRefresh(conns []*models.ProviderConnection, now time.Time) []ConnectionNeedingRefresh {
	var out []ConnectionNeedingRefresh
	for _, c := range conns {
		if c == nil {
			continue
		}
		var data struct {
			AccessToken        string         `json:"accessToken"`
			RefreshToken       string         `json:"refreshToken"`
			ExpiresAt          string         `json:"expiresAt"`
			RateLimitedUntil   string         `json:"rateLimitedUntil"`
			AccountLockedUntil string         `json:"accountLockedUntil"`
			LastError          any            `json:"lastError"`
			PSD                map[string]any `json:"providerSpecificData"`
		}
		if c.Data != "" {
			_ = json.Unmarshal([]byte(c.Data), &data)
		}
		if !strings.EqualFold(strings.ReplaceAll(c.AuthType, "_", ""), "oauth") {
			continue
		}
		if strings.TrimSpace(data.RefreshToken) == "" {
			continue
		}
		// A halted provider is not refreshed at all: its pool is suspended until
		// an operator clears the latch, and refreshing the accounts would only
		// spend token calls against the same verdict that halted it.
		if resilience.IsProviderSuspended(providers.ResolveAlias(c.Provider)) {
			continue
		}
		// A grant the provider already rejected is not retried on every tick:
		// the account stays parked until its cooldown expires, or until it is
		// re-logged in and the row is rewritten.
		if until, ok := db.ConnectionOAuthLockUntil(c.Data); ok && until.After(now) {
			continue
		}
		// An account parked for a spent monthly quota or rate-limit window, or
		// flagged as suspended in lastError, should not be background-refreshed
		// every 30 minutes while idle: refreshing 30+ parked accounts in a loop
		// generates >1,400 daily token refreshes from one IP with zero traffic.
		if until, err := time.Parse(time.RFC3339, strings.TrimSpace(data.RateLimitedUntil)); err == nil && until.After(now) {
			continue
		}
		if until, err := time.Parse(time.RFC3339, strings.TrimSpace(data.AccountLockedUntil)); err == nil && until.After(now) {
			continue
		}
		if connectionLastErrorLooksSuspended(data.LastError) {
			continue
		}
		exp, err := time.Parse(time.RFC3339, strings.TrimSpace(data.ExpiresAt))
		if err != nil {
			continue
		}
		if exp.Sub(now) < backgroundRefreshLead {
			out = append(out, ConnectionNeedingRefresh{
				ID:                   c.ID,
				Provider:             c.Provider,
				RefreshToken:         data.RefreshToken,
				AccessToken:          data.AccessToken,
				ExpiresAt:            exp,
				ProviderSpecificData: StringMap(data.PSD),
			})
		}
	}
	return out
}

func connectionLastErrorLooksSuspended(lastErr any) bool {
	switch v := lastErr.(type) {
	case string:
		return providers.LooksLikeAccountSuspension(0, v)
	case map[string]any:
		if msg, ok := v["message"].(string); ok {
			return providers.LooksLikeAccountSuspension(0, msg)
		}
	}
	return false
}

// StartBackgroundRefresh launches the proactive OAuth token refresh loop
// (upstream backgroundTokenRefresh.js parity). Safe to call multiple times.
// Fail-open: per-connection and per-tick failures are logged, never fatal.
func StartBackgroundRefresh(ctx context.Context, repo *db.Repo) {
	bgMu.Lock()
	if bgStarted {
		bgMu.Unlock()
		return
	}
	bgStarted = true
	bgMu.Unlock()

	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(backgroundInitialDelay):
		}

		ticker := time.NewTicker(backgroundRefreshInterval)
		defer ticker.Stop()

		runBackgroundRefreshTick(ctx, repo)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runBackgroundRefreshTick(ctx, repo)
			}
		}
	}()
}

// runBackgroundRefreshTick refreshes every due connection, sequentially with
// inter-account delays (upstream parity: Google accounts spaced 12s + jitter).
func runBackgroundRefreshTick(ctx context.Context, repo *db.Repo) {
	if repo == nil {
		return
	}
	conns, err := repo.GetProviderConnections("", true)
	if err != nil {
		log.Printf("[BG_TOKEN_REFRESH] load active connections failed: %v", err)
		return
	}

	due := SelectConnectionsNeedingRefresh(conns, time.Now())
	for i, c := range due {
		refreshBackgroundConnection(ctx, repo, c)
		if i < len(due)-1 {
			delay := backgroundNormalDelay
			if sensitiveProviders[c.Provider] {
				delay = backgroundSensitiveDelay
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		}
	}
}

// backgroundRefreshShouldPark reports whether a failed background refresh is
// worth persisting as an OAuth park. A dead grant is parked for every provider:
// IsRefreshGrantDead covers 401 plus the 400 invalid_grant shape minimax-code
// (-global) and xAI return for a revoked token, and only a re-login repairs it.
// Kiro also gets parked on the failures that do not prove the grant is dead
// (403, 429, 5xx, transport, empty result, retained token): the tick runs every
// two minutes, so without the persisted backoff one bad endpoint answer is
// retried forever.
// Context cancellation is never parked: it means the caller gave up, not that
// the credential is bad.
func backgroundRefreshShouldPark(provider string, err, ctxErr error, emptyResult bool) bool {
	if ctxErr != nil || errors.Is(err, context.Canceled) {
		return false
	}
	if providers.IsRefreshGrantDead(err) {
		return true
	}
	if providers.ResolveAlias(provider) != "kiro" {
		return false
	}
	return emptyResult || isTransientRefreshFailure(err)
}

// isTransientRefreshFailure matches the token-endpoint answers that are worth
// backing off but do not prove the grant is gone: 403, 429, 5xx, or a transport
// error (http.Client wraps those in *url.Error). A 400 that is not a dead grant
// and a malformed response are left alone.
func isTransientRefreshFailure(err error) bool {
	if err == nil {
		return false
	}
	var refreshErr *providers.OAuthRefreshError
	if errors.As(err, &refreshErr) {
		return refreshErr.Status == http.StatusForbidden ||
			refreshErr.Status == http.StatusTooManyRequests ||
			refreshErr.Status >= http.StatusInternalServerError
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

// backgroundRefreshFailureStatus is the status recorded on the park. A token
// endpoint that answered carries its own status; a dead grant without one reads
// as 401 (the historical default), and a transport failure reads as 503.
func backgroundRefreshFailureStatus(err error) int {
	var refreshErr *providers.OAuthRefreshError
	if errors.As(err, &refreshErr) && refreshErr.Status != 0 {
		return refreshErr.Status
	}
	if providers.IsRefreshGrantDead(err) {
		return http.StatusUnauthorized
	}
	return http.StatusServiceUnavailable
}

// refreshBackgroundConnection refreshes one due connection under the
// per-connection refresh lock, re-reading the row first so it does not spend
// a single-use refresh token that a concurrent request already rotated.
func refreshBackgroundConnection(ctx context.Context, repo *db.Repo, c ConnectionNeedingRefresh) {
	if repo == nil || c.ID == "" {
		return
	}
	_ = WithRefreshLock(c.ID, func() error {
		conn, err := repo.GetProviderConnectionByID(c.ID)
		if err != nil || conn == nil {
			log.Printf("[BG_TOKEN_REFRESH] read row failed conn=%s: %v", c.ID, err)
			return nil
		}
		if conn.IsActive == 0 {
			return nil
		}
		due := SelectConnectionsNeedingRefresh([]*models.ProviderConnection{conn}, time.Now())
		if len(due) == 0 {
			return nil
		}
		fresh := due[0]
		// Re-check immediately before the call: the latch can close between the
		// selection above and this refresh (another account of the same provider
		// getting suspended), and spending a token call after that is pointless.
		if resilience.IsProviderSuspended(providers.ResolveAlias(fresh.Provider)) {
			return nil
		}

		result, err := Refresh(ctx, &Params{
			Client:               defaultRefreshHTTPClient,
			Provider:             fresh.Provider,
			RefreshToken:         fresh.RefreshToken,
			AccessToken:          fresh.AccessToken,
			ExpiresAt:            fresh.ExpiresAt,
			ProviderSpecificData: fresh.ProviderSpecificData,
		})
		// A RetainedToken result is the fail-soft contract, not a rotation: the
		// old access token and its expiry are unchanged (upstream
		// decolua/9router#df51ed77). Treat it as a no-fresh-token outcome so
		// nothing is persisted and no park is cleared; the existing temporary
		// backoff containment below still parks Kiro, and a cancelled context
		// is still never parked.
		if err != nil || result == nil || result.AccessToken == "" || result.RetainedToken {
			emptyResult := err == nil && (result == nil || result.AccessToken == "" || result.RetainedToken)
			refreshErr := err
			if refreshErr == nil {
				if result != nil && result.RetainedToken {
					refreshErr = errors.New("refresh retained the current token")
				} else {
					refreshErr = errors.New("empty access token in refresh result")
				}
			}
			log.Printf("[BG_TOKEN_REFRESH] refresh failed conn=%s provider=%s: %v", c.ID, fresh.Provider, refreshErr)
			// Record the rejection so the tick, and the request path, stop
			// hammering the token endpoint. A dead grant is parked for every
			// provider because only a re-login fixes it; Kiro's transient
			// failures are parked too, because the 2-minute tick would otherwise
			// retry 403/429/5xx/transport/empty-or-retained-result forever with no backoff.
			// A cancelled context is never parked: the caller gave up, which
			// says nothing about the grant.
			if backgroundRefreshShouldPark(fresh.Provider, err, ctx.Err(), emptyResult) {
				if until, failures, lockErr := repo.RecordConnectionOAuthFailure(c.ID, backgroundRefreshFailureStatus(err), refreshErr); lockErr != nil {
					log.Printf("[BG_TOKEN_REFRESH] park failed conn=%s: %v", c.ID, lockErr)
				} else {
					log.Printf("[BG_TOKEN_REFRESH] parked conn=%s until=%s failures=%d", c.ID, until.Format(time.RFC3339), failures)
				}
			}
			return nil
		}

		var existing map[string]any
		if conn.Data != "" {
			_ = json.Unmarshal([]byte(conn.Data), &existing)
		}
		if existing == nil {
			existing = make(map[string]any)
		}
		// A provider that omits expiresIn yields ExpiresIn=0; feeding that to
		// BuildConnectionUpdate stamps expiresAt=now, so the next tick re-selects
		// this connection forever. Fall back to a conservative window.
		refreshed := result
		if refreshed.ExpiresIn <= 0 {
			refreshed = &TokenResult{
				AccessToken:  result.AccessToken,
				RefreshToken: result.RefreshToken,
				ExpiresIn:    defaultBackgroundExpiresIn,
				Scope:        result.Scope,
				ProjectID:    result.ProjectID,
			}
		}
		prevAccess, _ := existing["accessToken"].(string)
		SyncMirroredAPIKey(existing, fresh.Provider, prevAccess, refreshed.AccessToken)
		for k, v := range BuildConnectionUpdate(refreshed) {
			existing[k] = v
		}
		if result.ProjectID != "" {
			existing["projectId"] = result.ProjectID
		}
		// A refresher that rotated provider-specific material (ChatGPT
		// SIWC's earliestRefreshAt / scopes) merges it into the stored
		// providerSpecificData so the next refresh reads the new values.
		if len(result.ProviderSpecificData) > 0 {
			psd, _ := existing["providerSpecificData"].(map[string]any)
			if psd == nil {
				psd = map[string]any{}
			}
			for k, v := range result.ProviderSpecificData {
				psd[k] = v
			}
			existing["providerSpecificData"] = psd
		}
		merged, err := json.Marshal(existing)
		if err != nil {
			log.Printf("[BG_TOKEN_REFRESH] marshal failed conn=%s: %v", c.ID, err)
			return nil
		}
		if err := repo.UpdateConnectionData(ctx, c.ID, string(merged)); err != nil {
			log.Printf("[BG_TOKEN_REFRESH] persist failed conn=%s: %v", c.ID, err)
			return nil
		}
		// A successful refresh sheds the quarantine marker so the account is
		// selectable again on the next tick instead of staying parked out of
		// rotation for the rest of the cooldown window.
		if err := repo.ClearConnectionOAuthLock(c.ID); err != nil {
			log.Printf("[BG_TOKEN_REFRESH] clear lock failed conn=%s: %v", c.ID, err)
		}
		log.Printf("[BG_TOKEN_REFRESH] refreshed conn=%s provider=%s", c.ID, fresh.Provider)
		return nil
	})
}
