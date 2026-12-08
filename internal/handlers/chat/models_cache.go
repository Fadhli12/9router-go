package chat

import (
	"context"
	"sync"
	"time"
)

// modelsCacheTTL bounds how long a derived /v1/models catalog stays
// authoritative. The catalog is rebuilt from every provider connection row plus
// the static registry, so a burst of client discovery calls (a CLI refreshing
// its model picker, several IDEs booting at once) otherwise re-walks the same
// rows and re-serializes the same ~1300-entry catalog per request.
const modelsCacheTTL = 30 * time.Second

// modelsCacheEntry is one memoized catalog, the repository generation it was
// derived under, and the instant it stops being authoritative.
type modelsCacheEntry struct {
	result     ModelsListResult
	expiresAt  time.Time
	generation uint64
}

// modelsCache is a TTL memo of buildModelsListResult, keyed by ModelsListMode
// because the three modes publish genuinely different catalogs (a full static
// dump, a connected-only set, an all-rows set) that must never alias.
//
// The zero value is ready to use: the map is created lazily under the write
// lock, so a ChatHandler built as a struct literal caches without a constructor
// change.
type modelsCache struct {
	mu      sync.RWMutex
	entries map[ModelsListMode]modelsCacheEntry
}

// load returns the cached catalog for mode when it is present, unexpired, and
// derived under the current repository generation.
//
// The generation check is what makes a write in another handler visible: the
// dashboard saves a disabled-model row through its own DashboardHandler, and
// the Repo it shares with this one bumps its generation, so this memo is
// retired without either handler holding a pointer to the other's cache.
//
// The stored ModelsListResult is returned by value, sharing its Models slice.
// That is deliberate: the slice is never mutated after it is stored — callers
// only serialize it — so concurrent readers need no copy, and deep-copying
// ~1300 entries per request would defeat the cache.
func (c *modelsCache) load(mode ModelsListMode, generation uint64) (ModelsListResult, bool) {
	c.mu.RLock()
	entry, ok := c.entries[mode]
	c.mu.RUnlock()

	if !ok || entry.generation != generation || !time.Now().Before(entry.expiresAt) {
		return ModelsListResult{}, false
	}
	return entry.result, true
}

// store memoizes result for mode with a fresh expiry, tagged with the
// repository generation it was derived under.
func (c *modelsCache) store(mode ModelsListMode, result ModelsListResult, generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.entries == nil {
		c.entries = make(map[ModelsListMode]modelsCacheEntry, 3)
	}
	c.entries[mode] = modelsCacheEntry{
		result:     result,
		expiresAt:  time.Now().Add(modelsCacheTTL),
		generation: generation,
	}
}

// invalidate drops every mode, so the next read re-derives from the database.
func (c *modelsCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.entries = nil
}

// InvalidateModelsCache clears the memoized /v1/models catalog. Call it after a
// write that changes which models the gateway should publish (connection added,
// removed, enabled, or disabled), so the next listing reflects the change
// instead of serving up to modelsCacheTTL of stale catalog.
//
// It also retires the shared repository generation, so every other ChatHandler
// over the same database drops its own memo. The Repo already does that from
// its write methods; this is the explicit hook for a caller that wrote through
// a path the Repo cannot see.
func (h *ChatHandler) InvalidateModelsCache() {
	h.modelsCache.invalidate()
	if h.Repo != nil {
		h.Repo.InvalidateModelsCatalog()
	}
}

// modelsCatalogGeneration is the repository generation the memo is validated
// against. A handler without a repository (tooling, tests) has no writes to
// observe, so a constant generation keeps its memo behaviour unchanged.
func (h *ChatHandler) modelsCatalogGeneration() uint64 {
	if h.Repo == nil {
		return 0
	}
	return h.Repo.ModelsCatalogGeneration()
}

// modelsListResultCached is the read-through wrapper around
// buildModelsListResult: serve the memoized catalog when one is live, otherwise
// derive, memoize, and return.
func (h *ChatHandler) modelsListResultCached(ctx context.Context, mode ModelsListMode) ModelsListResult {
	// Capture before deriving: a write that lands during the build bumps the
	// generation, so the entry stored below is already stale and the next read
	// rebuilds instead of serving a half-observed catalog.
	generation := h.modelsCatalogGeneration()
	if cached, ok := h.modelsCache.load(mode, generation); ok {
		return cached
	}

	result := h.buildModelsListResult(ctx, mode)
	h.modelsCache.store(mode, result, generation)
	return result
}
