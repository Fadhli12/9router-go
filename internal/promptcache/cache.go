// Package promptcache is a thread-safe, memory-bounded LRU cache for identical
// prompt responses.
//
// Bounded in BYTES, not just in entries. The entry count alone is not a memory
// bound: with a 512 KiB per-response cap, 1000 entries can hold 512 MB, and a
// production deployment reached 194 MB of retained response bodies — 92% of the
// process heap — while serving a 0.5% hit rate. The byte budget is what makes
// the footprint predictable on the small host this gateway is expected to run
// on.
package promptcache

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"io"
	"slices"
	"sync"
	"time"
)

// Entry stores the cached response for an identical prompt request.
type Entry struct {
	Key         string
	Model       string
	ContentType string
	StatusCode  int
	Body        []byte
	IsStream    bool
	CreatedAt   time.Time
	ExpiresAt   time.Time
}

// Cache is a thread-safe, memory-bounded LRU cache for prompt responses.
type Cache struct {
	mu            sync.RWMutex
	capacity      int
	maxBytes      int64
	maxEntryBytes int64
	bytes         int64
	ttl           time.Duration
	items         map[string]*list.Element
	evict         *list.List
	hits          uint64
	misses        uint64
	lastSweep     time.Time
}

// DefaultMaxBytes caps how much response data the cache may retain.
//
// Sized for the smallest host this proxy is expected to run on (~1 GB): the
// cache is an optimisation for repeated prompts, so it must not be able to crowd
// out the process it lives in. A deployment with a 0.5% hit rate keeps paying
// this cost for nothing, which is the argument for keeping it small.
const DefaultMaxBytes int64 = 16 << 20 // 16 MiB

// DefaultMaxEntryBytes caps a single cached response.
//
// A response larger than this is unlikely to repeat verbatim, so storing it
// mostly buys the memory growth this budget exists to prevent. The writer that
// buffers responses reads this limit so the two cannot disagree.
const DefaultMaxEntryBytes int64 = 512 << 10 // 512 KiB

// sweepInterval bounds how often Set walks the list looking for expired
// entries. Sweeping on every write would add a 1000-node walk to every request;
// once a minute keeps an expired entry from lingering indefinitely on an idle
// server without measuring on the hot path.
const sweepInterval = time.Minute

// Config configures the prompt cache.
type Config struct {
	Enabled       bool          `json:"enabled"`
	Capacity      int           `json:"capacity"`
	TTL           time.Duration `json:"ttl"`
	MaxBytes      int64         `json:"maxBytes"`
	MaxEntryBytes int64         `json:"maxEntryBytes"`
}

// DefaultConfig returns safe, low-overhead defaults.
func DefaultConfig() Config {
	return Config{
		Enabled:       true,
		Capacity:      500,
		TTL:           15 * time.Minute,
		MaxBytes:      DefaultMaxBytes,
		MaxEntryBytes: DefaultMaxEntryBytes,
	}
}

// New creates a cache with the given entry capacity and TTL, using the default
// byte budget. Callers that need explicit limits use NewWithConfig.
func New(capacity int, ttl time.Duration) *Cache {
	return NewWithConfig(Config{Capacity: capacity, TTL: ttl})
}

// NewWithConfig creates a cache from an explicit config, filling in defaults for
// any limit left unset.
func NewWithConfig(cfg Config) *Cache {
	if cfg.Capacity <= 0 {
		cfg.Capacity = 500
	}
	if cfg.TTL <= 0 {
		cfg.TTL = 15 * time.Minute
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultMaxBytes
	}
	if cfg.MaxEntryBytes <= 0 {
		cfg.MaxEntryBytes = DefaultMaxEntryBytes
	}
	// A per-entry cap above the total budget would let one response evict the
	// whole cache; clamp it so the two limits cannot contradict each other.
	if cfg.MaxEntryBytes > cfg.MaxBytes {
		cfg.MaxEntryBytes = cfg.MaxBytes
	}
	return &Cache{
		capacity:      cfg.Capacity,
		maxBytes:      cfg.MaxBytes,
		maxEntryBytes: cfg.MaxEntryBytes,
		ttl:           cfg.TTL,
		items:         make(map[string]*list.Element),
		evict:         list.New(),
		lastSweep:     time.Now(),
	}
}

// MaxEntryBytes reports the largest response this cache will store. The writer
// that buffers responses uses it as its own cap.
func (c *Cache) MaxEntryBytes() int64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.maxEntryBytesLocked()
}

func (c *Cache) maxEntryBytesLocked() int64 {
	if c.maxEntryBytes <= 0 {
		return DefaultMaxEntryBytes
	}
	return c.maxEntryBytes
}

// hashVersion is mixed into every digest. Bump it whenever the fields that
// participate change: entries live in memory under a TTL, so a bump invalidates
// old keys by construction instead of replaying an answer keyed under the
// previous rules.
const hashVersion = "promptcache/v4"

// Section tags keep the model, body members, provider-routing steer and cache
// namespace in separate domains. Without them, a body member named "steer" and the
// external steer argument could serialize to the same bytes.
const (
	hashModelSection     = "model"
	hashBodySection      = "body"
	hashSteerSection     = "steer"
	hashNamespaceSection = "namespace"
)

// nonSemanticBodyFields are top-level request members that cannot change the
// model's answer. Hashing one would only split the cache across requests that
// deserve the same entry.
//
// This list is deliberately short. A member is excluded only when its
// irrelevance is structural, not merely true of today's providers: user and
// metadata used to be here, but a provider may read them for personalization,
// routing or tenant policy, and a wrong hit replays another caller's answer.
// Conservative inclusion costs a cache miss; a bad exclusion costs
// correctness.
var nonSemanticBodyFields = map[string]struct{}{
	// The model is already hashed once, as HashRequest's own argument; the
	// body copy can disagree with the resolved spelling without changing the
	// answer identity.
	"model": {},
	// stream selects the transport, and this exact layer only serves
	// non-streaming requests.
	"stream":         {},
	"stream_options": {},
	// Credentials a client may put in the body: they never decide the answer,
	// so there is no reason to fold a secret into the digest.
	"api_key":       {},
	"apiKey":        {},
	"api-key":       {},
	"authorization": {},
}

// topLevelFields decodes body's top-level object into its raw member values.
//
// Values stay as RAW JSON bytes so a member is hashed exactly as the client
// sent it. Re-encoding through map[string]any was the obvious approach and was
// wrong: Go randomises map iteration, and json/v2 does not sort object keys, so
// the SAME input produced two different byte streams about 15% of the time and
// the cache silently never hit. The map here only collects members; HashRequest
// sorts the names before hashing, so iteration order never reaches the digest.
func topLevelFields(body []byte) (map[string]jsontext.Value, bool) {
	dec := jsontext.NewDecoder(bytes.NewReader(body))
	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != '{' {
		return nil, false
	}
	fields := make(map[string]jsontext.Value)
	closed := false
	for dec.PeekKind() != 0 {
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, false
		}
		if tok.Kind() == '}' {
			closed = true
			break
		}
		if tok.Kind() != '"' {
			return nil, false
		}
		name := tok.String()
		value, err := dec.ReadValue()
		if err != nil {
			return nil, false
		}
		// The decoder owns ReadValue's buffer and reuses it on the next call,
		// so each value must be copied out before the loop continues.
		fields[name] = append(jsontext.Value(nil), value...)
	}
	if !closed {
		return nil, false
	}
	// ReadToken, not PeekKind: PeekKind reports 0 both at EOF and on a decode
	// error, so a malformed trailer would look like a clean end. Only io.EOF
	// proves the object was the whole body.
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return fields, true
}

// HashRequest calculates a deterministic SHA-256 hash for the given request
// payload.
//
// Every top-level member that can change the model's answer takes part, except
// nonSemanticBodyFields. The set is a deny-list on purpose: a field added by a
// provider tomorrow is hashed by default, which costs a cache miss at worst,
// while an allow-list would silently let it collide onto an unrelated answer.
//
// Each member is hashed from its RAW JSON bytes, with members visited in sorted
// name order. Raw bytes keep nested key order exactly as the client wrote it;
// sorting the top level makes the digest independent of Go's map iteration and
// of how the client ordered its top-level members.
//
// Every value is length-prefixed and every section carries a tag. A plain
// separator-joined stream was ambiguous: a body member named "steer" with
// value S serialized exactly like the external steer argument S, so
// {"steer":S} with no steer collided with a steer-less body plus steer S.
func HashRequest(model string, body, steer []byte, namespace string) (string, bool) {
	fields, ok := topLevelFields(body)
	if !ok {
		return "", false
	}
	// A request with no messages cannot be meaningfully cached, and hashing an
	// empty payload would let every malformed body collide onto one entry.
	//
	// An absent field and an explicitly empty array are both rejected: raw
	// bytes are preserved, so `[]` (or `[ ]`) is not caught by a length check.
	messages, ok := fields["messages"]
	if !ok {
		return "", false
	}
	messages = bytes.TrimSpace(messages)
	if len(messages) == 0 || bytes.Equal(messages, []byte("[]")) || bytes.Equal(messages, []byte("null")) {
		return "", false
	}
	names := make([]string, 0, len(fields))
	for name := range fields {
		if _, skip := nonSemanticBodyFields[name]; skip {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)

	h := sha256.New()
	writeTag := func(tag string) {
		h.Write([]byte(tag))
		h.Write([]byte{0})
	}
	writeLengthPrefixed := func(value []byte) {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(value)))
		h.Write(size[:])
		h.Write(value)
	}

	h.Write([]byte(hashVersion))
	h.Write([]byte{0})

	writeTag(hashModelSection)
	writeLengthPrefixed([]byte(model))

	writeTag(hashBodySection)
	var fieldCount [8]byte
	binary.BigEndian.PutUint64(fieldCount[:], uint64(len(names)))
	h.Write(fieldCount[:])
	for _, name := range names {
		writeLengthPrefixed([]byte(name))
		writeLengthPrefixed(fields[name])
	}

	// The provider-routing steer gets its own tagged section, only when
	// present: two requests that differ only in it can be served by different
	// providers, so one exact key would replay a provider's answer to the
	// client that excluded it.
	if len(steer) > 0 {
		writeTag(hashSteerSection)
		writeLengthPrefixed(steer)
	}
	// X-9Router-Cache optionally partitions entries into namespaces (#2825).
	if namespace != "" {
		writeTag(hashNamespaceSection)
		writeLengthPrefixed([]byte(namespace))
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// Get retrieves an unexpired entry by its hash key.
func (c *Cache) Get(key string) (*Entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		c.misses++
		return nil, false
	}
	entry := elem.Value.(*Entry)
	if time.Now().After(entry.ExpiresAt) {
		c.evictElement(elem)
		c.misses++
		return nil, false
	}
	c.evict.MoveToFront(elem)
	c.hits++
	return entry, true
}

// Set adds or updates an entry in the cache.
//
// A body larger than the per-entry cap is rejected rather than stored: one huge
// response would otherwise evict every useful entry to make room for data that
// is unlikely to repeat.
func (c *Cache) Set(key string, model, contentType string, statusCode int, body []byte, isStream bool) {
	if key == "" || len(body) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	size := int64(len(body))
	if size > c.maxEntryBytesLocked() {
		return
	}
	now := time.Now()
	c.sweepExpiredLocked(now)
	// Update existing
	if elem, ok := c.items[key]; ok {
		c.evict.MoveToFront(elem)
		entry := elem.Value.(*Entry)
		c.bytes += size - int64(len(entry.Body))
		entry.Model = model
		entry.ContentType = contentType
		entry.StatusCode = statusCode
		entry.Body = body
		entry.IsStream = isStream
		entry.CreatedAt = now
		entry.ExpiresAt = now.Add(c.ttl)
		c.enforceBudgetLocked()
		return
	}
	entry := &Entry{
		Key:         key,
		Model:       model,
		ContentType: contentType,
		StatusCode:  statusCode,
		Body:        body,
		IsStream:    isStream,
		CreatedAt:   now,
		ExpiresAt:   now.Add(c.ttl),
	}
	elem := c.evict.PushFront(entry)
	c.items[key] = elem
	c.bytes += size
	c.enforceBudgetLocked()
}

// enforceBudgetLocked evicts least-recently-used entries until both the entry
// count and the byte budget fit. Must be called with the lock held.
func (c *Cache) enforceBudgetLocked() {
	for c.evict.Len() > c.capacity || c.bytes > c.maxBytes {
		// Guard against evicting past an empty list: the byte total can only
		// exceed the budget while something is stored, so this cannot spin.
		if c.evict.Len() == 0 {
			c.bytes = 0
			return
		}
		c.evictOldest()
	}
}

// sweepExpiredLocked drops entries past their TTL by walking the whole list.
//
// A tail-first walk that stops at the first live entry strands expired entries
// that a recent Get moved toward the front: Get refreshes recency but not
// ExpiresAt, so expiry order and recency order disagree. The full walk keeps
// the O(n) cost bounded by sweepInterval, so it still never runs per write.
// Elements are collected first and removed after; list.Remove is safe to call
// on elements captured during a Front/Next walk.
func (c *Cache) sweepExpiredLocked(now time.Time) {
	if now.Sub(c.lastSweep) < sweepInterval {
		return
	}
	c.lastSweep = now
	var expired []*list.Element
	for elem := c.evict.Front(); elem != nil; elem = elem.Next() {
		if entry := elem.Value.(*Entry); !now.Before(entry.ExpiresAt) {
			expired = append(expired, elem)
		}
	}
	for _, elem := range expired {
		c.evictElement(elem)
	}
}

// Clear flushes all entries from the cache.
func (c *Cache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items = make(map[string]*list.Element)
	c.evict.Init()
	c.bytes = 0
}

// Stats returns the current cache metrics.
func (c *Cache) Stats() (len int, hits, misses uint64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.evict.Len(), c.hits, c.misses
}

// StatsDetail returns the metrics the dashboard reports, including the byte
// footprint. Without the byte count an operator cannot tell a cache holding a
// few small entries from one holding the process's whole heap.
func (c *Cache) StatsDetail() (entries int, bytes int64, maxBytes int64, hits, misses uint64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.evict.Len(), c.bytes, c.maxBytes, c.hits, c.misses
}

func (c *Cache) evictOldest() {
	elem := c.evict.Back()
	if elem != nil {
		c.evictElement(elem)
	}
}

func (c *Cache) evictElement(elem *list.Element) {
	c.evict.Remove(elem)
	entry := elem.Value.(*Entry)
	delete(c.items, entry.Key)
	c.bytes -= int64(len(entry.Body))
	if c.bytes < 0 {
		c.bytes = 0
	}
}
