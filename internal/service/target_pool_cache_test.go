package service

import (
	"context"
	"crypto/tls"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type fakePoolClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakePoolClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakePoolClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type noopConnector struct{}

func (noopConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, errors.New("noop connector does not dial")
}

func (noopConnector) Driver() driver.Driver { return nil }

func newFakeSQLDB() *sql.DB {
	return sql.OpenDB(noopConnector{})
}

func TestTargetPoolCacheMySQLReuseAndCredentialIsolation(t *testing.T) {
	var opens atomic.Int64
	cache := NewTargetPoolCache(TargetPoolCacheConfig{
		openMySQL: func(string) (*sql.DB, error) {
			opens.Add(1)
			return newFakeSQLDB(), nil
		},
	})
	defer cache.Close()

	db1, rel1, err := cache.AcquireMySQL("ro:pass1@tcp(127.0.0.1:3306)/app")
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	rel1()

	db2, rel2, err := cache.AcquireMySQL("ro:pass1@tcp(127.0.0.1:3306)/app")
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	rel2()
	// Double release must be safe and idempotent.
	rel2()

	if db1 != db2 {
		t.Fatalf("expected same *sql.DB instance on cache hit")
	}
	if opens.Load() != 1 {
		t.Fatalf("opens = %d, want 1", opens.Load())
	}

	// Rotated password must produce a distinct pool immediately.
	db3, rel3, err := cache.AcquireMySQL("ro:pass2@tcp(127.0.0.1:3306)/app")
	if err != nil {
		t.Fatalf("rotated acquire: %v", err)
	}
	rel3()
	if db3 == db1 {
		t.Fatalf("expected rotated DSN to allocate a distinct pool")
	}
	if opens.Load() != 2 {
		t.Fatalf("opens = %d, want 2", opens.Load())
	}
}

func TestTargetPoolCacheIdleTTLAndLRUEvictionDeferredWhileInUse(t *testing.T) {
	clock := &fakePoolClock{now: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	var closed atomic.Int64
	bucket := newPoolBucket(2, 5*time.Minute, clock, func(*int) {
		closed.Add(1)
	})

	k1 := mysqlPoolFingerprint("dsn-1")
	k2 := mysqlPoolFingerprint("dsn-2")
	k3 := mysqlPoolFingerprint("dsn-3")

	v1, rel1, err := bucket.acquire(context.Background(), k1, func(context.Context) (*int, error) {
		n := 1
		return &n, nil
	})
	if err != nil {
		t.Fatalf("acquire k1: %v", err)
	}
	clock.Advance(1 * time.Minute)
	_, rel2, err := bucket.acquire(context.Background(), k2, func(context.Context) (*int, error) {
		n := 2
		return &n, nil
	})
	if err != nil {
		t.Fatalf("acquire k2: %v", err)
	}
	rel2() // k2 is now idle; k1 is still actively leased!

	// Inserting k3 at capacity 2 should prefer evicting idle k2 over active k1.
	clock.Advance(1 * time.Minute)
	_, rel3, err := bucket.acquire(context.Background(), k3, func(context.Context) (*int, error) {
		n := 3
		return &n, nil
	})
	if err != nil {
		t.Fatalf("acquire k3: %v", err)
	}
	if closed.Load() != 1 {
		t.Fatalf("closed after LRU eviction of idle k2 = %d, want 1", closed.Load())
	}

	// Explicitly evicting in-use k1 must NOT close it until rel1 runs.
	bucket.evict(k1)
	if closed.Load() != 1 {
		t.Fatalf("in-use pool closed prematurely: closed = %d, want 1", closed.Load())
	}
	if *v1 != 1 {
		t.Fatalf("unexpected value for v1: %d", *v1)
	}
	rel1()
	if closed.Load() != 2 {
		t.Fatalf("evicted pool did not close on final release: closed = %d, want 2", closed.Load())
	}

	// Release k3 and advance past IdleTTL; EvictIdle must close it.
	rel3()
	clock.Advance(6 * time.Minute)
	bucket.evictIdle()
	if closed.Load() != 3 {
		t.Fatalf("closed after idle TTL eviction = %d, want 3", closed.Load())
	}
	if bucket.len() != 0 {
		t.Fatalf("bucket.len() = %d, want 0", bucket.len())
	}
}

func TestTargetPoolCacheCloseDrainsAndRejectsNewAcquires(t *testing.T) {
	var closed atomic.Int64
	bucket := newPoolBucket(4, 5*time.Minute, wallClock{}, func(*int) {
		closed.Add(1)
	})
	k1 := mysqlPoolFingerprint("dsn-active")
	k2 := mysqlPoolFingerprint("dsn-idle")

	_, rel1, err := bucket.acquire(context.Background(), k1, func(context.Context) (*int, error) {
		n := 1
		return &n, nil
	})
	if err != nil {
		t.Fatalf("acquire k1: %v", err)
	}
	_, rel2, err := bucket.acquire(context.Background(), k2, func(context.Context) (*int, error) {
		n := 2
		return &n, nil
	})
	if err != nil {
		t.Fatalf("acquire k2: %v", err)
	}
	rel2()

	bucket.closeAll()
	if closed.Load() != 1 {
		t.Fatalf("closed immediately on closeAll = %d, want 1 (idle only)", closed.Load())
	}
	if _, _, err := bucket.acquire(context.Background(), mysqlPoolFingerprint("dsn-new"), func(context.Context) (*int, error) {
		n := 3
		return &n, nil
	}); !errors.Is(err, ErrTargetPoolCacheClosed) {
		t.Fatalf("acquire after close = %v, want ErrTargetPoolCacheClosed", err)
	}

	rel1()
	if closed.Load() != 2 {
		t.Fatalf("closed after active lease released = %d, want 2", closed.Load())
	}
}

func TestTargetPoolCacheConcurrentRace(t *testing.T) {
	var opens atomic.Int64
	cache := NewTargetPoolCache(TargetPoolCacheConfig{
		MaxMySQLPools: 4,
		IdleTTL:       time.Minute,
		openMySQL: func(string) (*sql.DB, error) {
			opens.Add(1)
			return newFakeSQLDB(), nil
		},
	})
	defer cache.Close()

	dsns := []string{
		"ro:a@tcp(127.0.0.1:3306)/db1",
		"ro:b@tcp(127.0.0.1:3306)/db2",
		"ro:c@tcp(127.0.0.1:3306)/db3",
		"ro:d@tcp(127.0.0.1:3306)/db4",
		"ro:e@tcp(127.0.0.1:3306)/db5",
		"ro:f@tcp(127.0.0.1:3306)/db6",
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				dsn := dsns[(id+i)%len(dsns)]
				db, rel, err := cache.AcquireMySQL(dsn)
				if err != nil {
					t.Errorf("concurrent acquire failed: %v", err)
					return
				}
				if db == nil {
					t.Errorf("got nil db")
					rel()
					return
				}
				if i%13 == 0 {
					cache.EvictMySQL(dsn)
				}
				rel()
			}
		}(g)
	}
	wg.Wait()
	if opens.Load() == 0 {
		t.Fatal("expected at least one pool open")
	}
}

func TestTargetPoolCacheInvalidateAllEvictsIdleDefersInUseAndReopensFresh(t *testing.T) {
	var closed atomic.Int64
	bucket := newPoolBucket(4, 5*time.Minute, wallClock{}, func(*int) {
		closed.Add(1)
	})
	kActive := mysqlPoolFingerprint("dsn-active")
	kIdle := mysqlPoolFingerprint("dsn-idle")

	_, relActive, err := bucket.acquire(context.Background(), kActive, func(context.Context) (*int, error) {
		n := 1
		return &n, nil
	})
	if err != nil {
		t.Fatalf("acquire active: %v", err)
	}
	_, relIdle, err := bucket.acquire(context.Background(), kIdle, func(context.Context) (*int, error) {
		n := 2
		return &n, nil
	})
	if err != nil {
		t.Fatalf("acquire idle: %v", err)
	}
	relIdle()

	// evictAll closes idle pools immediately, defers active pools until release,
	// and keeps the bucket open for subsequent fresh acquires.
	bucket.evictAll()
	if closed.Load() != 1 {
		t.Fatalf("closed immediately after evictAll = %d, want 1", closed.Load())
	}
	if bucket.len() != 0 {
		t.Fatalf("bucket.len() after evictAll = %d, want 0", bucket.len())
	}

	// New acquire for the same key opens a brand-new pool instead of reusing evicted entry.
	freshVal, relFresh, err := bucket.acquire(context.Background(), kActive, func(context.Context) (*int, error) {
		n := 3
		return &n, nil
	})
	if err != nil {
		t.Fatalf("fresh acquire after evictAll: %v", err)
	}
	if *freshVal != 3 {
		t.Fatalf("freshVal = %d, want 3", *freshVal)
	}

	// Releasing the old evicted active lease closes it cleanly.
	relActive()
	if closed.Load() != 2 {
		t.Fatalf("closed after releasing evicted active lease = %d, want 2", closed.Load())
	}
	relFresh()

	// Racing open() that started before evictAll must not repopulate cache.
	enteredOpen := make(chan struct{})
	proceedOpen := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, rel, err := bucket.acquire(context.Background(), mysqlPoolFingerprint("dsn-racing"), func(context.Context) (*int, error) {
			close(enteredOpen)
			<-proceedOpen
			n := 4
			return &n, nil
		})
		if err != nil {
			t.Errorf("racing acquire: %v", err)
			return
		}
		rel()
	}()
	<-enteredOpen
	bucket.evictAll() // closes freshVal (closed -> 3) and bumps epoch
	close(proceedOpen)
	wg.Wait()
	if bucket.len() != 0 {
		t.Fatalf("racing open repopulated invalidated cache: len=%d", bucket.len())
	}
	if closed.Load() != 4 {
		t.Fatalf("closed after racing open released = %d, want 4", closed.Load())
	}

	// Verify TargetPoolCache.InvalidateAll clears MySQL pools and forces reopen.
	var opens atomic.Int64
	cache := NewTargetPoolCache(TargetPoolCacheConfig{
		openMySQL: func(string) (*sql.DB, error) {
			opens.Add(1)
			return newFakeSQLDB(), nil
		},
	})
	defer cache.Close()
	db1, rel1, err := cache.AcquireMySQL("ro:pass@tcp(127.0.0.1:3306)/app")
	if err != nil {
		t.Fatalf("AcquireMySQL #1: %v", err)
	}
	rel1()
	cache.InvalidateAll()
	db2, rel2, err := cache.AcquireMySQL("ro:pass@tcp(127.0.0.1:3306)/app")
	if err != nil {
		t.Fatalf("AcquireMySQL #2: %v", err)
	}
	rel2()
	if db1 == db2 || opens.Load() != 2 {
		t.Fatalf("expected fresh MySQL pool after InvalidateAll (opens=%d same=%v)", opens.Load(), db1 == db2)
	}
}

func TestPGAndClickHousePoolFingerprints(t *testing.T) {
	cfgA, err := pgx.ParseConfig("postgres://ro:pass1@127.0.0.1:5432/labdb?sslmode=disable")
	if err != nil {
		t.Fatalf("parse cfgA: %v", err)
	}
	cfgA2, err := pgx.ParseConfig("postgres://ro:pass1@127.0.0.1:5432/labdb?sslmode=disable")
	if err != nil {
		t.Fatalf("parse cfgA2: %v", err)
	}
	cfgB, err := pgx.ParseConfig("postgres://ro:pass2@127.0.0.1:5432/labdb?sslmode=disable")
	if err != nil {
		t.Fatalf("parse cfgB: %v", err)
	}
	cfgTLS := cfgA.Copy()
	cfgTLS.TLSConfig = &tls.Config{ServerName: "db.internal", MinVersion: tls.VersionTLS12}

	if pgPoolFingerprint(cfgA) != pgPoolFingerprint(cfgA2) {
		t.Fatalf("identical PG configs produced different fingerprints")
	}
	if pgPoolFingerprint(cfgA) == pgPoolFingerprint(cfgB) {
		t.Fatalf("different PG passwords collided")
	}
	if pgPoolFingerprint(cfgA) == pgPoolFingerprint(cfgTLS) {
		t.Fatalf("different PG TLS configs collided")
	}

	chA := clickHousePoolFingerprint("127.0.0.1:9440", "analytics", "ro", "p1", "127.0.0.1", []byte("ca-1"))
	chA2 := clickHousePoolFingerprint("127.0.0.1:9440", "analytics", "ro", "p1", "127.0.0.1", []byte("ca-1"))
	chB := clickHousePoolFingerprint("127.0.0.1:9440", "analytics", "ro", "p2", "127.0.0.1", []byte("ca-1"))
	chCA := clickHousePoolFingerprint("127.0.0.1:9440", "analytics", "ro", "p1", "127.0.0.1", []byte("ca-2"))
	if chA != chA2 {
		t.Fatalf("identical ClickHouse inputs produced different fingerprints")
	}
	if chA == chB || chA == chCA {
		t.Fatalf("distinct ClickHouse credential or CA bundle collided")
	}

	// Ensure nil PG config fails closed cleanly.
	cache := NewTargetPoolCache(TargetPoolCacheConfig{
		openPG: func(context.Context, *pgx.ConnConfig) (*pgxpool.Pool, error) {
			return nil, errors.New("should not dial")
		},
		openClickHouse: func(string, string, string, string, string, []byte) (ch.Conn, error) {
			return nil, errors.New("should not dial")
		},
	})
	defer cache.Close()
	if _, _, err := cache.AcquirePG(context.Background(), nil); !errors.Is(err, ErrPGConnectFailed) {
		t.Fatalf("AcquirePG(nil) = %v, want ErrPGConnectFailed", err)
	}
}
