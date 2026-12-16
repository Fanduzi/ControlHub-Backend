//go:build multiengine

package integration

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
	"github.com/fan/controlhub/internal/service"
)

type matrixMemoryTargetRepo struct {
	target model.QueryTarget
}

func (m matrixMemoryTargetRepo) ListQueryTargets(_ context.Context, _ model.QueryTargetListQuery) ([]model.QueryTarget, int, error) {
	return []model.QueryTarget{m.target}, 1, nil
}

type matrixMemoryCredRepo struct {
	cred model.QueryCredentialMetadata
}

func (m matrixMemoryCredRepo) GetCredential(_ context.Context, resourceID uint64, databaseName string) (model.QueryCredentialMetadata, error) {
	if resourceID != m.cred.ResourceID || databaseName != m.cred.DatabaseName {
		return model.QueryCredentialMetadata{}, sql.ErrNoRows
	}
	return m.cred, nil
}

type matrixMemorySecretResolver struct {
	ref string
	dsn string
}

func (m matrixMemorySecretResolver) Resolve(_ context.Context, credentialRef string) (string, error) {
	if credentialRef != m.ref {
		return "", errors.New("unknown credential ref")
	}
	return m.dsn, nil
}

type matrixMemoryDisclosureRepo struct {
	policies map[service.DisclosurePolicyScope]model.ResultDisclosurePolicy
}

func (m matrixMemoryDisclosureRepo) ListByTarget(_ context.Context, _ uint64) ([]model.ResultDisclosurePolicy, error) {
	out := make([]model.ResultDisclosurePolicy, 0, len(m.policies))
	for _, p := range m.policies {
		out = append(out, p)
	}
	return out, nil
}

func (m matrixMemoryDisclosureRepo) GetByScope(_ context.Context, _ uint64, database, schema, object, column string) (model.ResultDisclosurePolicy, error) {
	p, ok := m.policies[service.DisclosurePolicyScope{Database: database, Schema: schema, Object: object, Column: column}]
	if !ok {
		return model.ResultDisclosurePolicy{}, sql.ErrNoRows
	}
	return p, nil
}

func (m matrixMemoryDisclosureRepo) GetByScopes(_ context.Context, _ uint64, scopes []service.DisclosurePolicyScope) (map[service.DisclosurePolicyScope]model.ResultDisclosurePolicy, error) {
	out := make(map[service.DisclosurePolicyScope]model.ResultDisclosurePolicy, len(scopes))
	for _, sc := range scopes {
		if p, ok := m.policies[sc]; ok {
			out[sc] = p
		}
	}
	return out, nil
}

type matrixNoopAuditRepo struct{}

func (matrixNoopAuditRepo) InsertAuditEventWithChanges(_ context.Context, _ uint64, _ uint64, _, _ string, _ []model.AuditChange) error {
	return nil
}

// TestV112MultiEngineRealContainerMatrix exercises diagnostics (overview + slow queries),
// schema diff (CREATE TABLE + combined ALTER TABLE synthesis), and v1.12.0 governed data
// exports (disclosure preflight + masking + CSV formula neutralization + truncation + ZIP)
// against live Docker containers across MySQL 5.7, MySQL 8.0, Percona 8.0, MariaDB 11.4,
// TiDB v8.5.0, and PostgreSQL 16.
func TestV112MultiEngineRealContainerMatrix(t *testing.T) {
	mysqlCases := []struct {
		name      string
		image     string
		engine    string
		env       map[string]string
		cmd       []string
		port      string
		waitLog   string
		waitCount int
		rootUser  string
		rootPass  string
		isTiDB    bool
	}{
		{
			name:      "MySQL-5.7",
			image:     "mysql:5.7",
			engine:    model.DataExportEngineMySQL,
			env:       map[string]string{"MYSQL_ROOT_PASSWORD": "rootpass123"},
			port:      "3306/tcp",
			waitLog:   "ready for connections",
			waitCount: 2,
			rootUser:  "root",
			rootPass:  "rootpass123",
		},
		{
			name:      "MySQL-8.0",
			image:     "mysql:8.0",
			engine:    model.DataExportEngineMySQL,
			env:       map[string]string{"MYSQL_ROOT_PASSWORD": "rootpass123"},
			port:      "3306/tcp",
			waitLog:   "ready for connections",
			waitCount: 2,
			rootUser:  "root",
			rootPass:  "rootpass123",
		},
		{
			name:      "Percona-8.0",
			image:     "percona/percona-server:8.0",
			engine:    model.DataExportEngineMySQL,
			env:       map[string]string{"MYSQL_ROOT_PASSWORD": "rootpass123"},
			port:      "3306/tcp",
			waitLog:   "ready for connections",
			waitCount: 2,
			rootUser:  "root",
			rootPass:  "rootpass123",
		},
		{
			name:      "MariaDB-11.4",
			image:     "mariadb:11.4",
			engine:    model.DataExportEngineMySQL,
			env:       map[string]string{"MARIADB_ROOT_PASSWORD": "rootpass123"},
			port:      "3306/tcp",
			waitLog:   "ready for connections",
			waitCount: 2,
			rootUser:  "root",
			rootPass:  "rootpass123",
		},
		{
			name:      "TiDB-v8.5.0",
			image:     "pingcap/tidb:v8.5.0",
			engine:    model.DataExportEngineTiDB,
			port:      "4000/tcp",
			waitLog:   "server is running MySQL protocol",
			waitCount: 1,
			rootUser:  "root",
			rootPass:  "",
			isTiDB:    true,
		},
	}

	for _, tc := range mysqlCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()

			req := testcontainers.ContainerRequest{
				Image:        tc.image,
				ExposedPorts: []string{tc.port},
				Env:          tc.env,
				Cmd:          tc.cmd,
				WaitingFor: wait.ForLog(tc.waitLog).
					WithOccurrence(tc.waitCount).
					WithStartupTimeout(2 * time.Minute),
			}
			ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
				ContainerRequest: req,
				Started:          true,
			})
			if err != nil {
				t.Fatalf("start %s (%s): %v", tc.name, tc.image, err)
			}
			t.Cleanup(func() {
				stopCtx, stopCancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer stopCancel()
				_ = ctr.Terminate(stopCtx)
			})

			host, err := ctr.Host(ctx)
			if err != nil {
				t.Fatalf("host: %v", err)
			}
			mapped, err := ctr.MappedPort(ctx, tc.port)
			if err != nil {
				t.Fatalf("port: %v", err)
			}
			portNum, _ := strconv.Atoi(mapped.Port())

			rootCfg := mysqldriver.NewConfig()
			rootCfg.User = tc.rootUser
			rootCfg.Passwd = tc.rootPass
			rootCfg.Net = "tcp"
			rootCfg.Addr = fmt.Sprintf("%s:%d", host, portNum)
			rootCfg.Timeout = 10 * time.Second
			rootCfg.MultiStatements = false

			adminDB, err := sql.Open("mysql", rootCfg.FormatDSN())
			if err != nil {
				t.Fatalf("open root %s: %v", tc.name, err)
			}
			defer func() { _ = adminDB.Close() }()

			// Wait for SQL ping readiness (handles slight post-log listener delay).
			pingDeadline := time.Now().Add(30 * time.Second)
			for {
				if err := adminDB.PingContext(ctx); err == nil {
					break
				}
				if time.Now().After(pingDeadline) {
					t.Fatalf("ping %s timed out", tc.name)
				}
				time.Sleep(300 * time.Millisecond)
			}

			// Seed two databases for SchemaDiff + DataExport + SlowQueries.
			seedSQLs := []string{
				`CREATE DATABASE IF NOT EXISTS ch_src`,
				`CREATE DATABASE IF NOT EXISTS ch_dst`,
				`CREATE TABLE ch_src.orders (
					id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
					customer_name VARCHAR(128) NOT NULL COMMENT 'Customer display name',
					email VARCHAR(128) NULL,
					secret_note VARCHAR(64) NOT NULL,
					amount_cents INT NOT NULL,
					KEY idx_customer (customer_name)
				)`,
				`CREATE TABLE ch_dst.orders (
					id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
					customer_name VARCHAR(64) NOT NULL,
					email VARCHAR(128) NULL
				)`,
				`INSERT INTO ch_src.orders (customer_name, email, secret_note, amount_cents) VALUES
					('=SUM(1,1)', 'alice@example.com', 'NO_EXPORT_1', 4200),
					('Bob', NULL, 'NO_EXPORT_2', 1500),
					('Carol', 'carol@example.com', 'NO_EXPORT_3', 9900)`,
				`SELECT COUNT(*) FROM ch_src.orders WHERE amount_cents > 1000`,
			}
			for _, q := range seedSQLs {
				if _, err := adminDB.ExecContext(ctx, q); err != nil {
					t.Fatalf("%s seed %q: %v", tc.name, q, err)
				}
			}

			// Create restricted read-only user for both diagnostics and governed export/schema diff.
			roUser := "ch_matrix_ro"
			roPass := "MatrixROPass123!"
			if tc.isTiDB {
				_, _ = adminDB.ExecContext(ctx, fmt.Sprintf(`CREATE USER IF NOT EXISTS '%s'@'%%' IDENTIFIED BY '%s'`, roUser, roPass))
				for _, g := range []string{
					fmt.Sprintf(`GRANT SELECT ON ch_src.* TO '%s'@'%%'`, roUser),
					fmt.Sprintf(`GRANT SELECT ON ch_dst.* TO '%s'@'%%'`, roUser),
					fmt.Sprintf(`GRANT PROCESS ON *.* TO '%s'@'%%'`, roUser),
					fmt.Sprintf(`GRANT SELECT ON INFORMATION_SCHEMA.* TO '%s'@'%%'`, roUser),
				} {
					if _, err := adminDB.ExecContext(ctx, g); err != nil {
						t.Logf("%s grant warning (%s): %v", tc.name, g, err)
					}
				}
			} else {
				_, _ = adminDB.ExecContext(ctx, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser))
				if _, err := adminDB.ExecContext(ctx, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, roUser, roPass)); err != nil {
					t.Fatalf("%s create ro user: %v", tc.name, err)
				}
				for _, g := range []string{
					fmt.Sprintf(`GRANT SELECT ON ch_src.* TO '%s'@'%%'`, roUser),
					fmt.Sprintf(`GRANT SELECT ON ch_dst.* TO '%s'@'%%'`, roUser),
					fmt.Sprintf(`GRANT PROCESS, REPLICATION CLIENT ON *.* TO '%s'@'%%'`, roUser),
					fmt.Sprintf(`GRANT SELECT ON performance_schema.* TO '%s'@'%%'`, roUser),
				} {
					if _, err := adminDB.ExecContext(ctx, g); err != nil {
						t.Fatalf("%s grant (%s): %v", tc.name, g, err)
					}
				}
			}

			roCfg := mysqldriver.NewConfig()
			roCfg.User = roUser
			roCfg.Passwd = roPass
			roCfg.Net = "tcp"
			roCfg.Addr = fmt.Sprintf("%s:%d", host, portNum)
			roCfg.DBName = ""
			roCfg.Timeout = 10 * time.Second
			roDSN := roCfg.FormatDSN()

			// 1. Live Diagnostics Collector: ProbeCredential + CollectOverview + CollectSlowQueries.
			diagPolicy := dbdiag.DSNPolicy{
				SSRF: netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
			}
			pin := dbdiag.TargetPin{Host: host, Port: portNum}
			collector := dbdiag.NewMultiEngineCollector()

			probeRes, err := collector.ProbeCredential(ctx, tc.engine, roDSN, model.DBDiagCredKindDiagnosticRO, diagPolicy)
			if err != nil {
				t.Fatalf("%s ProbeCredential failed: %v", tc.name, err)
			}
			t.Logf("%s ProbeCredential OK: flavor=%s version=%s capabilities=%+v", tc.name, probeRes.Server.Flavor, probeRes.Server.Version, probeRes.Capabilities)

			overviewRes, err := collector.CollectOverview(ctx, tc.engine, roDSN, diagPolicy, pin, model.DefaultDBDiagThresholds(), dbdiag.CollectOptions{})
			if err != nil {
				t.Fatalf("%s CollectOverview failed: %v", tc.name, err)
			}
			t.Logf("%s CollectOverview OK: status=%s locks=%s repl=%s deadlocks=%s", tc.name, overviewRes.Status, overviewRes.Capabilities.Locks, overviewRes.Capabilities.Replication, overviewRes.Capabilities.Deadlocks)

			sqRes, err := collector.CollectSlowQueries(ctx, tc.engine, roDSN, diagPolicy, pin, dbdiag.SlowQueryCollectOptions{Limit: 10, SortBy: "total_latency"})
			if err != nil {
				t.Fatalf("%s CollectSlowQueries failed: %v", tc.name, err)
			}
			t.Logf("%s CollectSlowQueries OK: status=%s items=%d", tc.name, sqRes.SlowDigests.Status, len(sqRes.SlowDigests.Items))

			// 2. Live SchemaDiff: Compare ch_src vs ch_dst and verify CREATE TABLE + combined ALTER TABLE.
			target := model.QueryTarget{
				ResourceID:      100,
				DisplayName:     tc.name,
				EnvironmentSlug: "staging",
				EnvironmentTier: model.EnvironmentTierStaging,
				ConnectionContext: model.QueryTargetConnectionContext{
					Engine: tc.engine,
					Host:   host,
					Port:   portNum,
				},
			}
			cred := model.QueryCredentialMetadata{
				ResourceID:        100,
				Engine:            tc.engine,
				CredentialRef:     "MATRIX_RO",
				Enabled:           true,
				EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
			}
			access := service.NewTargetAccessResolver(
				matrixMemoryTargetRepo{target: target},
				matrixMemoryCredRepo{cred: cred},
				matrixMemorySecretResolver{ref: "MATRIX_RO", dsn: roDSN},
			)
			diffSvc := service.NewSchemaDiffService(access, nil, matrixNoopAuditRepo{}, nil)
			diffRes, err := diffSvc.Compare(ctx, service.AuthenticatedUser{ID: 1, Role: "admin"}, model.SchemaDiffRequest{
				SourceTargetID: 100,
				SourceDatabase: "ch_src",
				TargetTargetID: 100,
				TargetDatabase: "ch_dst",
			})
			if err != nil {
				t.Fatalf("%s SchemaDiff Compare failed: %v", tc.name, err)
			}
			if len(diffRes.TableDiffs) != 1 || diffRes.TableDiffs[0].TableName != "orders" || diffRes.TableDiffs[0].CombinedAlter == nil || diffRes.TableDiffs[0].CombinedAlter.SQL == "" || diffRes.TableDiffs[0].SourceCreateSQL == "" {
				t.Fatalf("%s SchemaDiff unexpected result: tables=%d", tc.name, len(diffRes.TableDiffs))
			}
			t.Logf("%s SchemaDiff OK: combinedAlter=%q", tc.name, diffRes.TableDiffs[0].CombinedAlter.SQL)

			// 3. Live v1.12.0 Governed Data Export Runner: Preflight + Execute (masking, CSV formula neutralization, truncation).
			discRepo := matrixMemoryDisclosureRepo{
				policies: map[service.DisclosurePolicyScope]model.ResultDisclosurePolicy{
					{Database: "ch_src", Object: "orders", Column: "id"}:            {Mode: model.ResultDisclosureRawCopyAllowed},
					{Database: "ch_src", Object: "orders", Column: "customer_name"}: {Mode: model.ResultDisclosureRawCopyAllowed},
					{Database: "ch_src", Object: "orders", Column: "amount_cents"}:  {Mode: model.ResultDisclosureRawCopyAllowed},
					{Database: "ch_src", Object: "orders", Column: "email"}:         {Mode: model.ResultDisclosureMaskedNoCopy},
				},
			}
			discSvc := service.NewQueryDisclosureService(discRepo, nil, service.NewMySQLSchemaInspector(), matrixMemoryTargetRepo{target: target})
			runner := service.NewDefaultDataExportRunner(access, discSvc, discRepo, nil)

			// Blocked column must fail closed.
			if _, err := runner.Preflight(ctx, service.DataExportPreflightInput{
				ActorUserID: 1, TargetResourceID: 100, DatabaseName: "ch_src",
				Statement: "SELECT id, secret_note FROM orders", MaxRows: 10,
			}); !errors.Is(err, service.ErrQueryDisclosureBlocked) {
				t.Fatalf("%s blocked column preflight = %v, want ErrQueryDisclosureBlocked", tc.name, err)
			}

			// Allowed + masked columns succeed and stream CSV ZIP with truncation at maxRows=2.
			pre, err := runner.Preflight(ctx, service.DataExportPreflightInput{
				ActorUserID: 1, TargetResourceID: 100, DatabaseName: "ch_src",
				Statement: "SELECT id, customer_name, email, amount_cents FROM orders ORDER BY id", MaxRows: 2,
			})
			if err != nil {
				t.Fatalf("%s valid Preflight failed: %v", tc.name, err)
			}
			if len(pre.MaskedColumns) != 1 || pre.MaskedColumns[0] != "email" {
				t.Fatalf("%s unexpected maskedColumns: %+v", tc.name, pre.MaskedColumns)
			}
			revID := uint64(2)
			execRes, err := runner.Execute(ctx, model.DataExportTicket{
				ID: 1, TargetResourceID: 100, TargetTier: model.EnvironmentTierStaging,
				Engine: tc.engine, DatabaseName: "ch_src",
				Statement: pre.CanonicalStatement, StatementSHA256: pre.StatementSHA256,
				SpecSHA256: strings.Repeat("a", 64), Format: model.DataExportFormatCSV,
				MaxRows: 2, MaskingMode: model.DataExportMaskingModeRedactMasked,
				RequesterUserID: 1, ReviewerUserID: &revID,
			}, time.Now().UTC())
			if err != nil {
				t.Fatalf("%s Execute export failed: %v", tc.name, err)
			}
			if execRes.RowCount != 2 || !execRes.Truncated {
				t.Fatalf("%s unexpected rowCount=%d truncated=%v", tc.name, execRes.RowCount, execRes.Truncated)
			}
			zr, err := zip.NewReader(bytes.NewReader(execRes.ZipBytes), int64(len(execRes.ZipBytes)))
			if err != nil {
				t.Fatalf("%s open zip: %v", tc.name, err)
			}
			rc, _ := zr.File[0].Open()
			recs, err := csv.NewReader(rc).ReadAll()
			_ = rc.Close()
			if err != nil || len(recs) != 3 {
				t.Fatalf("%s csv read failed: err=%v rows=%d", tc.name, err, len(recs))
			}
			if recs[1][1] != "'=SUM(1,1)" || recs[1][2] != "[MASKED]" || recs[2][2] != "" {
				t.Fatalf("%s csv masking/formula/NULL failed: row1=%+v row2=%+v", tc.name, recs[1], recs[2])
			}
			t.Logf("%s DataExport CSV ZIP OK: %d bytes, rows=%d truncated=%v", tc.name, len(execRes.ZipBytes), execRes.RowCount, execRes.Truncated)
		})
	}

	// PostgreSQL 16 live matrix case: Diagnostics + SchemaDiff + Governed NDJSON Export.
	t.Run("PostgreSQL-16", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()

		ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
			ContainerRequest: testcontainers.ContainerRequest{
				Image:        "postgres:16",
				ExposedPorts: []string{"5432/tcp"},
				Env: map[string]string{
					"POSTGRES_USER":     "pgadmin",
					"POSTGRES_PASSWORD": "pgadminpass123",
					"POSTGRES_DB":       "matrixdb",
				},
				WaitingFor: wait.ForLog("database system is ready to accept connections").
					WithOccurrence(2).WithStartupTimeout(90 * time.Second),
			},
			Started: true,
		})
		if err != nil {
			t.Fatalf("start postgres:16: %v", err)
		}
		t.Cleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer stopCancel()
			_ = ctr.Terminate(stopCtx)
		})

		host, _ := ctr.Host(ctx)
		mapped, _ := ctr.MappedPort(ctx, "5432/tcp")
		portNum, _ := strconv.Atoi(mapped.Port())

		adminDSN := fmt.Sprintf("postgres://pgadmin:pgadminpass123@%s:%d/matrixdb?sslmode=disable", host, portNum)
		adminConn, err := pgx.Connect(ctx, adminDSN)
		if err != nil {
			t.Fatalf("connect pg admin: %v", err)
		}
		defer func() { _ = adminConn.Close(ctx) }()

		for _, q := range []string{
			`CREATE ROLE ch_pg_ro NOSUPERUSER NOCREATEDB NOCREATEROLE LOGIN PASSWORD 'MatrixPGPass123!'`,
			`GRANT CONNECT ON DATABASE matrixdb TO ch_pg_ro`,
			`GRANT pg_monitor TO ch_pg_ro`,
			`CREATE SCHEMA src_app`,
			`CREATE SCHEMA dst_app`,
			`GRANT USAGE ON SCHEMA src_app, dst_app TO ch_pg_ro`,
			`CREATE TABLE src_app.orders (id bigint PRIMARY KEY, customer_name text NOT NULL, email text, secret_note text NOT NULL, amount_cents int NOT NULL)`,
			`CREATE TABLE dst_app.orders (id bigint PRIMARY KEY, customer_name text NOT NULL)`,
			`INSERT INTO src_app.orders VALUES (1, '=CMD()', 'alice@example.com', 'SECRET', 4200), (2, 'Bob', NULL, 'SECRET', 1500), (3, 'Carol', 'carol@example.com', 'SECRET', 9900)`,
			`GRANT SELECT ON ALL TABLES IN SCHEMA src_app TO ch_pg_ro`,
			`GRANT SELECT ON ALL TABLES IN SCHEMA dst_app TO ch_pg_ro`,
		} {
			if _, err := adminConn.Exec(ctx, q); err != nil {
				t.Fatalf("pg seed %q: %v", q, err)
			}
		}

		roDSN := fmt.Sprintf("postgres://ch_pg_ro:MatrixPGPass123!@%s:%d/matrixdb?sslmode=disable", host, portNum)
		diagPolicy := dbdiag.DSNPolicy{
			SSRF: netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
		}
		pin := dbdiag.TargetPin{Host: host, Port: portNum}
		collector := dbdiag.NewMultiEngineCollector()

		probeRes, err := collector.ProbeCredential(ctx, model.DBDiagEnginePostgreSQL, roDSN, model.DBDiagCredKindDiagnosticRO, diagPolicy)
		if err != nil {
			t.Fatalf("PG16 ProbeCredential failed: %v", err)
		}
		overviewRes, err := collector.CollectOverview(ctx, model.DBDiagEnginePostgreSQL, roDSN, diagPolicy, pin, model.DefaultDBDiagThresholds(), dbdiag.CollectOptions{})
		if err != nil {
			t.Fatalf("PG16 CollectOverview failed: %v", err)
		}
		sqRes, err := collector.CollectSlowQueries(ctx, model.DBDiagEnginePostgreSQL, roDSN, diagPolicy, pin, dbdiag.SlowQueryCollectOptions{Limit: 10})
		if err != nil {
			t.Fatalf("PG16 CollectSlowQueries failed: %v", err)
		}
		t.Logf("PG16 Diagnostics OK: version=%s status=%s slowQueriesStatus=%s", probeRes.Server.Version, overviewRes.Status, sqRes.SlowDigests.Status)

		target := model.QueryTarget{
			ResourceID: 200, DisplayName: "PostgreSQL-16", EnvironmentSlug: "staging", EnvironmentTier: model.EnvironmentTierStaging,
			ConnectionContext: model.QueryTargetConnectionContext{Engine: model.DataExportEnginePostgreSQL, Host: host, Port: portNum},
		}
		cred := model.QueryCredentialMetadata{
			ResourceID: 200, DatabaseName: "matrixdb", DefaultSchema: "src_app", Engine: model.DataExportEnginePostgreSQL,
			CredentialRef: "MATRIX_PG_RO", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
		}
		access := service.NewTargetAccessResolver(
			matrixMemoryTargetRepo{target: target},
			matrixMemoryCredRepo{cred: cred},
			matrixMemorySecretResolver{ref: "MATRIX_PG_RO", dsn: roDSN},
		)

		diffSvc := service.NewSchemaDiffService(access, nil, matrixNoopAuditRepo{}, nil)
		diffRes, err := diffSvc.Compare(ctx, service.AuthenticatedUser{ID: 1, Role: "admin"}, model.SchemaDiffRequest{
			SourceTargetID: 200, SourceDatabase: "matrixdb", SourceSchema: "src_app",
			TargetTargetID: 200, TargetDatabase: "matrixdb", TargetSchema: "dst_app",
		})
		if err != nil {
			t.Fatalf("PG16 SchemaDiff Compare failed: %v", err)
		}
		if len(diffRes.TableDiffs) != 1 || diffRes.TableDiffs[0].CombinedAlter == nil || diffRes.TableDiffs[0].CombinedAlter.SQL == "" {
			t.Fatalf("PG16 SchemaDiff unexpected result: %+v", diffRes.TableDiffs)
		}
		t.Logf("PG16 SchemaDiff OK: combinedAlter=%q", diffRes.TableDiffs[0].CombinedAlter.SQL)

		discRepo := matrixMemoryDisclosureRepo{
			policies: map[service.DisclosurePolicyScope]model.ResultDisclosurePolicy{
				{Database: "matrixdb", Schema: "src_app", Object: "orders", Column: "id"}:            {Mode: model.ResultDisclosureRawCopyAllowed},
				{Database: "matrixdb", Schema: "src_app", Object: "orders", Column: "customer_name"}: {Mode: model.ResultDisclosureRawCopyAllowed},
				{Database: "matrixdb", Schema: "src_app", Object: "orders", Column: "email"}:         {Mode: model.ResultDisclosureMaskedNoCopy},
			},
		}
		runner := service.NewDefaultDataExportRunner(access, nil, discRepo, nil)
		if _, err := runner.Preflight(ctx, service.DataExportPreflightInput{
			ActorUserID: 1, TargetResourceID: 200, DatabaseName: "matrixdb", SchemaName: "src_app",
			Statement: "SELECT id, secret_note FROM orders", MaxRows: 10,
		}); !errors.Is(err, service.ErrQueryDisclosureBlocked) {
			t.Fatalf("PG16 blocked col preflight = %v, want ErrQueryDisclosureBlocked", err)
		}

		pre, err := runner.Preflight(ctx, service.DataExportPreflightInput{
			ActorUserID: 1, TargetResourceID: 200, DatabaseName: "matrixdb", SchemaName: "src_app",
			Statement: "SELECT id, customer_name, email FROM orders ORDER BY id", MaxRows: 2,
		})
		if err != nil {
			t.Fatalf("PG16 valid Preflight failed: %v", err)
		}
		revID := uint64(2)
		execRes, err := runner.Execute(ctx, model.DataExportTicket{
			ID: 2, TargetResourceID: 200, TargetTier: model.EnvironmentTierStaging,
			Engine: model.DataExportEnginePostgreSQL, DatabaseName: "matrixdb", SchemaName: "src_app",
			Statement: pre.CanonicalStatement, StatementSHA256: pre.StatementSHA256,
			SpecSHA256: strings.Repeat("b", 64), Format: model.DataExportFormatJSON,
			MaxRows: 2, MaskingMode: model.DataExportMaskingModeRedactMasked,
			RequesterUserID: 1, ReviewerUserID: &revID,
		}, time.Now().UTC())
		if err != nil {
			t.Fatalf("PG16 Execute failed: %v", err)
		}
		if execRes.RowCount != 2 || !execRes.Truncated {
			t.Fatalf("PG16 rowCount=%d truncated=%v", execRes.RowCount, execRes.Truncated)
		}
		zr, err := zip.NewReader(bytes.NewReader(execRes.ZipBytes), int64(len(execRes.ZipBytes)))
		if err != nil {
			t.Fatalf("PG16 open zip: %v", err)
		}
		rc, _ := zr.File[0].Open()
		raw, _ := io.ReadAll(rc)
		_ = rc.Close()
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 2 {
			t.Fatalf("PG16 ndjson lines = %d, want 2", len(lines))
		}
		var row1, row2 map[string]any
		_ = json.Unmarshal([]byte(lines[0]), &row1)
		_ = json.Unmarshal([]byte(lines[1]), &row2)
		if row1["email"] != "[MASKED]" || row2["email"] != nil {
			t.Fatalf("PG16 masking/NULL mismatch: row1=%+v row2=%+v", row1, row2)
		}
		t.Logf("PG16 DataExport NDJSON ZIP OK: %d bytes, rows=%d truncated=%v", len(execRes.ZipBytes), execRes.RowCount, execRes.Truncated)
	})
}
