//go:build integration

package integration

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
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

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/totp"
)

func TestV112DataExports_LiveMySQLEndToEndLifecycleAndGuards(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v112_exports_it")
	adminDB := setupTestDB(t)

	const (
		targetSchema = "ch_v112_exp_target"
		roUser       = "ch_v112_exp_ro"
		roPass       = "export-ro-secret-v112"
		credRef      = "V112_EXPORT_TARGET_RO"
	)
	dropDatabase(t, adminDB, targetSchema)
	createDatabase(t, adminDB, targetSchema)
	t.Cleanup(func() { dropDatabase(t, adminDB, targetSchema) })

	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
			customer_name VARCHAR(128) NOT NULL,
			email VARCHAR(128) NULL,
			secret_note VARCHAR(128) NOT NULL,
			amount_cents INT NOT NULL
		) ENGINE=InnoDB
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		INSERT INTO %s.orders (customer_name, email, secret_note, amount_cents) VALUES
			('=HYPERLINK("http://evil.test")', 'alice@example.com', 'TOP_SECRET_1', 4200),
			('Bob Builder', NULL, 'TOP_SECRET_2', 1500),
			('Carol ThirdRow', 'carol@example.com', 'TOP_SECRET_3', 9900)
	`, targetSchema))

	mustExec(t, adminDB, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, roUser, roPass))
	t.Cleanup(func() { _, _ = adminDB.Exec(fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser)) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT ON %s.* TO '%s'@'%%'`, targetSchema, roUser))

	dsnCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse test dsn: %v", err)
	}
	dsnHost, dsnPortStr, err := net.SplitHostPort(dsnCfg.Addr)
	if err != nil {
		t.Fatalf("split dsn addr: %v", err)
	}
	dsnPort, _ := strconv.Atoi(dsnPortStr)

	roCfg := *dsnCfg
	roCfg.User = roUser
	roCfg.Passwd = roPass
	roCfg.DBName = targetSchema
	roCfg.MultiStatements = false
	roDSN := roCfg.FormatDSN()

	adminEmail := "v112-admin@example.com"
	adminID := insertAuthzTestUser(t, db, adminEmail, "admin")
	editorEmail := "v112-editor@example.com"
	_ = insertAuthzTestUser(t, db, editorEmail, "editor")
	viewerEmail := "v112-viewer@example.com"
	_ = insertAuthzTestUser(t, db, viewerEmail, "viewer")

	var stagingEnvID, prodEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("find nonprod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("find prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}

	resRepo := mysql.NewResourceRepository(db)
	stagingRes, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		Name: "v112-staging-mysql", DisplayName: "Orders Staging MySQL", ResourceType: "database_instance",
		EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create staging target: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(context.Background(), stagingRes.ID, "mysql", "8.0.40", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("upsert staging profile: %v", err)
	}

	prodRes, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		Name: "v112-prod-mysql", DisplayName: "Orders Prod MySQL", ResourceType: "database_instance",
		EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create prod target: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(context.Background(), prodRes.ID, "mysql", "8.0.40", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("upsert prod profile: %v", err)
	}

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret: authzIntegrationSecret,
	})
	defer parts.Close()
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, adminEmail, "secret123")
	editorToken := mustLogin(t, router, editorEmail, "secret123")
	viewerToken := mustLogin(t, router, viewerEmail, "secret123")

	// Store managed query credential secret & bind both staging and prod targets.
	rec := doWave2JSON(t, router, http.MethodPut, "/admin/query-credential-secrets/"+credRef, adminToken, map[string]any{
		"dsn": roDSN,
	})
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("upsert query credential secret = %d body=%s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		resID   uint64
		policy  string
		confirm bool
	}{
		{stagingRes.ID, "non_prod_only", false},
		{prodRes.ID, "all_environments", true},
	} {
		payload := map[string]any{
			"credentialRef": credRef, "enabled": true, "environmentPolicy": tc.policy,
		}
		if tc.confirm {
			payload["confirmAllEnvironments"] = true
		}
		rec = doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/query-targets/%d/credential", tc.resID), adminToken, payload)
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("bind target %d credential = %d body=%s", tc.resID, rec.Code, rec.Body.String())
		}
		for _, col := range []struct {
			name string
			mode string
		}{
			{"id", "raw_copy_allowed"},
			{"customer_name", "raw_copy_allowed"},
			{"amount_cents", "raw_copy_allowed"},
			{"email", "masked_no_copy"},
		} {
			pRec := doWave2JSON(t, router, http.MethodPost, "/query-disclosure-policies", adminToken, map[string]any{
				"targetResourceId": tc.resID,
				"databaseName":     targetSchema,
				"objectName":       "orders",
				"columnName":       col.name,
				"mode":             col.mode,
			})
			if pRec.Code != http.StatusCreated {
				t.Fatalf("create disclosure policy %s = %d body=%s", col.name, pRec.Code, pRec.Body.String())
			}
		}
	}

	// 1. Viewer cannot submit export tickets.
	rec = doWave2JSON(t, router, http.MethodPost, "/data-exports", viewerToken, map[string]any{
		"targetResourceId": stagingRes.ID, "databaseName": targetSchema,
		"statement": "SELECT id, customer_name FROM orders", "format": "csv", "reason": "viewer attempt",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer submit = %d, want 403", rec.Code)
	}

	// 2. Unconfigured column (secret_note) fails closed at submission.
	rec = doWave2JSON(t, router, http.MethodPost, "/data-exports", editorToken, map[string]any{
		"targetResourceId": stagingRes.ID, "databaseName": targetSchema,
		"statement": "SELECT id, secret_note FROM orders", "format": "csv", "reason": "should block",
	})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "query_result_disclosure_blocked") {
		t.Fatalf("blocked col submit = %d body=%s, want 403 query_result_disclosure_blocked", rec.Code, rec.Body.String())
	}

	// 3. Masked column in WHERE clause fails closed (no blind predicate oracle).
	rec = doWave2JSON(t, router, http.MethodPost, "/data-exports", editorToken, map[string]any{
		"targetResourceId": stagingRes.ID, "databaseName": targetSchema,
		"statement": "SELECT id FROM orders WHERE email = 'alice@example.com'", "format": "csv", "reason": "masked predicate",
	})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "query_result_disclosure_blocked") {
		t.Fatalf("masked WHERE col submit = %d body=%s, want 403 query_result_disclosure_blocked", rec.Code, rec.Body.String())
	}

	// 4. Valid CSV export with maxRows=2 (3 rows exist -> truncated=true) and masked email.
	rec = doWave2JSON(t, router, http.MethodPost, "/data-exports", editorToken, map[string]any{
		"targetResourceId": stagingRes.ID,
		"databaseName":     targetSchema,
		"statement":        "SELECT id, customer_name, email, amount_cents FROM orders ORDER BY id",
		"format":           "csv",
		"maxRows":          2,
		"maxDownloads":     1,
		"ttlHours":         12,
		"reason":           "reconcile top staging orders",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("valid CSV submit = %d body=%s", rec.Code, rec.Body.String())
	}
	var csvTicket model.DataExportTicket
	if err := json.NewDecoder(rec.Body).Decode(&csvTicket); err != nil {
		t.Fatalf("decode csv ticket: %v", err)
	}
	if csvTicket.Status != model.DataExportStatusPendingApproval || len(csvTicket.MaskedColumns) != 1 || csvTicket.MaskedColumns[0] != "email" {
		t.Fatalf("unexpected submitted csv ticket: %+v", csvTicket)
	}

	// 5. Wrong specSha256 rejected with 409 data_export_conflict.
	rec = doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/data-exports/%d/approve", csvTicket.ID), adminToken, map[string]any{
		"expectedSpecSha256": strings.Repeat("0", 64), "note": "bad pin",
	})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "data_export_conflict") {
		t.Fatalf("stale spec approve = %d body=%s", rec.Code, rec.Body.String())
	}

	// 6. Admin approves staging ticket -> worker executes & encrypts ZIP.
	rec = doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/data-exports/%d/approve", csvTicket.ID), adminToken, map[string]any{
		"expectedSpecSha256": csvTicket.SpecSHA256, "note": "approved for audit",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("approve csv ticket = %d body=%s", rec.Code, rec.Body.String())
	}

	waitForExportStatus := func(id uint64, want string) model.DataExportTicket {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			g := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/data-exports/%d", id), editorToken, nil)
			if g.Code == http.StatusOK {
				var cur model.DataExportTicket
				_ = json.NewDecoder(g.Body).Decode(&cur)
				if cur.Status == want {
					return cur
				}
				if cur.Status == model.DataExportStatusFailed && want != model.DataExportStatusFailed {
					t.Fatalf("ticket %d unexpectedly failed: code=%q msg=%q", id, cur.ErrorCode, cur.ErrorMessage)
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for export %d status=%s", id, want)
		return model.DataExportTicket{}
	}

	readyTicket := waitForExportStatus(csvTicket.ID, model.DataExportStatusReady)
	if readyTicket.RowCount != 2 || !readyTicket.Truncated || readyTicket.ArtifactBytes == 0 || readyTicket.ArtifactSHA256 == "" {
		t.Fatalf("unexpected ready ticket metadata: %+v", readyTicket)
	}

	// Verify ciphertext is sealed binary CHB1 envelope with zero plaintext email leakage.
	var storedCipher []byte
	if err := db.QueryRow(`SELECT ciphertext FROM data_export_artifacts WHERE export_id = ?`, csvTicket.ID).Scan(&storedCipher); err != nil {
		t.Fatalf("read stored artifact ciphertext: %v", err)
	}
	if !bytes.HasPrefix(storedCipher, []byte("CHB1")) || bytes.Contains(storedCipher, []byte("alice@example.com")) || bytes.Contains(storedCipher, []byte("Bob Builder")) {
		t.Fatalf("stored artifact not properly encrypted (prefix=%q len=%d)", string(storedCipher[:min(4, len(storedCipher))]), len(storedCipher))
	}

	// 7. Non-requester admin cannot download requester's export (403 forbidden).
	dlAdminReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/data-exports/%d/download", csvTicket.ID), nil)
	dlAdminReq.Header.Set("Authorization", "Bearer "+adminToken)
	dlAdminRec := httptest.NewRecorder()
	router.ServeHTTP(dlAdminRec, dlAdminReq)
	if dlAdminRec.Code != http.StatusForbidden {
		t.Fatalf("admin download = %d body=%s, want 403", dlAdminRec.Code, dlAdminRec.Body.String())
	}

	// 8. Requester downloads ZIP -> verify contents, formula neutralization, masking, manifest, and ciphertext purge!
	dlReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/data-exports/%d/download", csvTicket.ID), nil)
	dlReq.Header.Set("Authorization", "Bearer "+editorToken)
	dlRec := httptest.NewRecorder()
	router.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("requester download = %d body=%s", dlRec.Code, dlRec.Body.String())
	}
	if dlRec.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("content-type = %q, want application/zip", dlRec.Header().Get("Content-Type"))
	}
	zipBytes := dlRec.Body.Bytes()
	sum := sha256.Sum256(zipBytes)
	if hex.EncodeToString(sum[:]) != readyTicket.ArtifactSHA256 {
		t.Fatalf("download ZIP SHA-256 mismatch")
	}

	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("open downloaded ZIP: %v", err)
	}
	if len(zr.File) != 2 || zr.File[0].Name != "export.csv" || zr.File[1].Name != "manifest.json" {
		t.Fatalf("unexpected zip entries: %+v", zr.File)
	}
	rc, _ := zr.File[0].Open()
	csvRows, err := csv.NewReader(rc).ReadAll()
	_ = rc.Close()
	if err != nil {
		t.Fatalf("parse downloaded csv: %v", err)
	}
	if len(csvRows) != 3 {
		t.Fatalf("csv rows = %d, want 3 (header + 2 capped rows)", len(csvRows))
	}
	if csvRows[1][1] != `'=HYPERLINK("http://evil.test")` || csvRows[1][2] != "[MASKED]" {
		t.Fatalf("row 1 neutralization/masking failed: %+v", csvRows[1])
	}
	if csvRows[2][1] != "Bob Builder" || csvRows[2][2] != "" {
		t.Fatalf("row 2 NULL preservation failed: %+v", csvRows[2])
	}

	mrc, _ := zr.File[1].Open()
	mRaw, _ := io.ReadAll(mrc)
	_ = mrc.Close()
	var manifest model.DataExportManifest
	if err := json.Unmarshal(mRaw, &manifest); err != nil {
		t.Fatalf("parse manifest.json: %v", err)
	}
	if manifest.RowCount != 2 || !manifest.Truncated || len(manifest.MaskedColumns) != 1 || manifest.MaskedColumns[0] != "email" {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}

	// Artifact ciphertext row must be HARD-DELETED once maxDownloads reached.
	var artCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM data_export_artifacts WHERE export_id = ?`, csvTicket.ID).Scan(&artCount); err != nil {
		t.Fatalf("count remaining artifacts: %v", err)
	}
	if artCount != 0 {
		t.Fatalf("remaining artifact rows = %d, want 0 after consumption", artCount)
	}

	// Second download must return 409 data_export_conflict.
	dlReq2 := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/data-exports/%d/download", csvTicket.ID), nil)
	dlReq2.Header.Set("Authorization", "Bearer "+editorToken)
	dlRec2 := httptest.NewRecorder()
	router.ServeHTTP(dlRec2, dlReq2)
	if dlRec2.Code != http.StatusConflict {
		t.Fatalf("second download = %d, want 409", dlRec2.Code)
	}

	// 9. NDJSON export + Revoke purges ciphertext immediately.
	rec = doWave2JSON(t, router, http.MethodPost, "/data-exports", editorToken, map[string]any{
		"targetResourceId": stagingRes.ID, "databaseName": targetSchema,
		"statement": "SELECT id, email FROM orders ORDER BY id", "format": "json", "maxRows": 10, "reason": "ndjson revoke test",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("ndjson submit = %d body=%s", rec.Code, rec.Body.String())
	}
	var jsonTicket model.DataExportTicket
	_ = json.NewDecoder(rec.Body).Decode(&jsonTicket)
	rec = doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/data-exports/%d/approve", jsonTicket.ID), adminToken, map[string]any{
		"expectedSpecSha256": jsonTicket.SpecSHA256,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("ndjson approve = %d body=%s", rec.Code, rec.Body.String())
	}
	_ = waitForExportStatus(jsonTicket.ID, model.DataExportStatusReady)
	rec = doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/data-exports/%d/revoke", jsonTicket.ID), adminToken, map[string]any{
		"note": "revoked in audit drill",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d body=%s", rec.Code, rec.Body.String())
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM data_export_artifacts WHERE export_id = ?`, jsonTicket.ID).Scan(&artCount)
	if artCount != 0 {
		t.Fatalf("revoked artifact not purged: %d", artCount)
	}

	// 10. Production target requires fresh Step-Up TOTP on admin approval.
	enrollRec := doWave2JSON(t, router, http.MethodPost, "/me/mfa/totp/enroll", adminToken, nil)
	if enrollRec.Code != http.StatusOK {
		t.Fatalf("admin mfa enroll = %d body=%s", enrollRec.Code, enrollRec.Body.String())
	}
	var enrollOut struct {
		Secret string `json:"secret"`
	}
	_ = json.NewDecoder(enrollRec.Body).Decode(&enrollOut)
	codeNow, err := totp.GenerateCode(enrollOut.Secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("generate totp: %v", err)
	}
	verRec := doWave2JSON(t, router, http.MethodPost, "/me/mfa/totp/verify", adminToken, map[string]any{"code": codeNow})
	if verRec.Code != http.StatusOK {
		t.Fatalf("admin mfa verify = %d body=%s", verRec.Code, verRec.Body.String())
	}
	// Reset last_used_step back by 2 steps so the next GenerateCode is a fresh single-use TOTP step.
	mustExec(t, db, `UPDATE user_mfa_totp SET last_used_step = last_used_step - 2 WHERE user_id = ?`, adminID)

	rec = doWave2JSON(t, router, http.MethodPost, "/data-exports", editorToken, map[string]any{
		"targetResourceId": prodRes.ID, "databaseName": targetSchema,
		"statement": "SELECT id, amount_cents FROM orders ORDER BY id", "format": "csv", "maxRows": 100, "reason": "prod finance export",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("prod submit = %d body=%s", rec.Code, rec.Body.String())
	}
	var prodTicket model.DataExportTicket
	_ = json.NewDecoder(rec.Body).Decode(&prodTicket)
	if !prodTicket.RequiresStepUpTOTP {
		t.Fatalf("expected requiresStepUpTotp=true for production ticket")
	}
	rec = doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/data-exports/%d/approve", prodTicket.ID), adminToken, map[string]any{
		"expectedSpecSha256": prodTicket.SpecSHA256,
	})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "data_export_step_up_required") {
		t.Fatalf("prod approve without totp = %d body=%s, want 403 data_export_step_up_required", rec.Code, rec.Body.String())
	}
	stepCode, err := totp.GenerateCode(enrollOut.Secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("generate step-up totp: %v", err)
	}
	rec = doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/data-exports/%d/approve", prodTicket.ID), adminToken, map[string]any{
		"expectedSpecSha256": prodTicket.SpecSHA256, "totpCode": stepCode,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("prod approve with valid totp = %d body=%s", rec.Code, rec.Body.String())
	}
	_ = waitForExportStatus(prodTicket.ID, model.DataExportStatusReady)

	// 11. Live disclosure tightening between submit and execution fails closed.
	rec = doWave2JSON(t, router, http.MethodPost, "/data-exports", editorToken, map[string]any{
		"targetResourceId": stagingRes.ID, "databaseName": targetSchema,
		"statement": "SELECT id, customer_name FROM orders ORDER BY id", "format": "csv", "reason": "tighten policy race test",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("tighten submit = %d body=%s", rec.Code, rec.Body.String())
	}
	var tightenTicket model.DataExportTicket
	_ = json.NewDecoder(rec.Body).Decode(&tightenTicket)
	// Delete customer_name disclosure policy before approving.
	delRec := doWave2JSON(t, router, http.MethodDelete, fmt.Sprintf("/query-disclosure-policies?targetResourceId=%d&databaseName=%s&objectName=orders&columnName=customer_name", stagingRes.ID, targetSchema), adminToken, nil)
	if delRec.Code != http.StatusNoContent && delRec.Code != http.StatusOK {
		t.Fatalf("delete disclosure policy = %d body=%s", delRec.Code, delRec.Body.String())
	}
	rec = doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/data-exports/%d/approve", tightenTicket.ID), adminToken, map[string]any{
		"expectedSpecSha256": tightenTicket.SpecSHA256,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("approve tighten ticket = %d body=%s", rec.Code, rec.Body.String())
	}
	failedTicket := waitForExportStatus(tightenTicket.ID, model.DataExportStatusFailed)
	if failedTicket.ErrorCode != "query_result_disclosure_blocked" {
		t.Fatalf("tightened ticket errorCode = %q, want query_result_disclosure_blocked", failedTicket.ErrorCode)
	}

	// 12. TTL expiry sweep purges artifact row and transitions ready -> expired.
	mustExec(t, db, `UPDATE data_export_requests SET expires_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 1 MINUTE) WHERE id = ?`, prodTicket.ID)
	swept, err := parts.DataExportWorker.SweepOnce(context.Background())
	if err != nil || swept < 1 {
		t.Fatalf("SweepOnce = (%d, %v), want >= 1", swept, err)
	}
	var expStatus string
	_ = db.QueryRow(`SELECT status FROM data_export_requests WHERE id = ?`, prodTicket.ID).Scan(&expStatus)
	_ = db.QueryRow(`SELECT COUNT(*) FROM data_export_artifacts WHERE export_id = ?`, prodTicket.ID).Scan(&artCount)
	if expStatus != model.DataExportStatusExpired || artCount != 0 {
		t.Fatalf("expiry sweep failed: status=%q artCount=%d", expStatus, artCount)
	}
}

func TestV112DataExports_LivePostgreSQLMaskingAndNDJSON(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v112_exports_pg_it")
	pgFix := newPGDiscFixture(t)

	adminEmail := "v112-pg-admin@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	editorEmail := "v112-pg-editor@example.com"
	_ = insertAuthzTestUser(t, db, editorEmail, "editor")

	var stagingEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("find nonprod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}

	resRepo := mysql.NewResourceRepository(db)
	pgRes, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		Name: "v112-staging-pg", DisplayName: "Orders Staging PG", ResourceType: "database_instance",
		EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create pg target: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(context.Background(), pgRes.ID, "postgresql", "16", pgFix.host, pgFix.port, "primary"); err != nil {
		t.Fatalf("upsert pg profile: %v", err)
	}

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:     authzIntegrationSecret,
		PGHTTPEntries: true,
	})
	defer parts.Close()
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, adminEmail, "secret123")
	editorToken := mustLogin(t, router, editorEmail, "secret123")

	const pgCredRef = "V112_PG_EXPORT_RO"
	pgDSN := pgKeywordDSN(pgFix.host, pgFix.port, pgFix.db, pgDiscRole, pgStmtPassword, 5)
	rec := doWave2JSON(t, router, http.MethodPut, "/admin/query-credential-secrets/"+pgCredRef, adminToken, map[string]any{
		"dsn": pgDSN,
	})
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("upsert pg cred secret = %d body=%s", rec.Code, rec.Body.String())
	}
	rec = doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/query-targets/%d/credential?database=%s", pgRes.ID, pgFix.db), adminToken, map[string]any{
		"defaultSchema": "app",
		"credentialRef": pgCredRef, "enabled": true, "environmentPolicy": "non_prod_only",
	})
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("bind pg target cred = %d body=%s", rec.Code, rec.Body.String())
	}
	for _, col := range []struct {
		name string
		mode string
	}{
		{"id", "raw_copy_allowed"},
		{"qty", "raw_copy_allowed"},
		{"note", "masked_no_copy"},
	} {
		pRec := doWave2JSON(t, router, http.MethodPost, "/query-disclosure-policies", adminToken, map[string]any{
			"targetResourceId": pgRes.ID, "databaseName": pgFix.db, "schemaName": "app",
			"objectName": "orders", "columnName": col.name, "mode": col.mode,
		})
		if pRec.Code != http.StatusCreated {
			t.Fatalf("create pg disclosure policy %s = %d body=%s", col.name, pRec.Code, pRec.Body.String())
		}
	}

	// Missing schemaName must fail validation for PostgreSQL.
	rec = doWave2JSON(t, router, http.MethodPost, "/data-exports", editorToken, map[string]any{
		"targetResourceId": pgRes.ID, "databaseName": pgFix.db,
		"statement": "SELECT id, qty, note FROM orders ORDER BY id", "format": "json", "reason": "missing pg schema",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing pg schemaName = %d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// Valid PostgreSQL NDJSON export with explicit schemaName="app".
	rec = doWave2JSON(t, router, http.MethodPost, "/data-exports", editorToken, map[string]any{
		"targetResourceId": pgRes.ID, "databaseName": pgFix.db, "schemaName": "app",
		"statement": "SELECT id, qty, note FROM orders ORDER BY id", "format": "json", "maxRows": 100, "reason": "pg ndjson reconciliation",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("pg submit = %d body=%s", rec.Code, rec.Body.String())
	}
	var ticket model.DataExportTicket
	_ = json.NewDecoder(rec.Body).Decode(&ticket)
	if ticket.Engine != "postgresql" || ticket.SchemaName != "app" || len(ticket.MaskedColumns) != 1 || ticket.MaskedColumns[0] != "note" {
		t.Fatalf("unexpected pg ticket: %+v", ticket)
	}

	rec = doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/data-exports/%d/approve", ticket.ID), adminToken, map[string]any{
		"expectedSpecSha256": ticket.SpecSHA256,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("pg approve = %d body=%s", rec.Code, rec.Body.String())
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		g := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/data-exports/%d", ticket.ID), editorToken, nil)
		if g.Code == http.StatusOK {
			var cur model.DataExportTicket
			_ = json.NewDecoder(g.Body).Decode(&cur)
			if cur.Status == model.DataExportStatusReady {
				ticket = cur
				break
			}
			if cur.Status == model.DataExportStatusFailed {
				t.Fatalf("pg export failed: code=%q msg=%q", cur.ErrorCode, cur.ErrorMessage)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if ticket.Status != model.DataExportStatusReady || ticket.RowCount != 2 || ticket.Truncated {
		t.Fatalf("pg export did not become ready with 2 rows: %+v", ticket)
	}

	dlReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/data-exports/%d/download", ticket.ID), nil)
	dlReq.Header.Set("Authorization", "Bearer "+editorToken)
	dlRec := httptest.NewRecorder()
	router.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("pg download = %d body=%s", dlRec.Code, dlRec.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(dlRec.Body.Bytes()), int64(dlRec.Body.Len()))
	if err != nil {
		t.Fatalf("open pg zip: %v", err)
	}
	if len(zr.File) != 2 || zr.File[0].Name != "export.ndjson" || zr.File[1].Name != "manifest.json" {
		t.Fatalf("unexpected pg zip entries: %+v", zr.File)
	}
	rc, _ := zr.File[0].Open()
	ndjsonBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	lines := strings.Split(strings.TrimSpace(string(ndjsonBytes)), "\n")
	if len(lines) != 2 {
		t.Fatalf("pg ndjson lines = %d, want 2; raw=%s", len(lines), string(ndjsonBytes))
	}
	if lines[0] != `{"id":"1","qty":"10","note":"[MASKED]"}` || lines[1] != `{"id":"2","qty":"20","note":null}` {
		t.Fatalf("unexpected pg ndjson output:\n%s", string(ndjsonBytes))
	}
}

func TestV112DataExports_ReadCommittedTargetSerialization(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v112_rc_it")

	var envID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID); err != nil {
		t.Fatalf("find env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}
	reqUserID := insertAuthzTestUser(t, db, "v112-rc-req@example.com", "editor")
	revUserID := insertAuthzTestUser(t, db, "v112-rc-rev@example.com", "admin")

	resRepo := mysql.NewResourceRepository(db)
	resA, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		ResourceType: "database_instance", Name: "rc-target-a", DisplayName: "rc-target-a",
		EnvironmentID: envID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create resA: %v", err)
	}
	resB, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		ResourceType: "database_instance", Name: "rc-target-b", DisplayName: "rc-target-b",
		EnvironmentID: envID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create resB: %v", err)
	}

	// Open a dedicated pool pinned to READ-COMMITTED via DSN parameter so every
	// session runs at READ COMMITTED without mutating global server settings.
	rcCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse global dsn: %v", err)
	}
	rcCfg.DBName = "ch_v112_rc_it"
	if rcCfg.Params == nil {
		rcCfg.Params = map[string]string{}
	}
	rcCfg.Params["transaction_isolation"] = "'READ-COMMITTED'"
	rcDB, err := sql.Open("mysql", rcCfg.FormatDSN())
	if err != nil {
		t.Fatalf("open rc pool: %v", err)
	}
	t.Cleanup(func() { _ = rcDB.Close() })
	rcDB.SetMaxOpenConns(8)

	var iso string
	if err := rcDB.QueryRowContext(ctx, `SELECT @@SESSION.transaction_isolation`).Scan(&iso); err != nil {
		t.Fatalf("read session isolation: %v", err)
	}
	if iso != "READ-COMMITTED" {
		t.Fatalf("expected READ-COMMITTED session isolation, got %q", iso)
	}

	repo := mysql.NewDataExportRepository(rcDB)
	now := time.Now().UTC().Truncate(time.Microsecond)
	seedApproved := func(targetID uint64, suffix string) uint64 {
		t.Helper()
		rec, err := repo.CreateWithAudit(ctx, service.DataExportCreateRecord{
			TargetResourceID: targetID, Engine: model.DataExportEngineMySQL, DatabaseName: "orders",
			Statement: "SELECT 1", StatementSHA256: strings.Repeat(suffix, 64), StatementPreview: "SELECT 1",
			SpecSHA256: strings.Repeat(suffix, 64), Format: model.DataExportFormatCSV, MaxRows: 100,
			MaskingMode: model.DataExportMaskingModeRedactMasked, TTLHours: 24, MaxDownloads: 1,
			Reason: "read committed race test", ProjectedColumns: []string{"1"}, MaskedColumns: []string{},
			RequesterUserID: reqUserID,
		}, now)
		if err != nil {
			t.Fatalf("create ticket %s: %v", suffix, err)
		}
		if _, err := rcDB.ExecContext(ctx, `
			UPDATE data_export_requests
			   SET status = 'approved', approved_at = ?, reviewer_user_id = ?
			 WHERE id = ?
		`, now, revUserID, rec.ID); err != nil {
			t.Fatalf("approve ticket %d: %v", rec.ID, err)
		}
		return rec.ID
	}

	_ = seedApproved(resA.ID, "a")
	_ = seedApproved(resA.ID, "b")
	tB1 := seedApproved(resB.ID, "c")

	type claimOut struct {
		ticket  model.DataExportTicket
		claimed bool
		err     error
	}
	results := make(chan claimOut, 4)
	start := make(chan struct{})
	for i := 0; i < 4; i++ {
		workerID := fmt.Sprintf("rc-worker-%d", i)
		go func() {
			<-start
			tk, ok, err := repo.ClaimNextApproved(ctx, workerID, time.Minute, now)
			results <- claimOut{ticket: tk, claimed: ok, err: err}
		}()
	}
	close(start)

	claimedA, claimedB := 0, 0
	for i := 0; i < 4; i++ {
		r := <-results
		if r.err != nil {
			t.Fatalf("concurrent ClaimNextApproved error: %v", r.err)
		}
		if !r.claimed {
			continue
		}
		if r.ticket.TargetResourceID == resA.ID {
			claimedA++
		} else if r.ticket.TargetResourceID == resB.ID {
			claimedB++
		}
	}
	if claimedA != 1 {
		t.Fatalf("READ COMMITTED concurrent claims for resA = %d, want strictly 1", claimedA)
	}
	if claimedB == 0 {
		tk, ok, err := repo.ClaimNextApproved(ctx, "rc-worker-follow", time.Minute, now)
		if err != nil || !ok || tk.ID != tB1 {
			t.Fatalf("expected resB ticket %d to claim independently while resA is running; got ok=%v tk=%+v err=%v", tB1, ok, tk, err)
		}
		claimedB = 1
	}
	if claimedB != 1 {
		t.Fatalf("expected resB to proceed independently, claimedB=%d", claimedB)
	}
}
