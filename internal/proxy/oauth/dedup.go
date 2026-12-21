package oauth

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"9router/proxy/internal/providers"
)

const (
	refreshResultTTL       = 10 * time.Second
	refreshCacheMaxEntries = 512
)

type refreshCacheEntry struct {
	result    *TokenResult
	expiresAt time.Time
}

var (
	refreshFlight singleflight.Group
	refreshMu     sync.Mutex
	refreshCache  = make(map[string]refreshCacheEntry)
)

func cacheKey(provider, oldToken string) string {
	normalizedProvider := providers.ResolveAlias(provider)
	return normalizedProvider + ":" + oldToken
}

func getCachedRefresh(key string) *TokenResult {
	refreshMu.Lock()
	defer refreshMu.Unlock()
	entry, ok := refreshCache[key]
	if !ok {
		return nil
	}
	if time.Now().After(entry.expiresAt) {
		delete(refreshCache, key)
		return nil
	}
	return entry.result
}

func storeRefresh(key string, result *TokenResult) {
	refreshMu.Lock()
	defer refreshMu.Unlock()
	if len(refreshCache) >= refreshCacheMaxEntries {
		now := time.Now()
		for k, v := range refreshCache {
			if now.After(v.expiresAt) {
				delete(refreshCache, k)
			}
		}
		if len(refreshCache) >= refreshCacheMaxEntries {
			for k := range refreshCache {
				delete(refreshCache, k)
				break
			}
		}
	}
	refreshCache[key] = refreshCacheEntry{
		result:    result,
		expiresAt: time.Now().Add(refreshResultTTL),
	}
}

func CopyTokenResult(result *TokenResult) *TokenResult {
	if result == nil {
		return nil
	}
	copied := &TokenResult{
		AccessToken:   result.AccessToken,
		RefreshToken:  result.RefreshToken,
		ExpiresIn:     result.ExpiresIn,
		Scope:         result.Scope,
		ProjectID:     result.ProjectID,
		APIKey:        result.APIKey,
		RetainedToken: result.RetainedToken,
	}
	// ProviderSpecificData rides along: the background refresher merges it into
	// the stored row (refreshBackgroundConnection), so dropping it here
	// silently discarded a provider's rotated material — ChatGPT SIWC's
	// earliestRefreshAt, and google-ai-plan's dpop-nonce, without which the
	// next redeem is refused once.
	if len(result.ProviderSpecificData) > 0 {
		copied.ProviderSpecificData = make(map[string]any, len(result.ProviderSpecificData))
		for k, v := range result.ProviderSpecificData {
			copied.ProviderSpecificData[k] = v
		}
	}
	return copied
}

func DedupRefresh(ctx context.Context, provider, oldToken string, force bool, fn func(ctx context.Context) (*TokenResult, error)) (*TokenResult, error) {
	if oldToken == "" || provider == "" {
		return fn(ctx)
	}
	return dedupRefreshKeyed(ctx, cacheKey(provider, oldToken), force, fn)
}

// dedupRefreshKeyed is the collapse itself, with the key chosen by the caller.
// Refresh keys by connection id when it has one: one stored account can carry
// several refresh tokens over a turn, and keying on the token would let the
// same account issue a second upstream OAuth call while the first is in flight.
func dedupRefreshKeyed(ctx context.Context, key string, force bool, fn func(ctx context.Context) (*TokenResult, error)) (*TokenResult, error) {
	if key == "" {
		return fn(ctx)
	}

	if !force {
		if cached := getCachedRefresh(key); cached != nil {
			return CopyTokenResult(cached), nil
		}
	}

	res, err, _ := refreshFlight.Do(key, func() (any, error) {
		if !force {
			if cached := getCachedRefresh(key); cached != nil {
				return cached, nil
			}
		}
		flightCtx := context.WithoutCancel(ctx)
		result, err := fn(flightCtx)
		if err != nil {
			return nil, err
		}
		if result != nil {
			storeRefresh(key, result)
		}
		return result, nil
	})

	if err != nil {
		return nil, err
	}
	result, ok := res.(*TokenResult)
	if !ok {
		return nil, nil
	}
	return CopyTokenResult(result), nil
}

func ResetRefreshCache() {
	refreshMu.Lock()
	defer refreshMu.Unlock()
	refreshCache = make(map[string]refreshCacheEntry)
}
