// Package service provides a bounded in-memory cache for schema metadata
// queries. It reuses the shared Clock interface for testable TTLs and
// golang.org/x/sync/singleflight for request coalescing.
package service

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/fan/controlhub/internal/model"
)

// TTLs and singleflight upper bound for schema metadata cache entries.
const (
	schemaCachePositiveTTL    = 5 * time.Minute
	schemaCacheNegativeTTL    = 30 * time.Second
	schemaSingleflightTimeout = 30 * time.Second
)

// schemaCacheKey uniquely identifies a schema metadata request. It includes
// target_id, credential_ref, scope, database, schema, kind, query, page,
// pageSize, and includeSystem. Database and schema keep two PostgreSQL
// connections, or two namespaces in one database, from sharing an entry.
// The key intentionally excludes DSN, password, and database username.
type schemaCacheKey struct {
	Scope         string // "databases", "schemas", "objects", "object_details"
	TargetID      uint64
	CredentialRef string // non-secret reference only
	Database      string
	Schema        string
	Kind          string
	Query         string
	Page          int
	PageSize      int
	IncludeSystem bool
}

// cacheKey builds a schemaCacheKey from request parameters. The credentialRef
// is the non-secret reference (e.g. "ORDER_MYSQL_RO"), never a DSN or password.
func cacheKey(scope string, targetID uint64, credentialRef, database, schema, kind, query string, page, pageSize int, includeSystem bool) schemaCacheKey {
	return schemaCacheKey{
		Scope:         scope,
		TargetID:      targetID,
		CredentialRef: credentialRef,
		Database:      database,
		Schema:        schema,
		Kind:          kind,
		Query:         query,
		Page:          page,
		PageSize:      pageSize,
		IncludeSystem: includeSystem,
	}
}

// schemaCacheEntry holds a cached value with its insertion time and whether it
// represents an empty result (for negative TTL).
type schemaCacheEntry struct {
	value      any
	insertedAt time.Time
	isEmpty    bool
}

// QuerySchemaCache is a bounded, concurrency-safe, in-memory cache for schema
// metadata. It uses injected Clock for testable TTLs and singleflight for
// coalescing identical in-flight requests.
type QuerySchemaCache struct {
	mu       sync.RWMutex
	entries  map[schemaCacheKey]*schemaCacheEntry
	order    []schemaCacheKey
	capacity int
	clock    Clock
	group    singleflight.Group
}

// NewQuerySchemaCache constructs a cache with the given capacity and clock.
func NewQuerySchemaCache(capacity int, clock Clock) *QuerySchemaCache {
	return &QuerySchemaCache{
		entries:  make(map[schemaCacheKey]*schemaCacheEntry),
		order:    make([]schemaCacheKey, 0, capacity),
		capacity: capacity,
		clock:    clock,
	}
}

// Get returns the cached value for key if it exists and has not expired. It
// returns false if the entry is missing or expired. Expired entries are lazily
// evicted.
func (c *QuerySchemaCache) Get(key schemaCacheKey) (any, bool) {
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return nil, false
	}

	now := c.clock.Now()
	ttl := schemaCachePositiveTTL
	if entry.isEmpty {
		ttl = schemaCacheNegativeTTL
	}
	if now.Sub(entry.insertedAt) >= ttl {
		// Expired — re-verify under write lock so a concurrent Set is not evicted.
		c.mu.Lock()
		current, exists := c.entries[key]
		if !exists {
			c.mu.Unlock()
			return nil, false
		}
		currentTTL := schemaCachePositiveTTL
		if current.isEmpty {
			currentTTL = schemaCacheNegativeTTL
		}
		if c.clock.Now().Sub(current.insertedAt) < currentTTL {
			val := current.value
			c.mu.Unlock()
			return val, true
		}
		c.removeKey(key)
		c.mu.Unlock()
		return nil, false
	}
	return entry.value, true
}

// Set stores a value in the cache. If the cache is at capacity, the oldest
// entry is evicted first. Empty slices and nil are treated as empty results
// with a shorter negative TTL.
func (c *QuerySchemaCache) Set(key schemaCacheKey, value any) {
	isEmpty := c.isEmptyResult(value)

	c.mu.Lock()
	defer c.mu.Unlock()

	// If the key already exists, update in place.
	if _, ok := c.entries[key]; ok {
		c.entries[key] = &schemaCacheEntry{
			value:      value,
			insertedAt: c.clock.Now(),
			isEmpty:    isEmpty,
		}
		return
	}

	// Evict oldest if at capacity.
	for len(c.entries) >= c.capacity {
		if len(c.order) == 0 {
			break
		}
		oldest := c.order[0]
		delete(c.entries, oldest)
		c.order = c.order[1:]
	}

	c.entries[key] = &schemaCacheEntry{
		value:      value,
		insertedAt: c.clock.Now(),
		isEmpty:    isEmpty,
	}
	c.order = append(c.order, key)
}

// schemaSingleflightKey is the in-flight coalescing identity. JSON encoding
// keeps string fields bounded, so a schema or object name cannot borrow the
// next field's text and collapse two different requests.
func schemaSingleflightKey(key schemaCacheKey) (string, error) {
	raw, err := json.Marshal(key)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// Do coalesces concurrent calls for the same key through singleflight. The fn
// is called only once per in-flight key; other callers receive the same result.
func (c *QuerySchemaCache) Do(key schemaCacheKey, fn func() (any, error)) (any, error, bool) {
	k, err := schemaSingleflightKey(key)
	if err != nil {
		return nil, err, false
	}
	val, ferr, shared := c.group.Do(k, func() (any, error) {
		return fn()
	})
	return val, ferr, shared
}

// DoContext coalesces concurrent calls for the same key while decoupling the
// shared backend call from any individual caller's cancellation. The shared
// execution runs under a bounded detached context so one disconnected client
// never poisons concurrent waiters, while each waiter still unblocks
// immediately when its own ctx is canceled.
func (c *QuerySchemaCache) DoContext(
	ctx context.Context,
	key schemaCacheKey,
	fn func(context.Context) (any, error),
) (any, error, bool) {
	k, err := schemaSingleflightKey(key)
	if err != nil {
		return nil, err, false
	}
	ch := c.group.DoChan(k, func() (any, error) {
		sfCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), schemaSingleflightTimeout)
		defer cancel()
		return fn(sfCtx)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err(), false
	case res := <-ch:
		return res.Val, res.Err, res.Shared
	}
}

// InvalidateTarget removes all cached entries belonging to targetID.
func (c *QuerySchemaCache) InvalidateTarget(targetID uint64) {
	if c == nil || targetID == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	kept := c.order[:0]
	for _, k := range c.order {
		if k.TargetID == targetID {
			delete(c.entries, k)
			continue
		}
		kept = append(kept, k)
	}
	c.order = kept
}

// removeKey removes a key from the entries map and order slice. Caller must
// hold c.mu.
func (c *QuerySchemaCache) removeKey(key schemaCacheKey) {
	delete(c.entries, key)
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
}

// isEmptyResult reports whether value represents an empty result (nil slice,
// empty slice, or nil).
func (c *QuerySchemaCache) isEmptyResult(value any) bool {
	if value == nil {
		return true
	}
	switch v := value.(type) {
	case []model.SchemaCatalogMatch:
		return len(v) == 0
	case model.DatabaseListResponse:
		return len(v.Items) == 0
	case model.SchemaListResponse:
		return len(v.Items) == 0
	case model.ObjectListResponse:
		return len(v.Items) == 0
	case *model.ObjectDetailResponse:
		return v == nil
	default:
		return false
	}
}

// unused import guard
var _ = singleflight.Group{}
