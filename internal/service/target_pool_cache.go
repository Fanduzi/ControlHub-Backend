// Package service provides bounded in-process read-only connection pool reuse
// for target MySQL/TiDB, PostgreSQL, and ClickHouse databases.
package service

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"sync"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

const (
	defaultMaxMySQLPools      = 64
	defaultMaxPGPools         = 32
	defaultMaxClickHousePools = 16
	defaultMaxRedisPools      = 16
	defaultMaxMongoPools      = 16
	defaultPoolIdleTTL        = 5 * time.Minute

	defaultTargetRedisMaxIdleConns    = 4
	defaultTargetRedisConnMaxIdleTime = 60 * time.Second

	defaultTargetMongoMaxPoolSize     = uint64(4)
	defaultTargetMongoConnMaxIdleTime = 2 * time.Minute

	defaultTargetMySQLMaxOpenConns    = 4
	defaultTargetMySQLMaxIdleConns    = 2
	defaultTargetMySQLConnMaxIdleTime = 2 * time.Minute
	defaultTargetMySQLConnMaxLifetime = 5 * time.Minute

	defaultTargetPGMaxConns        = int32(4)
	defaultTargetPGConnMaxIdleTime = 2 * time.Minute
	defaultTargetPGConnMaxLifetime = 5 * time.Minute

	defaultTargetCHMaxOpenConns    = 4
	defaultTargetCHMaxIdleConns    = 2
	defaultTargetCHConnMaxLifetime = 5 * time.Minute
)

// ErrTargetPoolCacheClosed is returned when acquiring from a shut-down cache.
var ErrTargetPoolCacheClosed = errors.New("target pool cache is closed")

// TargetPoolCacheConfig configures bounds and idle eviction for TargetPoolCache.
// Zero values fall back to conservative read-only defaults.
type TargetPoolCacheConfig struct {
	MaxMySQLPools        int
	MaxPGPools           int
	MaxClickHousePools   int
	MaxRedisPools        int
	MaxMongoPools        int
	IdleTTL              time.Duration
	MySQLMaxOpenConns    int
	MySQLMaxIdleConns    int
	MySQLConnMaxIdleTime time.Duration
	MySQLConnMaxLifetime time.Duration
	PGMaxConns           int32
	PGConnMaxIdleTime    time.Duration
	PGConnMaxLifetime    time.Duration
	Clock                Clock

	// Optional test hooks replacing driver dialers. Production leaves them nil.
	openMySQL      func(dsn string) (*sql.DB, error)
	openPG         func(ctx context.Context, cfg *pgx.ConnConfig) (*pgxpool.Pool, error)
	openClickHouse func(addr, database, user, password, serverName string, caPEM []byte) (ch.Conn, error)
	openMongo      func(address, database, user, password, authSource string, tlsConfig *tls.Config) (*mongo.Client, error)
	dialRedis      func(ctx context.Context, address, user, password string, tlsConfig *tls.Config) (redisWorksheetWire, func(), error)
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

// TargetPoolCache caches bounded read-only connection pools keyed by SHA-256
// credential/connection fingerprints (never logging raw DSNs or secrets).
// Callers acquire a lease and invoke the returned release function when done;
// evicted pools close only after their last active lease releases.
type TargetPoolCache struct {
	cfg        TargetPoolCacheConfig
	mysql      *poolBucket[*sql.DB]
	pg         *poolBucket[*pgxpool.Pool]
	clickhouse *poolBucket[ch.Conn]
	redis      *poolBucket[*redisConnPool]
	mongo      *poolBucket[*mongo.Client]
}

// NewTargetPoolCache builds a TargetPoolCache with conservative defaults.
func NewTargetPoolCache(cfg TargetPoolCacheConfig) *TargetPoolCache {
	if cfg.MaxMySQLPools <= 0 {
		cfg.MaxMySQLPools = defaultMaxMySQLPools
	}
	if cfg.MaxPGPools <= 0 {
		cfg.MaxPGPools = defaultMaxPGPools
	}
	if cfg.MaxClickHousePools <= 0 {
		cfg.MaxClickHousePools = defaultMaxClickHousePools
	}
	if cfg.MaxRedisPools <= 0 {
		cfg.MaxRedisPools = defaultMaxRedisPools
	}
	if cfg.MaxMongoPools <= 0 {
		cfg.MaxMongoPools = defaultMaxMongoPools
	}
	if cfg.IdleTTL <= 0 {
		cfg.IdleTTL = defaultPoolIdleTTL
	}
	if cfg.MySQLMaxOpenConns <= 0 {
		cfg.MySQLMaxOpenConns = defaultTargetMySQLMaxOpenConns
	}
	if cfg.MySQLMaxIdleConns <= 0 {
		cfg.MySQLMaxIdleConns = defaultTargetMySQLMaxIdleConns
	}
	if cfg.MySQLConnMaxIdleTime <= 0 {
		cfg.MySQLConnMaxIdleTime = defaultTargetMySQLConnMaxIdleTime
	}
	if cfg.MySQLConnMaxLifetime <= 0 {
		cfg.MySQLConnMaxLifetime = defaultTargetMySQLConnMaxLifetime
	}
	if cfg.PGMaxConns <= 0 {
		cfg.PGMaxConns = defaultTargetPGMaxConns
	}
	if cfg.PGConnMaxIdleTime <= 0 {
		cfg.PGConnMaxIdleTime = defaultTargetPGConnMaxIdleTime
	}
	if cfg.PGConnMaxLifetime <= 0 {
		cfg.PGConnMaxLifetime = defaultTargetPGConnMaxLifetime
	}
	if cfg.Clock == nil {
		cfg.Clock = wallClock{}
	}

	c := &TargetPoolCache{cfg: cfg}
	c.mysql = newPoolBucket(cfg.MaxMySQLPools, cfg.IdleTTL, cfg.Clock, func(db *sql.DB) {
		if db != nil {
			_ = db.Close()
		}
	})
	c.pg = newPoolBucket(cfg.MaxPGPools, cfg.IdleTTL, cfg.Clock, func(pool *pgxpool.Pool) {
		if pool != nil {
			pool.Close()
		}
	})
	c.clickhouse = newPoolBucket(cfg.MaxClickHousePools, cfg.IdleTTL, cfg.Clock, func(conn ch.Conn) {
		if conn != nil {
			_ = conn.Close()
		}
	})
	c.redis = newPoolBucket(cfg.MaxRedisPools, cfg.IdleTTL, cfg.Clock, func(pool *redisConnPool) {
		if pool != nil {
			pool.close()
		}
	})
	c.mongo = newPoolBucket(cfg.MaxMongoPools, cfg.IdleTTL, cfg.Clock, func(client *mongo.Client) {
		if client != nil {
			disconnectCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = client.Disconnect(disconnectCtx)
		}
	})
	return c
}

// AcquireMySQL returns a leased *sql.DB pool for the MySQL/TiDB DSN fingerprint.
func (c *TargetPoolCache) AcquireMySQL(dsn string) (*sql.DB, func(), error) {
	key := mysqlPoolFingerprint(dsn)
	return c.mysql.acquire(context.Background(), key, func(context.Context) (*sql.DB, error) {
		if c.cfg.openMySQL != nil {
			return c.cfg.openMySQL(dsn)
		}
		db, err := sql.Open("mysql", dsn)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(c.cfg.MySQLMaxOpenConns)
		db.SetMaxIdleConns(c.cfg.MySQLMaxIdleConns)
		db.SetConnMaxIdleTime(c.cfg.MySQLConnMaxIdleTime)
		db.SetConnMaxLifetime(c.cfg.MySQLConnMaxLifetime)
		return db, nil
	})
}

// EvictMySQL removes the cached MySQL/TiDB pool for dsn, closing it once all
// active leases release.
func (c *TargetPoolCache) EvictMySQL(dsn string) {
	c.mysql.evict(mysqlPoolFingerprint(dsn))
}

// AcquirePG returns a leased *pgxpool.Pool for the validated PostgreSQL
// ConnConfig fingerprint. New physical connections still pass the AfterConnect
// server_version_num gate enforced by openPostgresPoolWithLimits.
func (c *TargetPoolCache) AcquirePG(ctx context.Context, cfg *pgx.ConnConfig) (*pgxpool.Pool, func(), error) {
	if cfg == nil {
		return nil, nil, ErrPGConnectFailed
	}
	key := pgPoolFingerprint(cfg)
	return c.pg.acquire(ctx, key, func(openCtx context.Context) (*pgxpool.Pool, error) {
		if c.cfg.openPG != nil {
			return c.cfg.openPG(openCtx, cfg)
		}
		return openPostgresPoolWithLimits(
			openCtx,
			cfg,
			c.cfg.PGMaxConns,
			c.cfg.PGConnMaxIdleTime,
			c.cfg.PGConnMaxLifetime,
			readPGServerVersionNum,
			loadPGPoolConfigShell,
		)
	})
}

// EvictPG removes the cached PostgreSQL pool for cfg.
func (c *TargetPoolCache) EvictPG(cfg *pgx.ConnConfig) {
	if cfg == nil {
		return
	}
	c.pg.evict(pgPoolFingerprint(cfg))
}

// AcquireClickHouse returns a leased ClickHouse connection pool keyed by
// endpoint, database, credential, TLS server name, and CA bundle fingerprint.
func (c *TargetPoolCache) AcquireClickHouse(addr, database, user, password, serverName string, caPEM []byte) (ch.Conn, func(), error) {
	key := clickHousePoolFingerprint(addr, database, user, password, serverName, caPEM)
	return c.clickhouse.acquire(context.Background(), key, func(context.Context) (ch.Conn, error) {
		if c.cfg.openClickHouse != nil {
			return c.cfg.openClickHouse(addr, database, user, password, serverName, caPEM)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(caPEM) {
			return nil, ErrQueryNotAllowed
		}
		return ch.Open(&ch.Options{
			Addr:                 []string{addr},
			Auth:                 ch.Auth{Database: database, Username: user, Password: password},
			TLS:                  &tls.Config{RootCAs: roots, ServerName: serverName, MinVersion: tls.VersionTLS12},
			MaxOpenConns:         defaultTargetCHMaxOpenConns,
			MaxIdleConns:         defaultTargetCHMaxIdleConns,
			ConnMaxLifetime:      defaultTargetCHConnMaxLifetime,
			DialTimeout:          2 * time.Second,
			ReadTimeout:          5 * time.Second,
			BlockBufferSize:      1,
			MaxCompressionBuffer: 1 << 20,
		})
	})
}

// EvictClickHouse removes the cached ClickHouse pool for the given parameters.
func (c *TargetPoolCache) EvictClickHouse(addr, database, user, password, serverName string, caPEM []byte) {
	c.clickhouse.evict(clickHousePoolFingerprint(addr, database, user, password, serverName, caPEM))
}

type idleRedisWire struct {
	wire      redisWorksheetWire
	idleSince time.Time
}

type redisConnPool struct {
	mu      sync.Mutex
	closed  bool
	maxIdle int
	idleTTL time.Duration
	clock   Clock
	idle    []idleRedisWire
}

func newRedisConnPool(maxIdle int, idleTTL time.Duration, clock Clock) *redisConnPool {
	return &redisConnPool{
		maxIdle: maxIdle,
		idleTTL: idleTTL,
		clock:   clock,
		idle:    make([]idleRedisWire, 0, maxIdle),
	}
}

func (p *redisConnPool) now() time.Time {
	if p.clock != nil {
		return p.clock.Now()
	}
	return time.Now()
}

func (p *redisConnPool) popIdle() (redisWorksheetWire, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return redisWorksheetWire{}, false
	}
	now := p.now()
	for len(p.idle) > 0 {
		last := p.idle[len(p.idle)-1]
		p.idle = p.idle[:len(p.idle)-1]
		if p.idleTTL > 0 && now.Sub(last.idleSince) >= p.idleTTL {
			_ = last.wire.Close()
			continue
		}
		return last.wire, true
	}
	return redisWorksheetWire{}, false
}

func (p *redisConnPool) putIdle(wire redisWorksheetWire) {
	p.mu.Lock()
	if p.closed || len(p.idle) >= p.maxIdle {
		p.mu.Unlock()
		_ = wire.Close()
		return
	}
	p.idle = append(p.idle, idleRedisWire{wire: wire, idleSince: p.now()})
	p.mu.Unlock()
}

func (p *redisConnPool) close() {
	p.mu.Lock()
	p.closed = true
	toClose := p.idle
	p.idle = nil
	p.mu.Unlock()
	for _, entry := range toClose {
		_ = entry.wire.Close()
	}
}

// AcquireRedis borrows an authenticated TLS RESP2 connection from the bounded
// idle pool for (address, user, password, serverName, caPEM), or dials a fresh
// one. Callers must invoke release(reusable) when done; setting reusable=false
// (or non-empty buffered unread bytes / canceled ctx) closes the socket instead
// of returning it to the pool.
func (c *TargetPoolCache) AcquireRedis(
	ctx context.Context,
	address, user, password string,
	caPEM []byte,
	tlsConfig *tls.Config,
	forceFresh bool,
) (redisWorksheetWire, bool, func(reusable bool), error) {
	serverName := ""
	if tlsConfig != nil {
		serverName = tlsConfig.ServerName
	}
	key := redisPoolFingerprint(address, user, password, serverName, caPEM)
	pool, releaseBucket, err := c.redis.acquire(ctx, key, func(context.Context) (*redisConnPool, error) {
		return newRedisConnPool(defaultTargetRedisMaxIdleConns, defaultTargetRedisConnMaxIdleTime, c.cfg.Clock), nil
	})
	if err != nil {
		return redisWorksheetWire{}, false, nil, err
	}

	if !forceFresh {
		if wire, ok := pool.popIdle(); ok {
			stop := context.AfterFunc(ctx, func() { _ = wire.Close() })
			deadline, _ := ctx.Deadline()
			if err := wire.SetDeadline(deadline); err == nil {
				var once sync.Once
				finish := func(reusable bool) {
					once.Do(func() {
						stop()
						if reusable && ctx.Err() == nil && wire.reader != nil && wire.reader.Buffered() == 0 && wire.SetDeadline(time.Time{}) == nil {
							pool.putIdle(wire)
						} else {
							_ = wire.Close()
						}
						releaseBucket()
					})
				}
				return wire, true, finish, nil
			}
			stop()
			_ = wire.Close()
		}
	}

	if c.cfg.dialRedis != nil {
		wire, cleanup, err := c.cfg.dialRedis(ctx, address, user, password, tlsConfig)
		if err != nil {
			releaseBucket()
			return redisWorksheetWire{}, false, nil, err
		}
		// Custom test dialer controls its own cleanup; return reusable directly
		// when clean without closing unless !reusable.
		var once sync.Once
		finish := func(reusable bool) {
			once.Do(func() {
				if reusable && ctx.Err() == nil && (wire.reader == nil || wire.reader.Buffered() == 0) {
					pool.putIdle(wire)
				} else {
					cleanup()
				}
				releaseBucket()
			})
		}
		return wire, false, finish, nil
	}

	wire, stopWatcher, err := dialRedisWorksheetReusable(ctx, address, user, password, tlsConfig)
	if err != nil {
		releaseBucket()
		return redisWorksheetWire{}, false, nil, err
	}
	var once sync.Once
	finish := func(reusable bool) {
		once.Do(func() {
			stopWatcher()
			if reusable && ctx.Err() == nil && wire.reader != nil && wire.reader.Buffered() == 0 && wire.SetDeadline(time.Time{}) == nil {
				pool.putIdle(wire)
			} else {
				_ = wire.Close()
			}
			releaseBucket()
		})
	}
	return wire, false, finish, nil
}

// AcquireMongo returns a leased *mongo.Client pooled by endpoint, database,
// SCRAM credentials, authSource, TLS server name, and CA bundle fingerprint.
func (c *TargetPoolCache) AcquireMongo(
	ctx context.Context,
	address, database, user, password, authSource string,
	caPEM []byte,
	tlsConfig *tls.Config,
) (*mongo.Client, func(), error) {
	serverName := ""
	if tlsConfig != nil {
		serverName = tlsConfig.ServerName
	}
	key := mongoPoolFingerprint(address, database, user, password, authSource, serverName, caPEM)
	return c.mongo.acquire(ctx, key, func(context.Context) (*mongo.Client, error) {
		if c.cfg.openMongo != nil {
			return c.cfg.openMongo(address, database, user, password, authSource, tlsConfig)
		}
		opts := options.Client().
			SetHosts([]string{address}).
			SetDirect(true).
			SetAuth(options.Credential{AuthMechanism: "SCRAM-SHA-256", Username: user, Password: password, AuthSource: authSource}).
			SetTLSConfig(tlsConfig).
			SetReadPreference(readpref.SecondaryPreferred()).
			SetMaxPoolSize(defaultTargetMongoMaxPoolSize).
			SetMaxConnIdleTime(defaultTargetMongoConnMaxIdleTime).
			SetConnectTimeout(mongoWorksheetTimeout).
			SetServerSelectionTimeout(mongoWorksheetTimeout).
			SetRetryReads(false).
			SetRetryWrites(false).
			SetAppName(mongoComment)
		return mongo.Connect(opts)
	})
}

// EvictIdle evicts all idle entries that exceeded IdleTTL across all engines.
func (c *TargetPoolCache) EvictIdle() {
	if c == nil {
		return
	}
	c.mysql.evictIdle()
	c.pg.evictIdle()
	c.clickhouse.evictIdle()
	c.redis.evictIdle()
	c.mongo.evictIdle()
}

// InvalidateAll evicts and closes all cached target pools across all engines
// without shutting down the cache. Active leases finish safely and close on
// release; subsequent acquires dial fresh pools using current credentials.
func (c *TargetPoolCache) InvalidateAll() {
	if c == nil {
		return
	}
	c.mysql.evictAll()
	c.pg.evictAll()
	c.clickhouse.evictAll()
	c.redis.evictAll()
	c.mongo.evictAll()
}

// Close closes all cached target pools and prevents new entries from being stored.
func (c *TargetPoolCache) Close() {
	if c == nil {
		return
	}
	c.mysql.closeAll()
	c.pg.closeAll()
	c.clickhouse.closeAll()
	c.redis.closeAll()
	c.mongo.closeAll()
}
