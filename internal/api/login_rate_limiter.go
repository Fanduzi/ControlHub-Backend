package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	loginRateWindow          = 60 * time.Second
	loginAttemptsPerRemoteIP = 120
	loginAttemptsPerAccount  = 30
	loginMaxTrackedKeys      = 10000
	loginBodyMaxBytes        = 16384

	loginRateStoreOpTimeout = 2 * time.Second
	loginRatePruneInterval  = 5 * time.Minute
	loginRatePruneRetention = 5 * loginRateWindow
)

// LoginRateLimitStore is the consumer-owned persistence interface backing
// multi-replica shared login rate-limit enforcement.
type LoginRateLimitStore interface {
	AllowLoginAttempt(
		ctx context.Context,
		ipScopeKey string,
		ipLimit int,
		accountScopeKey string,
		accountLimit int,
		window time.Duration,
		now time.Time,
	) (bool, error)
	PruneExpiredLoginRateLimits(ctx context.Context, cutoff time.Time) error
}

type loginWindowCounter struct {
	start time.Time
	count int
}

// LoginRateLimiter enforces bounded per-IP and per-account login attempt quotas.
// With a nil store it operates strictly in memory with zero background
// goroutines. With a shared LoginRateLimitStore attached via WithStore it
// enforces unified quotas across replicas, periodically prunes stale rows, and
// fails open to the local in-memory limiter if the backing store returns a
// transient error.
type LoginRateLimiter struct {
	mu            sync.Mutex
	now           func() time.Time
	perRemoteIP   int
	perAccount    int
	entries       map[string]*loginWindowCounter
	store         LoginRateLimitStore
	pruneInterval time.Duration
	pruneCancel   context.CancelFunc
	pruneDone     chan struct{}
	closeOnce     sync.Once
}

// loginRateLimiter is an internal alias preserving existing package-internal callers.
type loginRateLimiter = LoginRateLimiter

// NewLoginRateLimiter constructs an in-memory login rate limiter with
// production defaults (120 attempts/IP and 30 attempts/account per 60s).
func NewLoginRateLimiter(now func() time.Time) *LoginRateLimiter {
	return NewLoginRateLimiterWithLimits(now, loginAttemptsPerRemoteIP, loginAttemptsPerAccount)
}

// NewLoginRateLimiterWithLimits constructs an in-memory login rate limiter with
// optional per-IP and per-account overrides (zero values preserve defaults).
func NewLoginRateLimiterWithLimits(now func() time.Time, perRemoteIP, perAccount int) *LoginRateLimiter {
	if now == nil {
		now = time.Now
	}
	if perRemoteIP <= 0 {
		perRemoteIP = loginAttemptsPerRemoteIP
	}
	if perAccount <= 0 {
		perAccount = loginAttemptsPerAccount
	}
	return &LoginRateLimiter{
		now:           now,
		perRemoteIP:   perRemoteIP,
		perAccount:    perAccount,
		entries:       make(map[string]*loginWindowCounter),
		pruneInterval: loginRatePruneInterval,
	}
}

func newLoginRateLimiter(now func() time.Time) *loginRateLimiter {
	return NewLoginRateLimiter(now)
}

func newLoginRateLimiterWithLimits(now func() time.Time, perRemoteIP, perAccount int) *loginRateLimiter {
	return NewLoginRateLimiterWithLimits(now, perRemoteIP, perAccount)
}

// SetLimits updates positive per-IP and/or per-account attempt limits.
// Non-positive arguments leave the existing limit unchanged.
func (l *LoginRateLimiter) SetLimits(perRemoteIP, perAccount int) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if perRemoteIP > 0 {
		l.perRemoteIP = perRemoteIP
	}
	if perAccount > 0 {
		l.perAccount = perAccount
	}
}

// WithStore attaches a multi-replica LoginRateLimitStore and starts a
// background stale-row prune goroutine stopped cleanly by Close(). Passing a
// nil store keeps the limiter strictly in memory.
func (l *LoginRateLimiter) WithStore(store LoginRateLimitStore) *LoginRateLimiter {
	if l == nil || store == nil {
		return l
	}
	l.mu.Lock()
	alreadyRunning := l.pruneCancel != nil
	l.store = store
	if l.pruneInterval <= 0 {
		l.pruneInterval = loginRatePruneInterval
	}
	var loopCtx context.Context
	if !alreadyRunning {
		loopCtx, l.pruneCancel = context.WithCancel(context.Background())
		l.pruneDone = make(chan struct{})
	}
	done := l.pruneDone
	l.mu.Unlock()

	if !alreadyRunning {
		go l.runPruneLoop(loopCtx, done)
	}
	return l
}

// Close stops any background stale-row prune goroutine cleanly. It is
// idempotent and safe to call on nil or in-memory limiters.
func (l *LoginRateLimiter) Close() {
	if l == nil {
		return
	}
	l.closeOnce.Do(func() {
		l.mu.Lock()
		cancel := l.pruneCancel
		done := l.pruneDone
		l.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if done != nil {
			<-done
		}
	})
}

func (l *LoginRateLimiter) runPruneLoop(ctx context.Context, done chan struct{}) {
	defer close(done)

	l.mu.Lock()
	interval := l.pruneInterval
	l.mu.Unlock()
	if interval <= 0 {
		interval = loginRatePruneInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.mu.Lock()
			store := l.store
			nowFn := l.now
			l.mu.Unlock()
			if store == nil {
				continue
			}
			now := time.Now().UTC()
			if nowFn != nil {
				now = nowFn().UTC()
			}
			opCtx, cancel := context.WithTimeout(ctx, loginRateStoreOpTimeout)
			err := store.PruneExpiredLoginRateLimits(opCtx, now.Add(-loginRatePruneRetention))
			cancel()
			if err != nil {
				if isClosedRateLimitDBError(err) {
					return
				}
				if ctx.Err() == nil {
					log.Printf("login_rate_limit_prune_failed error_class=store_error")
				}
			}
		}
	}
}

func isClosedRateLimitDBError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, sql.ErrConnDone) || strings.Contains(err.Error(), "database is closed")
}

// Allow evaluates whether a login attempt from remoteAddr for email is
// permitted under per-IP and per-account quotas.
func (l *LoginRateLimiter) Allow(remoteAddr, email string) bool {
	return l.AllowContext(context.Background(), remoteAddr, email)
}

func (l *LoginRateLimiter) allow(remoteAddr, email string) bool {
	return l.AllowContext(context.Background(), remoteAddr, email)
}

// AllowContext evaluates whether a login attempt from remoteAddr for email is
// permitted. When a shared store is configured, it checks and bumps buckets
// atomically in the shared store and fails open to local in-memory accounting
// if the store returns a transient error.
func (l *LoginRateLimiter) AllowContext(ctx context.Context, remoteAddr, email string) bool {
	ip := remoteAddr
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		ip = host
	}
	acct := strings.TrimSpace(strings.ToLower(email))

	l.mu.Lock()
	nowFn := l.now
	store := l.store
	perIP := l.perRemoteIP
	perAcct := l.perAccount
	l.mu.Unlock()

	now := time.Now()
	if nowFn != nil {
		now = nowFn()
	}

	if store != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		opCtx, cancel := context.WithTimeout(ctx, loginRateStoreOpTimeout)
		allowed, err := store.AllowLoginAttempt(
			opCtx,
			loginRateScopeKey("ip", ip),
			perIP,
			loginRateScopeKey("acct", acct),
			perAcct,
			loginRateWindow,
			now.UTC(),
		)
		cancel()
		if err == nil {
			return allowed
		}
		log.Printf("login_rate_limit_store_fallback error_class=store_error")
	}

	return l.allowInMemory(ip, acct, now)
}

func (l *LoginRateLimiter) allowInMemory(ip, acct string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	ipKey := "ip:" + ip
	acctKey := "account:" + acct

	ipCount := windowCount(l.entries[ipKey], now)
	acctCount := windowCount(l.entries[acctKey], now)
	if ipCount >= l.perRemoteIP || acctCount >= l.perAccount {
		return false
	}

	missing := 0
	if l.entries[ipKey] == nil {
		missing++
	}
	if l.entries[acctKey] == nil {
		missing++
	}
	if len(l.entries)+missing > loginMaxTrackedKeys {
		for k, e := range l.entries {
			if now.Sub(e.start) >= loginRateWindow {
				delete(l.entries, k)
			}
		}
		missing = 0
		if l.entries[ipKey] == nil {
			missing++
		}
		if l.entries[acctKey] == nil {
			missing++
		}
		if len(l.entries)+missing > loginMaxTrackedKeys {
			return false
		}
	}

	l.entries[ipKey] = bumpWindow(l.entries[ipKey], now)
	l.entries[acctKey] = bumpWindow(l.entries[acctKey], now)
	return true
}

func loginRateScopeKey(namespace, value string) string {
	sum := sha256.Sum256([]byte(namespace + ":" + value))
	return namespace + ":" + hex.EncodeToString(sum[:])
}

func windowCount(c *loginWindowCounter, now time.Time) int {
	if c == nil || now.Sub(c.start) >= loginRateWindow {
		return 0
	}
	return c.count
}

func bumpWindow(c *loginWindowCounter, now time.Time) *loginWindowCounter {
	if c == nil || now.Sub(c.start) >= loginRateWindow {
		return &loginWindowCounter{start: now, count: 1}
	}
	c.count++
	return c
}

func writeLoginRateLimited(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "60")
	writeJSONError(w, http.StatusTooManyRequests, "login_rate_limited", "too many login attempts; try again later")
}
