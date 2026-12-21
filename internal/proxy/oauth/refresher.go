// Package oauth provides per-provider OAuth token refresh.
// Register custom refresh functions for providers that need non-standard OAuth flows.
package oauth

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

// TokenResult holds the result of a token refresh.
type TokenResult struct {
	AccessToken  string
	RefreshToken string
	ExpiresIn    int // seconds
	Scope        string
	ProjectID    string // provider-specific extra field
	APIKey       string

	// RetainedToken marks a fail-soft refresh: AccessToken is the caller's
	// existing token, not a freshly minted one, and ExpiresIn is unknown (0).
	// Transport, read and parse failures say nothing about the grant
	// (upstream decolua/9router#df51ed77), so the refresh reports the old
	// token with a nil error instead of a hard failure.
	//
	// A caller that persists tokens, stamps an expiry, clears an OAuth park
	// or otherwise treats the result as a rotation MUST check this first.
	RetainedToken bool

	// ProviderSpecificData carries the provider-specific fields a refresh
	// rotated (ChatGPT SIWC's earliestRefreshAt and scopes). The background
	// refresher merges them into the connection row; a provider that leaves
	// it nil changes nothing.
	ProviderSpecificData map[string]any
}

// Params holds all inputs for a refresh call.
type Params struct {
	Client       *http.Client
	Provider     string
	RefreshToken string
	AccessToken  string // current (possibly expired) token
	Force        bool
	// ConnectionID identifies the stored connection being refreshed. When set,
	// it keys deduplication so concurrent refreshes for the same connection
	// coalesce into one upstream OAuth call.
	ConnectionID string
	// ExpiresAt is when the current access token stops working. A refresher
	// whose provider gates refreshes by a not-before time (ChatGPT SIWC's
	// earliest_refresh_at) uses it to answer "keep the current token"
	// instead of failing a request the current token can still serve.
	ExpiresAt time.Time
	// ProviderSpecificData carries per-account OAuth material stored at login
	// time (e.g. Kiro clientId/clientSecret/region for AWS SSO OIDC refresh).
	ProviderSpecificData map[string]string
}

// Refresher refreshes an OAuth token for a specific provider.
type Refresher func(ctx context.Context, p *Params) (*TokenResult, error)

var (
	registryMu sync.RWMutex
	registry   = map[string]Refresher{}

	// DefaultOAuthTransport pools connections and keeps them alive across token
	// refreshes. A fresh transport per refresh would redo the TLS handshake with
	// the same few OAuth endpoints on every expiry, for every account.
	DefaultOAuthTransport = &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
	}

	// DefaultTransport is an alias for DefaultOAuthTransport.
	DefaultTransport = DefaultOAuthTransport

	// DefaultOAuthClient is the shared client every refresher gets when the
	// caller supplies none.
	DefaultOAuthClient = &http.Client{
		Transport: DefaultOAuthTransport,
		Timeout:   30 * time.Second,
	}

	// DefaultClient is an alias for DefaultOAuthClient.
	DefaultClient = DefaultOAuthClient
)

// Register adds a refresher for the given provider.
func Register(provider string, fn Refresher) {
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[provider] = fn
}

// Get returns the refresher for the given provider, or nil.
func Get(provider string) Refresher {
	registryMu.RLock()
	defer registryMu.RUnlock()
	return registry[provider]
}

// Unregister removes the refresher for a provider, restoring the entry to
// "none registered". Tests that register a stub under a real provider id need
// this to put the process-wide registry back the way they found it — a leaked
// stub silently changes what production code under test does.
func Unregister(provider string) {
	registryMu.Lock()
	defer registryMu.Unlock()
	delete(registry, provider)
}

// Refresh calls the provider's refresher, or falls back to standard OAuth2.
// Concurrent calls for the same connection — or for the same provider and
// refresh token when no connection id is given — collapse into one upstream
// OAuth call.
func Refresh(ctx context.Context, p *Params) (*TokenResult, error) {
	if p == nil {
		return nil, fmt.Errorf("oauth: params cannot be nil")
	}
	// The cancellation is checked before the registry lookup so a caller that
	// gave up is told so, rather than being told its provider is unknown.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fn := Get(p.Provider)
	if fn == nil {
		return nil, fmt.Errorf("no OAuth refresher for: %s", p.Provider)
	}

	// The client is injected into a copy: the caller's Params is its own, and
	// a refresher that reads p.Client must still see a usable one.
	pCopy := *p
	if pCopy.Client == nil {
		pCopy.Client = DefaultOAuthClient
	}

	call := func(ctx context.Context) (*TokenResult, error) { return fn(ctx, &pCopy) }
	if pCopy.ConnectionID != "" {
		return dedupRefreshKeyed(ctx, "conn:"+pCopy.ConnectionID, pCopy.Force, call)
	}
	return DedupRefresh(ctx, pCopy.Provider, pCopy.RefreshToken, pCopy.Force, call)
}

// StringMap flattens a connection providerSpecificData blob to the string
// fields refreshers need (clientId/clientSecret/region). Non-string values
// are dropped.
func StringMap(m map[string]any) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if s, ok := v.(string); ok && s != "" {
			out[k] = s
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
