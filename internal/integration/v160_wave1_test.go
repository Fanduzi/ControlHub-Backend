//go:build integration

package integration

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/migrations"
)

func setupIsolatedV160DB(t *testing.T, schemaName string) *sql.DB {
	t.Helper()
	admin := setupTestDB(t)
	dropDatabase(t, admin, schemaName)
	createDatabase(t, admin, schemaName)
	t.Cleanup(func() { dropDatabase(t, admin, schemaName) })

	db := openNamedTestDB(t, schemaName)
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("goose.Up(%s): %v", schemaName, err)
	}
	return db
}

func generateV160TestCert(t *testing.T, cn string, notBefore, notAfter time.Time, selfSigned bool) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ControlHub Integration Root CA"},
		NotBefore:             time.Now().Add(-365 * 24 * time.Hour),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create ca cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ca cert: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(0x12345678),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     []string{cn},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	parent, signer := caCert, caKey
	if selfSigned {
		parent, signer = leafTmpl, leafKey
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, parent, &leafKey.PublicKey, signer)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}, pool
}

func startV160TLSServer(t *testing.T, cert tls.Certificate) (int, func()) {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	})
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(2 * time.Second))
				if tc, ok := c.(*tls.Conn); ok {
					_ = tc.Handshake()
				}
			}(conn)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, func() { _ = ln.Close() }
}

func TestV160Wave1_Migration00060DownGuard(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_w1_down_guard")
	adminID := insertAuthzTestUser(t, db, "v160-guard-admin@example.com", "admin")

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}

	// Insert a scheduled job row and confirm 00060 Down refuses rollback with SQLSTATE 45000.
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := db.Exec(`
		INSERT INTO ops_scheduled_jobs (
			name, description, job_kind, cron_expr, timezone, enabled, is_global,
			config_json, status, next_run_at, claimable_at, created_by_user_id, created_at, updated_at
		) VALUES ('guard-test-job', '', 'expiry_radar_sweep', '*/15 * * * *', 'UTC', 1, 1,
		          JSON_OBJECT('horizonDays', 30), 'idle', ?, ?, ?, ?, ?)
	`, now.Add(time.Hour), now.Add(time.Hour), adminID, now, now); err != nil {
		t.Fatalf("seed ops_scheduled_jobs: %v", err)
	}
	if err := goose.DownTo(db, ".", 59); err == nil || !strings.Contains(err.Error(), "ops_scheduled_jobs") {
		t.Fatalf("expected DownTo(59) blocked by guard_v160_phase2_down for ops_scheduled_jobs, got %v", err)
	}

	if _, err := db.Exec(`DELETE FROM ops_scheduled_jobs`); err != nil {
		t.Fatalf("cleanup ops_scheduled_jobs: %v", err)
	}

	// Also prove non-NULL resource_probe_configs.target_host blocks DownTo(59).
	var svcID uint64
	if err := db.QueryRow(`SELECT id FROM resources WHERE resource_type = 'service' AND archived_at IS NULL LIMIT 1`).Scan(&svcID); err != nil {
		t.Fatalf("lookup service resource: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO resource_probe_configs (resource_id, protocol, port, target_host, enabled, updated_by)
		VALUES (?, 'https', 443, 'payments.internal.example', 1, ?)
	`, svcID, adminID); err != nil {
		t.Fatalf("seed target_host: %v", err)
	}
	if err := goose.DownTo(db, ".", 59); err == nil || !strings.Contains(err.Error(), "target_host") {
		t.Fatalf("expected DownTo(59) blocked by guard_v160_phase2_down for target_host, got %v", err)
	}

	// Clearing target_host allows clean 60 -> 59 -> 60 rollback and re-apply.
	if _, err := db.Exec(`DELETE FROM resource_probe_configs WHERE resource_id = ?`, svcID); err != nil {
		t.Fatalf("cleanup probe config: %v", err)
	}
	if err := goose.DownTo(db, ".", 59); err != nil {
		t.Fatalf("expected clean DownTo(59) after purge, got %v", err)
	}
	if err := goose.UpTo(db, ".", 60); err != nil {
		t.Fatalf("expected clean UpTo(60) after rollback, got %v", err)
	}
}

func TestV160Wave1_TargetHost_ActiveHealthProbe_SLOLightUp_AndMultiReplicaLeasing(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_w1_probe_slo")
	cfg := config.Config{
		JWTSecret: "v160-wave1-integration-jwt-secret-0123456789abcdef",
		Scheduler: config.SchedulerConfig{Enabled: false}, // Drive scheduler deterministically via ProcessOnce
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	_ = insertAuthzTestUser(t, db, "v160-admin@example.com", "admin")
	adminToken := mustLogin(t, router, "v160-admin@example.com", "secret123")

	// Start a local HTTP health target on 127.0.0.1.
	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer probeSrv.Close()
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(probeSrv.URL, "http://"))
	if err != nil {
		t.Fatalf("split probe server port: %v", err)
	}
	probePort, _ := strconv.Atoi(portStr)

	// Look up a seeded service CI and a database_instance CI.
	var svcID, svcEnvID, dbInstID uint64
	if err := db.QueryRow(`SELECT id, environment_id FROM resources WHERE resource_type = 'service' AND archived_at IS NULL ORDER BY id ASC LIMIT 1`).Scan(&svcID, &svcEnvID); err != nil {
		t.Fatalf("lookup service: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM resources WHERE resource_type = 'database_instance' AND archived_at IS NULL ORDER BY id ASC LIMIT 1`).Scan(&dbInstID); err != nil {
		t.Fatalf("lookup database_instance: %v", err)
	}

	// 1. targetHost MUST be rejected on database_instance and on URL/metadata inputs (400).
	rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/resources/%d/probe-config", dbInstID), adminToken,
		`{"protocol":"tcp","port":3306,"targetHost":"db.example.com","enabled":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 targetHost on database_instance, got %d body=%s", rec.Code, rec.Body.String())
	}
	for _, badHost := range []string{"http://evil.example/health", "169.254.169.254", "metadata.google.internal", "svc.example:8080"} {
		rec = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/resources/%d/probe-config", svcID), adminToken,
			fmt.Sprintf(`{"protocol":"http","port":%d,"path":"/healthz","targetHost":%q,"enabled":true}`, probePort, badHost))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for bad targetHost %q, got %d body=%s", badHost, rec.Code, rec.Body.String())
		}
	}

	// 2. Configure valid targetHost via HTTP API on service CI, then point to 127.0.0.1 in DB for local test server probe.
	rec = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/resources/%d/probe-config", svcID), adminToken,
		fmt.Sprintf(`{"protocol":"http","port":%d,"path":"/healthz","expectedStatus":200,"targetHost":"payments.internal.example","enabled":true}`, probePort))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT service probe-config failed: %d body=%s", rec.Code, rec.Body.String())
	}
	var savedCfg model.ResourceProbeConfig
	if err := json.Unmarshal(rec.Body.Bytes(), &savedCfg); err != nil || savedCfg.TargetHost == nil || *savedCfg.TargetHost != "payments.internal.example" {
		t.Fatalf("unexpected probe config response: err=%v cfg=%+v", err, savedCfg)
	}
	// Swap target_host to 127.0.0.1 strictly in this disposable test DB so our test-only loopback scheduler probes probeSrv.
	if _, err := db.Exec(`UPDATE resource_probe_configs SET target_host = '127.0.0.1' WHERE resource_id = ?`, svcID); err != nil {
		t.Fatalf("update test target_host: %v", err)
	}

	// 3. Create a probe_availability Service SLO and confirm initial evaluation is insufficient_data.
	rec = doBearerWithBody(t, router, http.MethodPost, "/ops/slos", adminToken,
		fmt.Sprintf(`{"resourceId":%d,"name":"Service Probe Availability","sliKind":"probe_availability","targetValue":99.0,"windowDays":30}`, svcID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create SLO failed: %d body=%s", rec.Code, rec.Body.String())
	}
	var sloCreated model.ServiceSLOWithEvaluation
	if err := json.Unmarshal(rec.Body.Bytes(), &sloCreated); err != nil {
		t.Fatalf("decode SLO: %v", err)
	}
	if sloCreated.Evaluation.DataStatus != model.SLODataStatusInsufficientData || sloCreated.Evaluation.ActualPercent != nil {
		t.Fatalf("expected initial insufficient_data + nil actualPercent, got %+v", sloCreated.Evaluation)
	}

	// 4. Create active_health_probe scheduled job + manual trigger.
	rec = doBearerWithBody(t, router, http.MethodPost, "/ops/schedules", adminToken,
		fmt.Sprintf(`{"name":"Prod Service Active Probe","jobKind":"active_health_probe","cronExpr":"* * * * *","timezone":"UTC","scopeEnvironmentId":%d,"configJson":{"includeDefaultTargets":false,"timeoutSeconds":3}}`, svcEnvID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create scheduled job failed: %d body=%s", rec.Code, rec.Body.String())
	}
	var createdJob model.ScheduledJob
	if err := json.Unmarshal(rec.Body.Bytes(), &createdJob); err != nil {
		t.Fatalf("decode created job: %v", err)
	}

	rec = doBearer(t, router, http.MethodPost, fmt.Sprintf("/ops/schedules/%d/trigger", createdJob.ID), adminToken)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("trigger scheduled job failed: %d body=%s", rec.Code, rec.Body.String())
	}

	// 5. Run TWO concurrent replicas simultaneously (SKIP LOCKED must execute the job STRICTLY ONCE!).
	schedRepo := mysql.NewScheduledJobRepository(db)
	resourceRepo := mysql.NewResourceRepository(db)
	probeRepo := mysql.NewSchedulerProbeRepository(db, resourceRepo)
	loopbackCIDR := []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	executors := service.NewSchedulerExecutors(service.SchedulerExecutorsOptions{
		ProbeStore:    probeRepo,
		ScopeResolver: schedRepo,
		SSRFPolicy: netprobe.SSRFPolicy{
			AllowCIDRs:            loopbackCIDR,
			AllowLoopbackForTests: true,
		},
		Concurrency: 4,
	})
	repA := service.NewBuiltinScheduler(schedRepo, executors, service.BuiltinSchedulerOptions{ReplicaID: "replica-a"})
	repB := service.NewBuiltinScheduler(schedRepo, executors, service.BuiltinSchedulerOptions{ReplicaID: "replica-b"})

	var (
		wg          sync.WaitGroup
		totalClaims int
		claimMu     sync.Mutex
	)
	for _, rep := range []*service.BuiltinScheduler{repA, repB} {
		wg.Add(1)
		go func(s *service.BuiltinScheduler) {
			defer wg.Done()
			n, pErr := s.ProcessOnce(context.Background())
			if pErr != nil {
				t.Errorf("ProcessOnce error: %v", pErr)
			}
			claimMu.Lock()
			totalClaims += n
			claimMu.Unlock()
		}(rep)
	}
	wg.Wait()
	if totalClaims != 1 {
		t.Fatalf("SKIP LOCKED concurrency violation: totalClaims = %d, want exactly 1", totalClaims)
	}

	// Confirm manual trigger run recorded cleanly with triggerSource=manual and succeeded status.
	rec = doBearer(t, router, http.MethodGet, fmt.Sprintf("/ops/schedules/%d/runs", createdJob.ID), adminToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET runs failed: %d body=%s", rec.Code, rec.Body.String())
	}
	var runsResp model.ScheduledJobRunListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &runsResp); err != nil {
		t.Fatalf("decode runs: %v", err)
	}
	if len(runsResp.Items) != 1 || runsResp.Items[0].Status != model.ScheduledJobRunStatusSucceeded || runsResp.Items[0].TriggerSource != model.ScheduledJobTriggerManual {
		t.Fatalf("unexpected job runs: %+v", runsResp.Items)
	}

	// Confirm 15s trigger cooldown rejects immediate re-trigger with 409 scheduled_job_already_running.
	rec = doBearer(t, router, http.MethodPost, fmt.Sprintf("/ops/schedules/%d/trigger", createdJob.ID), adminToken)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "scheduled_job_already_running") {
		t.Fatalf("expected 409 scheduled_job_already_running during 15s cooldown, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 6. Confirm resource_health_observations + resource_health_probe_buckets lit up Service SLO live!
	var observerStatus string
	if err := db.QueryRow(`SELECT health_status FROM resource_health_observations WHERE resource_id = ? AND observer = ?`, svcID, service.BuiltinSchedulerObserver).Scan(&observerStatus); err != nil {
		t.Fatalf("read resource_health_observations: %v", err)
	}
	if observerStatus != string(model.HealthStatusHealthy) {
		t.Fatalf("observer status = %q, want healthy", observerStatus)
	}
	rec = doBearer(t, router, http.MethodGet, fmt.Sprintf("/ops/slos/%d", sloCreated.ID), adminToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET SLO failed: %d body=%s", rec.Code, rec.Body.String())
	}
	var sloAfter model.ServiceSLOWithEvaluation
	if err := json.Unmarshal(rec.Body.Bytes(), &sloAfter); err != nil {
		t.Fatalf("decode updated SLO: %v", err)
	}
	if sloAfter.Evaluation.DataStatus != model.SLODataStatusOK || sloAfter.Evaluation.ActualPercent == nil || *sloAfter.Evaluation.ActualPercent < 99.9 {
		t.Fatalf("expected SLO flipped to ok / 100%%, got %+v", sloAfter.Evaluation)
	}

	// 7. Expired lease recovery + stale fencing token rejection!
	if _, err := db.Exec(`
		UPDATE ops_scheduled_jobs
		SET status = 'running',
		    lease_token = 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',
		    lease_owner = 'crashed-replica',
		    lease_expires_at = DATE_SUB(NOW(6), INTERVAL 2 MINUTE),
		    claimable_at = DATE_SUB(NOW(6), INTERVAL 2 MINUTE)
		WHERE id = ?
	`, createdJob.ID); err != nil {
		t.Fatalf("simulate crashed lease: %v", err)
	}
	// Mark latest run as running to prove reclaim marks it lease_expired.
	if _, err := db.Exec(`UPDATE ops_scheduled_job_runs SET status = 'running', completed_at = NULL WHERE id = ?`, runsResp.Items[0].ID); err != nil {
		t.Fatalf("simulate running prior run: %v", err)
	}

	reclaimed, err := schedRepo.ClaimDueJobs(context.Background(), "replica-recovery", 90*time.Second, 4)
	if err != nil || len(reclaimed) != 1 || reclaimed[0].ReclaimedPriorID == nil {
		t.Fatalf("expected 1 reclaimed expired-lease job, got len=%d err=%v", len(reclaimed), err)
	}
	var priorStatus string
	if err := db.QueryRow(`SELECT status FROM ops_scheduled_job_runs WHERE id = ?`, runsResp.Items[0].ID).Scan(&priorStatus); err != nil {
		t.Fatalf("read prior run status: %v", err)
	}
	if priorStatus != model.ScheduledJobRunStatusLeaseExpired {
		t.Fatalf("prior run status = %q, want lease_expired", priorStatus)
	}
	// Stale crashed replica attempting fenced completion MUST be rejected cleanly (ok == false).
	staleOK, err := schedRepo.CompleteJobRunWithFence(context.Background(), service.ScheduledJobCompletionInput{
		JobID:      createdJob.ID,
		RunID:      runsResp.Items[0].ID,
		LeaseToken: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		NextRunAt:  time.Now().UTC().Add(time.Minute),
		RunStatus:  model.ScheduledJobRunStatusSucceeded,
	})
	if err != nil || staleOK {
		t.Fatalf("stale lease completion must return (false, nil), got (%v, %v)", staleOK, err)
	}
}

func TestV160Wave1_TLSCertScan_ValidAndExpiredSelfSigned(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_w1_tls_scan")
	adminID := insertAuthzTestUser(t, db, "v160-tls-admin@example.com", "admin")

	now := time.Now().UTC().Truncate(time.Microsecond)
	validCert, rootPool := generateV160TestCert(t, "valid-svc.internal.example", now.Add(-24*time.Hour), now.Add(45*24*time.Hour), false)
	expiredSelfCert, _ := generateV160TestCert(t, "expired-svc.internal.example", now.Add(-90*24*time.Hour), now.Add(-48*time.Hour), true)

	validPort, closeValid := startV160TLSServer(t, validCert)
	defer closeValid()
	expiredPort, closeExpired := startV160TLSServer(t, expiredSelfCert)
	defer closeExpired()

	// Grab two distinct active service CIs from seeded DB.
	rows, err := db.Query(`SELECT id FROM resources WHERE resource_type = 'service' AND archived_at IS NULL ORDER BY id ASC LIMIT 2`)
	if err != nil {
		t.Fatalf("query two service CIs: %v", err)
	}
	var svcIDs []uint64
	for rows.Next() {
		var id uint64
		_ = rows.Scan(&id)
		svcIDs = append(svcIDs, id)
	}
	rows.Close()
	if len(svcIDs) < 2 {
		t.Fatalf("expected >= 2 seeded services, got %d", len(svcIDs))
	}

	if _, err := db.Exec(`
		INSERT INTO resource_probe_configs (resource_id, protocol, port, tls_server_name, target_host, enabled, updated_by)
		VALUES (?, 'tls', ?, 'valid-svc.internal.example', '127.0.0.1', 1, ?),
		       (?, 'tls', ?, 'expired-svc.internal.example', '127.0.0.1', 1, ?)
	`, svcIDs[0], validPort, adminID, svcIDs[1], expiredPort, adminID); err != nil {
		t.Fatalf("seed tls probe configs: %v", err)
	}

	schedRepo := mysql.NewScheduledJobRepository(db)
	probeRepo := mysql.NewSchedulerProbeRepository(db, mysql.NewResourceRepository(db))
	executors := service.NewSchedulerExecutors(service.SchedulerExecutorsOptions{
		ProbeStore:    probeRepo,
		ScopeResolver: schedRepo,
		SSRFPolicy:    netprobe.SSRFPolicy{AllowLoopbackForTests: true},
		TLSRootCAs:    rootPool,
		Concurrency:   4,
	})

	res := executors.Execute(context.Background(), model.ScheduledJob{
		ID:         1,
		JobKind:    model.ScheduledJobKindTLSCertScan,
		IsGlobal:   true,
		ConfigJSON: json.RawMessage(`{"timeoutSeconds":5,"maxTargets":200}`),
	})
	if !res.Succeeded {
		t.Fatalf("tls_cert_scan failed: code=%q err=%q", res.ErrorCode, res.ErrorSummary)
	}

	// Verify BOTH valid AND expired/self-signed certs persisted with exact expiry metadata.
	var (
		validStatus, validSubject, validFP string
		validVerified                      int
		validNotAfter                      time.Time
	)
	if err := db.QueryRow(`
		SELECT scan_status, subject_cn, fingerprint_sha256, chain_verified, not_after
		FROM resource_tls_certificates WHERE resource_id = ?
	`, svcIDs[0]).Scan(&validStatus, &validSubject, &validFP, &validVerified, &validNotAfter); err != nil {
		t.Fatalf("read valid cert snapshot: %v", err)
	}
	if validStatus != "ok" || validVerified != 1 || validSubject != "valid-svc.internal.example" || len(validFP) != 64 {
		t.Fatalf("unexpected valid cert snapshot: status=%q verified=%d subj=%q fp=%q", validStatus, validVerified, validSubject, validFP)
	}

	var (
		expStatus, expSubject string
		expVerified           int
		expNotAfter           time.Time
	)
	if err := db.QueryRow(`
		SELECT scan_status, subject_cn, chain_verified, not_after
		FROM resource_tls_certificates WHERE resource_id = ?
	`, svcIDs[1]).Scan(&expStatus, &expSubject, &expVerified, &expNotAfter); err != nil {
		t.Fatalf("read expired cert snapshot: %v", err)
	}
	if expStatus != "ok" || expVerified != 0 || expSubject != "expired-svc.internal.example" {
		t.Fatalf("unexpected expired cert snapshot: status=%q verified=%d subj=%q", expStatus, expVerified, expSubject)
	}
	if days := model.ExpiryDaysRemaining(expNotAfter, now); days >= 0 {
		t.Fatalf("expected negative daysRemaining for expired cert, got %d (notAfter=%s)", days, expNotAfter)
	}
}

func TestV160Wave1_ExpiryRadar_Dedupe_ProdIncidentConcurrency_ScopeIsolation_AndPruning(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_w1_expiry_radar")
	cfg := config.Config{
		JWTSecret: "v160-wave1-expiry-jwt-secret-0123456789abcdef",
		Scheduler: config.SchedulerConfig{Enabled: false},
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	adminID := insertAuthzTestUser(t, db, "v160-er-admin@example.com", "admin")
	editorAID := insertAuthzTestUser(t, db, "v160-er-editor-a@example.com", "editor")
	editorBID := insertAuthzTestUser(t, db, "v160-er-editor-b@example.com", "editor")
	viewerID := insertAuthzTestUser(t, db, "v160-er-viewer@example.com", "viewer")

	// Scope Editor A strictly to Owner A + Prod Environment.
	var prodEnvID, stagingEnvID, ownerAID, ownerBID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("lookup non-prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerAID); err != nil {
		t.Fatalf("lookup owner A: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners WHERE id <> ? ORDER BY id ASC LIMIT 1`, ownerAID).Scan(&ownerBID); err != nil {
		t.Fatalf("lookup owner B: %v", err)
	}

	// Create Team A bound to ownerAID + (prodEnvID, ownerAID) scope and assign Editor A as scoped user.
	teamRes, err := db.Exec(`INSERT INTO teams (slug, name, owner_id) VALUES ('team-alpha-v160', 'Team Alpha', ?)`, ownerAID)
	if err != nil {
		t.Fatalf("insert team A: %v", err)
	}
	teamAID64, _ := teamRes.LastInsertId()
	teamAID := uint64(teamAID64)
	if _, err := db.Exec(`INSERT INTO team_members (team_id, user_id, role) VALUES (?, ?, 'member')`, teamAID, editorAID); err != nil {
		t.Fatalf("insert team member A: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO team_scopes (team_id, environment_id, owner_id) VALUES (?, ?, ?)`, teamAID, prodEnvID, ownerAID); err != nil {
		t.Fatalf("insert team scope A: %v", err)
	}
	if _, err := db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, editorAID); err != nil {
		t.Fatalf("set editor A scoped: %v", err)
	}

	// Insert two service CIs: one prod (Team A/Owner A), one staging (Owner B).
	prodRes, err := db.Exec(`
		INSERT INTO resources (name, display_name, resource_type, resource_subtype, environment_id, owner_id, lifecycle_status, origin, labels)
		VALUES ('prod-tls-svc-v160', 'Prod TLS Gateway', 'service', 'api', ?, ?, 'active', 'manual', JSON_OBJECT())
	`, prodEnvID, ownerAID)
	if err != nil {
		t.Fatalf("insert prod service: %v", err)
	}
	prodSvcID64, _ := prodRes.LastInsertId()
	prodSvcID := uint64(prodSvcID64)

	nonProdRes, err := db.Exec(`
		INSERT INTO resources (name, display_name, resource_type, resource_subtype, environment_id, owner_id, lifecycle_status, origin, labels)
		VALUES ('staging-tls-svc-v160', 'Staging TLS Service', 'service', 'api', ?, ?, 'active', 'manual', JSON_OBJECT())
	`, stagingEnvID, ownerBID)
	if err != nil {
		t.Fatalf("insert staging service: %v", err)
	}
	nonProdSvcID64, _ := nonProdRes.LastInsertId()
	nonProdSvcID := uint64(nonProdSvcID64)

	now := time.Now().UTC().Truncate(time.Microsecond)
	prodNotAfter := now.Add(5 * 24 * time.Hour)
	stagingNotAfter := now.Add(10 * 24 * time.Hour)
	if _, err := db.Exec(`
		INSERT INTO resource_tls_certificates (
			resource_id, target_host, port, server_name, subject_cn, issuer_cn,
			serial_hex, fingerprint_sha256, tls_version, not_before, not_after,
			chain_verified, scan_status, scanned_at, updated_at
		) VALUES
			(?, 'prod.example.com', 443, 'prod.example.com', 'prod.example.com', 'Test CA', 'aa', ?, 'TLS 1.3', ?, ?, 1, 'ok', ?, ?),
			(?, 'staging.example.com', 443, 'staging.example.com', 'staging.example.com', 'Test CA', 'bb', ?, 'TLS 1.3', ?, ?, 1, 'ok', ?, ?)
	`, prodSvcID, strings.Repeat("1", 64), now.Add(-10*24*time.Hour), prodNotAfter, now, now,
		nonProdSvcID, strings.Repeat("2", 64), now.Add(-10*24*time.Hour), stagingNotAfter, now, now); err != nil {
		t.Fatalf("seed tls certs: %v", err)
	}

	// Seed 3 machine credentials: 1 admin service principal, 1 Editor A personal token, 1 Editor B personal token.
	insertCred := func(name string, ownerID *uint64, lookupID string, expiresAt time.Time) uint64 {
		var ownerArg any
		var ownerVerArg any
		if ownerID != nil {
			ownerArg = *ownerID
			ownerVerArg = 1
		}
		pRes, err := db.Exec(`INSERT INTO machine_principals (name, created_by_user_id, owner_user_id, owner_authorization_version, created_at) VALUES (?, ?, ?, ?, ?)`,
			name, adminID, ownerArg, ownerVerArg, now)
		if err != nil {
			t.Fatalf("insert principal %s: %v", name, err)
		}
		pID, _ := pRes.LastInsertId()
		cRes, err := db.Exec(`
			INSERT INTO machine_principal_credentials (
				machine_principal_id, lookup_id, secret_hash, scopes, expires_at, created_by_user_id, created_at
			) VALUES (?, ?, UNHEX(REPEAT('ab', 32)), JSON_ARRAY('inventory:read'), ?, ?, ?)
		`, pID, lookupID, expiresAt, adminID, now)
		if err != nil {
			t.Fatalf("insert cred %s: %v", name, err)
		}
		cID, _ := cRes.LastInsertId()
		return uint64(cID)
	}
	svcCredID := insertCred("svc-collector-v160", nil, "lookupsvc0000001", now.Add(6*24*time.Hour))
	edACredID := insertCred("editor-a-personal", &editorAID, "lookupeda0000002", now.Add(12*24*time.Hour))
	edBCredID := insertCred("editor-b-personal", &editorBID, "lookupedb0000003", now.Add(5*24*time.Hour))

	// Seed 2 approved 24h query access grants:
	// - Grant A1 (Editor A on prodSvcID, 20h remaining -> healthy, MUST NOT alert!)
	// - Grant A2 (Editor A on prodSvcID, 30m remaining -> expiring_1h, MUST emit expiry.warning!)
	if _, err := db.Exec(`
		INSERT INTO query_access_requests (
			kind, target_resource_id, database_name, requester_user_id, reason,
			requested_duration_minutes, status, reviewer_user_id, approved_duration_minutes,
			approved_at, expires_at, created_at, updated_at
		) VALUES
			('target_access', ?, 'orders', ?, 'fresh 24h grant', 1440, 'approved', ?, 1440, ?, ?, ?, ?),
			('target_access', ?, 'orders', ?, 'about to expire grant', 1440, 'approved', ?, 1440, ?, ?, ?, ?)
	`, prodSvcID, editorAID, adminID, now.Add(-4*time.Hour), now.Add(20*time.Hour), now, now,
		prodSvcID, editorAID, adminID, now.Add(-23*time.Hour-30*time.Minute), now.Add(30*time.Minute), now, now); err != nil {
		t.Fatalf("seed query access grants: %v", err)
	}

	adminToken := mustLogin(t, router, "v160-er-admin@example.com", "secret123")
	editorAToken := mustLogin(t, router, "v160-er-editor-a@example.com", "secret123")
	viewerToken := mustLogin(t, router, "v160-er-viewer@example.com", "secret123")

	// 1. Strict Caller Isolation on GET /ops/expiry-radar!
	adminRec := doBearer(t, router, http.MethodGet, "/ops/expiry-radar?horizonDays=30&pageSize=100", adminToken)
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin GET /ops/expiry-radar failed: %d body=%s", adminRec.Code, adminRec.Body.String())
	}
	adminBody := adminRec.Body.String()
	// Zero secret/lookup_id/email leakage check!
	for _, forbidden := range []string{"lookupsvc0000001", "lookupeda0000002", "lookupedb0000003", "v160-er-editor-a@example.com", "secretHash"} {
		if strings.Contains(adminBody, forbidden) {
			t.Fatalf("GET /ops/expiry-radar leaked forbidden value %q", forbidden)
		}
	}

	edARec := doBearer(t, router, http.MethodGet, "/ops/expiry-radar?horizonDays=30&pageSize=100", editorAToken)
	if edARec.Code != http.StatusOK {
		t.Fatalf("scoped editor A GET /ops/expiry-radar failed: %d body=%s", edARec.Code, edARec.Body.String())
	}
	var edAResp model.ExpiryRadarListResponse
	if err := json.Unmarshal(edARec.Body.Bytes(), &edAResp); err != nil {
		t.Fatalf("decode editor A radar: %v", err)
	}
	seenProdCert, seenEdACred := false, false
	for _, item := range edAResp.Items {
		if item.ItemKind == model.ExpiryItemKindTLSCert {
			if item.ItemID == nonProdSvcID {
				t.Fatal("SCOPE LEAK: scoped Editor A saw out-of-scope Team B TLS certificate!")
			}
			if item.ItemID == prodSvcID {
				seenProdCert = true
			}
		}
		if item.ItemKind == model.ExpiryItemKindMachineCredential {
			if item.ItemID == svcCredID || item.ItemID == edBCredID {
				t.Fatalf("CREDENTIAL LEAK: scoped Editor A saw foreign/service credential %d!", item.ItemID)
			}
			if item.ItemID == edACredID {
				seenEdACred = true
			}
		}
	}
	if !seenProdCert || !seenEdACred {
		t.Fatalf("expected Editor A to see own prod TLS cert (%v) and own personal cred (%v)", seenProdCert, seenEdACred)
	}
	// Viewer read allowed (200), viewer schedule create denied (403).
	if vRec := doBearer(t, router, http.MethodGet, "/ops/expiry-radar", viewerToken); vRec.Code != http.StatusOK {
		t.Fatalf("viewer GET /ops/expiry-radar = %d, want 200", vRec.Code)
	}
	if vRec := doBearerWithBody(t, router, http.MethodPost, "/ops/schedules", viewerToken, `{"name":"v","jobKind":"active_health_probe","cronExpr":"*/5 * * * *","scopeEnvironmentId":1}`); vRec.Code != http.StatusForbidden {
		t.Fatalf("viewer POST /ops/schedules = %d, want 403", vRec.Code)
	}
	// Non-admin editor MUST be rejected on global expiry_radar_sweep creation (403).
	if eRec := doBearerWithBody(t, router, http.MethodPost, "/ops/schedules", editorAToken, `{"name":"ed-sweep","jobKind":"expiry_radar_sweep","cronExpr":"*/15 * * * *","isGlobal":true}`); eRec.Code != http.StatusForbidden {
		t.Fatalf("editor global expiry_radar_sweep POST = %d, want 403", eRec.Code)
	}
	_ = viewerID

	// 2. Concurrent expiry_radar_sweep: zero duplicate outbox events & zero duplicate prod TLS incidents!
	expiryRepo := mysql.NewExpiryRadarRepository(db)
	expirySvc := service.NewExpiryRadarService(expiryRepo, nil)
	sweepCfg := model.ExpiryRadarSweepJobConfig{HorizonDays: 30, AutoCreateProdTLSIncidents: true}

	var wg sync.WaitGroup
	var s1, s2 service.ExpirySweepSummary
	wg.Add(2)
	go func() {
		defer wg.Done()
		var sErr error
		s1, sErr = expirySvc.RunSweep(context.Background(), sweepCfg)
		if sErr != nil {
			t.Errorf("concurrent sweep 1: %v", sErr)
		}
	}()
	go func() {
		defer wg.Done()
		var sErr error
		s2, sErr = expirySvc.RunSweep(context.Background(), sweepCfg)
		if sErr != nil {
			t.Errorf("concurrent sweep 2: %v", sErr)
		}
	}()
	wg.Wait()

	// Exactly ONE prod TLS incident created (p3 for 7d bucket), ZERO for staging cert!
	var incCount int
	var incSev string
	if err := db.QueryRow(`SELECT COUNT(*), COALESCE(MIN(severity), '') FROM incidents WHERE resource_id = ? AND integration_id IS NULL`, prodSvcID).Scan(&incCount, &incSev); err != nil {
		t.Fatalf("query prod tls incidents: %v", err)
	}
	if incCount != 1 || incSev != "p3" {
		t.Fatalf("expected exactly 1 p3 prod TLS incident under concurrency, got count=%d sev=%q (s1=%+v s2=%+v)", incCount, incSev, s1, s2)
	}
	var stagingIncCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM incidents WHERE resource_id = ?`, nonProdSvcID).Scan(&stagingIncCount); err != nil {
		t.Fatalf("query staging incidents: %v", err)
	}
	if stagingIncCount != 0 {
		t.Fatalf("expected 0 incidents for non-prod TLS cert, got %d", stagingIncCount)
	}

	// Outbox routing check: tls_cert event has team_id = teamAID; machine_credential & query_access_grant have team_id IS NULL!
	// Expiry outbox events use injective kind-tagged aggregate_id ((tag<<56)|itemID) for cross-kind independence + per-item FIFO.
	var tlsOutboxTeam sql.Null[uint64]
	var tlsAggID uint64
	if err := db.QueryRow(`
		SELECT team_id, aggregate_id
		FROM ops_event_outbox
		WHERE aggregate_type = 'expiry_radar'
		  AND event_type = 'expiry.critical'
		  AND dedupe_key LIKE ?
	`, fmt.Sprintf("expiry:tls_cert:%d:%%", prodSvcID)).Scan(&tlsOutboxTeam, &tlsAggID); err != nil {
		t.Fatalf("query tls outbox row: %v", err)
	}
	wantTLSAggID := (uint64(1) << 56) | prodSvcID
	if !tlsOutboxTeam.Valid || tlsOutboxTeam.V != teamAID || tlsAggID != wantTLSAggID {
		t.Fatalf("tls outbox team_id=%+v agg_id=%d, want team=%d agg_id=%d", tlsOutboxTeam, tlsAggID, teamAID, wantTLSAggID)
	}
	var credOutboxTeam sql.Null[uint64]
	var credAggID uint64
	if err := db.QueryRow(`
		SELECT team_id, aggregate_id
		FROM ops_event_outbox
		WHERE aggregate_type = 'expiry_radar'
		  AND event_type = 'expiry.critical'
		  AND dedupe_key LIKE ?
	`, fmt.Sprintf("expiry:machine_credential:%d:%%", svcCredID)).Scan(&credOutboxTeam, &credAggID); err != nil {
		t.Fatalf("query cred outbox row: %v", err)
	}
	wantCredAggID := (uint64(2) << 56) | svcCredID
	if credOutboxTeam.Valid || credAggID != wantCredAggID {
		t.Fatalf("machine_credential outbox must route strictly to global webhooks (team_id IS NULL, agg_id=%d), got team=%+v agg=%d", wantCredAggID, credOutboxTeam, credAggID)
	}
	// Verify ONLY the 30m expiring_1h query grant alerted (NOT the 20h healthy grant!).
	var grantDispatchCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM expiry_alert_dispatches WHERE item_kind = 'query_access_grant'`).Scan(&grantDispatchCount); err != nil {
		t.Fatalf("count grant dispatches: %v", err)
	}
	if grantDispatchCount != 1 {
		t.Fatalf("expected exactly 1 query_access_grant alert dispatch (expiring_1h only), got %d", grantDispatchCount)
	}

	// 3. Second sweep immediately skips already-dispatched items in SQL -> ZERO new dispatches & ZERO new incidents!
	s3, err := expirySvc.RunSweep(context.Background(), sweepCfg)
	if err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	if s3.AlertsDispatched != 0 || s3.IncidentsCreated != 0 || s3.Evaluated != 0 {
		t.Fatalf("expected 0 evaluated/dispatches/incidents on repeat sweep (SQL prefix skip), got %+v", s3)
	}

	// 4. Advance prod TLS cert to expired -> upgrades existing p3 incident to p2 without duplicate!
	expiredTime := now.Add(-2 * time.Hour)
	if _, err := db.Exec(`UPDATE resource_tls_certificates SET not_after = ? WHERE resource_id = ?`, expiredTime, prodSvcID); err != nil {
		t.Fatalf("expire prod cert: %v", err)
	}
	s4, err := expirySvc.RunSweep(context.Background(), sweepCfg)
	if err != nil {
		t.Fatalf("expired sweep: %v", err)
	}
	if s4.IncidentsCreated != 0 || s4.IncidentsUpgraded != 1 || s4.AlertsDispatched != 1 {
		t.Fatalf("expected incident upgrade p3->p2 + 1 expired alert, got %+v", s4)
	}
	if err := db.QueryRow(`SELECT COUNT(*), MIN(severity) FROM incidents WHERE resource_id = ? AND integration_id IS NULL`, prodSvcID).Scan(&incCount, &incSev); err != nil {
		t.Fatalf("re-read prod incident: %v", err)
	}
	if incCount != 1 || incSev != "p2" {
		t.Fatalf("expected 1 upgraded p2 incident, got count=%d sev=%q", incCount, incSev)
	}

	// 5. Cert renewal shifts target_expires_at -> automatically re-arms threshold alerting!
	renewedNotAfter := now.Add(12 * 24 * time.Hour) // new 14d bucket on a brand new expires_at
	if _, err := db.Exec(`UPDATE resource_tls_certificates SET not_after = ? WHERE resource_id = ?`, renewedNotAfter, prodSvcID); err != nil {
		t.Fatalf("renew prod cert: %v", err)
	}
	s5, err := expirySvc.RunSweep(context.Background(), sweepCfg)
	if err != nil {
		t.Fatalf("renewed sweep: %v", err)
	}
	if s5.AlertsDispatched != 1 {
		t.Fatalf("expected renewal to re-arm 14d alert (dispatched=1), got %+v", s5)
	}

	// 6. Retention pruning (180d expiry dispatches + 30d scheduled job runs).
	oldExpires := now.Add(-200 * 24 * time.Hour)
	if _, err := db.Exec(`
		INSERT INTO expiry_alert_dispatches (item_kind, item_id, threshold_bucket, target_expires_at, event_type, dispatched_at)
		VALUES ('tls_cert', 999999, 'expired', ?, 'expiry.critical', ?)
	`, oldExpires, oldExpires); err != nil {
		t.Fatalf("seed stale dispatch: %v", err)
	}
	if err := expiryRepo.PruneExpiryAlertDispatches(context.Background(), now.Add(-180*24*time.Hour)); err != nil {
		t.Fatalf("PruneExpiryAlertDispatches: %v", err)
	}
	var staleLeft int
	if err := db.QueryRow(`SELECT COUNT(*) FROM expiry_alert_dispatches WHERE item_id = 999999`).Scan(&staleLeft); err != nil {
		t.Fatalf("check stale dispatch: %v", err)
	}
	if staleLeft != 0 {
		t.Fatalf("expected stale expiry dispatch pruned, found %d", staleLeft)
	}
}

func TestV160Wave1_RunbookDryRun_SideEffectFreeAndAudited(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_w1_runbook_dryrun")
	cfg := config.Config{
		JWTSecret: "v160-wave1-runbook-jwt-secret-0123456789abcdef",
		Scheduler: config.SchedulerConfig{Enabled: false},
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	_ = insertAuthzTestUser(t, db, "v160-rb-admin@example.com", "admin")
	adminToken := mustLogin(t, router, "v160-rb-admin@example.com", "secret123")

	var nonProdEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&nonProdEnvID); err != nil {
		t.Fatalf("lookup non-prod env: %v", err)
	}

	// Create and publish a sop_only runbook.
	rec := doBearerWithBody(t, router, http.MethodPost, "/runbooks", adminToken,
		fmt.Sprintf(`{"slug":"v160-preflight-sop","name":"V160 Preflight SOP","actionKind":"sop_only","scopeEnvironmentId":%d,"sopMarkdown":"# Check replicas"}`, nonProdEnvID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create runbook failed: %d body=%s", rec.Code, rec.Body.String())
	}
	var rbDetail model.RunbookDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &rbDetail); err != nil {
		t.Fatalf("decode runbook: %v", err)
	}
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/publish", rbDetail.Runbook.ID), adminToken, `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("publish runbook failed: %d body=%s", rec.Code, rec.Body.String())
	}

	// Schedule a runbook_dry_run job (5m floor enforced; * * * * * must return 400).
	rec = doBearerWithBody(t, router, http.MethodPost, "/ops/schedules", adminToken,
		fmt.Sprintf(`{"name":"Too Fast DryRun","jobKind":"runbook_dry_run","cronExpr":"* * * * *","timezone":"UTC","scopeEnvironmentId":%d,"configJson":{"runbookId":%d}}`, nonProdEnvID, rbDetail.Runbook.ID))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 cadence floor violation on runbook_dry_run * * * * *, got %d body=%s", rec.Code, rec.Body.String())
	}

	rec = doBearerWithBody(t, router, http.MethodPost, "/ops/schedules", adminToken,
		fmt.Sprintf(`{"name":"SOP Preflight DryRun","jobKind":"runbook_dry_run","cronExpr":"*/10 * * * *","timezone":"UTC","scopeEnvironmentId":%d,"configJson":{"runbookId":%d}}`, nonProdEnvID, rbDetail.Runbook.ID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create runbook_dry_run schedule failed: %d body=%s", rec.Code, rec.Body.String())
	}
	var job model.ScheduledJob
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode job: %v", err)
	}

	// Trigger & run via BuiltinScheduler.
	rec = doBearer(t, router, http.MethodPost, fmt.Sprintf("/ops/schedules/%d/trigger", job.ID), adminToken)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("trigger runbook_dry_run failed: %d body=%s", rec.Code, rec.Body.String())
	}

	schedRepo := mysql.NewScheduledJobRepository(db)
	runbookRepo := mysql.NewRunbookRepository(db)
	runbookTargetRepo := mysql.NewRunbookTargetRepository(db)
	govWindowRepo := mysql.NewGovernanceWindowRepository(db)
	incidentRepo := mysql.NewIncidentRepository(db)
	blastSvc := service.NewBlastRadiusService(mysql.NewBlastRadiusRepository(db, mysql.NewRelationRepository(db)), nil)
	rbSvc := service.NewRunbookService(runbookRepo, runbookTargetRepo, govWindowRepo, incidentRepo, blastSvc, nil)

	executors := service.NewSchedulerExecutors(service.SchedulerExecutorsOptions{
		ScopeResolver: schedRepo,
		RunbookSvc:    rbSvc,
	})
	sched := service.NewBuiltinScheduler(schedRepo, executors, service.BuiltinSchedulerOptions{ReplicaID: "dryrun-replica"})
	n, err := sched.ProcessOnce(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("ProcessOnce = (%d, %v), want (1, nil)", n, err)
	}

	// Verify run succeeded AND zero runbook_executions rows were written!
	var execCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM runbook_executions`).Scan(&execCount); err != nil {
		t.Fatalf("count runbook_executions: %v", err)
	}
	if execCount != 0 {
		t.Fatalf("runbook_dry_run MUST NOT write runbook_executions, found %d", execCount)
	}
	var runStatus, summaryJSON string
	if err := db.QueryRow(`SELECT status, summary_json FROM ops_scheduled_job_runs WHERE job_id = ?`, job.ID).Scan(&runStatus, &summaryJSON); err != nil {
		t.Fatalf("read dry-run job run: %v", err)
	}
	var parsedSummary struct {
		Valid          bool   `json:"valid"`
		RunbookID      uint64 `json:"runbookId"`
		RunbookVersion uint32 `json:"runbookVersion"`
	}
	if err := json.Unmarshal([]byte(summaryJSON), &parsedSummary); err != nil || runStatus != model.ScheduledJobRunStatusSucceeded || !parsedSummary.Valid || parsedSummary.RunbookID != rbDetail.Runbook.ID {
		t.Fatalf("unexpected dry-run result: status=%q summary=%s err=%v", runStatus, summaryJSON, err)
	}

	// Verify atomic audit events recorded for create + trigger.
	var auditCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type IN ('scheduled_job.created','scheduled_job.triggered')`).Scan(&auditCount); err != nil {
		t.Fatalf("count schedule audit events: %v", err)
	}
	if auditCount != 2 {
		t.Fatalf("expected 2 atomic audit events (created + triggered), got %d", auditCount)
	}
}
