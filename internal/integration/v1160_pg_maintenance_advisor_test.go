//go:build integration

package integration

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	pgc "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
)

type ephemeralPGTLSBundle struct {
	caPath   string
	certPath string
	keyPath  string
}

func generateEphemeralPGTLS(t *testing.T) ephemeralPGTLSBundle {
	t.Helper()
	dir := t.TempDir()
	now := time.Now().UTC()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate pg ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ControlHub Test PG CA"},
		NotBefore:             now.Add(-1 * time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create pg ca cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate pg server key: %v", err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    now.Add(-1 * time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost", "host.docker.internal"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caTmpl, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create pg server cert: %v", err)
	}
	srvCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER})
	srvKeyDER, err := x509.MarshalECPrivateKey(srvKey)
	if err != nil {
		t.Fatalf("marshal pg server key: %v", err)
	}
	srvKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: srvKeyDER})

	caPath := filepath.Join(dir, "ca.crt")
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")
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
	return ephemeralPGTLSBundle{
		caPath:   caPath,
		certPath: certPath,
		keyPath:  keyPath,
	}
}

func TestV1160_PostgreSQLMaintenanceAdvisor_LivePGAndSecurityGates(t *testing.T) {
	ctx := context.Background()
	startCtx, startCancel := context.WithTimeout(ctx, 3*time.Minute)
	defer startCancel()

	pgTLS := generateEphemeralPGTLS(t)
	enableSSLScript := `#!/bin/sh
set -eu
cp /tmp/pgtls/server.crt "$PGDATA/server.crt"
cp /tmp/pgtls/server.key "$PGDATA/server.key"
chmod 600 "$PGDATA/server.key"
chmod 644 "$PGDATA/server.crt"
{
  echo "ssl = on"
  echo "ssl_cert_file = 'server.crt'"
  echo "ssl_key_file = 'server.key'"
} >> "$PGDATA/postgresql.conf"
`

	// Spin up real disposable PostgreSQL 16 container with verified TLS enabled
	// (while still accepting non-TLS staging connections so both plaintext rejection
	// and verified-TLS production enforcement are verified live).
	container, err := pgc.Run(startCtx, "postgres:16-alpine",
		pgc.WithDatabase("advisorpg"),
		pgc.WithUsername("pgadmin"),
		pgc.WithPassword("pgadmin_secret_123"),
		testcontainers.WithFiles(
			testcontainers.ContainerFile{
				HostFilePath:      pgTLS.certPath,
				ContainerFilePath: "/tmp/pgtls/server.crt",
				FileMode:          0o644,
			},
			testcontainers.ContainerFile{
				HostFilePath:      pgTLS.keyPath,
				ContainerFilePath: "/tmp/pgtls/server.key",
				FileMode:          0o644,
			},
			testcontainers.ContainerFile{
				Reader:            strings.NewReader(enableSSLScript),
				ContainerFilePath: "/docker-entrypoint-initdb.d/00-enable-ssl.sh",
				FileMode:          0o755,
			},
		),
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

	pgAdminDSN := fmt.Sprintf("postgres://pgadmin:pgadmin_secret_123@%s:%d/advisorpg?sslmode=disable", pgHost, pgPort)
	pgAdminConn, err := pgx.Connect(ctx, pgAdminDSN)
	if err != nil {
		t.Fatalf("connect pg admin: %v", err)
	}
	defer func() { _ = pgAdminConn.Close(ctx) }()

	// Provision strict least-privilege diagnostic_ro role (zero user-table SELECT privileges)
	// plus realistic tables/indexes covering bloat, unused indexes (excluding PK/unique/constraints,
	// actively scanned indexes, and attached partition leaf indexes), user schemas whose names
	// resemble pg_temp (pgxtempest), genuine pg_temp objects, and sequential-scan hotspots.
	setupSQL := []string{
		`CREATE ROLE diag_ro LOGIN PASSWORD 'diag_ro_secret_v116' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS`,
		`GRANT pg_read_all_stats TO diag_ro`,
		`REVOKE CREATE ON SCHEMA public FROM PUBLIC`,

		// 1. Critical bloated table with PK, UNIQUE index, UNIQUE constraint, one actively used
		// non-unique index (lookup_key), and one truly unused non-unique index (legacy).
		`CREATE TABLE public.bloated_orders (
			id BIGINT PRIMARY KEY,
			order_code TEXT NOT NULL,
			ref_code TEXT NOT NULL,
			lookup_key INT NOT NULL,
			status TEXT NOT NULL,
			payload TEXT NOT NULL,
			CONSTRAINT uq_bloated_orders_ref UNIQUE (ref_code)
		) WITH (autovacuum_enabled = false)`,
		`CREATE UNIQUE INDEX idx_bloated_orders_code_uk ON public.bloated_orders (order_code)`,
		`CREATE INDEX idx_bloated_orders_lookup ON public.bloated_orders (lookup_key)`,
		`CREATE INDEX idx_bloated_orders_legacy ON public.bloated_orders (status, payload)`,
		`INSERT INTO public.bloated_orders (id, order_code, ref_code, lookup_key, status, payload)
		 SELECT g, 'ORD-' || g, 'REF-' || g, g, 'pending', repeat('x', 80)
		 FROM generate_series(1, 25000) AS g`,
		`ANALYZE public.bloated_orders`,
		`DELETE FROM public.bloated_orders WHERE id <= 12000`,
		`REVOKE ALL ON public.bloated_orders FROM PUBLIC`,

		// 2. Sequential-scan hotspot table (>= 10,000 live tuples, > 100 seq scans, 0 idx scans, healthy bloat).
		`CREATE TABLE public.seq_hotspot_events (
			id BIGINT PRIMARY KEY,
			kind TEXT NOT NULL,
			payload TEXT NOT NULL
		) WITH (autovacuum_enabled = false)`,
		`INSERT INTO public.seq_hotspot_events (id, kind, payload)
		 SELECT g, 'evt', 'body-' || g
		 FROM generate_series(1, 12000) AS g`,
		`ANALYZE public.seq_hotspot_events`,
		`REVOKE ALL ON public.seq_hotspot_events FROM PUBLIC`,

		// 3. Large table never vacuumed or analyzed (warning vacuum_analyze).
		`CREATE TABLE public.never_analyzed_ledger (
			id BIGINT PRIMARY KEY,
			note TEXT NOT NULL
		) WITH (autovacuum_enabled = false)`,
		`INSERT INTO public.never_analyzed_ledger (id, note)
		 SELECT g, 'row'
		 FROM generate_series(1, 11000) AS g`,
		`REVOKE ALL ON public.never_analyzed_ledger FROM PUBLIC`,

		// 4. Partitioned table with parent index (attaching leaf index relispartition=true)
		// plus an independent local index on the leaf partition (relispartition=false).
		`CREATE TABLE public.part_events (
			id BIGINT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL,
			tag TEXT NOT NULL
		) PARTITION BY RANGE (created_at)`,
		`CREATE TABLE public.part_events_2026 PARTITION OF public.part_events
			FOR VALUES FROM ('2026-01-01 00:00:00+00') TO ('2027-01-01 00:00:00+00')
			WITH (autovacuum_enabled = false)`,
		`CREATE INDEX idx_part_events_id ON public.part_events (id)`,
		`CREATE INDEX idx_part_events_2026_local_tag ON public.part_events_2026 (tag)`,
		`INSERT INTO public.part_events (id, created_at, tag)
		 SELECT g, '2026-06-01 00:00:00+00'::timestamptz, 'tag-' || g
		 FROM generate_series(1, 2000) AS g`,
		`ANALYZE public.part_events`,
		`REVOKE ALL ON public.part_events, public.part_events_2026 FROM PUBLIC`,

		// 5. Legitimate user schema whose name matches LIKE 'pg_temp%' if '_' were a wildcard.
		`CREATE SCHEMA pgxtempest`,
		`CREATE TABLE pgxtempest.sales (
			id BIGINT PRIMARY KEY,
			note TEXT NOT NULL
		) WITH (autovacuum_enabled = false)`,
		`CREATE INDEX idx_pgxtempest_sales_note ON pgxtempest.sales (note)`,
		`INSERT INTO pgxtempest.sales (id, note)
		 SELECT g, 'sale-' || g
		 FROM generate_series(1, 500) AS g`,
		`ANALYZE pgxtempest.sales`,
		`REVOKE ALL ON pgxtempest.sales FROM PUBLIC`,

		// 6. Genuine temporary table & index in pg_temp_* (stays alive while pgAdminConn is open).
		`CREATE TEMP TABLE temp_advisor_scratch (
			id BIGINT NOT NULL,
			note TEXT NOT NULL
		)`,
		`CREATE INDEX idx_temp_advisor_scratch_note ON temp_advisor_scratch (note)`,
		`INSERT INTO temp_advisor_scratch (id, note)
		 SELECT g, 'tmp-' || g
		 FROM generate_series(1, 500) AS g`,
	}
	for _, stmt := range setupSQL {
		if _, err := pgAdminConn.Exec(ctx, stmt); err != nil {
			t.Fatalf("pg setup %q: %v", stmt, err)
		}
	}

	// Confirm the attached leaf partition index exists with relispartition=true so
	// our negative assertion genuinely exercises the pg_class.relispartition filter.
	var attachedPartIndexName string
	if err := pgAdminConn.QueryRow(ctx, `
		SELECT c.relname
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_index i ON i.indexrelid = c.oid
		JOIN pg_catalog.pg_class t ON t.oid = i.indrelid
		WHERE t.relname = 'part_events_2026' AND c.relispartition = true
		LIMIT 1
	`).Scan(&attachedPartIndexName); err != nil || attachedPartIndexName == "" {
		t.Fatalf("expected attached partition leaf index on part_events_2026: name=%q err=%v", attachedPartIndexName, err)
	}

	// Execute an index scan against idx_bloated_orders_lookup so it is actively used when track_counts=on.
	var matchedID int64
	if err := pgAdminConn.QueryRow(ctx, `SELECT id FROM public.bloated_orders WHERE lookup_key = 15000`).Scan(&matchedID); err != nil || matchedID != 15000 {
		t.Fatalf("index scan on idx_bloated_orders_lookup: id=%d err=%v", matchedID, err)
	}

	// Execute 105 sequential scans on seq_hotspot_events without using primary key index.
	for i := 0; i < 105; i++ {
		var cnt int64
		if err := pgAdminConn.QueryRow(ctx, `SELECT COUNT(*) FROM public.seq_hotspot_events WHERE kind = 'never-matches'`).Scan(&cnt); err != nil {
			t.Fatalf("seq scan #%d: %v", i, err)
		}
	}
	// Force immediate PostgreSQL 16 stats flush so pg_stat_user_tables & pg_stat_user_indexes reflect counts deterministically.
	if _, err := pgAdminConn.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
		t.Fatalf("pg_stat_force_next_flush: %v", err)
	}
	var lookupIdxScans int64
	if err := pgAdminConn.QueryRow(ctx, `SELECT COALESCE(idx_scan, 0) FROM pg_catalog.pg_stat_user_indexes WHERE indexrelname = 'idx_bloated_orders_lookup'`).Scan(&lookupIdxScans); err != nil || lookupIdxScans < 1 {
		t.Fatalf("expected idx_bloated_orders_lookup idx_scan >= 1 with track_counts=on, got %d (err=%v)", lookupIdxScans, err)
	}

	// Verify live PostgreSQL 16 SQL 2-decimal rounded ratio-first ORDER BY on both 31-row cutoff fixtures.
	for _, tc := range []struct {
		name      string
		sql       string
		wantFirst string
		wantRatio string
	}{
		{
			name: "83.33% with 10000 dead beats 30 rows with 10001 dead at 20.41%",
			sql: `
				WITH stats(schemaname, relname, n_live_tup, n_dead_tup, size_bytes) AS (
					SELECT 'public', 'bulk_' || lpad(g::text, 2, '0'), 39000::bigint, 10001::bigint, 1000000::bigint
					FROM generate_series(1, 30) AS g
					UNION ALL
					SELECT 'public', 'extreme_ratio', 2000::bigint, 10000::bigint, 500000::bigint
				)
				SELECT relname,
				       pg_catalog.round((n_dead_tup::numeric * 100) / (n_live_tup::numeric + n_dead_tup::numeric), 2)::text
				FROM stats
				ORDER BY pg_catalog.round((n_dead_tup::numeric * 100) / (n_live_tup::numeric + n_dead_tup::numeric), 2) DESC,
				         n_dead_tup DESC,
				         size_bytes DESC,
				         schemaname COLLATE "C" ASC,
				         relname COLLATE "C" ASC
				LIMIT 1
			`,
			wantFirst: "extreme_ratio",
			wantRatio: "83.33",
		},
		{
			name: "19.9996% rounding to 20.00% beats 30 warnings at 5.00%",
			sql: `
				WITH stats(schemaname, relname, n_live_tup, n_dead_tup, size_bytes) AS (
					SELECT 'public', 'warn_' || lpad(g::text, 2, '0'), 190019::bigint, 10001::bigint, 2000000::bigint
					FROM generate_series(1, 30) AS g
					UNION ALL
					SELECT 'public', 'rounded_critical', 40001::bigint, 10000::bigint, 1000000::bigint
				)
				SELECT relname,
				       pg_catalog.round((n_dead_tup::numeric * 100) / (n_live_tup::numeric + n_dead_tup::numeric), 2)::text
				FROM stats
				ORDER BY pg_catalog.round((n_dead_tup::numeric * 100) / (n_live_tup::numeric + n_dead_tup::numeric), 2) DESC,
				         n_dead_tup DESC,
				         size_bytes DESC,
				         schemaname COLLATE "C" ASC,
				         relname COLLATE "C" ASC
				LIMIT 1
			`,
			wantFirst: "rounded_critical",
			wantRatio: "20.00",
		},
	} {
		var gotName, gotRatio string
		if err := pgAdminConn.QueryRow(ctx, tc.sql).Scan(&gotName, &gotRatio); err != nil {
			t.Fatalf("live PG 31-row SQL ranking (%s): %v", tc.name, err)
		}
		if gotName != tc.wantFirst || gotRatio != tc.wantRatio {
			t.Fatalf("live PG 31-row SQL ranking (%s) = (%q, %q), want (%q, %q)", tc.name, gotName, gotRatio, tc.wantFirst, tc.wantRatio)
		}
	}

	// Boot isolated ControlHub metadata DB and router.
	db := setupIsolatedV160DB(t, "ch_v1160_pg_advisor_it")
	adminEmail := "v1160-admin@example.com"
	viewerEmail := "v1160-viewer@example.com"
	scopedInEmail := "v1160-scoped-in@example.com"
	scopedOutEmail := "v1160-scoped-out@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	_ = insertAuthzTestUser(t, db, viewerEmail, "viewer")
	scopedInID := insertAuthzTestUser(t, db, scopedInEmail, "viewer")
	scopedOutID := insertAuthzTestUser(t, db, scopedOutEmail, "viewer")
	mustExec(t, db, `UPDATE users SET access_mode = 'scoped' WHERE id IN (?, ?)`, scopedInID, scopedOutID)

	var stagingEnvID, prodEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("select staging env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("select prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("select owner: %v", err)
	}

	// Grant scopedInID access to stagingEnvID via a team scope; scopedOutID gets no scopes.
	teamRes, err := db.Exec(`INSERT INTO teams (slug, name, description, created_at, updated_at) VALUES ('v1160-pg-team', 'PG Team', 'scoped team', UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))`)
	if err != nil {
		t.Fatalf("insert team: %v", err)
	}
	teamID, _ := teamRes.LastInsertId()
	mustExec(t, db, `INSERT INTO team_members (team_id, user_id, created_at) VALUES (?, ?, UTC_TIMESTAMP(6))`, teamID, scopedInID)
	mustExec(t, db, `INSERT INTO team_scopes (team_id, environment_id, created_at) VALUES (?, ?, UTC_TIMESTAMP(6))`, teamID, stagingEnvID)

	resRepo := mysql.NewResourceRepository(db)
	pgRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1160-orders-pg-staging", ResourceType: "database_instance", EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource(pg): %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, pgRes.ID, "postgresql", "16", pgHost, pgPort, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile(pg): %v", err)
	}

	mysqlRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1160-orders-mysql-staging", ResourceType: "database_instance", EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource(mysql): %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, mysqlRes.ID, "mysql", "8.0.40", "127.0.0.1", 3306, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile(mysql): %v", err)
	}

	// Pick a guaranteed closed local TCP port for unreachable PG verification.
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral: %v", err)
	}
	closedPort := closedLn.Addr().(*net.TCPAddr).Port
	_ = closedLn.Close()

	unreachablePGRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1160-unreachable-pg", ResourceType: "database_instance", EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource(unreachable): %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, unreachablePGRes.ID, "postgresql", "16", "127.0.0.1", closedPort, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile(unreachable): %v", err)
	}

	prodPGPlainRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1160-orders-pg-prod-plain", ResourceType: "database_instance", EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource(prod pg plain): %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, prodPGPlainRes.ID, "postgresql", "16", pgHost, pgPort, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile(prod pg plain): %v", err)
	}

	prodPGTLSRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1160-orders-pg-prod-tls", ResourceType: "database_instance", EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource(prod pg tls): %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, prodPGTLSRes.ID, "postgresql", "16", pgHost, pgPort, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile(prod pg tls): %v", err)
	}

	prodPGOverprivRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1160-orders-pg-prod-overpriv", ResourceType: "database_instance", EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource(prod pg overpriv): %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, prodPGOverprivRes.ID, "postgresql", "16", pgHost, pgPort, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile(prod pg overpriv): %v", err)
	}

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:           authzIntegrationSecret,
		PersonalQueryTokens: true,
		DBDiagnostics: config.DBDiagnosticsConfig{
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
		},
	})
	defer parts.Close()

	clk := &v180StepClock{now: time.Now().UTC()}
	parts.UserMFAService.WithClock(clk)
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, adminEmail, "secret123")
	viewerToken := mustLogin(t, router, viewerEmail, "secret123")
	scopedInToken := mustLogin(t, router, scopedInEmail, "secret123")
	scopedOutToken := mustLogin(t, router, scopedOutEmail, "secret123")

	// Register diagnostic credentials and targets.
	pgDSN := fmt.Sprintf("postgres://diag_ro:diag_ro_secret_v116@%s:%d/advisorpg?sslmode=disable", pgHost, pgPort)
	pgCredRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "v1160-pg-ro", "engine": "postgresql", "credentialKind": "diagnostic_ro", "dsn": pgDSN,
	})
	if pgCredRec.Code != http.StatusCreated {
		t.Fatalf("create pg cred = %d %s", pgCredRec.Code, pgCredRec.Body.String())
	}
	var pgCred model.DBDiagCredential
	_ = json.Unmarshal(pgCredRec.Body.Bytes(), &pgCred)

	pgTLSDSN := fmt.Sprintf("postgres://diag_ro:diag_ro_secret_v116@%s:%d/advisorpg?sslmode=verify-full&sslrootcert=%s", pgHost, pgPort, url.QueryEscape(pgTLS.caPath))
	pgTLSCredRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "v1160-pg-ro-tls", "engine": "postgresql", "credentialKind": "diagnostic_ro", "dsn": pgTLSDSN,
	})
	if pgTLSCredRec.Code != http.StatusCreated {
		t.Fatalf("create pg tls cred = %d %s", pgTLSCredRec.Code, pgTLSCredRec.Body.String())
	}
	var pgTLSCred model.DBDiagCredential
	_ = json.Unmarshal(pgTLSCredRec.Body.Bytes(), &pgTLSCred)

	pgOverprivTLSDSN := fmt.Sprintf("postgres://pgadmin:pgadmin_secret_123@%s:%d/advisorpg?sslmode=verify-full&sslrootcert=%s", pgHost, pgPort, url.QueryEscape(pgTLS.caPath))
	pgOverprivCredRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "v1160-pg-overpriv-tls", "engine": "postgresql", "credentialKind": "diagnostic_ro", "dsn": pgOverprivTLSDSN,
	})
	if pgOverprivCredRec.Code != http.StatusCreated {
		t.Fatalf("create pg overpriv tls cred = %d %s", pgOverprivCredRec.Code, pgOverprivCredRec.Body.String())
	}
	var pgOverprivCred model.DBDiagCredential
	_ = json.Unmarshal(pgOverprivCredRec.Body.Bytes(), &pgOverprivCred)

	mysqlCredRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "v1160-mysql-ro", "engine": "mysql", "credentialKind": "diagnostic_ro", "dsn": "diag_ro:pw@tcp(127.0.0.1:3306)/?tls=false",
	})
	if mysqlCredRec.Code != http.StatusCreated {
		t.Fatalf("create mysql cred = %d %s", mysqlCredRec.Code, mysqlCredRec.Body.String())
	}
	var mysqlCred model.DBDiagCredential
	_ = json.Unmarshal(mysqlCredRec.Body.Bytes(), &mysqlCred)

	unreachCredRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "v1160-unreach-pg-ro", "engine": "postgresql", "credentialKind": "diagnostic_ro",
		"dsn": fmt.Sprintf("postgres://diag_ro:super_secret_pw_999@127.0.0.1:%d/advisorpg?sslmode=disable", closedPort),
	})
	if unreachCredRec.Code != http.StatusCreated {
		t.Fatalf("create unreachable pg cred = %d %s", unreachCredRec.Code, unreachCredRec.Body.String())
	}
	var unreachCred model.DBDiagCredential
	_ = json.Unmarshal(unreachCredRec.Body.Bytes(), &unreachCred)

	for _, bind := range []map[string]any{
		{"resourceId": pgRes.ID, "engine": "postgresql", "diagCredentialId": pgCred.ID},
		{"resourceId": mysqlRes.ID, "engine": "mysql", "diagCredentialId": mysqlCred.ID},
		{"resourceId": unreachablePGRes.ID, "engine": "postgresql", "diagCredentialId": unreachCred.ID},
		{"resourceId": prodPGPlainRes.ID, "engine": "postgresql", "diagCredentialId": pgCred.ID},
		{"resourceId": prodPGTLSRes.ID, "engine": "postgresql", "diagCredentialId": pgTLSCred.ID},
		{"resourceId": prodPGOverprivRes.ID, "engine": "postgresql", "diagCredentialId": pgOverprivCred.ID},
	} {
		rec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-targets", adminToken, bind)
		if rec.Code != http.StatusCreated {
			t.Fatalf("bind target %+v = %d %s", bind, rec.Code, rec.Body.String())
		}
	}

	// 1. Live PostgreSQL advisor call by admin & global viewer against least-privilege diag_ro.
	for _, tc := range []struct {
		name  string
		token string
	}{
		{"admin", adminToken},
		{"global viewer", viewerToken},
	} {
		rec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", pgRes.ID), tc.token, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s advisor = %d %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s missing Cache-Control: no-store", tc.name)
		}
		var resp model.PGMaintenanceAdvisorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s unmarshal advisor response: %v", tc.name, err)
		}
		if resp.DatabaseID != pgRes.ID || resp.DatabaseName != "v1160-orders-pg-staging" || resp.Engine != "postgresql" || resp.DetailRedactedByScope {
			t.Fatalf("%s unexpected header: %+v", tc.name, resp)
		}
		if resp.Summary.TablesAnalyzed < 5 || resp.Summary.BloatCriticalCount < 1 || resp.Summary.BloatWarningCount < 1 ||
			resp.Summary.UnusedIndexCount != 3 || resp.Summary.UnusedIndexReclaimableBytes == 0 || resp.Summary.SeqScanHotspotCount < 1 {
			t.Fatalf("%s unexpected summary: %+v (body=%s)", tc.name, resp.Summary, rec.Body.String())
		}

		// Verify ratio-first ordering on resp.Tables.
		for i := 1; i < len(resp.Tables); i++ {
			if resp.Tables[i-1].DeadTupleRatioPct < resp.Tables[i].DeadTupleRatioPct {
				t.Fatalf("%s tables not ordered by deadTupleRatioPct DESC at %d: %+v", tc.name, i, resp.Tables)
			}
		}

		var sawBloated, sawNeverAnalyzed, sawSeqTable, sawPgxTempest bool
		for _, tbl := range resp.Tables {
			if strings.HasPrefix(tbl.SchemaName, "pg_temp") || tbl.TableName == "temp_advisor_scratch" {
				t.Fatalf("%s genuine pg_temp table must be excluded: %+v", tc.name, tbl)
			}
			switch tbl.SchemaName + "." + tbl.TableName {
			case "public.bloated_orders":
				sawBloated = true
				if tbl.Severity != model.PGAdvisorSeverityCritical || tbl.RecommendedAction != model.PGAdvisorActionVacuumAnalyze ||
					tbl.SuggestedSQL != `VACUUM (ANALYZE) "public"."bloated_orders";` || tbl.DeadTuples < 10000 || tbl.DeadTupleRatioPct < 20 {
					t.Fatalf("%s unexpected bloated_orders item: %+v", tc.name, tbl)
				}
			case "public.never_analyzed_ledger":
				sawNeverAnalyzed = true
				if tbl.Severity != model.PGAdvisorSeverityWarning || tbl.RecommendedAction != model.PGAdvisorActionVacuumAnalyze ||
					tbl.SuggestedSQL != `VACUUM (ANALYZE) "public"."never_analyzed_ledger";` || tbl.LastAnalyzeAt != nil || tbl.LastVacuumAt != nil || tbl.LastAutovacuumAt != nil {
					t.Fatalf("%s unexpected never_analyzed_ledger item: %+v", tc.name, tbl)
				}
			case "public.seq_hotspot_events":
				sawSeqTable = true
				if tbl.Severity != model.PGAdvisorSeverityWarning || tbl.RecommendedAction != model.PGAdvisorActionReviewIndex || tbl.SuggestedSQL != "" {
					t.Fatalf("%s unexpected seq_hotspot_events item: %+v", tc.name, tbl)
				}
			case "pgxtempest.sales":
				sawPgxTempest = true
			}
		}
		if !sawBloated || !sawNeverAnalyzed || !sawSeqTable || !sawPgxTempest {
			t.Fatalf("%s missing expected tables: bloated=%v neverAnalyzed=%v seqTable=%v pgxtempest=%v tables=%+v", tc.name, sawBloated, sawNeverAnalyzed, sawSeqTable, sawPgxTempest, resp.Tables)
		}

		// Verify unusedIndexes contains ONLY the 3 independent unused non-constraint indexes:
		// - public.idx_bloated_orders_legacy
		// - public.idx_part_events_2026_local_tag (independent local index on leaf partition)
		// - pgxtempest.idx_pgxtempest_sales_note (user schema not hidden by LIKE '_' wildcard)
		// and NEVER includes PK/unique/constraints, actively used idx_bloated_orders_lookup,
		// attached partition leaf index (relispartition=true), or pg_temp indexes.
		wantUnused := map[string]string{
			"public.idx_bloated_orders_legacy":      `DROP INDEX CONCURRENTLY IF EXISTS "public"."idx_bloated_orders_legacy";`,
			"public.idx_part_events_2026_local_tag": `DROP INDEX CONCURRENTLY IF EXISTS "public"."idx_part_events_2026_local_tag";`,
			"pgxtempest.idx_pgxtempest_sales_note":  `DROP INDEX CONCURRENTLY IF EXISTS "pgxtempest"."idx_pgxtempest_sales_note";`,
		}
		if len(resp.UnusedIndexes) != len(wantUnused) {
			t.Fatalf("%s unexpected unusedIndexes count (%d, want %d): %+v", tc.name, len(resp.UnusedIndexes), len(wantUnused), resp.UnusedIndexes)
		}
		seenUnused := make(map[string]bool, len(wantUnused))
		for _, idx := range resp.UnusedIndexes {
			if idx.IndexName == attachedPartIndexName || idx.IndexName == "idx_part_events_id" {
				t.Fatalf("%s attached partition leaf index must be excluded: %+v", tc.name, idx)
			}
			if idx.IndexName == "idx_bloated_orders_lookup" {
				t.Fatalf("%s actively used index must not be suggested for drop: %+v", tc.name, idx)
			}
			if strings.HasPrefix(idx.SchemaName, "pg_temp") || idx.IndexName == "idx_temp_advisor_scratch_note" {
				t.Fatalf("%s genuine pg_temp index must be excluded: %+v", tc.name, idx)
			}
			key := idx.SchemaName + "." + idx.IndexName
			wantSQL, ok := wantUnused[key]
			if !ok {
				t.Fatalf("%s unexpected unused index %q: %+v", tc.name, key, idx)
			}
			if idx.IsPrimary || idx.IsUnique || idx.IdxScan != 0 || idx.SuggestedSQL != wantSQL {
				t.Fatalf("%s unexpected unused index item %q: %+v", tc.name, key, idx)
			}
			seenUnused[key] = true
		}
		if len(seenUnused) != len(wantUnused) {
			t.Fatalf("%s missing expected unused indexes: seen=%v want=%v", tc.name, seenUnused, wantUnused)
		}

		// Verify seqScanHotspots includes seq_hotspot_events with guidance.
		var sawHotspot bool
		for _, hs := range resp.SeqScanHotspots {
			if hs.TableName == "seq_hotspot_events" {
				sawHotspot = true
				if hs.SeqScan <= 100 || hs.LiveTuples < 10000 || hs.SeqScanPct < 90 || hs.Guidance == "" {
					t.Fatalf("%s unexpected hotspot item: %+v", tc.name, hs)
				}
			}
		}
		if !sawHotspot {
			t.Fatalf("%s missing seq_hotspot_events in seqScanHotspots: %+v", tc.name, resp.SeqScanHotspots)
		}
	}

	// 2. Non-PostgreSQL engine returns 400 validation_failed.
	mysqlRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", mysqlRes.ID), adminToken, nil)
	if mysqlRec.Code != http.StatusBadRequest || !strings.Contains(mysqlRec.Body.String(), `"error":"validation_failed"`) {
		t.Fatalf("mysql advisor = %d %s, want 400 validation_failed", mysqlRec.Code, mysqlRec.Body.String())
	}

	// 3. Unconfigured resource returns 404 db_diag_target_not_found.
	missingRec := doWave2JSON(t, router, http.MethodGet, "/databases/999999/pg-maintenance-advisor", adminToken, nil)
	if missingRec.Code != http.StatusNotFound || !strings.Contains(missingRec.Body.String(), `"error":"db_diag_target_not_found"`) {
		t.Fatalf("missing target advisor = %d %s, want 404 db_diag_target_not_found", missingRec.Code, missingRec.Body.String())
	}

	// 4. Unreachable PG returns 502 db_diag_unreachable without leaking DSN password.
	unreachRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", unreachablePGRes.ID), adminToken, nil)
	if unreachRec.Code != http.StatusBadGateway || !strings.Contains(unreachRec.Body.String(), `"error":"db_diag_unreachable"`) {
		t.Fatalf("unreachable pg advisor = %d %s, want 502 db_diag_unreachable", unreachRec.Code, unreachRec.Body.String())
	}
	if strings.Contains(unreachRec.Body.String(), "super_secret_pw_999") {
		t.Fatal("unreachable error body leaked DSN password")
	}

	// 5. Scoped access isolation & whole-instance detail redaction.
	scopedOutRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", pgRes.ID), scopedOutToken, nil)
	if scopedOutRec.Code != http.StatusNotFound || !strings.Contains(scopedOutRec.Body.String(), `"error":"db_diag_target_not_found"`) {
		t.Fatalf("out-of-scope advisor = %d %s, want 404 db_diag_target_not_found", scopedOutRec.Code, scopedOutRec.Body.String())
	}
	scopedInRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", pgRes.ID), scopedInToken, nil)
	if scopedInRec.Code != http.StatusOK {
		t.Fatalf("in-scope advisor = %d %s, want 200", scopedInRec.Code, scopedInRec.Body.String())
	}
	var scopedResp model.PGMaintenanceAdvisorResponse
	if err := json.Unmarshal(scopedInRec.Body.Bytes(), &scopedResp); err != nil {
		t.Fatalf("unmarshal scoped advisor: %v", err)
	}
	if !scopedResp.DetailRedactedByScope || scopedResp.Summary.BloatCriticalCount < 1 || scopedResp.Summary.UnusedIndexCount != 3 ||
		len(scopedResp.Tables) != 0 || len(scopedResp.UnusedIndexes) != 0 || len(scopedResp.SeqScanHotspots) != 0 {
		t.Fatalf("scoped in-scope advisor must redact detail arrays while preserving summary: %+v", scopedResp)
	}

	// 6. Production target security gates under DBDiagnostics.IsProduction=false:
	//    - MFA enrollment required (403 mfa_enrollment_required before enrollment)
	//    - Plaintext (sslmode=disable) production target rejected after enrollment (400 validation_failed)
	//    - Verified-TLS least-privilege production target succeeds (200 OK)
	//    - Verified-TLS overprivileged production target rejected (422 db_diag_credential_overprivileged)
	_ = enrollAdminTOTP(t, router, adminToken, clk)
	policyRec := doWave2JSON(t, router, http.MethodPut, "/admin/security-policy", adminToken, map[string]any{
		"requireMfaForProductionAccess": true,
		"requireMfaForAdmins":           false,
	})
	if policyRec.Code != http.StatusOK {
		t.Fatalf("enable prod MFA policy = %d %s", policyRec.Code, policyRec.Body.String())
	}
	// Global viewer without TOTP enrolled is blocked on production PG advisor.
	viewerProdRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", prodPGPlainRes.ID), viewerToken, nil)
	if viewerProdRec.Code != http.StatusForbidden || !strings.Contains(viewerProdRec.Body.String(), `"error":"mfa_enrollment_required"`) {
		t.Fatalf("prod PG advisor without MFA = %d %s, want 403 mfa_enrollment_required", viewerProdRec.Code, viewerProdRec.Body.String())
	}
	// Enrolled admin targeting plaintext production fixture must be rejected even when cfg.IsProduction=false.
	adminPlainProdRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", prodPGPlainRes.ID), adminToken, nil)
	if adminPlainProdRec.Code != http.StatusBadRequest || !strings.Contains(adminPlainProdRec.Body.String(), `"error":"validation_failed"`) {
		t.Fatalf("plaintext prod PG advisor with enrolled admin = %d %s, want 400 validation_failed (verified TLS required)", adminPlainProdRec.Code, adminPlainProdRec.Body.String())
	}
	// Enrolled admin targeting verified-TLS least-privilege production fixture succeeds.
	adminTLSProdRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", prodPGTLSRes.ID), adminToken, nil)
	if adminTLSProdRec.Code != http.StatusOK {
		t.Fatalf("verified-TLS prod PG advisor with enrolled admin = %d %s, want 200", adminTLSProdRec.Code, adminTLSProdRec.Body.String())
	}
	// Enrolled admin targeting verified-TLS overprivileged production fixture is rejected with 422.
	adminOverprivProdRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", prodPGOverprivRes.ID), adminToken, nil)
	if adminOverprivProdRec.Code != http.StatusUnprocessableEntity || !strings.Contains(adminOverprivProdRec.Body.String(), `"error":"db_diag_credential_overprivileged"`) {
		t.Fatalf("overprivileged prod PG advisor = %d %s, want 422 db_diag_credential_overprivileged", adminOverprivProdRec.Code, adminOverprivProdRec.Body.String())
	}

	// 7. Disabling PostgreSQL track_counts must withhold unused-index drop suggestions (and reclaimable bytes)
	//    even when an actively used index records idx_scan = 0 after stats reset.
	t.Cleanup(func() {
		_, _ = pgAdminConn.Exec(context.Background(), `ALTER SYSTEM RESET track_counts`)
		_, _ = pgAdminConn.Exec(context.Background(), `SELECT pg_reload_conf()`)
	})
	if _, err := pgAdminConn.Exec(ctx, `ALTER SYSTEM SET track_counts = off`); err != nil {
		t.Fatalf("ALTER SYSTEM SET track_counts = off: %v", err)
	}
	if _, err := pgAdminConn.Exec(ctx, `SELECT pg_reload_conf()`); err != nil {
		t.Fatalf("pg_reload_conf (off): %v", err)
	}
	// Wait briefly for new sessions to observe track_counts = off.
	trackOffObserved := false
	for attempt := 0; attempt < 20; attempt++ {
		checkConn, cErr := pgx.Connect(ctx, pgAdminDSN)
		if cErr == nil {
			var setting string
			if qErr := checkConn.QueryRow(ctx, `SELECT pg_catalog.current_setting('track_counts')`).Scan(&setting); qErr == nil && setting == "off" {
				trackOffObserved = true
				_ = checkConn.Close(ctx)
				break
			}
			_ = checkConn.Close(ctx)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !trackOffObserved {
		t.Fatal("PostgreSQL did not apply track_counts = off after pg_reload_conf")
	}
	// Reset stats and run an index scan while track_counts = off (idx_scan stays 0 despite active use).
	if _, err := pgAdminConn.Exec(ctx, `SELECT pg_stat_reset()`); err != nil {
		t.Fatalf("pg_stat_reset: %v", err)
	}
	offQueryConn, err := pgx.Connect(ctx, pgAdminDSN)
	if err != nil {
		t.Fatalf("connect for track_counts=off query: %v", err)
	}
	if err := offQueryConn.QueryRow(ctx, `SELECT id FROM public.bloated_orders WHERE lookup_key = 15000`).Scan(&matchedID); err != nil || matchedID != 15000 {
		_ = offQueryConn.Close(ctx)
		t.Fatalf("index scan with track_counts=off failed: id=%d err=%v", matchedID, err)
	}
	_, _ = offQueryConn.Exec(ctx, `SELECT pg_stat_force_next_flush()`)
	_ = offQueryConn.Close(ctx)

	trackOffRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", pgRes.ID), adminToken, nil)
	if trackOffRec.Code != http.StatusOK {
		t.Fatalf("advisor with track_counts=off = %d %s", trackOffRec.Code, trackOffRec.Body.String())
	}
	var trackOffResp model.PGMaintenanceAdvisorResponse
	if err := json.Unmarshal(trackOffRec.Body.Bytes(), &trackOffResp); err != nil {
		t.Fatalf("unmarshal track_counts=off response: %v", err)
	}
	if trackOffResp.UnusedIndexes == nil || len(trackOffResp.UnusedIndexes) != 0 ||
		trackOffResp.Summary.UnusedIndexCount != 0 || trackOffResp.Summary.UnusedIndexReclaimableBytes != 0 {
		t.Fatalf("track_counts=off must withhold unusedIndexes and reclaimable bytes, got summary=%+v unused=%+v", trackOffResp.Summary, trackOffResp.UnusedIndexes)
	}
	if trackOffResp.SeqScanHotspots == nil || len(trackOffResp.SeqScanHotspots) != 0 || trackOffResp.Summary.SeqScanHotspotCount != 0 {
		t.Fatalf("track_counts=off must withhold seqScanHotspots, got summary=%+v hotspots=%+v", trackOffResp.Summary, trackOffResp.SeqScanHotspots)
	}
	if trackOffResp.Summary.BloatCriticalCount != 0 || trackOffResp.Summary.BloatWarningCount != 0 {
		t.Fatalf("track_counts=off must not report stale bloat counts, got %+v", trackOffResp.Summary)
	}

	// 8. Machine credentials (chmp_*) are rejected with 403 machine_scope_denied.
	mpRec := doWave2JSON(t, router, http.MethodPost, "/me/machine-principals", adminToken, map[string]any{
		"name": "v1160-personal-ops", "scopes": []string{"ops:read"},
	})
	if mpRec.Code != http.StatusCreated {
		t.Fatalf("create personal machine principal = %d %s", mpRec.Code, mpRec.Body.String())
	}
	var mpIssue model.MachineCredentialIssue
	if err := json.Unmarshal(mpRec.Body.Bytes(), &mpIssue); err != nil || mpIssue.Secret == "" {
		t.Fatalf("decode machine credential issue: %v body=%s", err, mpRec.Body.String())
	}
	mReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", pgRes.ID), nil)
	mReq.Header.Set("Authorization", "Bearer "+mpIssue.Secret)
	mRec := httptest.NewRecorder()
	router.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusForbidden || !strings.Contains(mRec.Body.String(), `"error":"machine_scope_denied"`) {
		t.Fatalf("machine credential on pg advisor = %d %s, want 403 machine_scope_denied", mRec.Code, mRec.Body.String())
	}
}
