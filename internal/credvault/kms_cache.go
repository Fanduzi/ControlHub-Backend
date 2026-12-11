package credvault

import (
	"container/list"
	"context"
	"crypto/sha256"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

type unwrapCacheEntry struct {
	key       [32]byte
	dek       []byte
	expiresAt time.Time
}

// UnwrapCache is a bounded LRU + short-TTL cache for KMS-unwrapped 32-byte DEKs
// with singleflight deduplication and explicit memory zeroing on eviction,
// expiration, and Close. GenerateDataKey (encrypt) is NEVER cached.
type UnwrapCache struct {
	maxEntries int
	ttl        time.Duration
	now        func() time.Time

	mu      sync.Mutex
	closed  bool
	order   *list.List
	entries map[[32]byte]*list.Element
	sf      singleflight.Group
}

// NewUnwrapCache constructs a bounded unwrap cache. Passing ttl <= 0 returns
// nil so callers skip caching completely.
func NewUnwrapCache(maxEntries int, ttl time.Duration, now func() time.Time) *UnwrapCache {
	if ttl <= 0 {
		return nil
	}
	if ttl > MaxUnwrapCacheTTL {
		ttl = MaxUnwrapCacheTTL
	}
	if maxEntries <= 0 {
		maxEntries = MaxUnwrapCacheEntries
	}
	if now == nil {
		now = time.Now
	}
	return &UnwrapCache{
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        now,
		order:      list.New(),
		entries:    make(map[[32]byte]*list.Element, maxEntries),
	}
}

func buildUnwrapCacheKey(provider, logicalKeyID string, wrappedDEK []byte, aad string) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(provider))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(logicalKeyID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(wrappedDEK)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(aad))
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// GetOrUnwrap returns a fresh copy of the 32-byte plaintext DEK (callers MUST
// defer clear(dek)) along with hit=true when served from cache.
func (c *UnwrapCache) GetOrUnwrap(
	ctx context.Context,
	provider, logicalKeyID string,
	wrappedDEK []byte,
	aad string,
	unwrapFn func(context.Context) ([]byte, error),
) (dek []byte, hit bool, err error) {
	if c == nil {
		raw, uErr := unwrapFn(ctx)
		return raw, false, uErr
	}
	cacheKey := buildUnwrapCacheKey(provider, logicalKeyID, wrappedDEK, aad)
	if cached, ok := c.get(cacheKey); ok {
		return cached, true, nil
	}

	sfKey := string(cacheKey[:])
	type sfResult struct {
		dek []byte
	}
	ch := c.sf.DoChan(sfKey, func() (any, error) {
		// Re-check cache inside singleflight in case a peer just populated it.
		if cached, ok := c.get(cacheKey); ok {
			return sfResult{dek: cached}, nil
		}
		// Use a detached bounded context if caller cancels while peers wait,
		// capped at DefaultKMSTimeout so a single slow caller can't hang peers.
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultKMSTimeout)
		defer cancel()
		raw, uErr := unwrapFn(callCtx)
		if uErr != nil {
			return nil, uErr
		}
		if len(raw) != KeySizeBytes {
			clear(raw)
			return nil, ErrKMSResponseInvalid
		}
		c.put(cacheKey, raw)
		return sfResult{dek: raw}, nil
	})

	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, false, res.Err
		}
		got := res.Val.(sfResult).dek
		out := make([]byte, len(got))
		copy(out, got)
		// Clear the singleflight shared buffer only when not shared across multiple waiters;
		// since sfResult.dek is a dedicated slice per execution and waiters copy it synchronously
		// after channel receive, returning a fresh copy ensures caller clear(dek) never corrupts
		// sibling waiters or the cache entry.
		return out, false, nil
	}
}

func (c *UnwrapCache) get(key [32]byte) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, false
	}
	elem, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	ent := elem.Value.(*unwrapCacheEntry)
	if !c.now().Before(ent.expiresAt) {
		c.removeElementLocked(elem)
		return nil, false
	}
	c.order.MoveToFront(elem)
	out := make([]byte, len(ent.dek))
	copy(out, ent.dek)
	return out, true
}

func (c *UnwrapCache) put(key [32]byte, dek []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	now := c.now()
	if elem, ok := c.entries[key]; ok {
		ent := elem.Value.(*unwrapCacheEntry)
		clear(ent.dek)
		ent.dek = make([]byte, len(dek))
		copy(ent.dek, dek)
		ent.expiresAt = now.Add(c.ttl)
		c.order.MoveToFront(elem)
		return
	}
	for c.order.Len() >= c.maxEntries {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.removeElementLocked(oldest)
	}
	stored := make([]byte, len(dek))
	copy(stored, dek)
	ent := &unwrapCacheEntry{
		key:       key,
		dek:       stored,
		expiresAt: now.Add(c.ttl),
	}
	elem := c.order.PushFront(ent)
	c.entries[key] = elem
}

func (c *UnwrapCache) removeElementLocked(elem *list.Element) {
	ent := elem.Value.(*unwrapCacheEntry)
	clear(ent.dek)
	ent.dek = nil
	delete(c.entries, ent.key)
	c.order.Remove(elem)
}

// Len reports the number of currently stored cache entries (for tests/diagnostics).
func (c *UnwrapCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Close evicts and zeroes every cached DEK slice immediately.
func (c *UnwrapCache) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for elem := c.order.Front(); elem != nil; {
		next := elem.Next()
		c.removeElementLocked(elem)
		elem = next
	}
}
