//go:build integration

package integration

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
)

func TestLoginRateLimiter_RealMySQL_SharedAcrossTwoReplicas(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	const targetEmail = "ratelimit-shared-it@example.com"
	userID := insertAuthzTestUser(t, db, targetEmail, "editor")
	t.Cleanup(func() {
		_, _ = db.Exec(`delete from auth_login_rate_limits`)
		_, _ = db.Exec(`delete from audit_events where event_type = 'auth.login' and actor_user_id is null`)
		deleteAuthzTestUser(t, db, userID)
	})

	_, _ = db.Exec(`delete from auth_login_rate_limits`)

	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	store := mysql.NewLoginRateLimitRepository(db)

	// Two completely independent LoginRateLimiter instances sharing one MySQL DB.
	replicaA := api.NewLoginRateLimiterWithLimits(nowFn, 10, 4).WithStore(store)
	defer replicaA.Close()
	replicaB := api.NewLoginRateLimiterWithLimits(nowFn, 10, 4).WithStore(store)
	defer replicaB.Close()

	authSvc := service.NewAuthService(mysql.NewUserRepository(db), authzIntegrationSecret).WithClock(nowFn)
	routerA := api.NewRouter(api.Dependencies{
		AuthService:      authSvc,
		LoginRateLimiter: replicaA,
	})
	routerB := api.NewRouter(api.Dependencies{
		AuthService:      authSvc,
		LoginRateLimiter: replicaB,
	})

	doBadLogin := func(router http.Handler, remoteIP, email string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":"wrong-password"}`, email)))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = remoteIP + ":54321"
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Split 4 failed attempts across replica-a and replica-b from distinct IPs.
	// All 4 reach AuthService (401 invalid_credentials).
	for i, step := range []struct {
		router http.Handler
		ip     string
		email  string
	}{
		{routerA, "198.51.100.1", targetEmail},
		{routerB, "198.51.100.2", strings.ToUpper(targetEmail)},
		{routerA, "198.51.100.3", " " + targetEmail + " "},
		{routerB, "198.51.100.4", targetEmail},
	} {
		rec := doBadLogin(step.router, step.ip, step.email)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d %s, want 401", i+1, rec.Code, rec.Body.String())
		}
	}

	// 5th attempt is unified-blocked with 429 login_rate_limited on BOTH replicas!
	blockedA := doBadLogin(routerA, "198.51.100.5", targetEmail)
	if blockedA.Code != http.StatusTooManyRequests || blockedA.Header().Get("Retry-After") != "60" || !strings.Contains(blockedA.Body.String(), `"login_rate_limited"`) {
		t.Fatalf("replica-a 5th attempt = %d retry=%q body=%s, want 429 login_rate_limited", blockedA.Code, blockedA.Header().Get("Retry-After"), blockedA.Body.String())
	}
	blockedB := doBadLogin(routerB, "198.51.100.6", targetEmail)
	if blockedB.Code != http.StatusTooManyRequests || blockedB.Header().Get("Retry-After") != "60" || !strings.Contains(blockedB.Body.String(), `"login_rate_limited"`) {
		t.Fatalf("replica-b 5th attempt = %d retry=%q body=%s, want 429 login_rate_limited", blockedB.Code, blockedB.Header().Get("Retry-After"), blockedB.Body.String())
	}

	// Verify DB never stores raw email addresses in scope_key.
	var rawEmailCount int
	if err := db.QueryRow(`select count(*) from auth_login_rate_limits where scope_key like ?`, "%"+targetEmail+"%").Scan(&rawEmailCount); err != nil || rawEmailCount != 0 {
		t.Fatalf("scope_key leaked raw email: count=%d err=%v", rawEmailCount, err)
	}

	// Advancing clock by 60s expires the shared lockout on both replicas.
	advance(60 * time.Second)
	afterWindow := doBadLogin(routerB, "198.51.100.7", targetEmail)
	if afterWindow.Code != http.StatusUnauthorized {
		t.Fatalf("attempt after 60s window = %d %s, want 401 (unblocked)", afterWindow.Code, afterWindow.Body.String())
	}

	// Pruning stale rows removes entries older than cutoff cleanly.
	if err := store.PruneExpiredLoginRateLimits(context.Background(), nowFn().Add(time.Minute)); err != nil {
		t.Fatalf("PruneExpiredLoginRateLimits: %v", err)
	}
	var remaining int
	if err := db.QueryRow(`select count(*) from auth_login_rate_limits`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("remaining rows after prune = %d err=%v, want 0", remaining, err)
	}
}
