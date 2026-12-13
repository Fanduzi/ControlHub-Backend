//go:build integration

package integration

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	pgc "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/totp"
	"github.com/fan/controlhub/migrations"
)

type v180StepClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *v180StepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *v180StepClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

func enrollAdminTOTP(t *testing.T, router http.Handler, token string, clk *v180StepClock) string {
	t.Helper()
	enrRec := doWave2JSON(t, router, http.MethodPost, "/me/mfa/totp/enroll", token, map[string]any{})
	if enrRec.Code != http.StatusOK {
		t.Fatalf("enroll TOTP = %d %s", enrRec.Code, enrRec.Body.String())
	}
	var enr model.UserMFATOTPEnrollResponse
	if err := json.Unmarshal(enrRec.Body.Bytes(), &enr); err != nil || enr.Secret == "" {
		t.Fatalf("decode enroll response: %v %s", err, enrRec.Body.String())
	}
	code0, err := totp.GenerateCode(enr.Secret, clk.Now())
	if err != nil {
		t.Fatalf("GenerateCode(enroll): %v", err)
	}
	verRec := doWave2JSON(t, router, http.MethodPost, "/me/mfa/totp/verify", token, map[string]any{"code": code0})
	if verRec.Code != http.StatusOK {
		t.Fatalf("verify TOTP = %d %s", verRec.Code, verRec.Body.String())
	}
	return enr.Secret
}

func nextStepTOTPCode(t *testing.T, secret string, clk *v180StepClock) string {
	t.Helper()
	clk.Advance(35 * time.Second)
	code, err := totp.GenerateCode(secret, clk.Now())
	if err != nil {
		t.Fatalf("GenerateCode: %v", err)
	}
	return code
}

func TestV180Wave2_PostgreSQLLiveDiagnostics_And_ControlledRemediation(t *testing.T) {
	ctx := context.Background()
	startCtx, startCancel := context.WithTimeout(ctx, 3*time.Minute)
	defer startCancel()

	// Spin up real PostgreSQL 16 container with logical replication slots enabled.
	container, err := pgc.Run(startCtx, "postgres:16-alpine",
		pgc.WithDatabase("diagpg"),
		pgc.WithUsername("pgadmin"),
		pgc.WithPassword("pgadmin_secret_123"),
		testcontainers.WithCmd("postgres", "-c", "wal_level=logical", "-c", "max_replication_slots=4"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(90*time.Second),
		),
	)
	if err != nil {
		t.Fatalf("start postgres:16-alpine: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer stopCancel()
		_ = container.Terminate(stopCtx)
	})

	pgHost, err := container.Host(startCtx)
	if err != nil {
		t.Fatalf("pg host: %v", err)
	}
	pgMapped, err := container.MappedPort(startCtx, "5432/tcp")
	if err != nil {
		t.Fatalf("pg port: %v", err)
	}
	pgPort, _ := strconv.Atoi(pgMapped.Port())

	pgAdminDSN := fmt.Sprintf("postgres://pgadmin:pgadmin_secret_123@%s:%d/diagpg?sslmode=disable", pgHost, pgPort)
	pgAdminConn, err := pgx.Connect(ctx, pgAdminDSN)
	if err != nil {
		t.Fatalf("connect pg admin: %v", err)
	}
	defer func() { _ = pgAdminConn.Close(ctx) }()

	const (
		pgQuerySentinel  = "SECRET_PG_QUERY_SENTINEL_V180_XYZ"
		pgReasonSentinel = "OPERATOR_SECRET_PG_REASON_DO_NOT_LEAK_777"
	)

	// Provision least-privilege diag_ro, remediation rem_kill, overprivileged super_ro, and app_user.
	setupSQL := []string{
		`CREATE ROLE diag_ro LOGIN PASSWORD 'diag_ro_pass_123' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS`,
		`GRANT pg_monitor TO diag_ro`,
		`CREATE ROLE rem_kill LOGIN PASSWORD 'rem_kill_pass_123' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS`,
		`GRANT pg_monitor, pg_signal_backend TO rem_kill`,
		`CREATE ROLE super_ro LOGIN PASSWORD 'super_ro_pass_123' SUPERUSER`,
		`CREATE ROLE app_user LOGIN PASSWORD 'app_user_pass_123' NOSUPERUSER NOCREATEDB NOCREATEROLE`,
		`CREATE TABLE public.lock_demo (id INT PRIMARY KEY, payload TEXT NOT NULL)`,
		`INSERT INTO public.lock_demo (id, payload) VALUES (1, 'row-one')`,
		`GRANT SELECT, UPDATE, INSERT ON public.lock_demo TO app_user`,
		`REVOKE ALL ON public.lock_demo FROM PUBLIC`,
		`REVOKE CREATE ON SCHEMA public FROM PUBLIC`,
		// Create one inactive logical replication slot so pg_replication_slots reports it!
		`SELECT pg_create_logical_replication_slot('ch_v180_inactive_slot', 'test_decoding')`,
	}
	for _, stmt := range setupSQL {
		if _, err := pgAdminConn.Exec(ctx, stmt); err != nil {
			t.Fatalf("pg setup %q: %v", stmt, err)
		}
	}

	// Boot isolated ControlHub database and server.
	db := setupIsolatedV160DB(t, "ch_v180_w2_pg_live")
	adminEmail := "v180-w2-pg-admin@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")

	var prodEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("select prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("select owner: %v", err)
	}

	resRepo := mysql.NewResourceRepository(db)
	pgRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name:            "v180-w2-pg-prod",
		ResourceType:    "database_instance",
		EnvironmentID:   prodEnvID,
		OwnerID:         ownerID,
		LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource(pg): %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, pgRes.ID, "postgresql", "16", pgHost, pgPort, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile(pg): %v", err)
	}

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret: authzIntegrationSecret,
		DBDiagnostics: config.DBDiagnosticsConfig{
			IsProduction:       false, // allow loopback sslmode=disable to Testcontainers PG while target CMDB env tier is production!
			AllowPrivate:       true,
			AllowLoopback:      true,
			AllowHardTerminate: false,
		},
	})
	defer parts.Close()

	clk := &v180StepClock{now: time.Now().UTC()}
	parts.UserMFAService.WithClock(clk)
	router := api.NewRouter(deps)
	adminToken := mustLogin(t, router, adminEmail, "secret123")
	totpSecret := enrollAdminTOTP(t, router, adminToken, clk)

	// 1. Register diag_ro, rem_kill, and super_ro credentials and probe capabilities.
	diagDSN := fmt.Sprintf("postgres://diag_ro:diag_ro_pass_123@%s:%d/diagpg?sslmode=disable", pgHost, pgPort)
	remDSN := fmt.Sprintf("postgres://rem_kill:rem_kill_pass_123@%s:%d/diagpg?sslmode=disable", pgHost, pgPort)
	superDSN := fmt.Sprintf("postgres://super_ro:super_ro_pass_123@%s:%d/diagpg?sslmode=disable", pgHost, pgPort)

	createDiagCred := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "w2-pg-diag-ro", "engine": "postgresql", "credentialKind": "diagnostic_ro", "dsn": diagDSN,
	})
	if createDiagCred.Code != http.StatusCreated {
		t.Fatalf("create pg diag cred = %d %s", createDiagCred.Code, createDiagCred.Body.String())
	}
	var diagCred model.DBDiagCredential
	_ = json.Unmarshal(createDiagCred.Body.Bytes(), &diagCred)

	testDiagRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/admin/db-diagnostic-credentials/%d/test", diagCred.ID), adminToken, map[string]any{})
	if testDiagRec.Code != http.StatusOK {
		t.Fatalf("test pg diag cred = %d %s", testDiagRec.Code, testDiagRec.Body.String())
	}
	var diagTestRes model.DBDiagCredentialTestResult
	_ = json.Unmarshal(testDiagRec.Body.Bytes(), &diagTestRes)
	if !diagTestRes.Reachable || diagTestRes.Overprivileged ||
		diagTestRes.Capabilities.Sessions != model.DBDiagCapAvailable ||
		diagTestRes.Capabilities.Locks != model.DBDiagCapAvailable ||
		diagTestRes.Capabilities.Slots != model.DBDiagCapAvailable ||
		diagTestRes.Capabilities.Bloat != model.DBDiagCapAvailable ||
		diagTestRes.Capabilities.Deadlocks != model.DBDiagCapAvailable {
		t.Fatalf("unexpected PG diag_ro test result: %+v", diagTestRes)
	}

	createSuperCred := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "w2-pg-super-ro", "engine": "postgresql", "credentialKind": "diagnostic_ro", "dsn": superDSN,
	})
	var superCred model.DBDiagCredential
	_ = json.Unmarshal(createSuperCred.Body.Bytes(), &superCred)
	testSuperRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/admin/db-diagnostic-credentials/%d/test", superCred.ID), adminToken, map[string]any{})
	var superTestRes model.DBDiagCredentialTestResult
	_ = json.Unmarshal(testSuperRec.Body.Bytes(), &superTestRes)
	if !superTestRes.Overprivileged || len(superTestRes.Warnings) == 0 {
		t.Fatalf("expected PG superuser diagnostic_ro to be flagged overprivileged: %+v", superTestRes)
	}

	createRemCred := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "w2-pg-rem-kill", "engine": "postgresql", "credentialKind": "remediation_kill", "dsn": remDSN,
	})
	if createRemCred.Code != http.StatusCreated {
		t.Fatalf("create pg rem cred = %d %s", createRemCred.Code, createRemCred.Body.String())
	}
	var remCred model.DBDiagCredential
	_ = json.Unmarshal(createRemCred.Body.Bytes(), &remCred)

	// Bind PG target with BOTH diag_ro and remediation_kill credentials.
	bindRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-targets", adminToken, map[string]any{
		"resourceId":              pgRes.ID,
		"engine":                  "postgresql",
		"diagCredentialId":        diagCred.ID,
		"remediationCredentialId": remCred.ID,
	})
	if bindRec.Code != http.StatusCreated {
		t.Fatalf("bind pg target = %d %s", bindRec.Code, bindRec.Body.String())
	}

	// 2. Create live two-session PG row-lock blocking tree with a secret query sentinel!
	appDSN := fmt.Sprintf("postgres://app_user:app_user_pass_123@%s:%d/diagpg?sslmode=disable", pgHost, pgPort)
	connA, err := pgx.Connect(ctx, appDSN)
	if err != nil {
		t.Fatalf("connect app connA: %v", err)
	}
	defer func() { _ = connA.Close(ctx) }()
	connB, err := pgx.Connect(ctx, appDSN)
	if err != nil {
		t.Fatalf("connect app connB: %v", err)
	}
	defer func() { _ = connB.Close(ctx) }()

	var pidA, pidB int32
	if err := connA.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pidA); err != nil {
		t.Fatalf("pidA: %v", err)
	}
	if err := connB.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pidB); err != nil {
		t.Fatalf("pidB: %v", err)
	}

	if _, err := connA.Exec(ctx, `BEGIN`); err != nil {
		t.Fatalf("connA BEGIN: %v", err)
	}
	if _, err := connA.Exec(ctx, fmt.Sprintf(`/* %s */ UPDATE public.lock_demo SET payload = 'held' WHERE id = 1`, pgQuerySentinel)); err != nil {
		t.Fatalf("connA UPDATE: %v", err)
	}

	blockCtx, blockCancel := context.WithTimeout(ctx, 20*time.Second)
	defer blockCancel()
	waiterDone := make(chan error, 1)
	go func() {
		_, uErr := connB.Exec(blockCtx, fmt.Sprintf(`/* %s */ UPDATE public.lock_demo SET payload = 'waiting' WHERE id = 1`, pgQuerySentinel))
		waiterDone <- uErr
	}()

	// Poll until PG shows connB blocked by connA.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var blockers []int32
		if err := pgAdminConn.QueryRow(ctx, `SELECT pg_blocking_pids($1)`, pidB).Scan(&blockers); err == nil && len(blockers) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	ovRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/diagnostics/overview", pgRes.ID), adminToken)
	if ovRec.Code != http.StatusOK {
		t.Fatalf("GET PG overview = %d %s", ovRec.Code, ovRec.Body.String())
	}
	ovRaw := ovRec.Body.String()
	if strings.Contains(ovRaw, pgQuerySentinel) {
		t.Fatalf("HARD PRIVACY VIOLATION: PG overview leaked raw query sentinel %q!", pgQuerySentinel)
	}

	var ov model.DBDiagOverviewResponse
	if err := json.Unmarshal(ovRec.Body.Bytes(), &ov); err != nil {
		t.Fatalf("decode PG overview: %v", err)
	}
	if ov.Engine != model.DBDiagEnginePostgreSQL || ov.ServerFlavor != model.DBDiagFlavorPostgreSQL {
		t.Fatalf("unexpected PG engine/flavor: %s / %s", ov.Engine, ov.ServerFlavor)
	}
	if ov.Locks.BlockedSessions == nil || *ov.Locks.BlockedSessions < 1 || ov.Locks.RootBlockerCount == nil || *ov.Locks.RootBlockerCount < 1 {
		t.Fatalf("expected live PG blocking tree counts >= 1, got blocked=%v roots=%v", ov.Locks.BlockedSessions, ov.Locks.RootBlockerCount)
	}
	if len(ov.Locks.BlockingWaits) == 0 {
		t.Fatalf("expected non-empty PG blockingWaits edges: %+v", ov.Locks)
	}
	if ov.Locks.MaxLockWaitMs == nil || *ov.Locks.MaxLockWaitMs < 0 || *ov.Locks.MaxLockWaitMs > 30000 {
		t.Fatalf("expected PG MaxLockWaitMs derived from pg_locks.waitstart in [0,30000], got %v", ov.Locks.MaxLockWaitMs)
	}
	if ov.Replication.PGInactiveSlotCount == nil || *ov.Replication.PGInactiveSlotCount < 1 || len(ov.Replication.PGSlots) == 0 {
		t.Fatalf("expected ch_v180_inactive_slot in PGSlots, got count=%v slots=%+v", ov.Replication.PGInactiveSlotCount, ov.Replication.PGSlots)
	}
	if ov.PGBloatAndXID == nil || !ov.PGBloatAndXID.DeadTuplesEstimated || len(ov.PGBloatAndXID.Databases) == 0 ||
		ov.PGBloatAndXID.MaxXIDFreezeRatioPct == nil || ov.PGBloatAndXID.MaxXIDWraparoundPct == nil {
		t.Fatalf("expected dual-denominator XID & estimated dead tuples, got %+v", ov.PGBloatAndXID)
	}
	if !ov.RemediationAvailable {
		t.Fatal("expected remediationAvailable=true for admin with bound remediation_kill credential")
	}

	// Release the lock-demo transaction.
	_, _ = connA.Exec(ctx, `ROLLBACK`)
	<-waiterDone

	// 3. Verify stats_reset-aware PG deadlock delta:
	//    2nd overview yields delta == 0; after pg_stat_reset(), 3rd overview suppresses delta (nil)!
	ov2Rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/diagnostics/overview", pgRes.ID), adminToken)
	var ov2 model.DBDiagOverviewResponse
	_ = json.Unmarshal(ov2Rec.Body.Bytes(), &ov2)
	if ov2.Deadlocks.Delta == nil || *ov2.Deadlocks.Delta != 0 {
		t.Fatalf("expected second PG overview deadlock delta = 0, got %v", ov2.Deadlocks.Delta)
	}
	if _, err := pgAdminConn.Exec(ctx, `SELECT pg_stat_reset()`); err != nil {
		t.Fatalf("pg_stat_reset: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	ov3Rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/diagnostics/overview", pgRes.ID), adminToken)
	var ov3 model.DBDiagOverviewResponse
	_ = json.Unmarshal(ov3Rec.Body.Bytes(), &ov3)
	if ov3.Deadlocks.Delta != nil {
		t.Fatalf("expected PG deadlock delta to be nil after pg_stat_reset(), got %d", *ov3.Deadlocks.Delta)
	}

	// Verify snapshots summary_json never leaked raw query sentinel!
	var leakedSnapCnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM db_diagnostic_snapshots WHERE summary_json LIKE ?`, "%"+pgQuerySentinel+"%").Scan(&leakedSnapCnt); err != nil || leakedSnapCnt != 0 {
		t.Fatalf("snapshot leak check: count=%d err=%v", leakedSnapCnt, err)
	}

	// 4. Real live pg_cancel_backend remediation with Step-Up TOTP, hard-terminate disabled, handle replay, and stale session!
	sleepConn, err := pgx.Connect(ctx, appDSN)
	if err != nil {
		t.Fatalf("connect sleepConn: %v", err)
	}
	defer func() { _ = sleepConn.Close(ctx) }()
	var sleepPID int32
	_ = sleepConn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&sleepPID)

	sleepDone := make(chan error, 1)
	go func() {
		_, sErr := sleepConn.Exec(ctx, `SELECT pg_sleep(30)`)
		sleepDone <- sErr
	}()

	// Wait until pg_sleep(30) shows active in overview and grab its sealed observationHandle.
	sleepPIDStr := strconv.Itoa(int(sleepPID))
	var sleepHandle string
	for tries := 0; tries < 20; tries++ {
		rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/diagnostics/overview", pgRes.ID), adminToken)
		var o model.DBDiagOverviewResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &o)
		for _, s := range o.Locks.Sessions {
			if s.SessionID == sleepPIDStr && s.ObservationHandle != nil && *s.ObservationHandle != "" {
				sleepHandle = *s.ObservationHandle
				break
			}
		}
		if sleepHandle != "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if sleepHandle == "" {
		t.Fatalf("failed to obtain sealed observationHandle for active PG PID %s", sleepPIDStr)
	}

	// 4a. Production target without totpCode -> 403 db_remediation_step_up_required.
	noTOTPRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/databases/%d/remediations", pgRes.ID), adminToken, map[string]any{
		"actionKind": "pg_cancel_backend", "observationHandle": sleepHandle,
		"reason": "cancel pg_sleep without totp", "idempotencyKey": "pg-no-totp",
	})
	if noTOTPRec.Code != http.StatusForbidden || !strings.Contains(noTOTPRec.Body.String(), `"error":"db_remediation_step_up_required"`) {
		t.Fatalf("missing totp on prod = %d %s, want 403 db_remediation_step_up_required", noTOTPRec.Code, noTOTPRec.Body.String())
	}

	// 4b. Hard terminate disabled by default -> 403 db_remediation_action_disabled.
	hardDisRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/databases/%d/remediations", pgRes.ID), adminToken, map[string]any{
		"actionKind": "pg_terminate_backend", "observationHandle": sleepHandle,
		"reason": "attempt disabled hard terminate", "idempotencyKey": "pg-hard-dis",
		"totpCode": nextStepTOTPCode(t, totpSecret, clk),
	})
	if hardDisRec.Code != http.StatusForbidden || !strings.Contains(hardDisRec.Body.String(), `"error":"db_remediation_action_disabled"`) {
		t.Fatalf("hard terminate disabled = %d %s, want 403 db_remediation_action_disabled", hardDisRec.Code, hardDisRec.Body.String())
	}

	// 4c. Live pg_cancel_backend with valid Step-Up TOTP -> 201 Created and pg_sleep(30) is ACTUALLY cancelled (SQLSTATE 57014)!
	cancelRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/databases/%d/remediations", pgRes.ID), adminToken, map[string]any{
		"actionKind":        "pg_cancel_backend",
		"observationHandle": sleepHandle,
		"reason":            "Emergency cancel: " + pgReasonSentinel,
		"idempotencyKey":    "pg-cancel-live-1",
		"totpCode":          nextStepTOTPCode(t, totpSecret, clk),
	})
	if cancelRec.Code != http.StatusCreated {
		t.Fatalf("live pg_cancel_backend = %d %s, want 201", cancelRec.Code, cancelRec.Body.String())
	}
	var cancelAct model.DBRemediationAction
	_ = json.Unmarshal(cancelRec.Body.Bytes(), &cancelAct)
	if !strings.HasPrefix(cancelAct.ActionKey, "REM-") ||
		(cancelAct.Status != model.DBRemStatusObservedEnded && cancelAct.Status != model.DBRemStatusDelivered) {
		t.Fatalf("unexpected PG cancel action: %+v", cancelAct)
	}

	select {
	case sErr := <-sleepDone:
		var pgErr *pgconn.PgError
		if sErr == nil || !errorsAsPG(sErr, &pgErr) || pgErr.Code != "57014" {
			t.Fatalf("expected pg_sleep to abort with SQLSTATE 57014 (query_canceled), got %v", sErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pg_sleep(30) was NOT cancelled within 5s after pg_cancel_backend")
	}

	// Verify atomic audit_events & ops_event_outbox exist AND contain ZERO raw reason sentinel!
	var auditCnt, outboxCnt int
	var auditLeak, outboxLeak int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'db.remediation.executed'`).Scan(&auditCnt); err != nil {
		t.Fatalf("count audit_events: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE aggregate_type = 'db_remediation' AND event_type = 'db.remediation.executed'`).Scan(&outboxCnt); err != nil {
		t.Fatalf("count ops_event_outbox: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE CAST(changes AS CHAR) LIKE ?`, "%"+pgReasonSentinel+"%").Scan(&auditLeak); err != nil {
		t.Fatalf("check audit_events reason leak: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE CAST(payload_json AS CHAR) LIKE ?`, "%"+pgReasonSentinel+"%").Scan(&outboxLeak); err != nil {
		t.Fatalf("check ops_event_outbox reason leak: %v", err)
	}
	if auditCnt < 1 || outboxCnt < 1 || auditLeak != 0 || outboxLeak != 0 {
		t.Fatalf("audit/outbox check failed: auditCnt=%d outboxCnt=%d auditLeak=%d outboxLeak=%d", auditCnt, outboxCnt, auditLeak, outboxLeak)
	}

	// 4d. Handle replay with fresh idempotencyKey + next TOTP step -> 400 db_remediation_handle_invalid!
	replayRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/databases/%d/remediations", pgRes.ID), adminToken, map[string]any{
		"actionKind":        "pg_cancel_backend",
		"observationHandle": sleepHandle,
		"reason":            "attempt handle replay",
		"idempotencyKey":    "pg-cancel-replay-2",
		"totpCode":          nextStepTOTPCode(t, totpSecret, clk),
	})
	if replayRec.Code != http.StatusBadRequest || !strings.Contains(replayRec.Body.String(), `"error":"db_remediation_handle_invalid"`) {
		t.Fatalf("handle replay = %d %s, want 400 db_remediation_handle_invalid", replayRec.Code, replayRec.Body.String())
	}

	// 4e. Stale session check: observe a brief pg_sleep(1), wait for it to finish (now idle), submit handle -> 409 db_session_changed!
	shortDone := make(chan error, 1)
	go func() {
		_, sErr := sleepConn.Exec(ctx, `SELECT pg_sleep(0.6)`)
		shortDone <- sErr
	}()
	var staleHandle string
	for tries := 0; tries < 20; tries++ {
		rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/diagnostics/overview", pgRes.ID), adminToken)
		var o model.DBDiagOverviewResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &o)
		for _, s := range o.Locks.Sessions {
			if s.SessionID == sleepPIDStr && s.State == "active" && s.ObservationHandle != nil && *s.ObservationHandle != "" {
				staleHandle = *s.ObservationHandle
				break
			}
		}
		if staleHandle != "" {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	<-shortDone
	if staleHandle == "" {
		t.Fatal("failed to capture handle for short pg_sleep")
	}
	staleRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/databases/%d/remediations", pgRes.ID), adminToken, map[string]any{
		"actionKind":        "pg_cancel_backend",
		"observationHandle": staleHandle,
		"reason":            "stale session after query finished",
		"idempotencyKey":    "pg-cancel-stale-3",
		"totpCode":          nextStepTOTPCode(t, totpSecret, clk),
	})
	if staleRec.Code != http.StatusConflict || !strings.Contains(staleRec.Body.String(), `"error":"db_session_changed"`) {
		t.Fatalf("stale session cancel = %d %s, want 409 db_session_changed", staleRec.Code, staleRec.Body.String())
	}
	// Replay of the exact same idempotencyKey + staleHandle MUST preserve HTTP 409 db_session_changed (P1-18)!
	staleReplayRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/databases/%d/remediations", pgRes.ID), adminToken, map[string]any{
		"actionKind":        "pg_cancel_backend",
		"observationHandle": staleHandle,
		"reason":            "stale session replay check",
		"idempotencyKey":    "pg-cancel-stale-3",
		"totpCode":          nextStepTOTPCode(t, totpSecret, clk),
	})
	if staleReplayRec.Code != http.StatusConflict || !strings.Contains(staleReplayRec.Body.String(), `"error":"db_session_changed"`) {
		t.Fatalf("stale session idempotent replay = %d %s, want 409 db_session_changed", staleReplayRec.Code, staleReplayRec.Body.String())
	}

	// 4f. GET /databases/{id}/remediations lists both persisted actions (observed_ended + rejected_stale).
	listRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/remediations", pgRes.ID), adminToken)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET PG remediations = %d %s", listRec.Code, listRec.Body.String())
	}
	var listResp model.DBRemediationListResponse
	_ = json.Unmarshal(listRec.Body.Bytes(), &listResp)
	if len(listResp.Items) < 2 {
		t.Fatalf("expected >= 2 PG remediation records, got %d", len(listResp.Items))
	}
}

func errorsAsPG(err error, target **pgconn.PgError) bool {
	if err == nil {
		return false
	}
	pe, ok := err.(*pgconn.PgError)
	if ok {
		*target = pe
		return true
	}
	return false
}

func TestV180Wave2_MySQLRemediation_SweepAutoIncident_Retention_And_BinlogServer(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v180_w2_mysql_live")
	adminDB := setupTestDB(t)

	const (
		targetSchema  = "ch_v180_w2_mysql_target"
		roUser        = "v180_w2_ro"
		roPass        = "w2-ro-pass-123"
		remUser       = "v180_w2_rem"
		remPass       = "w2-rem-pass-123"
		appUser       = "v180_w2_app"
		appPass       = "w2-app-pass-123"
		binlogSecret  = "binlog-api-key-secret-888"
		binlogErrLeak = "BINLOG_RAW_INTERNAL_ERROR_PATH_SECRET_999"
	)

	dropDatabase(t, adminDB, targetSchema)
	createDatabase(t, adminDB, targetSchema)
	t.Cleanup(func() { dropDatabase(t, adminDB, targetSchema) })
	mustExec(t, adminDB, fmt.Sprintf(`CREATE TABLE %s.lock_tbl (id INT PRIMARY KEY, v VARCHAR(64)) ENGINE=InnoDB`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`INSERT INTO %s.lock_tbl VALUES (1, 'init')`, targetSchema))

	for _, u := range []struct{ user, pass string }{{roUser, roPass}, {remUser, remPass}, {appUser, appPass}} {
		mustExec(t, adminDB, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, u.user))
		mustExec(t, adminDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, u.user, u.pass))
		uName := u.user
		t.Cleanup(func() { _, _ = adminDB.Exec(fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, uName)) })
	}
	mustExec(t, adminDB, fmt.Sprintf(`GRANT PROCESS, REPLICATION CLIENT ON *.* TO '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT ON performance_schema.* TO '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`GRANT PROCESS, CONNECTION_ADMIN ON *.* TO '%s'@'%%'`, remUser))
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT ON performance_schema.* TO '%s'@'%%'`, remUser))
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT, UPDATE, INSERT ON %s.* TO '%s'@'%%'`, targetSchema, appUser))

	dsnCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse global dsn: %v", err)
	}
	dsnHost, dsnPortStr, _ := net.SplitHostPort(dsnCfg.Addr)
	dsnPort, _ := strconv.Atoi(dsnPortStr)

	mkDSN := func(user, pass, dbName string) string {
		c := *dsnCfg
		c.User = user
		c.Passwd = pass
		c.DBName = dbName
		c.MultiStatements = false
		return c.FormatDSN()
	}

	// Mock BinlogServer HTTP endpoint verifying X-API-Key header and returning sanitized + adversarial fields.
	binlogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != binlogSecret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/sources/lookup":
			_, _ = w.Write([]byte(`{"host":"127.0.0.1","port":3306,"exists":true,"count":1,"task_ids":["task-mysql-w2"]}`))
		case "/api/tasks/task-mysql-w2/replication":
			_, _ = w.Write([]byte(`{"task_id":"task-mysql-w2","state":"RUNNING","status":"NORMAL","has_progress":true,"delay_seconds":2,"last_event_at":"2026-12-13T10:00:00Z","last_error":"` + binlogErrLeak + `"}`))
		case "/api/tasks/task-mysql-w2/window":
			_, _ = w.Write([]byte(`{"continuous":true,"earliest":"2026-12-01T00:00:00Z","latest":"2026-12-13T10:00:00Z","breaks":[]}`))
		case "/api/tasks/task-mysql-w2/findings":
			_, _ = w.Write([]byte(`[{"task_id":"task-mysql-w2","kind":"UPLOAD_UNVERIFIED","subject":"bin.0001","severity":"WARNING","detail":"` + binlogErrLeak + `"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer binlogSrv.Close()

	adminEmail := "v180-w2-mysql-admin@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	var prodEnvID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID)
	_ = db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)

	resRepo := mysql.NewResourceRepository(db)
	mysqlRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v180-w2-mysql-prod", ResourceType: "database_instance",
		EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource(mysql): %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, mysqlRes.ID, "mysql", "8.4", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile: %v", err)
	}

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret: authzIntegrationSecret,
		DBDiagnostics: config.DBDiagnosticsConfig{
			IsProduction:           false,
			AllowPrivate:           true,
			AllowLoopback:          true,
			AllowHardTerminate:     false,
			BinlogServerAuthToken:  binlogSecret,
			BinlogServerAuthHeader: "X-API-Key",
		},
	})
	defer parts.Close()

	clk := &v180StepClock{now: time.Now().UTC()}
	parts.UserMFAService.WithClock(clk)
	router := api.NewRouter(deps)
	adminToken := mustLogin(t, router, adminEmail, "secret123")
	totpSecret := enrollAdminTOTP(t, router, adminToken, clk)

	cRO := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "w2-mysql-ro", "engine": "mysql", "credentialKind": "diagnostic_ro", "dsn": mkDSN(roUser, roPass, ""),
	})
	var roCred model.DBDiagCredential
	_ = json.Unmarshal(cRO.Body.Bytes(), &roCred)

	cRem := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "w2-mysql-rem", "engine": "mysql", "credentialKind": "remediation_kill", "dsn": mkDSN(remUser, remPass, ""),
	})
	var remCred model.DBDiagCredential
	_ = json.Unmarshal(cRem.Body.Bytes(), &remCred)

	bindRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-targets", adminToken, map[string]any{
		"resourceId":              mysqlRes.ID,
		"engine":                  "mysql",
		"diagCredentialId":        roCred.ID,
		"remediationCredentialId": remCred.ID,
		"binlogServerConfig":      map[string]any{"baseUrl": binlogSrv.URL, "lookupHost": dsnHost, "lookupPort": dsnPort},
		"autoIncidentEnabled":     true,
		"thresholds": map[string]any{
			"lockWaitWarningMs": 50, "lockWaitCriticalMs": 100,
			"trxAgeWarningSec": 60, "trxAgeCriticalSec": 300,
			"replicationLagWarningMs": 5000, "replicationLagCriticalMs": 30000,
			"blockedSessionsWarning": 1, "blockedSessionsCritical": 1,
			"deadlockDeltaWarning": 1, "deadlockDeltaCritical": 10,
		},
	})
	if bindRec.Code != http.StatusCreated {
		t.Fatalf("bind mysql target = %d %s", bindRec.Code, bindRec.Body.String())
	}

	// 1. Live overview includes sanitized BinlogServer backup summary (zero raw error/token leak!).
	appDB, err := sql.Open("mysql", mkDSN(appUser, appPass, targetSchema))
	if err != nil {
		t.Fatalf("open appDB: %v", err)
	}
	defer appDB.Close()

	sleepConn, err := appDB.Conn(ctx)
	if err != nil {
		t.Fatalf("sleepConn: %v", err)
	}
	defer sleepConn.Close()
	var sleepID uint64
	_ = sleepConn.QueryRowContext(ctx, `SELECT CONNECTION_ID()`).Scan(&sleepID)
	sleepIDStr := strconv.FormatUint(sleepID, 10)

	sleepResCh := make(chan int, 1)
	go func() {
		var ret int
		if qErr := sleepConn.QueryRowContext(ctx, `SELECT SLEEP(30)`).Scan(&ret); qErr != nil {
			sleepResCh <- -1
			return
		}
		sleepResCh <- ret // MySQL returns 1 when SLEEP() is interrupted by KILL QUERY!
	}()

	var mysqlHandle string
	for tries := 0; tries < 20; tries++ {
		rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/diagnostics/overview", mysqlRes.ID), adminToken)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET mysql overview = %d %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), binlogErrLeak) || strings.Contains(rec.Body.String(), binlogSecret) {
			t.Fatalf("MySQL overview leaked BinlogServer raw error or token: %s", rec.Body.String())
		}
		var o model.DBDiagOverviewResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &o)
		if o.BinlogBackup == nil || o.BinlogBackup.Status != model.DBDiagExtStatusAvailable ||
			o.BinlogBackup.TaskID != "task-mysql-w2" || o.BinlogBackup.OpenFindingsCount != 1 ||
			o.BinlogBackup.UploadFailureCount != 1 || o.BinlogBackup.LagSeconds == nil || *o.BinlogBackup.LagSeconds != 2 ||
			o.BinlogBackup.WindowContinuous == nil || !*o.BinlogBackup.WindowContinuous {
			t.Fatalf("unexpected BinlogBackup summary: %+v", o.BinlogBackup)
		}
		for _, s := range o.Locks.Sessions {
			if s.SessionID == sleepIDStr && s.ObservationHandle != nil && *s.ObservationHandle != "" {
				mysqlHandle = *s.ObservationHandle
				break
			}
		}
		if mysqlHandle != "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if mysqlHandle == "" {
		t.Fatalf("failed to obtain sealed observationHandle for MySQL SLEEP session %s", sleepIDStr)
	}

	// 2. Live mysql_kill_query with Step-Up TOTP cancels SLEEP(30) via remediation_kill credential!
	killRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/databases/%d/remediations", mysqlRes.ID), adminToken, map[string]any{
		"actionKind":        "mysql_kill_query",
		"observationHandle": mysqlHandle,
		"reason":            "Cancel long MySQL sleep query safely",
		"idempotencyKey":    "mysql-kill-1",
		"totpCode":          nextStepTOTPCode(t, totpSecret, clk),
	})
	if killRec.Code != http.StatusCreated {
		t.Fatalf("live mysql_kill_query = %d %s", killRec.Code, killRec.Body.String())
	}
	select {
	case sleepRet := <-sleepResCh:
		if sleepRet == 0 {
			t.Fatal("MySQL SLEEP(30) completed normally instead of being cancelled by KILL QUERY")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("MySQL SLEEP(30) did not abort within 5s after mysql_kill_query")
	}

	// 3. Stale MySQL statement rejection: observe a short SLEEP(0.5), wait for completion, submit handle -> 409 db_session_changed!
	shortDone := make(chan struct{})
	go func() {
		defer close(shortDone)
		var v int
		_ = sleepConn.QueryRowContext(ctx, `SELECT SLEEP(0.5)`).Scan(&v)
	}()
	var staleMySQLHandle string
	for tries := 0; tries < 20; tries++ {
		rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/diagnostics/overview", mysqlRes.ID), adminToken)
		var o model.DBDiagOverviewResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &o)
		for _, s := range o.Locks.Sessions {
			if s.SessionID == sleepIDStr && strings.EqualFold(s.Command, "Query") && s.ObservationHandle != nil && *s.ObservationHandle != "" {
				staleMySQLHandle = *s.ObservationHandle
				break
			}
		}
		if staleMySQLHandle != "" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	<-shortDone
	if staleMySQLHandle == "" {
		t.Fatal("failed to capture handle for short MySQL SLEEP")
	}
	staleRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/databases/%d/remediations", mysqlRes.ID), adminToken, map[string]any{
		"actionKind":        "mysql_kill_query",
		"observationHandle": staleMySQLHandle,
		"reason":            "stale mysql statement test",
		"idempotencyKey":    "mysql-kill-stale-2",
		"totpCode":          nextStepTOTPCode(t, totpSecret, clk),
	})
	if staleRec.Code != http.StatusConflict || !strings.Contains(staleRec.Body.String(), `"error":"db_session_changed"`) {
		t.Fatalf("stale mysql kill = %d %s, want 409 db_session_changed", staleRec.Code, staleRec.Body.String())
	}

	// 4. HA db_diagnostics_sweep scheduler run + retention prune + SINGLE deduplicated auto-incident across repeated sweeps!
	// Seed a 45-day-old snapshot to verify retention pruning.
	if _, err := db.Exec(`
		INSERT INTO db_diagnostic_snapshots (
			resource_id, target_generation, engine, server_flavor, captured_at, status, summary_json
		) VALUES (?, 1, 'mysql', 'mysql_84', DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 45 DAY), 'healthy', JSON_OBJECT('status','healthy'))
	`, mysqlRes.ID); err != nil {
		t.Fatalf("insert expired snapshot: %v", err)
	}

	// Hold a real InnoDB row lock so blockedSessions >= 1 crosses critical threshold.
	lockConnA, err := appDB.Conn(ctx)
	if err != nil {
		t.Fatalf("lockConnA: %v", err)
	}
	defer lockConnA.Close()
	lockConnB, err := appDB.Conn(ctx)
	if err != nil {
		t.Fatalf("lockConnB: %v", err)
	}
	defer lockConnB.Close()
	_, _ = lockConnA.ExecContext(ctx, `BEGIN`)
	_, _ = lockConnA.ExecContext(ctx, `UPDATE lock_tbl SET v = 'locked' WHERE id = 1`)
	lockWaitCh := make(chan error, 1)
	go func() {
		lCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		_, uErr := lockConnB.ExecContext(lCtx, `UPDATE lock_tbl SET v = 'blocked' WHERE id = 1`)
		lockWaitCh <- uErr
	}()
	time.Sleep(250 * time.Millisecond)

	schedExec := service.NewSchedulerExecutors(service.SchedulerExecutorsOptions{
		DBDiagnosticsSvc: parts.DBDiagnosticsService,
	})
	sweepJob := model.ScheduledJob{
		ID:         99,
		JobKind:    model.ScheduledJobKindDBDiagnosticsSweep,
		IsGlobal:   true,
		ConfigJSON: json.RawMessage(`{"maxTargetsPerRun":20,"retentionDays":30}`),
	}
	run1 := schedExec.Execute(ctx, sweepJob)
	run2 := schedExec.Execute(ctx, sweepJob)

	_, _ = lockConnA.ExecContext(ctx, `ROLLBACK`)
	<-lockWaitCh

	if !run1.Succeeded || !run2.Succeeded {
		t.Fatalf("db_diagnostics_sweep runs failed: run1=%+v run2=%+v", run1, run2)
	}
	var sum1, sum2 service.DBDiagSweepSummary
	_ = json.Unmarshal([]byte(run1.SummaryJSON), &sum1)
	_ = json.Unmarshal([]byte(run2.SummaryJSON), &sum2)
	if sum1.PrunedSnapshots < 1 {
		t.Fatalf("expected >= 1 old snapshot pruned on run1, got %+v", sum1)
	}
	if sum1.IncidentsCreated != 1 || sum2.IncidentsCreated != 0 {
		t.Fatalf("expected exactly 1 auto-incident created on run1 and 0 duplicates on run2: run1=%+v run2=%+v", sum1, sum2)
	}

	// Verify exact group_key_sha256 = sha256("dbdiag:<resource_id>:lock_wait_storm") and integration_id IS NULL!
	expectedGroup := sha256.Sum256([]byte(fmt.Sprintf("dbdiag:%d:lock_wait_storm", mysqlRes.ID)))
	var openIncCount int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM incidents
		WHERE integration_id IS NULL
		  AND group_key_sha256 = ?
		  AND status <> 'resolved'
	`, expectedGroup[:]).Scan(&openIncCount); err != nil || openIncCount != 1 {
		t.Fatalf("expected exactly 1 open deduplicated internal incident for lock_wait_storm, got count=%d err=%v", openIncCount, err)
	}
}

func TestV180Wave2_CrossVersionUpgrade61To62AndRollback(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v180_w2_upgrade_61_62")
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}

	// Verify 62 -> 61 -> 62 -> 61 -> 62 roundtrip works cleanly!
	for round := 1; round <= 2; round++ {
		if err := goose.DownTo(db, ".", 61); err != nil {
			t.Fatalf("round %d DownTo(61): %v", round, err)
		}
		ver, err := goose.GetDBVersion(db)
		if err != nil || ver != 61 {
			t.Fatalf("round %d version after down = (%d, %v), want 61", round, ver, err)
		}
		if err := goose.UpTo(db, ".", 62); err != nil {
			t.Fatalf("round %d UpTo(62): %v", round, err)
		}
		ver, err = goose.GetDBVersion(db)
		if err != nil || ver != 62 {
			t.Fatalf("round %d version after up = (%d, %v), want 62", round, ver, err)
		}
	}
}

func TestV180Wave2_ScopedRetentionAntiStarvationAndStaleRebindIncidentGuard(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v180_w2_scope_starve")
	adminDB := setupTestDB(t)

	const (
		roUser = "v180_w2_scope_ro"
		roPass = "w2-scope-ro-pass-123"
	)
	mustExec(t, adminDB, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, roUser, roPass))
	t.Cleanup(func() { _, _ = adminDB.Exec(fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser)) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT PROCESS, REPLICATION CLIENT ON *.* TO '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT ON performance_schema.* TO '%s'@'%%'`, roUser))

	dsnCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse global dsn: %v", err)
	}
	dsnHost, dsnPortStr, _ := net.SplitHostPort(dsnCfg.Addr)
	dsnPort, _ := strconv.Atoi(dsnPortStr)
	mkDSN := func(host string, port int) string {
		c := *dsnCfg
		c.User = roUser
		c.Passwd = roPass
		c.DBName = ""
		c.Addr = net.JoinHostPort(host, strconv.Itoa(port))
		c.MultiStatements = false
		return c.FormatDSN()
	}

	// Ensure two distinct environments (envA, envB) so we can test disjoint AccessScopes.
	var envA, envB, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envA); err != nil {
		t.Fatalf("select envA: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE id <> ? ORDER BY id ASC LIMIT 1`, envA).Scan(&envB); err != nil {
		t.Fatalf("select envB: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("select owner: %v", err)
	}

	resRepo := mysql.NewResourceRepository(db)
	resDrift, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "w2-drift-target-1", ResourceType: "database_instance",
		EnvironmentID: envA, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource(resDrift): %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, resDrift.ID, "mysql", "8.4", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile(resDrift): %v", err)
	}
	resReassign, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "w2-reassign-target-2", ResourceType: "database_instance",
		EnvironmentID: envA, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource(resReassign): %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, resReassign.ID, "mysql", "8.4", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile(resReassign): %v", err)
	}
	resHealthy, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "w2-healthy-target-3", ResourceType: "database_instance",
		EnvironmentID: envB, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource(resHealthy): %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, resHealthy.ID, "mysql", "8.4", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile(resHealthy): %v", err)
	}

	// Two independent HA replicas sharing the same ControlHub DB.
	cfg := config.Config{
		JWTSecret: authzIntegrationSecret,
		DBDiagnostics: config.DBDiagnosticsConfig{
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
		},
	}
	depsA, partsA := serverboot.Build(db, cfg)
	defer partsA.Close()
	_, partsB := serverboot.Build(db, cfg)
	defer partsB.Close()

	adminEmail := "v180-w2-scope-admin@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	routerA := api.NewRouter(depsA)
	adminToken := mustLogin(t, routerA, adminEmail, "secret123")

	cRO := doWave2JSON(t, routerA, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "w2-scope-ro", "engine": "mysql", "credentialKind": "diagnostic_ro", "dsn": mkDSN(dsnHost, dsnPort),
	})
	if cRO.Code != http.StatusCreated {
		t.Fatalf("create ro cred = %d %s", cRO.Code, cRO.Body.String())
	}
	var roCred model.DBDiagCredential
	_ = json.Unmarshal(cRO.Body.Bytes(), &roCred)

	for _, resID := range []uint64{resDrift.ID, resReassign.ID, resHealthy.ID} {
		bRec := doWave2JSON(t, routerA, http.MethodPost, "/admin/db-diagnostic-targets", adminToken, map[string]any{
			"resourceId": resID, "engine": "mysql", "diagCredentialId": roCred.ID, "autoIncidentEnabled": true,
		})
		if bRec.Code != http.StatusCreated {
			t.Fatalf("bind target %d = %d %s", resID, bRec.Code, bRec.Body.String())
		}
	}

	// 1. P0-4 + Re-check #4: Scoped snapshot retention pruning MUST NEVER cross
	//    environment boundaries, deny-all deletes 0, AND concurrent resource
	//    reassignment from envA -> envB between candidate selection and deletion
	//    MUST preserve the reassigned resource's snapshots!
	for _, resID := range []uint64{resDrift.ID, resReassign.ID, resHealthy.ID} {
		if _, err := db.Exec(`
			INSERT INTO db_diagnostic_snapshots (
				resource_id, target_generation, engine, server_flavor, captured_at, status, summary_json
			) VALUES (?, 1, 'mysql', 'mysql_84', DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 10 DAY), 'healthy', JSON_OBJECT('status','healthy'))
		`, resID); err != nil {
			t.Fatalf("seed 10d snapshot for res %d: %v", resID, err)
		}
	}
	diagRepo := mysql.NewDBDiagnosticsRepository(db)
	cutoff1d := time.Now().UTC().Add(-24 * time.Hour)

	denyAllCtx := model.WithAccessScope(ctx, model.ScopedAccessScope(nil))
	if prunedDeny, err := diagRepo.PruneOldSnapshots(denyAllCtx, cutoff1d, 100); err != nil || prunedDeny != 0 {
		t.Fatalf("deny-all prune = (%d, %v), want (0, nil)", prunedDeny, err)
	}

	// Interleave a committed reassignment of resReassign from envA -> envB right
	// after candidate selection (which selected both resDrift and resReassign)
	// and right BEFORE the atomic joined DELETE!
	reassigned := false
	diagRepo.SetBeforeScopedPruneDeleteHook(func(_ context.Context, candidateIDs []uint64) {
		if reassigned {
			return
		}
		reassigned = true
		if len(candidateIDs) != 2 {
			t.Errorf("expected 2 envA candidate snapshot IDs before reassignment, got %v", candidateIDs)
		}
		if _, err := db.Exec(`UPDATE resources SET environment_id = ? WHERE id = ?`, envB, resReassign.ID); err != nil {
			t.Errorf("concurrent reassign resReassign envA->envB: %v", err)
		}
	})
	envACtx := model.WithAccessScope(ctx, model.ScopedAccessScope([]model.AccessScopeRule{{EnvironmentID: &envA}}))
	prunedEnvA, err := diagRepo.PruneOldSnapshots(envACtx, cutoff1d, 100)
	diagRepo.SetBeforeScopedPruneDeleteHook(nil)
	if err != nil || prunedEnvA != 1 {
		t.Fatalf("envA scoped prune with concurrent reassignment = (%d, %v), want (1, nil)", prunedEnvA, err)
	}
	var cntDrift, cntReassign, cntHealthy int
	if err := db.QueryRow(`SELECT COUNT(*) FROM db_diagnostic_snapshots WHERE resource_id = ?`, resDrift.ID).Scan(&cntDrift); err != nil {
		t.Fatalf("count resDrift snapshots: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM db_diagnostic_snapshots WHERE resource_id = ?`, resReassign.ID).Scan(&cntReassign); err != nil {
		t.Fatalf("count resReassign snapshots: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM db_diagnostic_snapshots WHERE resource_id = ?`, resHealthy.ID).Scan(&cntHealthy); err != nil {
		t.Fatalf("count resHealthy snapshots: %v", err)
	}
	if cntDrift != 0 || cntReassign != 1 || cntHealthy != 1 {
		t.Fatalf("scoped retention leaked or deleted reassigned resource: drift=%d (want 0), reassigned=%d (want 1), envB=%d (want 1)",
			cntDrift, cntReassign, cntHealthy)
	}

	// Clean remaining seeded snapshots so all 3 targets start fresh for durable cursor rotation check.
	if _, err := db.Exec(`DELETE FROM db_diagnostic_snapshots`); err != nil {
		t.Fatalf("clear snapshots: %v", err)
	}

	// 2. P0-5 + Re-check #5: Durable per-job sweep cursor across 3 enabled targets
	//    with maxTargetsPerRun=1, retentionDays=1, alternating HA replicas A & B,
	//    and weekly-equivalent snapshot aging/pruning on EVERY tick!
	//    Even with target 1 permanently drifting AND retention erasing all snapshots
	//    every tick, 6 ticks MUST produce 2 full rotations [t1, t2, t3, t1, t2, t3]!
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, resDrift.ID, "mysql", "8.4", dsnHost, dsnPort+1000, "primary"); err != nil {
		t.Fatalf("drift resDrift endpoint: %v", err)
	}
	createJobRec := doWave2JSON(t, routerA, http.MethodPost, "/ops/schedules", adminToken, map[string]any{
		"name":       "w2-weekly-cursor-sweep",
		"jobKind":    "db_diagnostics_sweep",
		"cronExpr":   "0 0 * * 0",
		"timezone":   "UTC",
		"isGlobal":   true,
		"configJson": map[string]any{"maxTargetsPerRun": 1, "retentionDays": 1},
	})
	if createJobRec.Code != http.StatusCreated {
		t.Fatalf("create db_diagnostics_sweep job = %d %s", createJobRec.Code, createJobRec.Body.String())
	}
	var sweepJob model.ScheduledJob
	if err := json.Unmarshal(createJobRec.Body.Bytes(), &sweepJob); err != nil {
		t.Fatalf("decode scheduled job: %v", err)
	}

	schedRepo := mysql.NewScheduledJobRepository(db)
	execA := service.NewSchedulerExecutors(service.SchedulerExecutorsOptions{
		ScopeResolver:    schedRepo,
		DBDiagnosticsSvc: partsA.DBDiagnosticsService,
	})
	execB := service.NewSchedulerExecutors(service.SchedulerExecutorsOptions{
		ScopeResolver:    schedRepo,
		DBDiagnosticsSvc: partsB.DBDiagnosticsService,
	})

	runOneTicket := func(tick int) service.DBDiagSweepSummary {
		t.Helper()
		// Age all snapshots by 7 days so retentionDays=1 prunes ALL prior snapshots on every tick!
		if _, err := db.Exec(`UPDATE db_diagnostic_snapshots SET captured_at = DATE_SUB(captured_at, INTERVAL 7 DAY)`); err != nil {
			t.Fatalf("tick %d age snapshots: %v", tick, err)
		}
		if _, err := db.Exec(`UPDATE ops_scheduled_jobs SET claimable_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 1 SECOND) WHERE id = ?`, sweepJob.ID); err != nil {
			t.Fatalf("tick %d make job due: %v", tick, err)
		}
		replicaID := fmt.Sprintf("replica-%d", tick%2)
		claimed, err := schedRepo.ClaimDueJobs(ctx, replicaID, time.Minute, 1)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("tick %d ClaimDueJobs = (%d, %v), want 1", tick, len(claimed), err)
		}
		exec := execA
		if tick%2 == 0 {
			exec = execB
		}
		res := exec.Execute(ctx, claimed[0].Job)
		if !res.Succeeded {
			t.Fatalf("tick %d execute failed: %+v", tick, res)
		}
		applied, cErr := schedRepo.CompleteJobRunWithFence(ctx, service.ScheduledJobCompletionInput{
			JobID:       claimed[0].Job.ID,
			RunID:       claimed[0].RunID,
			LeaseToken:  claimed[0].LeaseToken,
			RunStatus:   model.ScheduledJobRunStatusSucceeded,
			DurationMs:  50,
			SummaryJSON: res.SummaryJSON,
		})
		if cErr != nil || !applied {
			t.Fatalf("tick %d CompleteJobRunWithFence = (%v, %v)", tick, applied, cErr)
		}
		var sum service.DBDiagSweepSummary
		if err := json.Unmarshal([]byte(res.SummaryJSON), &sum); err != nil {
			t.Fatalf("tick %d decode summary %q: %v", tick, res.SummaryJSON, err)
		}
		return sum
	}

	wantOrder := []uint64{resDrift.ID, resReassign.ID, resHealthy.ID, resDrift.ID, resReassign.ID, resHealthy.ID}
	gotOrder := make([]uint64, 0, 6)
	for tick := 1; tick <= 6; tick++ {
		sum := runOneTicket(tick)
		if tick > 1 && sum.PrunedSnapshots < 1 {
			t.Fatalf("tick %d expected prior snapshot pruned under 1d retention, got %+v", tick, sum)
		}
		gotOrder = append(gotOrder, sum.LastCursorResourceID)
	}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("6 weekly ticks with 1d retention visited %v, want 2 full rotations %v", gotOrder, wantOrder)
		}
	}

	// Verify 30-day job-run pruning preserves the latest summary-bearing run cursor!
	if err := schedRepo.PruneScheduledJobRuns(ctx, time.Now().UTC().Add(24*time.Hour)); err != nil {
		t.Fatalf("PruneScheduledJobRuns: %v", err)
	}
	tick7Sum := runOneTicket(7)
	if tick7Sum.LastCursorResourceID != resDrift.ID {
		t.Fatalf("tick 7 after run pruning visited %d, want wrap-around to %d", tick7Sum.LastCursorResourceID, resDrift.ID)
	}

	// 3. P1-12: Stale generation/version incident guard under FOR SHARE prevents creating incident after concurrent rebind!
	globalCtx := model.WithAccessScope(ctx, model.UnrestrictedAccessScope())
	if _, err := db.Exec(`UPDATE db_diagnostic_targets SET target_generation = target_generation + 1, version = version + 1 WHERE resource_id = ?`, resHealthy.ID); err != nil {
		t.Fatalf("simulate concurrent rebind: %v", err)
	}
	if incID, created, err := diagRepo.UpsertDBDiagAutoIncident(globalCtx, service.DBDiagIncidentSignal{
		ResourceID:            resHealthy.ID,
		Engine:                model.DBDiagEngineMySQL,
		Category:              "lock_wait_storm",
		Severity:              "p2",
		Summary:               "stale generation sample should be ignored",
		ExpectedGeneration:    1,
		ExpectedTargetVersion: 1,
	}, time.Now().UTC()); err != nil || created || incID != 0 {
		t.Fatalf("stale generation incident guard failed: id=%d created=%v err=%v, want (0, false, nil)", incID, created, err)
	}
	if incID, created, err := diagRepo.UpsertDBDiagAutoIncident(globalCtx, service.DBDiagIncidentSignal{
		ResourceID:            resHealthy.ID,
		Engine:                model.DBDiagEngineMySQL,
		Category:              "lock_wait_storm",
		Severity:              "p2",
		Summary:               "current generation sample creates incident",
		ExpectedGeneration:    2,
		ExpectedTargetVersion: 2,
	}, time.Now().UTC()); err != nil || !created || incID == 0 {
		t.Fatalf("current generation incident creation failed: id=%d created=%v err=%v, want (>0, true, nil)", incID, created, err)
	}
}
