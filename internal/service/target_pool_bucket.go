package service

import (
	"context"
	"sync"
	"time"
)

type cachedPoolEntry[T any] struct {
	key      [32]byte
	pool     T
	lastUsed time.Time
	inUse    int
	evicted  bool
}

type poolBucket[T any] struct {
	mu       sync.Mutex
	closed   bool
	epoch    uint64
	maxPools int
	idleTTL  time.Duration
	clock    Clock
	closeFn  func(T)
	entries  map[[32]byte]*cachedPoolEntry[T]
}

func newPoolBucket[T any](maxPools int, idleTTL time.Duration, clock Clock, closeFn func(T)) *poolBucket[T] {
	return &poolBucket[T]{
		maxPools: maxPools,
		idleTTL:  idleTTL,
		clock:    clock,
		closeFn:  closeFn,
		entries:  make(map[[32]byte]*cachedPoolEntry[T]),
	}
}

func (b *poolBucket[T]) now() time.Time {
	if b.clock != nil {
		return b.clock.Now()
	}
	return time.Now()
}

func (b *poolBucket[T]) makeRelease(e *cachedPoolEntry[T]) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			var shouldClose bool
			b.mu.Lock()
			e.inUse--
			e.lastUsed = b.now()
			if e.evicted && e.inUse == 0 {
				shouldClose = true
			}
			b.mu.Unlock()
			if shouldClose {
				b.closeFn(e.pool)
			}
		})
	}
}

func (b *poolBucket[T]) collectIdleLocked(now time.Time) []T {
	if b.idleTTL <= 0 {
		return nil
	}
	var toClose []T
	for k, e := range b.entries {
		if e.inUse == 0 && now.Sub(e.lastUsed) >= b.idleTTL {
			e.evicted = true
			delete(b.entries, k)
			toClose = append(toClose, e.pool)
		}
	}
	return toClose
}

func (b *poolBucket[T]) evictOneLRULocked() []T {
	var (
		idleVictim *cachedPoolEntry[T]
		anyVictim  *cachedPoolEntry[T]
	)
	for _, e := range b.entries {
		if e.inUse == 0 && (idleVictim == nil || e.lastUsed.Before(idleVictim.lastUsed)) {
			idleVictim = e
		}
		if anyVictim == nil || e.lastUsed.Before(anyVictim.lastUsed) {
			anyVictim = e
		}
	}
	victim := idleVictim
	if victim == nil {
		victim = anyVictim
	}
	if victim == nil {
		return nil
	}
	victim.evicted = true
	delete(b.entries, victim.key)
	if victim.inUse == 0 {
		return []T{victim.pool}
	}
	return nil
}

func (b *poolBucket[T]) closePools(pools []T) {
	for _, p := range pools {
		b.closeFn(p)
	}
}

func (b *poolBucket[T]) acquire(ctx context.Context, key [32]byte, open func(context.Context) (T, error)) (T, func(), error) {
	var zero T

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return zero, nil, ErrTargetPoolCacheClosed
	}
	now := b.now()
	toClose := b.collectIdleLocked(now)
	if existing, ok := b.entries[key]; ok {
		existing.inUse++
		existing.lastUsed = now
		release := b.makeRelease(existing)
		b.mu.Unlock()
		b.closePools(toClose)
		return existing.pool, release, nil
	}
	startEpoch := b.epoch
	b.mu.Unlock()
	b.closePools(toClose)

	pool, err := open(ctx)
	if err != nil {
		return zero, nil, err
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		b.closeFn(pool)
		return zero, nil, ErrTargetPoolCacheClosed
	}
	now = b.now()
	if b.epoch != startEpoch {
		// InvalidateAll ran while open(ctx) was in flight; let the active
		// caller finish cleanly without re-populating the cache, then close
		// the pool immediately on release.
		entry := &cachedPoolEntry[T]{
			key:      key,
			pool:     pool,
			lastUsed: now,
			inUse:    1,
			evicted:  true,
		}
		release := b.makeRelease(entry)
		b.mu.Unlock()
		return entry.pool, release, nil
	}
	if existing, ok := b.entries[key]; ok {
		existing.inUse++
		existing.lastUsed = now
		release := b.makeRelease(existing)
		b.mu.Unlock()
		b.closeFn(pool)
		return existing.pool, release, nil
	}
	evicted := b.collectIdleLocked(now)
	for len(b.entries) >= b.maxPools {
		evicted = append(evicted, b.evictOneLRULocked()...)
	}
	entry := &cachedPoolEntry[T]{
		key:      key,
		pool:     pool,
		lastUsed: now,
		inUse:    1,
	}
	b.entries[key] = entry
	release := b.makeRelease(entry)
	b.mu.Unlock()
	b.closePools(evicted)
	return entry.pool, release, nil
}

func (b *poolBucket[T]) evict(key [32]byte) {
	var toClose []T
	b.mu.Lock()
	if e, ok := b.entries[key]; ok {
		e.evicted = true
		delete(b.entries, key)
		if e.inUse == 0 {
			toClose = append(toClose, e.pool)
		}
	}
	b.mu.Unlock()
	b.closePools(toClose)
}

func (b *poolBucket[T]) evictIdle() {
	b.mu.Lock()
	toClose := b.collectIdleLocked(b.now())
	b.mu.Unlock()
	b.closePools(toClose)
}

func (b *poolBucket[T]) evictAll() {
	var toClose []T
	b.mu.Lock()
	b.epoch++
	for k, e := range b.entries {
		e.evicted = true
		delete(b.entries, k)
		if e.inUse == 0 {
			toClose = append(toClose, e.pool)
		}
	}
	b.mu.Unlock()
	b.closePools(toClose)
}

func (b *poolBucket[T]) closeAll() {
	var toClose []T
	b.mu.Lock()
	b.closed = true
	for k, e := range b.entries {
		e.evicted = true
		delete(b.entries, k)
		if e.inUse == 0 {
			toClose = append(toClose, e.pool)
		}
	}
	b.mu.Unlock()
	b.closePools(toClose)
}

func (b *poolBucket[T]) len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.entries)
}
