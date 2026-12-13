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
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
	"github.com/fan/controlhub/internal/serverboot"
)

type ephemeralTLSBundle struct {
	dir     string
	caPath  string
	srvCert string
	srvKey  string
	tlsName string
}

func generateEphemeralMySQLTLS(t *testing.T, tlsConfigName string) ephemeralTLSBundle {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod tls dir: %v", err)
	}

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ca key: %v", err)
	}
	now := time.Now().UTC()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ControlHub Test MySQL CA"},
		NotBefore:             now.Add(-1 * time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create ca cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate server key: %v", err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    now.Add(-1 * time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caTmpl, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create server cert: %v", err)
	}
	srvCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER})
	srvKeyDER, err := x509.MarshalECPrivateKey(srvKey)
	if err != nil {
		t.Fatalf("marshal server key: %v", err)
	}
	srvKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: srvKeyDER})

	caPath := filepath.Join(dir, "ca.pem")
	certPath := filepath.Join(dir, "server-cert.pem")
	keyPath := filepath.Join(dir, "server-key.pem")
	for _, f := range []struct {
		p string
		b []byte
	}{
		{caPath, caPEM},
		{certPath, srvCertPEM},
		{keyPath, srvKeyPEM},
	} {
		if err := os.WriteFile(f.p, f.b, 0o644); err != nil {
			t.Fatalf("write %s: %v", f.p, err)
		}
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("failed to parse generated CA cert")
	}
	if err := mysqldriver.RegisterTLSConfig(tlsConfigName, &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}); err != nil {
		t.Fatalf("RegisterTLSConfig: %v", err)
	}
	t.Cleanup(func() { mysqldriver.DeregisterTLSConfig(tlsConfigName) })

	return ephemeralTLSBundle{
		dir:     dir,
		caPath:  caPath,
		srvCert: certPath,
		srvKey:  keyPath,
		tlsName: tlsConfigName,
	}
}

func holdLiveInnoDBLockWait(
	t *testing.T,
	rootDB *sql.DB,
	schema string,
	waitTableQuery string,
	holdDuration time.Duration,
) (connAID, connBID uint64, cleanup func()) {
	t.Helper()
	ctx := context.Background()

	mustExec(t, rootDB, fmt.Sprintf(`CREATE DATABASE IF NOT EXISTS %s`, schema))
	mustExec(t, rootDB, fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s.lock_age_demo (
			id BIGINT UNSIGNED NOT NULL PRIMARY KEY,
			val VARCHAR(64) NOT NULL
		) ENGINE=InnoDB
	`, schema))
	mustExec(t, rootDB, fmt.Sprintf(`REPLACE INTO %s.lock_age_demo (id, val) VALUES (1, 'v0')`, schema))

	connA, err := rootDB.Conn(ctx)
	if err != nil {
		t.Fatalf("open connA: %v", err)
	}
	connB, err := rootDB.Conn(ctx)
	if err != nil {
		_ = connA.Close()
		t.Fatalf("open connB: %v", err)
	}
	if err := connA.QueryRowContext(ctx, `SELECT CONNECTION_ID()`).Scan(&connAID); err != nil {
		t.Fatalf("connA id: %v", err)
	}
	if err := connB.QueryRowContext(ctx, `SELECT CONNECTION_ID()`).Scan(&connBID); err != nil {
		t.Fatalf("connB id: %v", err)
	}
	if _, err := connB.ExecContext(ctx, `SET SESSION innodb_lock_wait_timeout = 30`); err != nil {
		t.Fatalf("set lock wait timeout: %v", err)
	}

	txA, err := connA.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin txA: %v", err)
	}
	var gotID uint64
	if err := txA.QueryRowContext(ctx, fmt.Sprintf(`SELECT id FROM %s.lock_age_demo WHERE id = 1 FOR UPDATE`, schema)).Scan(&gotID); err != nil {
		t.Fatalf("txA lock row: %v", err)
	}

	waiterCtx, cancelWaiter := context.WithCancel(ctx)
	waiterDone := make(chan struct{})
	go func() {
		defer close(waiterDone)
		txB, txErr := connB.BeginTx(waiterCtx, nil)
		if txErr != nil {
			return
		}
		_, _ = txB.ExecContext(waiterCtx, fmt.Sprintf(`UPDATE %s.lock_age_demo SET val = 'v1' WHERE id = 1`, schema))
		_ = txB.Rollback()
	}()

	ready := false
	for i := 0; i < 50; i++ {
		var cnt int
		if err := rootDB.QueryRowContext(ctx, waitTableQuery).Scan(&cnt); err == nil && cnt > 0 {
			ready = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		_ = txA.Rollback()
		cancelWaiter()
		<-waiterDone
		_ = connA.Close()
		_ = connB.Close()
		t.Fatalf("timed out waiting for lock wait (%s)", waitTableQuery)
	}

	// Let both transaction age and wait duration accumulate well above 1 second
	// so any +08:00 UTC offset bug would collapse wait/age to 0 or jump to +28800s.
	time.Sleep(holdDuration)

	return connAID, connBID, func() {
		_ = txA.Rollback()
		cancelWaiter()
		<-waiterDone
		_ = connA.Close()
		_ = connB.Close()
	}
}

func assertLockWaitEdgeAndAgeInBounds(
	t *testing.T,
	label string,
	ov dbdiag.OverviewResult,
	blockerID, waiterID uint64,
) {
	t.Helper()
	if ov.Locks.Status != model.DBDiagCapAvailable {
		t.Fatalf("%s: locks status = %q, want available", label, ov.Locks.Status)
	}
	if ov.Locks.BlockedSessions == nil || *ov.Locks.BlockedSessions < 1 {
		t.Fatalf("%s: expected blockedSessions >= 1, got %+v", label, ov.Locks)
	}
	if ov.Locks.RootBlockerCount == nil || *ov.Locks.RootBlockerCount < 1 {
		t.Fatalf("%s: expected rootBlockerCount >= 1, got %+v", label, ov.Locks)
	}
	found := false
	for _, e := range ov.Locks.BlockingWaits {
		if e.BlockerSessionID == strconv.FormatUint(blockerID, 10) && e.WaiterSessionID == strconv.FormatUint(waiterID, 10) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("%s: expected edge blocker=%d -> waiter=%d in %+v", label, blockerID, waiterID, ov.Locks.BlockingWaits)
	}
	// Hold duration is ~2.2s: valid ages must be strictly positive (>= 1s / >= 1000ms)
	// and strictly below 30s (never collapsed to 0 and never shifted by timezone offset).
	if ov.Locks.MaxTrxAgeSec == nil || *ov.Locks.MaxTrxAgeSec < 1 || *ov.Locks.MaxTrxAgeSec > 30 {
		t.Fatalf("%s: MaxTrxAgeSec = %v, want within [1, 30] (non-UTC clock accuracy)", label, ov.Locks.MaxTrxAgeSec)
	}
	if ov.Locks.MaxLockWaitMs == nil || *ov.Locks.MaxLockWaitMs < 1000 || *ov.Locks.MaxLockWaitMs > 30000 {
		t.Fatalf("%s: MaxLockWaitMs = %v, want within [1000, 30000] (non-UTC clock accuracy)", label, ov.Locks.MaxLockWaitMs)
	}
}

func TestV180Wave1_MySQL84_NonUTC_TLS_And_LockAgeAccuracy(t *testing.T) {
	ctx := context.Background()
	tlsBundle := generateEphemeralMySQLTLS(t, "v180_mysql84_verified_ca")

	// Start target-only MySQL 8.4 container running on non-UTC TZ=Asia/Shanghai (+08:00)
	// with real mounted TLS certificates.
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "mysql:8.4",
			ExposedPorts: []string{"3306/tcp"},
			Env: map[string]string{
				"MYSQL_ROOT_PASSWORD": "test",
				"TZ":                  "Asia/Shanghai",
			},
			Cmd: []string{
				"--ssl-ca=/etc/mysql-test-tls/ca.pem",
				"--ssl-cert=/etc/mysql-test-tls/server-cert.pem",
				"--ssl-key=/etc/mysql-test-tls/server-key.pem",
			},
			Files: []testcontainers.ContainerFile{
				{HostFilePath: tlsBundle.caPath, ContainerFilePath: "/etc/mysql-test-tls/ca.pem", FileMode: 0o644},
				{HostFilePath: tlsBundle.srvCert, ContainerFilePath: "/etc/mysql-test-tls/server-cert.pem", FileMode: 0o644},
				{HostFilePath: tlsBundle.srvKey, ContainerFilePath: "/etc/mysql-test-tls/server-key.pem", FileMode: 0o644},
			},
			WaitingFor: wait.ForLog("port: 3306  MySQL Community Server - GPL").
				WithOccurrence(1).
				WithStartupTimeout(120 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start mysql:8.4 target container: %v", err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })

	host, err := c.Host(ctx)
	if err != nil {
		t.Fatalf("mysql:8.4 host: %v", err)
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	mappedPort, err := c.MappedPort(ctx, "3306")
	if err != nil {
		t.Fatalf("mysql:8.4 port: %v", err)
	}
	portNum, err := strconv.Atoi(mappedPort.Port())
	if err != nil {
		t.Fatalf("parse mysql:8.4 port: %v", err)
	}

	rootDSN := fmt.Sprintf("root:test@tcp(%s:%d)/?parseTime=true&tls=%s", host, portNum, tlsBundle.tlsName)
	rootDB, err := sql.Open("mysql", rootDSN)
	if err != nil {
		t.Fatalf("open mysql:8.4 root db: %v", err)
	}
	defer rootDB.Close()
	if err := rootDB.PingContext(ctx); err != nil {
		t.Fatalf("ping mysql:8.4 over verified TLS: %v", err)
	}

	// Verify host OS timezone is non-UTC (CST/+08:00), AND intentionally set
	// @@global.time_zone = '+00:00' to prove session time_zone='SYSTEM' pinning
	// still keeps InnoDB trx_started/trx_wait_started calculations exact!
	var sysTZ string
	if err := rootDB.QueryRowContext(ctx, `SELECT @@system_time_zone`).Scan(&sysTZ); err != nil {
		t.Fatalf("read @@system_time_zone: %v", err)
	}
	if strings.EqualFold(sysTZ, "UTC") {
		t.Fatalf("expected non-UTC @@system_time_zone for Asia/Shanghai container, got %q", sysTZ)
	}
	mustExec(t, rootDB, `SET GLOBAL time_zone = '+00:00'`)

	// Provision least-privilege diagnostic_ro and overprivileged users.
	mustExec(t, rootDB, `CREATE USER 'diag84_ro'@'%' IDENTIFIED BY 'diag84-pass'`)
	mustExec(t, rootDB, `GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'diag84_ro'@'%'`)
	mustExec(t, rootDB, `GRANT SELECT ON performance_schema.* TO 'diag84_ro'@'%'`)

	mustExec(t, rootDB, `CREATE USER 'diag84_over'@'%' IDENTIFIED BY 'diag84-over-pass'`)
	mustExec(t, rootDB, `GRANT PROCESS, REPLICATION CLIENT, INSERT, DROP ON *.* TO 'diag84_over'@'%'`)
	mustExec(t, rootDB, `GRANT SELECT ON performance_schema.* TO 'diag84_over'@'%'`)

	roTLSDSN := fmt.Sprintf("diag84_ro:diag84-pass@tcp(%s:%d)/?tls=%s", host, portNum, tlsBundle.tlsName)
	overTLSDSN := fmt.Sprintf("diag84_over:diag84-over-pass@tcp(%s:%d)/?tls=%s", host, portNum, tlsBundle.tlsName)

	// 1. Verify production SSRF unconditionally blocks loopback even when AllowLoopback is configured,
	//    and verify real verified-TLS MySQL 8.4 production probes (rejecting weak TLS, rejecting
	//    overprivileged accounts with ErrCredentialOverprivileged, and succeeding for least-privilege).
	cpDB := setupIsolatedV160DB(t, "ch_v180_mysql84_prod_tls")
	adminEmail := "v180-tls-admin@example.com"
	_ = insertAuthzTestUser(t, cpDB, adminEmail, "admin")
	prodDeps, prodParts := serverboot.Build(cpDB, config.Config{
		JWTSecret: authzIntegrationSecret,
		DBDiagnostics: config.DBDiagnosticsConfig{
			IsProduction:  true,
			AllowPrivate:  true,
			AllowLoopback: true, // intentionally ignored in production mode!
		},
	})
	defer prodParts.Close()
	prodRouter := api.NewRouter(prodDeps)
	adminToken := mustLogin(t, prodRouter, adminEmail, "secret123")
	loopbackBlocked := doWave2JSON(t, prodRouter, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "mysql84-prod-loopback", "engine": "mysql", "credentialKind": "diagnostic_ro", "dsn": roTLSDSN,
	})
	if loopbackBlocked.Code != http.StatusBadRequest || !strings.Contains(loopbackBlocked.Body.String(), "SSRF") {
		t.Fatalf("production mode must unconditionally block loopback via SSRF: got %d %s", loopbackBlocked.Code, loopbackBlocked.Body.String())
	}

	// Real verified TLS + IsProduction=true collector probes against live MySQL 8.4:
	col := dbdiag.NewMySQLCollector()
	prodPolicy := dbdiag.DSNPolicy{
		IsProduction: true,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
	}
	for _, weakSuffix := range []string{"", "?tls=false", "?tls=skip-verify", "?tls=preferred"} {
		weakDSN := fmt.Sprintf("diag84_ro:diag84-pass@tcp(%s:%d)/%s", host, portNum, weakSuffix)
		if _, err := col.ProbeCredential(ctx, weakDSN, model.DBDiagCredKindDiagnosticRO, prodPolicy); !errors.Is(err, dbdiag.ErrDSNTLSRequired) {
			t.Fatalf("prod ProbeCredential(%q) = %v, want ErrDSNTLSRequired", weakSuffix, err)
		}
	}
	overProbe, overErr := col.ProbeCredential(ctx, overTLSDSN, model.DBDiagCredKindDiagnosticRO, prodPolicy)
	if !errors.Is(overErr, dbdiag.ErrCredentialOverprivileged) || !overProbe.Overprivileged {
		t.Fatalf("prod verified-TLS overprivileged probe = (%+v, %v), want ErrCredentialOverprivileged", overProbe, overErr)
	}
	roProbe, roErr := col.ProbeCredential(ctx, roTLSDSN, model.DBDiagCredKindDiagnosticRO, prodPolicy)
	if roErr != nil {
		t.Fatalf("prod verified-TLS least-privilege probe failed: %v", roErr)
	}
	if roProbe.Server.Flavor != model.DBDiagFlavorMySQL84 || roProbe.Overprivileged ||
		roProbe.Capabilities.Sessions != model.DBDiagCapAvailable ||
		roProbe.Capabilities.Locks != model.DBDiagCapAvailable ||
		roProbe.Capabilities.Replication != model.DBDiagCapAvailable {
		t.Fatalf("unexpected MySQL 8.4 prod TLS probe result: %+v", roProbe)
	}

	// Also verify end-to-end HTTP credential test over REAL verified TLS in nonprod serverboot!
	httpDeps, httpParts := serverboot.Build(cpDB, config.Config{
		JWTSecret: authzIntegrationSecret,
		DBDiagnostics: config.DBDiagnosticsConfig{
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
		},
	})
	defer httpParts.Close()
	httpRouter := api.NewRouter(httpDeps)
	createRO := doWave2JSON(t, httpRouter, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "mysql84-tls-ro", "engine": "mysql", "credentialKind": "diagnostic_ro", "dsn": roTLSDSN,
	})
	if createRO.Code != http.StatusCreated {
		t.Fatalf("create TLS ro cred = %d %s", createRO.Code, createRO.Body.String())
	}
	var roCred model.DBDiagCredential
	_ = json.Unmarshal(createRO.Body.Bytes(), &roCred)
	testRO := doWave2JSON(t, httpRouter, http.MethodPost, fmt.Sprintf("/admin/db-diagnostic-credentials/%d/test", roCred.ID), adminToken, map[string]any{})
	if testRO.Code != http.StatusOK {
		t.Fatalf("HTTP verified-TLS test ro cred = %d %s", testRO.Code, testRO.Body.String())
	}
	var roTestRes model.DBDiagCredentialTestResult
	_ = json.Unmarshal(testRO.Body.Bytes(), &roTestRes)
	if roTestRes.Flavor != model.DBDiagFlavorMySQL84 || !roTestRes.Reachable || roTestRes.Overprivileged {
		t.Fatalf("unexpected HTTP verified-TLS MySQL 8.4 test result: %+v", roTestRes)
	}

	// 2. Compare lock-wait age accuracy on non-UTC MySQL 8.4 (TZ=Asia/Shanghai + global TZ=+00:00)
	//    against UTC MySQL 8.0 (globalEnv).

	b84, w84, release84 := holdLiveInnoDBLockWait(t, rootDB, "diag84_tz_test", `SELECT COUNT(*) FROM performance_schema.data_lock_waits`, 2200*time.Millisecond)
	ov84, err := col.CollectOverview(ctx, roTLSDSN, prodPolicy, dbdiag.TargetPin{Host: host, Port: portNum}, model.DefaultDBDiagThresholds())
	release84()
	if err != nil {
		t.Fatalf("CollectOverview MySQL 8.4 non-UTC: %v", err)
	}
	if ov84.Server.Flavor != model.DBDiagFlavorMySQL84 {
		t.Fatalf("MySQL 8.4 flavor = %q, want mysql_84", ov84.Server.Flavor)
	}
	assertLockWaitEdgeAndAgeInBounds(t, "MySQL 8.4 (TZ=Asia/Shanghai, global=+00:00)", ov84, b84, w84)

	// Same fixture on UTC MySQL 8.0 target for UTC vs non-UTC parity!
	utcDB := setupTestDB(t)
	mustExec(t, utcDB, `DROP USER IF EXISTS 'diag80_tz_ro'@'%'`)
	mustExec(t, utcDB, `CREATE USER 'diag80_tz_ro'@'%' IDENTIFIED BY 'diag80-pass'`)
	t.Cleanup(func() { _, _ = utcDB.Exec(`DROP USER IF EXISTS 'diag80_tz_ro'@'%'`) })
	mustExec(t, utcDB, `GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'diag80_tz_ro'@'%'`)
	mustExec(t, utcDB, `GRANT SELECT ON performance_schema.* TO 'diag80_tz_ro'@'%'`)

	utcCfg, _ := mysqldriver.ParseDSN(globalEnv.dsn)
	utcHost, utcPortStr, _ := net.SplitHostPort(utcCfg.Addr)
	utcPort, _ := strconv.Atoi(utcPortStr)
	roUTCDSN := fmt.Sprintf("diag80_tz_ro:diag80-pass@tcp(%s:%d)/", utcHost, utcPort)

	b80, w80, release80 := holdLiveInnoDBLockWait(t, utcDB, "diag80_tz_test", `SELECT COUNT(*) FROM performance_schema.data_lock_waits`, 2200*time.Millisecond)
	t.Cleanup(func() { dropDatabase(t, utcDB, "diag80_tz_test") })
	ov80, err := col.CollectOverview(ctx, roUTCDSN, dbdiag.DSNPolicy{
		IsProduction: false,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
	}, dbdiag.TargetPin{Host: utcHost, Port: utcPort}, model.DefaultDBDiagThresholds())
	release80()
	if err != nil {
		t.Fatalf("CollectOverview MySQL 8.0 UTC: %v", err)
	}
	assertLockWaitEdgeAndAgeInBounds(t, "MySQL 8.0 (UTC)", ov80, b80, w80)
}

func TestV180Wave1_MariaDB114_LiveTarget_LegacyLocks_And_NumericMetrics(t *testing.T) {
	ctx := context.Background()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "mariadb:11.4",
			ExposedPorts: []string{"3306/tcp"},
			Env: map[string]string{
				"MARIADB_ROOT_PASSWORD": "test",
				"TZ":                    "Asia/Shanghai",
			},
			WaitingFor: wait.ForLog("ready for connections").
				WithOccurrence(2).
				WithStartupTimeout(120 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start mariadb:11.4 target container: %v", err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })

	host, err := c.Host(ctx)
	if err != nil {
		t.Fatalf("mariadb:11.4 host: %v", err)
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	mappedPort, err := c.MappedPort(ctx, "3306")
	if err != nil {
		t.Fatalf("mariadb:11.4 port: %v", err)
	}
	portNum, err := strconv.Atoi(mappedPort.Port())
	if err != nil {
		t.Fatalf("parse mysql:8.4 port: %v", err)
	}

	rootDB, err := sql.Open("mysql", fmt.Sprintf("root:test@tcp(%s:%d)/?parseTime=true", host, portNum))
	if err != nil {
		t.Fatalf("open mariadb root db: %v", err)
	}
	defer rootDB.Close()
	if err := rootDB.PingContext(ctx); err != nil {
		t.Fatalf("ping mariadb: %v", err)
	}

	mustExec(t, rootDB, `CREATE USER 'diag_maria'@'%' IDENTIFIED BY 'maria-pass'`)
	mustExec(t, rootDB, `GRANT PROCESS, REPLICA MONITOR ON *.* TO 'diag_maria'@'%'`)
	mustExec(t, rootDB, `GRANT SELECT ON performance_schema.* TO 'diag_maria'@'%'`)

	roDSN := fmt.Sprintf("diag_maria:maria-pass@tcp(%s:%d)/", host, portNum)
	col := dbdiag.NewMySQLCollector()
	policy := dbdiag.DSNPolicy{
		IsProduction: false,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
	}

	// Ensure lock_deadlocks starts disabled, verify MariaDB numeric ENABLED=0 reports disabled honestly.
	mustExec(t, rootDB, `SET GLOBAL innodb_monitor_disable = 'lock_deadlocks'`)
	probeDisabled, err := col.ProbeCredential(ctx, roDSN, model.DBDiagCredKindDiagnosticRO, policy)
	if err != nil {
		t.Fatalf("MariaDB ProbeCredential (disabled deadlocks): %v", err)
	}
	if probeDisabled.Server.Flavor != model.DBDiagFlavorMariaDB || probeDisabled.Overprivileged {
		t.Fatalf("unexpected MariaDB probe: %+v", probeDisabled)
	}
	if probeDisabled.Capabilities.Sessions != model.DBDiagCapAvailable ||
		probeDisabled.Capabilities.Locks != model.DBDiagCapAvailable ||
		probeDisabled.Capabilities.Replication != model.DBDiagCapAvailable ||
		probeDisabled.Capabilities.Deadlocks != model.DBDiagCapDisabled {
		t.Fatalf("unexpected MariaDB capabilities (disabled deadlocks): %+v", probeDisabled.Capabilities)
	}

	// Enable lock_deadlocks and verify MariaDB numeric ENABLED=1 reports available + live legacy INNODB_LOCK_WAITS!
	mustExec(t, rootDB, `SET GLOBAL innodb_monitor_enable = 'lock_deadlocks'`)
	bID, wID, release := holdLiveInnoDBLockWait(t, rootDB, "diag_maria_lock", `SELECT COUNT(*) FROM information_schema.INNODB_LOCK_WAITS`, 2200*time.Millisecond)
	ov, err := col.CollectOverview(ctx, roDSN, policy, dbdiag.TargetPin{Host: host, Port: portNum}, model.DefaultDBDiagThresholds())
	release()
	if err != nil {
		t.Fatalf("MariaDB CollectOverview: %v", err)
	}
	if ov.Server.Flavor != model.DBDiagFlavorMariaDB {
		t.Fatalf("MariaDB flavor = %q, want mariadb", ov.Server.Flavor)
	}
	if ov.Deadlocks.Status != model.DBDiagCapAvailable || !ov.Deadlocks.MetricEnabled || ov.Deadlocks.TotalCount == nil || ov.Deadlocks.MeasuredAt == nil {
		t.Fatalf("MariaDB enabled lock_deadlocks must report available with non-nil count and target MeasuredAt, got %+v", ov.Deadlocks)
	}
	if ov.Replication.Status != model.DBDiagCapAvailable || ov.Replication.Role != model.DBDiagRoleStandalone {
		t.Fatalf("MariaDB SHOW ALL REPLICAS STATUS unexpected: %+v", ov.Replication)
	}
	assertLockWaitEdgeAndAgeInBounds(t, "MariaDB 11.4 (TZ=Asia/Shanghai)", ov, bID, wID)
}

func TestV180Wave1_MySQL57_LiveTarget_LegacyLocks_And_SlaveStatus(t *testing.T) {
	ctx := context.Background()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:         "mysql:5.7",
			ImagePlatform: "linux/amd64",
			ExposedPorts:  []string{"3306/tcp"},
			Env: map[string]string{
				"MYSQL_ROOT_PASSWORD": "test",
				"TZ":                  "Asia/Shanghai",
			},
			WaitingFor: wait.ForLog("port: 3306  MySQL Community Server (GPL)").
				WithOccurrence(1).
				WithStartupTimeout(120 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start mysql:5.7 target container: %v", err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })

	host, err := c.Host(ctx)
	if err != nil {
		t.Fatalf("mysql:5.7 host: %v", err)
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	mappedPort, err := c.MappedPort(ctx, "3306")
	if err != nil {
		t.Fatalf("mysql:5.7 port: %v", err)
	}
	portNum, err := strconv.Atoi(mappedPort.Port())
	if err != nil {
		t.Fatalf("parse mysql:8.4 port: %v", err)
	}

	rootDB, err := sql.Open("mysql", fmt.Sprintf("root:test@tcp(%s:%d)/?parseTime=true", host, portNum))
	if err != nil {
		t.Fatalf("open mysql:5.7 root db: %v", err)
	}
	defer rootDB.Close()
	if err := rootDB.PingContext(ctx); err != nil {
		t.Fatalf("ping mysql:5.7: %v", err)
	}

	mustExec(t, rootDB, `CREATE USER 'diag57_ro'@'%' IDENTIFIED BY 'diag57-pass'`)
	mustExec(t, rootDB, `GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'diag57_ro'@'%'`)
	mustExec(t, rootDB, `GRANT SELECT ON performance_schema.* TO 'diag57_ro'@'%'`)

	roDSN := fmt.Sprintf("diag57_ro:diag57-pass@tcp(%s:%d)/", host, portNum)
	col := dbdiag.NewMySQLCollector()
	policy := dbdiag.DSNPolicy{
		IsProduction: false,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
	}

	// Verify 5.7 least-privilege probe and legacy INNODB_LOCK_WAITS + SHOW SLAVE STATUS + 5.7 GR projection.
	mustExec(t, rootDB, `SET GLOBAL innodb_monitor_enable = 'lock_deadlocks'`)
	probe, err := col.ProbeCredential(ctx, roDSN, model.DBDiagCredKindDiagnosticRO, policy)
	if err != nil {
		t.Fatalf("MySQL 5.7 ProbeCredential: %v", err)
	}
	if probe.Server.Flavor != model.DBDiagFlavorMySQL57 || probe.Overprivileged {
		t.Fatalf("unexpected MySQL 5.7 probe: %+v", probe)
	}
	if probe.Capabilities.Sessions != model.DBDiagCapAvailable ||
		probe.Capabilities.Locks != model.DBDiagCapAvailable ||
		probe.Capabilities.Replication != model.DBDiagCapAvailable ||
		probe.Capabilities.Deadlocks != model.DBDiagCapAvailable {
		t.Fatalf("unexpected MySQL 5.7 capabilities: %+v", probe.Capabilities)
	}

	bID, wID, release := holdLiveInnoDBLockWait(t, rootDB, "diag57_lock", `SELECT COUNT(*) FROM information_schema.INNODB_LOCK_WAITS`, 2200*time.Millisecond)
	ov, err := col.CollectOverview(ctx, roDSN, policy, dbdiag.TargetPin{Host: host, Port: portNum}, model.DefaultDBDiagThresholds())
	release()
	if err != nil {
		t.Fatalf("MySQL 5.7 CollectOverview: %v", err)
	}
	if ov.Server.Flavor != model.DBDiagFlavorMySQL57 {
		t.Fatalf("MySQL 5.7 flavor = %q, want mysql_57", ov.Server.Flavor)
	}
	if ov.Replication.Status != model.DBDiagCapAvailable || ov.Replication.Role != model.DBDiagRoleStandalone {
		t.Fatalf("MySQL 5.7 SHOW SLAVE STATUS unexpected: %+v", ov.Replication)
	}
	if ov.Deadlocks.Status != model.DBDiagCapAvailable || !ov.Deadlocks.MetricEnabled || ov.Deadlocks.TotalCount == nil || ov.Deadlocks.MeasuredAt == nil {
		t.Fatalf("MySQL 5.7 deadlocks must report available with non-nil count and target MeasuredAt, got %+v", ov.Deadlocks)
	}
	assertLockWaitEdgeAndAgeInBounds(t, "MySQL 5.7 (TZ=Asia/Shanghai)", ov, bID, wID)

	// Confirm error sentinel usage in case MySQL 5.7 rejects missing PROCESS on a weak account.
	mustExec(t, rootDB, `CREATE USER 'diag57_weak'@'%' IDENTIFIED BY 'weak57-pass'`)
	weakDSN := fmt.Sprintf("diag57_weak:weak57-pass@tcp(%s:%d)/", host, portNum)
	weakProbe, err := col.ProbeCredential(ctx, weakDSN, model.DBDiagCredKindDiagnosticRO, policy)
	if err != nil && !errors.Is(err, dbdiag.ErrTargetUnreachable) {
		t.Fatalf("MySQL 5.7 weak ProbeCredential unexpected err: %v", err)
	}
	if weakProbe.Capabilities.Sessions != model.DBDiagCapDenied || weakProbe.Capabilities.Locks != model.DBDiagCapDenied {
		t.Fatalf("MySQL 5.7 weak user without PROCESS must report sessions=denied, locks=denied, got %+v", weakProbe.Capabilities)
	}
}
