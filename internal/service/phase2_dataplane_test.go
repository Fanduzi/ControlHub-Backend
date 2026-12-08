package service

import (
	"bufio"
	"context"
	"crypto/tls"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type countingDisclosureInspector struct {
	mu     sync.Mutex
	calls  int
	detail *ObjectDetail
}

func (c *countingDisclosureInspector) ListDatabases(context.Context, string, string, bool, int, int) ([]DatabaseSummary, model.PageInfo, error) {
	return nil, model.PageInfo{}, nil
}

func (c *countingDisclosureInspector) ListObjects(context.Context, string, string, string, string, int, int) ([]ObjectSummary, model.PageInfo, error) {
	return nil, model.PageInfo{}, nil
}

func (c *countingDisclosureInspector) GetObjectDetails(_ context.Context, _, _, _, _ string) (*ObjectDetail, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.detail == nil {
		return nil, nil
	}
	cp := *c.detail
	cp.Columns = append([]ColumnSummary(nil), c.detail.Columns...)
	return &cp, nil
}

func (c *countingDisclosureInspector) GetTableDefinition(context.Context, string, string, string) (*TableDefinition, error) {
	return nil, nil
}

func (c *countingDisclosureInspector) GetRelationshipMap(context.Context, string, string, string) (*RelationshipMapResult, error) {
	return nil, nil
}

func (c *countingDisclosureInspector) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func TestDisclosurePreflight_SchemaCacheHitAndDriftInvalidation(t *testing.T) {
	t.Parallel()

	inspector := &countingDisclosureInspector{
		detail: &ObjectDetail{
			Name: "users",
			Kind: "table",
			Columns: []ColumnSummary{
				{Name: "id", Position: 1, Type: "int", Nullable: "NO", Key: "PRI"},
				{Name: "name", Position: 2, Type: "varchar(255)", Nullable: "YES"},
			},
		},
	}
	reader := &fakeDisclosureReader{
		policies: map[disclosureScopeKeyT]model.ResultDisclosurePolicy{
			disclosureScopeKey("testdb", "", "users", "id"): {
				TargetResourceID: 7,
				DatabaseName:     "testdb",
				ObjectName:       "users",
				ColumnName:       "id",
				Mode:             model.ResultDisclosureRawCopyAllowed,
			},
			disclosureScopeKey("testdb", "", "users", "name"): {
				TargetResourceID: 7,
				DatabaseName:     "testdb",
				ObjectName:       "users",
				ColumnName:       "name",
				Mode:             model.ResultDisclosureMaskedNoCopy,
			},
		},
	}
	targets := &fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 7}}}
	cache := NewQuerySchemaCache(128, &fakePoolClock{now: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)})
	svc := NewQueryDisclosureService(reader, &fakeDisclosureWriter{}, inspector, targets).WithSchemaCache(cache)

	guarded := GuardedQuery{OriginalStatement: "SELECT * FROM users"}

	// 10 repeated preflights should hit the shared schema cache after the first inspection.
	for i := 0; i < 10; i++ {
		plan, err := svc.Preflight(context.Background(), testDSN, 7, guarded)
		if err != nil {
			t.Fatalf("Preflight #%d error = %v", i, err)
		}
		if len(plan.Columns) != 2 {
			t.Fatalf("Preflight #%d got %d columns, want 2", i, len(plan.Columns))
		}
	}
	if got := inspector.callCount(); got != 1 {
		t.Fatalf("inspector.GetObjectDetails calls = %d, want 1", got)
	}

	// Simulate DDL drift: target table gains a 3rd column, so Apply fails closed
	// on column-count mismatch and caller invalidates the target's cached schema.
	inspector.mu.Lock()
	inspector.detail.Columns = append(inspector.detail.Columns, ColumnSummary{Name: "email", Position: 3, Type: "varchar(255)", Nullable: "YES"})
	inspector.mu.Unlock()
	reader.policies[disclosureScopeKey("testdb", "", "users", "email")] = model.ResultDisclosurePolicy{
		TargetResourceID: 7,
		DatabaseName:     "testdb",
		ObjectName:       "users",
		ColumnName:       "email",
		Mode:             model.ResultDisclosureMaskedNoCopy,
	}

	svc.InvalidateTargetSchemaCache(7)

	plan, err := svc.Preflight(context.Background(), testDSN, 7, guarded)
	if err != nil {
		t.Fatalf("Preflight after invalidation error = %v", err)
	}
	if len(plan.Columns) != 3 {
		t.Fatalf("Preflight after invalidation got %d columns, want 3", len(plan.Columns))
	}
	if got := inspector.callCount(); got != 2 {
		t.Fatalf("inspector.GetObjectDetails calls after invalidation = %d, want 2", got)
	}
}

func TestTargetPoolCache_RedisReuseDiscardIsolationAndEviction(t *testing.T) {
	t.Parallel()

	clock := &fakePoolClock{now: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}
	var dials atomic.Int32
	var closes atomic.Int32

	cache := NewTargetPoolCache(TargetPoolCacheConfig{
		Clock:   clock,
		IdleTTL: time.Minute,
		dialRedis: func(_ context.Context, _, _, _ string, _ *tls.Config) (redisWorksheetWire, func(), error) {
			dials.Add(1)
			c1, c2 := net.Pipe()
			t.Cleanup(func() {
				_ = c1.Close()
				_ = c2.Close()
			})
			wire := redisWorksheetWire{Conn: c1, reader: bufio.NewReaderSize(c1, 64)}
			cleanup := func() {
				closes.Add(1)
				_ = c1.Close()
				_ = c2.Close()
			}
			return wire, cleanup, nil
		},
	})
	defer cache.Close()

	ctx := context.Background()
	tlsA := &tls.Config{ServerName: "redis.internal", MinVersion: tls.VersionTLS12}

	// 1. Fresh dial + reusable release returns wire to idle pool.
	_, fromPool, release1, err := cache.AcquireRedis(ctx, "127.0.0.1:6379", "reader", "pw1", []byte("CA-A"), tlsA, false)
	if err != nil {
		t.Fatalf("AcquireRedis #1 error = %v", err)
	}
	if fromPool {
		t.Fatal("AcquireRedis #1 unexpectedly reported fromPool=true")
	}
	release1(true)

	// 2. Second acquire with same key reuses the idle socket.
	_, fromPool, release2, err := cache.AcquireRedis(ctx, "127.0.0.1:6379", "reader", "pw1", []byte("CA-A"), tlsA, false)
	if err != nil {
		t.Fatalf("AcquireRedis #2 error = %v", err)
	}
	if !fromPool {
		t.Fatal("AcquireRedis #2 expected fromPool=true")
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("dials after reuse = %d, want 1", got)
	}
	// Discarding with reusable=false closes the socket.
	release2(false)

	// 3. Third acquire dials fresh because #2 discarded the socket.
	_, fromPool, release3, err := cache.AcquireRedis(ctx, "127.0.0.1:6379", "reader", "pw1", []byte("CA-A"), tlsA, false)
	if err != nil {
		t.Fatalf("AcquireRedis #3 error = %v", err)
	}
	if fromPool {
		t.Fatal("AcquireRedis #3 expected fromPool=false after discard")
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dials after discard = %d, want 2", got)
	}
	release3(true)

	// 4. Different password or CA PEM isolates buckets (never shares sockets).
	_, fromPool, releaseOtherPw, err := cache.AcquireRedis(ctx, "127.0.0.1:6379", "reader", "pw2", []byte("CA-A"), tlsA, false)
	if err != nil {
		t.Fatalf("AcquireRedis other password error = %v", err)
	}
	if fromPool {
		t.Fatal("AcquireRedis with different password must not reuse pool")
	}
	releaseOtherPw(true)

	_, fromPool, releaseOtherCA, err := cache.AcquireRedis(ctx, "127.0.0.1:6379", "reader", "pw1", []byte("CA-B"), tlsA, false)
	if err != nil {
		t.Fatalf("AcquireRedis other CA error = %v", err)
	}
	if fromPool {
		t.Fatal("AcquireRedis with different CA PEM must not reuse pool")
	}
	releaseOtherCA(true)

	// 5. Idle TTL eviction drops stale sockets.
	clock.Advance(2 * time.Minute)
	cache.EvictIdle()

	_, fromPool, releasePostEvict, err := cache.AcquireRedis(ctx, "127.0.0.1:6379", "reader", "pw1", []byte("CA-A"), tlsA, false)
	if err != nil {
		t.Fatalf("AcquireRedis post-evict error = %v", err)
	}
	if fromPool {
		t.Fatal("AcquireRedis post-evict expected fresh dial")
	}
	releasePostEvict(true)
}

func TestTargetPoolCache_MongoReuseIsolationAndClose(t *testing.T) {
	t.Parallel()

	clock := &fakePoolClock{now: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}
	var opens atomic.Int32

	cache := NewTargetPoolCache(TargetPoolCacheConfig{
		Clock:   clock,
		IdleTTL: time.Minute,
		openMongo: func(address, _, _, _, _ string, _ *tls.Config) (*mongo.Client, error) {
			opens.Add(1)
			return mongo.Connect(options.Client().SetHosts([]string{address}).SetDirect(true))
		},
	})
	defer cache.Close()

	ctx := context.Background()
	tlsCfg := &tls.Config{ServerName: "mongo.internal", MinVersion: tls.VersionTLS12}

	c1, rel1, err := cache.AcquireMongo(ctx, "127.0.0.1:27017", "appdb", "reader", "pw1", "appdb", []byte("CA-A"), tlsCfg)
	if err != nil {
		t.Fatalf("AcquireMongo #1 error = %v", err)
	}
	rel1()

	c2, rel2, err := cache.AcquireMongo(ctx, "127.0.0.1:27017", "appdb", "reader", "pw1", "appdb", []byte("CA-A"), tlsCfg)
	if err != nil {
		t.Fatalf("AcquireMongo #2 error = %v", err)
	}
	rel2()

	if c1 != c2 {
		t.Fatal("expected identical *mongo.Client instance on same key")
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("openMongo calls = %d, want 1", got)
	}

	// Different authSource or CA PEM gets an isolated client.
	c3, rel3, err := cache.AcquireMongo(ctx, "127.0.0.1:27017", "appdb", "reader", "pw1", "admin", []byte("CA-A"), tlsCfg)
	if err != nil {
		t.Fatalf("AcquireMongo different authSource error = %v", err)
	}
	rel3()
	if c3 == c1 {
		t.Fatal("different authSource must not share *mongo.Client")
	}
	if got := opens.Load(); got != 2 {
		t.Fatalf("openMongo calls after authSource change = %d, want 2", got)
	}

	// Idle eviction closes and drops idle clients.
	clock.Advance(2 * time.Minute)
	cache.EvictIdle()

	c4, rel4, err := cache.AcquireMongo(ctx, "127.0.0.1:27017", "appdb", "reader", "pw1", "appdb", []byte("CA-A"), tlsCfg)
	if err != nil {
		t.Fatalf("AcquireMongo post-evict error = %v", err)
	}
	rel4()
	if c4 == c1 {
		t.Fatal("expected fresh *mongo.Client after idle eviction")
	}
}

func BenchmarkDisclosurePreflight_Cached(b *testing.B) {
	inspector := &countingDisclosureInspector{
		detail: &ObjectDetail{
			Name: "users",
			Kind: "table",
			Columns: []ColumnSummary{
				{Name: "id", Position: 1, Type: "int", Nullable: "NO", Key: "PRI"},
				{Name: "name", Position: 2, Type: "varchar(255)", Nullable: "YES"},
				{Name: "email", Position: 3, Type: "varchar(255)", Nullable: "YES"},
			},
		},
	}
	reader := &fakeDisclosureReader{
		policies: map[disclosureScopeKeyT]model.ResultDisclosurePolicy{
			disclosureScopeKey("testdb", "", "users", "id"):    {TargetResourceID: 7, DatabaseName: "testdb", ObjectName: "users", ColumnName: "id", Mode: model.ResultDisclosureRawCopyAllowed},
			disclosureScopeKey("testdb", "", "users", "name"):  {TargetResourceID: 7, DatabaseName: "testdb", ObjectName: "users", ColumnName: "name", Mode: model.ResultDisclosureMaskedNoCopy},
			disclosureScopeKey("testdb", "", "users", "email"): {TargetResourceID: 7, DatabaseName: "testdb", ObjectName: "users", ColumnName: "email", Mode: model.ResultDisclosureMaskedNoCopy},
		},
	}
	targets := &fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 7}}}
	cache := NewQuerySchemaCache(128, &fakePoolClock{now: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)})
	svc := NewQueryDisclosureService(reader, &fakeDisclosureWriter{}, inspector, targets).WithSchemaCache(cache)
	guarded := GuardedQuery{OriginalStatement: "SELECT * FROM users"}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := svc.Preflight(context.Background(), testDSN, 7, guarded); err != nil {
				b.Fatal(err)
			}
		}
	})
}
