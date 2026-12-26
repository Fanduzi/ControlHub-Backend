//go:build integration

package integration

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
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

type itXLSXWorksheet struct {
	Rows []struct {
		R     uint64 `xml:"r,attr"`
		Cells []struct {
			R    string  `xml:"r,attr"`
			T    string  `xml:"t,attr"`
			V    *string `xml:"v"`
			Text *string `xml:"is>t"`
		} `xml:"c"`
	} `xml:"sheetData>row"`
	AutoFilter *struct {
		Ref string `xml:"ref,attr"`
	} `xml:"autoFilter"`
}

func decodeDownloadedXLSXArchive(t *testing.T, zipBytes []byte) (model.DataExportManifest, itXLSXWorksheet, string) {
	t.Helper()
	outer, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("open outer zip: %v", err)
	}
	if len(outer.File) != 2 || outer.File[0].Name != "export.xlsx" || outer.File[1].Name != "manifest.json" {
		t.Fatalf("unexpected outer zip entries: %+v", outer.File)
	}
	if outer.File[0].Method != zip.Store {
		t.Fatalf("outer export.xlsx method = %d, want zip.Store", outer.File[0].Method)
	}
	rc0, _ := outer.File[0].Open()
	xlsxBytes, _ := io.ReadAll(rc0)
	_ = rc0.Close()

	rc1, _ := outer.File[1].Open()
	mRaw, _ := io.ReadAll(rc1)
	_ = rc1.Close()
	var manifest model.DataExportManifest
	if err := json.Unmarshal(mRaw, &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	sum := sha256.Sum256(xlsxBytes)
	if manifest.Format != model.DataExportFormatXLSX || manifest.DataFile != "export.xlsx" ||
		manifest.DataFileSHA256 != hex.EncodeToString(sum[:]) || manifest.DataFileBytes != int64(len(xlsxBytes)) {
		t.Fatalf("manifest mismatch: %+v", manifest)
	}

	inner, err := zip.NewReader(bytes.NewReader(xlsxBytes), int64(len(xlsxBytes)))
	if err != nil {
		t.Fatalf("open inner export.xlsx: %v", err)
	}
	var rawSheet string
	for _, f := range inner.File {
		if f.Name == "xl/worksheets/sheet1.xml" {
			pr, _ := f.Open()
			b, _ := io.ReadAll(pr)
			_ = pr.Close()
			rawSheet = string(b)
		}
	}
	if rawSheet == "" {
		t.Fatal("export.xlsx missing xl/worksheets/sheet1.xml")
	}
	if strings.Contains(rawSheet, "<f") {
		t.Fatalf("export.xlsx must never contain <f> formula elements: %s", rawSheet)
	}
	var sheet itXLSXWorksheet
	if err := xml.Unmarshal([]byte(rawSheet), &sheet); err != nil {
		t.Fatalf("unmarshal sheet1.xml: %v", err)
	}
	return manifest, sheet, rawSheet
}

func TestV1250GovernedXLSXDataExportMySQLAndPG(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v1250_xlsx_it")
	adminDB := setupTestDB(t)

	// 1. Seed MySQL target with formula payload, masked email, SQL NULL, and 64-bit snowflake ID.
	const (
		mysqlSchema = "ch_v1250_xlsx_mysql"
		mysqlROUser = "ch_v1250_xlsx_ro"
		mysqlROPass = "xlsx-ro-pass-v1250"
		mysqlRef    = "V1250_XLSX_MYSQL_RO"
	)
	dropDatabase(t, adminDB, mysqlSchema)
	createDatabase(t, adminDB, mysqlSchema)
	t.Cleanup(func() { dropDatabase(t, adminDB, mysqlSchema) })
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id BIGINT UNSIGNED NOT NULL PRIMARY KEY,
			customer_name VARCHAR(128) NOT NULL,
			email VARCHAR(128) NULL,
			amount_cents INT NOT NULL
		) ENGINE=InnoDB
	`, mysqlSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		INSERT INTO %s.orders (id, customer_name, email, amount_cents) VALUES
			(9007199254740993, '=HYPERLINK("http://evil.test")', 'alice@example.com', 14900),
			(42, 'Bob Builder', NULL, -250)
	`, mysqlSchema))
	mustExec(t, adminDB, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, mysqlROUser))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, mysqlROUser, mysqlROPass))
	t.Cleanup(func() { _, _ = adminDB.Exec(fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, mysqlROUser)) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT ON %s.* TO '%s'@'%%'`, mysqlSchema, mysqlROUser))

	dsnCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatal(err)
	}
	mysqlHost, mysqlPortStr, _ := net.SplitHostPort(dsnCfg.Addr)
	mysqlPort, _ := strconv.Atoi(mysqlPortStr)
	roCfg := *dsnCfg
	roCfg.User = mysqlROUser
	roCfg.Passwd = mysqlROPass
	roCfg.DBName = mysqlSchema
	roCfg.MultiStatements = false
	mysqlRODSN := roCfg.FormatDSN()

	// 2. Seed PostgreSQL 16 Testcontainers target.
	pgCtx, pgCancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer pgCancel()
	pgCont, err := pgc.Run(pgCtx, "postgres:16-alpine",
		pgc.WithDatabase("xlsx_pg_db"),
		pgc.WithUsername("pgadmin"),
		pgc.WithPassword("pgadmin_xlsx_123"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(60*time.Second),
		),
	)
	if err != nil {
		t.Fatalf("start postgres:16-alpine: %v", err)
	}
	testcontainers.CleanupContainer(t, pgCont)
	pgHost, err := pgCont.Host(pgCtx)
	if err != nil {
		t.Fatal(err)
	}
	pgMapped, err := pgCont.MappedPort(pgCtx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	pgPort, err := strconv.Atoi(pgMapped.Port())
	if err != nil {
		t.Fatal(err)
	}
	pgAdminDSN := fmt.Sprintf("postgres://pgadmin:pgadmin_xlsx_123@%s:%d/xlsx_pg_db?sslmode=disable", pgHost, pgPort)
	pgConn, err := pgx.Connect(pgCtx, pgAdminDSN)
	if err != nil {
		t.Fatalf("connect pg admin: %v", err)
	}
	for _, stmt := range []string{
		`CREATE ROLE ch_xlsx_pg_ro LOGIN PASSWORD 'pg_xlsx_ro_pass'`,
		`GRANT CONNECT ON DATABASE xlsx_pg_db TO ch_xlsx_pg_ro`,
		`GRANT USAGE ON SCHEMA public TO ch_xlsx_pg_ro`,
		`CREATE TABLE public.invoices (id BIGINT PRIMARY KEY, label TEXT NOT NULL, email TEXT NULL, total_cents INTEGER NOT NULL)`,
		`INSERT INTO public.invoices (id, label, email, total_cents) VALUES (9007199254740993, '+SUM(A1:A2)', 'carol@pg.test', 8800), (7, 'Clean PG', NULL, 1200)`,
		`GRANT SELECT ON TABLE public.invoices TO ch_xlsx_pg_ro`,
	} {
		if _, err := pgConn.Exec(pgCtx, stmt); err != nil {
			t.Fatalf("pg seed %q: %v", stmt, err)
		}
	}
	_ = pgConn.Close(pgCtx)
	const pgRef = "V1250_XLSX_PG_RO"
	pgRODSN := fmt.Sprintf("postgres://ch_xlsx_pg_ro:pg_xlsx_ro_pass@%s:%d/xlsx_pg_db?sslmode=disable", pgHost, pgPort)

	// 3. Boot ControlHub with Prometheus metrics enabled to verify format="xlsx" counter!
	adminEmail := "v1250-xlsx-admin@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	editorEmail := "v1250-xlsx-editor@example.com"
	_ = insertAuthzTestUser(t, db, editorEmail, "editor")

	var stagingEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	resRepo := mysql.NewResourceRepository(db)
	mysqlRes, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		Name: "v1250-xlsx-mysql", DisplayName: "XLSX MySQL", ResourceType: "database_instance",
		EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(context.Background(), mysqlRes.ID, "mysql", "8.0.40", mysqlHost, mysqlPort, "primary"); err != nil {
		t.Fatal(err)
	}
	pgRes, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		Name: "v1250-xlsx-pg", DisplayName: "XLSX PG16", ResourceType: "database_instance",
		EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(context.Background(), pgRes.ID, "postgresql", "16", pgHost, pgPort, "primary"); err != nil {
		t.Fatal(err)
	}

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:      authzIntegrationSecret,
		MetricsEnabled: true,
	})
	defer parts.Close()
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, adminEmail, "secret123")
	editorToken := mustLogin(t, router, editorEmail, "secret123")

	for ref, dsn := range map[string]string{mysqlRef: mysqlRODSN, pgRef: pgRODSN} {
		rec := doWave2JSON(t, router, http.MethodPut, "/admin/query-credential-secrets/"+ref, adminToken, map[string]any{"dsn": dsn})
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("put secret %s = %d %s", ref, rec.Code, rec.Body.String())
		}
	}
	if rec := doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/query-targets/%d/credential", mysqlRes.ID), adminToken, map[string]any{
		"credentialRef": mysqlRef, "enabled": true, "environmentPolicy": "non_prod_only",
	}); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("bind mysql cred = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/query-targets/%d/credential?database=xlsx_pg_db", pgRes.ID), adminToken, map[string]any{
		"credentialRef": pgRef, "enabled": true, "environmentPolicy": "non_prod_only", "defaultSchema": "public",
	}); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("bind pg cred = %d %s", rec.Code, rec.Body.String())
	}

	for _, pol := range []map[string]any{
		{"targetResourceId": mysqlRes.ID, "databaseName": mysqlSchema, "objectName": "orders", "columnName": "id", "mode": "raw_copy_allowed"},
		{"targetResourceId": mysqlRes.ID, "databaseName": mysqlSchema, "objectName": "orders", "columnName": "customer_name", "mode": "raw_copy_allowed"},
		{"targetResourceId": mysqlRes.ID, "databaseName": mysqlSchema, "objectName": "orders", "columnName": "email", "mode": "masked_no_copy"},
		{"targetResourceId": mysqlRes.ID, "databaseName": mysqlSchema, "objectName": "orders", "columnName": "amount_cents", "mode": "raw_copy_allowed"},
		{"targetResourceId": pgRes.ID, "databaseName": "xlsx_pg_db", "schemaName": "public", "objectName": "invoices", "columnName": "id", "mode": "raw_copy_allowed"},
		{"targetResourceId": pgRes.ID, "databaseName": "xlsx_pg_db", "schemaName": "public", "objectName": "invoices", "columnName": "label", "mode": "raw_copy_allowed"},
		{"targetResourceId": pgRes.ID, "databaseName": "xlsx_pg_db", "schemaName": "public", "objectName": "invoices", "columnName": "email", "mode": "masked_no_copy"},
		{"targetResourceId": pgRes.ID, "databaseName": "xlsx_pg_db", "schemaName": "public", "objectName": "invoices", "columnName": "total_cents", "mode": "raw_copy_allowed"},
	} {
		rec := doWave2JSON(t, router, http.MethodPost, "/query-disclosure-policies", adminToken, pol)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create policy %+v = %d %s", pol, rec.Code, rec.Body.String())
		}
	}

	runXLSXExport := func(name string, payload map[string]any) (model.DataExportManifest, itXLSXWorksheet) {
		t.Helper()
		sub := doWave2JSON(t, router, http.MethodPost, "/data-exports", editorToken, payload)
		if sub.Code != http.StatusCreated {
			t.Fatalf("%s submit = %d %s", name, sub.Code, sub.Body.String())
		}
		var ticket model.DataExportTicket
		if err := json.Unmarshal(sub.Body.Bytes(), &ticket); err != nil {
			t.Fatal(err)
		}
		if ticket.Format != model.DataExportFormatXLSX {
			t.Fatalf("%s format = %q, want xlsx", name, ticket.Format)
		}
		app := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/data-exports/%d/approve", ticket.ID), adminToken, map[string]any{
			"expectedSpecSha256": ticket.SpecSHA256,
		})
		if app.Code != http.StatusOK {
			t.Fatalf("%s approve = %d %s", name, app.Code, app.Body.String())
		}

		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			g := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/data-exports/%d", ticket.ID), editorToken, nil)
			if g.Code == http.StatusOK {
				var cur model.DataExportTicket
				_ = json.Unmarshal(g.Body.Bytes(), &cur)
				if cur.Status == model.DataExportStatusReady {
					break
				}
				if cur.Status == model.DataExportStatusFailed {
					t.Fatalf("%s worker failed: code=%q msg=%q", name, cur.ErrorCode, cur.ErrorMessage)
				}
			}
			time.Sleep(100 * time.Millisecond)
		}

		dlReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/data-exports/%d/download", ticket.ID), nil)
		dlReq.Header.Set("Authorization", "Bearer "+editorToken)
		dlRec := httptest.NewRecorder()
		router.ServeHTTP(dlRec, dlReq)
		if dlRec.Code != http.StatusOK || dlRec.Header().Get("Content-Type") != "application/zip" {
			t.Fatalf("%s download = %d ct=%q body=%s", name, dlRec.Code, dlRec.Header().Get("Content-Type"), dlRec.Body.String())
		}
		manifest, sheet, _ := decodeDownloadedXLSXArchive(t, dlRec.Body.Bytes())
		return manifest, sheet
	}

	// Verify MySQL XLSX export end-to-end.
	mManifest, mSheet := runXLSXExport("mysql", map[string]any{
		"targetResourceId": mysqlRes.ID,
		"databaseName":     mysqlSchema,
		"statement":        "SELECT id, customer_name, email, amount_cents FROM orders ORDER BY id DESC",
		"format":           "xlsx",
		"maxRows":          10,
		"reason":           "v1.25.0 live MySQL xlsx export verification",
	})
	if mManifest.RowCount != 2 || len(mSheet.Rows) != 3 || mSheet.AutoFilter == nil || mSheet.AutoFilter.Ref != "A1:D3" {
		t.Fatalf("unexpected mysql xlsx structure: manifest=%+v sheet=%+v", mManifest, mSheet)
	}
	// Row 1: 64-bit snowflake ID stays lossless inlineStr, formula neutralized, email masked, amount numeric!
	r1 := mSheet.Rows[1]
	if r1.Cells[0].T != "inlineStr" || *r1.Cells[0].Text != "9007199254740993" {
		t.Fatalf("mysql 64-bit ID cell = %+v, want inlineStr 9007199254740993", r1.Cells[0])
	}
	if r1.Cells[1].T != "inlineStr" || *r1.Cells[1].Text != `'=HYPERLINK("http://evil.test")` {
		t.Fatalf("mysql formula cell = %+v", r1.Cells[1])
	}
	if r1.Cells[2].T != "inlineStr" || *r1.Cells[2].Text != "[MASKED]" {
		t.Fatalf("mysql masked cell = %+v", r1.Cells[2])
	}
	if r1.Cells[3].T != "n" || *r1.Cells[3].V != "14900" {
		t.Fatalf("mysql numeric cell = %+v", r1.Cells[3])
	}
	// Row 2: 42 numeric, email NULL omitted -> only 3 <c> elements (A3, B3, D3)!
	r2 := mSheet.Rows[2]
	if len(r2.Cells) != 3 || r2.Cells[0].T != "n" || *r2.Cells[0].V != "42" || r2.Cells[2].R != "D3" || r2.Cells[2].T != "n" || *r2.Cells[2].V != "-250" {
		t.Fatalf("mysql row 2 (NULL omission + numeric) failed: %+v", r2.Cells)
	}

	// Verify PostgreSQL XLSX export end-to-end.
	pManifest, pSheet := runXLSXExport("postgresql", map[string]any{
		"targetResourceId": pgRes.ID,
		"databaseName":     "xlsx_pg_db",
		"schemaName":       "public",
		"statement":        "SELECT id, label, email, total_cents FROM invoices ORDER BY id DESC",
		"format":           "xlsx",
		"maxRows":          10,
		"reason":           "v1.25.0 live PostgreSQL xlsx export verification",
	})
	if pManifest.RowCount != 2 || len(pSheet.Rows) != 3 {
		t.Fatalf("unexpected pg xlsx structure: manifest=%+v sheet=%+v", pManifest, pSheet)
	}
	pr1 := pSheet.Rows[1]
	if pr1.Cells[0].T != "inlineStr" || *pr1.Cells[0].Text != "9007199254740993" ||
		pr1.Cells[1].T != "inlineStr" || *pr1.Cells[1].Text != `'+SUM(A1:A2)` ||
		pr1.Cells[2].T != "inlineStr" || *pr1.Cells[2].Text != "[MASKED]" ||
		pr1.Cells[3].T != "n" || *pr1.Cells[3].V != "8800" {
		t.Fatalf("pg row 1 verification failed: %+v", pr1.Cells)
	}
	pr2 := pSheet.Rows[2]
	if len(pr2.Cells) != 3 || pr2.Cells[0].T != "n" || *pr2.Cells[0].V != "7" || pr2.Cells[2].R != "D3" || pr2.Cells[2].T != "n" || *pr2.Cells[2].V != "1200" {
		t.Fatalf("pg row 2 verification failed: %+v", pr2.Cells)
	}

	// Verify Prometheus metrics recorded format="xlsx" (NOT miscounted as "csv").
	mReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	mRec := httptest.NewRecorder()
	router.ServeHTTP(mRec, mReq)
	metricsBody := mRec.Body.String()
	for _, want := range []string{
		`controlhub_data_export_downloads_total{engine="mysql",format="xlsx"} 1`,
		`controlhub_data_export_downloads_total{engine="postgresql",format="xlsx"} 1`,
	} {
		if !strings.Contains(metricsBody, want) {
			t.Fatalf("/metrics missing %q", want)
		}
	}
}
