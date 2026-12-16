//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
)

func TestV1121UXPolish_ChangesScopedExecCredsBulkDisclosureAndWorkbenchErrors(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v1121_ux_it")
	adminDB := setupTestDB(t)

	const (
		targetSchema = "ch_v1121_wb_target"
		roUser       = "ch_v1121_wb_ro"
		roPass       = "wb-ro-secret-v1121"
		credRef      = "V1121_WB_TARGET_RO"
	)
	dropDatabase(t, adminDB, targetSchema)
	createDatabase(t, adminDB, targetSchema)
	t.Cleanup(func() { dropDatabase(t, adminDB, targetSchema) })

	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
			email VARCHAR(128) NULL,
			secret_note VARCHAR(128) NOT NULL
		) ENGINE=InnoDB
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		INSERT INTO %s.orders (email, secret_note) VALUES ('alice@example.com', 'CLASSIFIED')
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

	adminEmail := "v1121-admin@example.com"
	adminID := insertAuthzTestUser(t, db, adminEmail, "admin")
	editorEmail := "v1121-editor@example.com"
	editorID := insertAuthzTestUser(t, db, editorEmail, "editor")
	viewerEmail := "v1121-viewer@example.com"
	_ = insertAuthzTestUser(t, db, viewerEmail, "viewer")

	mustExec(t, db, `UPDATE users SET display_name = 'Admin Lead' WHERE id = ?`, adminID)
	mustExec(t, db, `UPDATE users SET display_name = 'Editor Dev' WHERE id = ?`, editorID)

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
	stagingRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1121-staging-db", DisplayName: "Orders Staging DB", ResourceType: "database_instance",
		EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create staging resource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, stagingRes.ID, "mysql", "8.0.40", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("upsert staging profile: %v", err)
	}

	prodRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1121-prod-db", DisplayName: "Orders Prod DB", ResourceType: "database_instance",
		EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create prod resource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, prodRes.ID, "mysql", "8.0.40", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("upsert prod profile: %v", err)
	}

	// Scope editor to stagingEnvID ONLY so we verify scoped /db-execution-credentials filtering.
	teamRes, err := db.Exec(`INSERT INTO teams (slug, name, description, version, created_at, updated_at) VALUES ('v1121-staging', 'V1121 Staging', '', 1, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))`)
	if err != nil {
		t.Fatalf("insert staging team: %v", err)
	}
	teamID, _ := teamRes.LastInsertId()
	mustExec(t, db, `INSERT INTO team_members (team_id, user_id, role, source) VALUES (?, ?, 'member', 'manual')`, teamID, editorID)
	mustExec(t, db, `INSERT INTO team_scopes (team_id, environment_id, owner_id) VALUES (?, ?, NULL)`, teamID, stagingEnvID)
	mustExec(t, db, `UPDATE users SET access_mode = 'scoped' WHERE id = ?`, editorID)

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret: authzIntegrationSecret,
	})
	defer parts.Close()
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, adminEmail, "secret123")
	editorToken := mustLogin(t, router, editorEmail, "secret123")
	viewerToken := mustLogin(t, router, viewerEmail, "secret123")

	// 1. POST /changes with executionKind validation & enriched response + FOR UPDATE OF c compatibility.
	t.Run("changes executionKind and enrichment", func(t *testing.T) {
		// Reject managed_sql for non-SQL changeType.
		rec := doWave2JSON(t, router, http.MethodPost, "/changes", editorToken, map[string]any{
			"title":              "Bad managed SQL deploy",
			"description":        "Should fail validation",
			"changeType":         "deployment",
			"executionKind":      "managed_sql",
			"riskLevel":          "low",
			"resourceId":         stagingRes.ID,
			"scopeEnvironmentId": stagingEnvID,
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("managed_sql + deployment = %d body=%s, want 400", rec.Code, rec.Body.String())
		}

		// Create managed_sql database_dml change.
		rec = doWave2JSON(t, router, http.MethodPost, "/changes", editorToken, map[string]any{
			"title":              "Backfill staging order status",
			"description":        "Managed SQL backfill",
			"changeType":         "database_dml",
			"executionKind":      "managed_sql",
			"riskLevel":          "low",
			"resourceId":         stagingRes.ID,
			"scopeEnvironmentId": stagingEnvID,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create managed_sql change = %d body=%s", rec.Code, rec.Body.String())
		}
		var managedChange model.ChangeRequest
		if err := json.NewDecoder(rec.Body).Decode(&managedChange); err != nil {
			t.Fatalf("decode managed change: %v", err)
		}
		if managedChange.ExecutionKind != model.ChangeExecutionKindManagedSQL {
			t.Fatalf("executionKind = %q, want managed_sql", managedChange.ExecutionKind)
		}
		if managedChange.RequesterEmail == nil || *managedChange.RequesterEmail != editorEmail {
			t.Fatalf("requesterEmail = %v, want %q", managedChange.RequesterEmail, editorEmail)
		}
		if managedChange.RequesterDisplayName == nil || *managedChange.RequesterDisplayName != "Editor Dev" {
			t.Fatalf("requesterDisplayName = %v, want Editor Dev", managedChange.RequesterDisplayName)
		}
		if managedChange.ResourceName == nil || *managedChange.ResourceName != "v1121-staging-db" {
			t.Fatalf("resourceName = %v, want v1121-staging-db", managedChange.ResourceName)
		}
		if managedChange.ResourceDisplayName == nil || *managedChange.ResourceDisplayName != "Orders Staging DB" {
			t.Fatalf("resourceDisplayName = %v, want Orders Staging DB", managedChange.ResourceDisplayName)
		}

		// PATCH managed_sql draft (exercises FOR UPDATE OF c with LEFT JOINs on MySQL 8.0).
		rec = doWave2JSON(t, router, http.MethodPatch, fmt.Sprintf("/changes/%d", managedChange.ID), editorToken, map[string]any{
			"title": "Backfill staging order status (v2)",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("patch managed_sql draft = %d body=%s", rec.Code, rec.Body.String())
		}
		// Reject changing a managed_sql draft to deployment.
		rec = doWave2JSON(t, router, http.MethodPatch, fmt.Sprintf("/changes/%d", managedChange.ID), editorToken, map[string]any{
			"changeType": "deployment",
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("patch managed_sql changeType=deployment = %d body=%s, want 400", rec.Code, rec.Body.String())
		}

		// Create manual change (omitted executionKind defaults to manual), submit, and approve -> approver fields populated.
		rec = doWave2JSON(t, router, http.MethodPost, "/changes", editorToken, map[string]any{
			"title":              "Manual config change",
			"description":        "Defaults to manual",
			"changeType":         "config",
			"riskLevel":          "low",
			"resourceId":         stagingRes.ID,
			"scopeEnvironmentId": stagingEnvID,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create manual change = %d body=%s", rec.Code, rec.Body.String())
		}
		var manualChange model.ChangeRequest
		_ = json.NewDecoder(rec.Body).Decode(&manualChange)
		if manualChange.ExecutionKind != model.ChangeExecutionKindManual {
			t.Fatalf("default executionKind = %q, want manual", manualChange.ExecutionKind)
		}

		rec = doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", manualChange.ID), editorToken, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("submit manual change = %d body=%s", rec.Code, rec.Body.String())
		}
		rec = doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", manualChange.ID), adminToken, map[string]any{})
		if rec.Code != http.StatusOK {
			t.Fatalf("approve manual change = %d body=%s", rec.Code, rec.Body.String())
		}
		var approved model.ChangeRequest
		_ = json.NewDecoder(rec.Body).Decode(&approved)
		if approved.ApproverEmail == nil || *approved.ApproverEmail != adminEmail {
			t.Fatalf("approverEmail = %v, want %q", approved.ApproverEmail, adminEmail)
		}
		if approved.ApproverDisplayName == nil || *approved.ApproverDisplayName != "Admin Lead" {
			t.Fatalf("approverDisplayName = %v, want Admin Lead", approved.ApproverDisplayName)
		}

		// List endpoint also returns enriched fields.
		rec = doWave2JSON(t, router, http.MethodGet, "/changes", adminToken, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /changes = %d body=%s", rec.Code, rec.Body.String())
		}
		var listResp model.ChangeRequestListResponse
		_ = json.NewDecoder(rec.Body).Decode(&listResp)
		foundApproved := false
		for _, item := range listResp.Items {
			if item.ID == manualChange.ID {
				foundApproved = true
				if item.RequesterEmail == nil || *item.RequesterEmail != editorEmail ||
					item.ApproverEmail == nil || *item.ApproverEmail != adminEmail ||
					item.ResourceName == nil || *item.ResourceName != "v1121-staging-db" {
					t.Fatalf("GET /changes missing enriched fields: %+v", item)
				}
			}
		}
		if !foundApproved {
			t.Fatalf("approved change %d missing from GET /changes", manualChange.ID)
		}
	})

	// 2. Scoped non-secret GET /db-execution-credentials.
	t.Run("scoped db execution credentials", func(t *testing.T) {
		seedCred := func(name, secretRef string, resID uint64, enabled int) {
			t.Helper()
			mustExec(t, db, `
				INSERT INTO db_execution_credentials (
					name, resource_id, engine, bound_host, bound_port,
					allowed_databases_json, allowed_modes_json, max_dml_rows_per_change,
					secret_ref, dsn_ciphertext, key_id, enabled, version, policy_version,
					created_by_user_id, rotated_at, created_at, updated_at
				) VALUES (
					?, ?, 'mysql', ?, ?,
					JSON_ARRAY(?), JSON_ARRAY('dml_single_tx', 'dml_batched'), 50000,
					?, 'cv1.k1.ciphertext', 'k1', ?, 1, 1,
					?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), UTC_TIMESTAMP(6)
				)
			`, name, resID, dsnHost, dsnPort, targetSchema, secretRef, enabled, adminID)
		}
		seedCred("staging-enabled", "11111111111111111111111111111111", stagingRes.ID, 1)
		seedCred("staging-disabled", "22222222222222222222222222222222", stagingRes.ID, 0)
		seedCred("prod-enabled", "33333333333333333333333333333333", prodRes.ID, 1)

		// Viewer rejected.
		rec := doWave2JSON(t, router, http.MethodGet, "/db-execution-credentials", viewerToken, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("viewer GET /db-execution-credentials = %d, want 403", rec.Code)
		}

		// Scoped editor sees ONLY staging-enabled (not disabled, not out-of-scope prod).
		rec = doWave2JSON(t, router, http.MethodGet, "/db-execution-credentials", editorToken, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("editor GET /db-execution-credentials = %d body=%s", rec.Code, rec.Body.String())
		}
		raw := rec.Body.String()
		for _, forbidden := range []string{"boundHost", "boundPort", "secretRef", "keyId", "dsnCiphertext", "ciphertext"} {
			if strings.Contains(raw, forbidden) {
				t.Fatalf("scoped response leaked %q: %s", forbidden, raw)
			}
		}
		var edList model.DBExecCredentialSummaryListResponse
		if err := json.Unmarshal([]byte(raw), &edList); err != nil {
			t.Fatalf("decode editor creds: %v", err)
		}
		if len(edList.Items) != 1 || edList.Items[0].Name != "staging-enabled" || edList.Items[0].ResourceName != "v1121-staging-db" {
			t.Fatalf("editor scoped creds = %+v, want only staging-enabled", edList.Items)
		}

		// Global admin sees both enabled creds, and ?resourceId filters to one.
		rec = doWave2JSON(t, router, http.MethodGet, "/db-execution-credentials", adminToken, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("admin GET /db-execution-credentials = %d body=%s", rec.Code, rec.Body.String())
		}
		var adList model.DBExecCredentialSummaryListResponse
		_ = json.NewDecoder(rec.Body).Decode(&adList)
		if len(adList.Items) != 2 {
			t.Fatalf("admin enabled creds = %d, want 2", len(adList.Items))
		}
		rec = doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/db-execution-credentials?resourceId=%d", prodRes.ID), adminToken, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("admin filtered GET /db-execution-credentials = %d body=%s", rec.Code, rec.Body.String())
		}
		var prodList model.DBExecCredentialSummaryListResponse
		_ = json.NewDecoder(rec.Body).Decode(&prodList)
		if len(prodList.Items) != 1 || prodList.Items[0].Name != "prod-enabled" {
			t.Fatalf("filtered prod creds = %+v, want only prod-enabled", prodList.Items)
		}
	})

	// 3. Bulk disclosure policy + workbench unknown column (400) vs blocked column details (403) + AuditEvent.actorEmail.
	t.Run("bulk disclosure policy workbench errors and audit actorEmail", func(t *testing.T) {
		rec := doWave2JSON(t, router, http.MethodPut, "/admin/query-credential-secrets/"+credRef, adminToken, map[string]any{
			"dsn": roDSN,
		})
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("upsert query secret = %d body=%s", rec.Code, rec.Body.String())
		}
		rec = doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/query-targets/%d/credential", stagingRes.ID), adminToken, map[string]any{
			"credentialRef": credRef, "enabled": true, "environmentPolicy": "non_prod_only",
		})
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("bind target credential = %d body=%s", rec.Code, rec.Body.String())
		}

		// Bulk upsert 3 columns.
		rec = doWave2JSON(t, router, http.MethodPut, "/query-disclosure-policies/bulk", adminToken, map[string]any{
			"targetResourceId": stagingRes.ID,
			"databaseName":     targetSchema,
			"items": []map[string]any{
				{"objectName": "orders", "columnName": "id", "mode": "raw_copy_allowed"},
				{"objectName": "orders", "columnName": "email", "mode": "masked_no_copy"},
				{"objectName": "orders", "columnName": "secret_note", "mode": "raw_copy_allowed"},
			},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("bulk disclosure upsert #1 = %d body=%s", rec.Code, rec.Body.String())
		}
		var bulk1 model.ResultDisclosurePolicyBulkResponse
		_ = json.NewDecoder(rec.Body).Decode(&bulk1)
		if bulk1.Upserted != 3 || bulk1.Deleted != 0 || bulk1.Total != 3 {
			t.Fatalf("bulk1 = %+v, want upserted=3 deleted=0 total=3", bulk1)
		}

		// Bulk update: change email -> raw_copy_allowed and block secret_note (must DELETE row!).
		rec = doWave2JSON(t, router, http.MethodPut, "/query-disclosure-policies/bulk", adminToken, map[string]any{
			"targetResourceId": stagingRes.ID,
			"databaseName":     targetSchema,
			"items": []map[string]any{
				{"objectName": "orders", "columnName": "email", "mode": "raw_copy_allowed"},
				{"objectName": "orders", "columnName": "secret_note", "mode": "blocked"},
			},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("bulk disclosure upsert #2 = %d body=%s", rec.Code, rec.Body.String())
		}
		var bulk2 model.ResultDisclosurePolicyBulkResponse
		_ = json.NewDecoder(rec.Body).Decode(&bulk2)
		if bulk2.Upserted != 1 || bulk2.Deleted != 1 || bulk2.Total != 2 {
			t.Fatalf("bulk2 = %+v, want upserted=1 deleted=1 total=2", bulk2)
		}

		// Verify absent=blocked invariant in MySQL.
		var blockedRows, secretNoteRows int
		if err := db.QueryRow(`SELECT COUNT(*) FROM query_result_disclosure_policies WHERE mode = 'blocked'`).Scan(&blockedRows); err != nil {
			t.Fatalf("count blocked disclosure policies: %v", err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM query_result_disclosure_policies WHERE target_resource_id = ? AND column_name = 'secret_note'`, stagingRes.ID).Scan(&secretNoteRows); err != nil {
			t.Fatalf("count secret_note disclosure policies: %v", err)
		}
		if blockedRows != 0 || secretNoteRows != 0 {
			t.Fatalf("expected 0 blocked rows and 0 secret_note rows, got blocked=%d secret_note=%d", blockedRows, secretNoteRows)
		}

		// Verify AuditEvent.actorEmail on GET /audit-events for bulk_updated.
		rec = doWave2JSON(t, router, http.MethodGet, "/audit-events?eventType=query.disclosure_policy.bulk_updated", adminToken, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /audit-events = %d body=%s", rec.Code, rec.Body.String())
		}
		var auditResp struct {
			Items []model.AuditEvent `json:"items"`
		}
		_ = json.NewDecoder(rec.Body).Decode(&auditResp)
		if len(auditResp.Items) < 2 {
			t.Fatalf("expected >= 2 bulk_updated audit events, got %d", len(auditResp.Items))
		}
		if auditResp.Items[0].ActorEmail == nil || *auditResp.Items[0].ActorEmail != adminEmail {
			t.Fatalf("AuditEvent.actorEmail = %v, want %q", auditResp.Items[0].ActorEmail, adminEmail)
		}

		// Workbench unknown column -> 400 validation_failed (NOT 403/500) naming the unknown column.
		rec = doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", stagingRes.ID), adminToken, map[string]any{
			"statement": "SELECT no_such_col FROM orders",
		})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"validation_failed"`) || !strings.Contains(rec.Body.String(), "no_such_col") {
			t.Fatalf("unknown column execute = %d body=%s, want 400 validation_failed naming no_such_col", rec.Code, rec.Body.String())
		}

		// Workbench blocked column -> 403 query_result_disclosure_blocked with details map.
		rec = doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", stagingRes.ID), adminToken, map[string]any{
			"statement": "SELECT id, secret_note FROM orders",
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("blocked column execute = %d body=%s, want 403", rec.Code, rec.Body.String())
		}
		var errBody struct {
			Error   string            `json:"error"`
			Message string            `json:"message"`
			Details map[string]string `json:"details"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&errBody); err != nil {
			t.Fatalf("decode blocked error: %v", err)
		}
		if errBody.Error != "query_result_disclosure_blocked" {
			t.Fatalf("error = %q, want query_result_disclosure_blocked", errBody.Error)
		}
		if errBody.Details["orders.secret_note"] != "missing_policy" {
			t.Fatalf("details = %+v, want orders.secret_note=missing_policy", errBody.Details)
		}

		// Untyped data export disclosure refusal (multi-table projection with marker literal) must NOT echo raw SQL or marker.
		rec = doWave2JSON(t, router, http.MethodPost, "/data-exports", adminToken, map[string]any{
			"targetResourceId": stagingRes.ID,
			"databaseName":     targetSchema,
			"statement":        "SELECT a.id FROM orders a, orders b WHERE a.email = 'MARKER_LEAK_EXPORT_999'",
			"format":           "csv",
			"reason":           "untyped disclosure refusal check",
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("untyped export refusal = %d body=%s, want 403", rec.Code, rec.Body.String())
		}
		exportRefusalRaw := rec.Body.String()
		if !strings.Contains(exportRefusalRaw, `"query_result_disclosure_blocked"`) {
			t.Fatalf("untyped export refusal missing error code: %s", exportRefusalRaw)
		}
		if strings.Contains(exportRefusalRaw, "SELECT a.id") || strings.Contains(exportRefusalRaw, "MARKER_LEAK_EXPORT_999") {
			t.Fatalf("untyped export refusal echoed raw SQL or marker literal: %s", exportRefusalRaw)
		}
	})
}

func TestV1121UXPolish_DiagSnapshotZeroValuesAndDataExportWorkerAuditAttribution(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v1121_diag_exp_it")

	adminEmail := "v1121-de-admin@example.com"
	adminID := insertAuthzTestUser(t, db, adminEmail, "admin")
	reqUserID := insertAuthzTestUser(t, db, "v1121-de-editor@example.com", "editor")

	var envID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID); err != nil {
		t.Fatalf("find env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}
	res, err := mysql.NewResourceRepository(db).CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1121-diag-db", DisplayName: "Diag DB", ResourceType: "database_instance",
		EnvironmentID: envID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create resource: %v", err)
	}

	// 1. Diagnostic overview snapshot preserves explicit 0 metrics (not NULL!).
	t.Run("diagnostic snapshot preserves zero metrics", func(t *testing.T) {
		credExec, err := db.Exec(`
			INSERT INTO db_diagnostic_credentials (
				name, engine, credential_kind, secret_ref, dsn_ciphertext, key_id,
				created_by_user_id, rotated_at, created_at, updated_at
			) VALUES (
				'v1121-diag-cred', 'postgresql', 'diagnostic_ro', '0123456789abcdef0123456789abcdef', 'cv1.k1.ct', 'k1',
				?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), UTC_TIMESTAMP(6)
			)
		`, adminID)
		if err != nil {
			t.Fatalf("insert diag credential: %v", err)
		}
		credID, _ := credExec.LastInsertId()
		mustExec(t, db, `
			INSERT INTO db_diagnostic_targets (
				resource_id, target_generation, engine, bound_host, bound_port,
				diag_credential_id, thresholds_json, enabled, created_by_user_id, created_at, updated_at
			) VALUES (
				?, 1, 'postgresql', '127.0.0.1', 5432, ?, '{}', 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6)
			)
		`, res.ID, credID, adminID)

		diagRepo := mysql.NewDBDiagnosticsRepository(db)
		zero := uint64(0)
		deadlocks := uint64(10)
		t1 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Minute)

		// Snapshot 1 establishes deadlock baseline = 10.
		_, err = diagRepo.RecordOverviewSnapshot(ctx, service.DBDiagOverviewSnapshotWrite{
			ResourceID:          res.ID,
			ExpectedGeneration:  1,
			Engine:              "postgresql",
			ServerFlavor:        "postgresql",
			CapturedAt:          t1,
			Status:              "healthy",
			ActiveSessions:      &zero,
			BlockedSessions:     &zero,
			MaxLockWaitMs:       &zero,
			MaxTrxAgeSec:        &zero,
			DeadlockTotal:       &deadlocks,
			DeadlockMeasuredAt:  &t1,
			PGInactiveSlotCount: &zero,
			SummaryJSON:         fmt.Sprintf(`{"deadlockTotal":10,"deadlockMeasuredAt":%q}`, service.FormatDBDiagMeasuredAt(t1)),
		})
		if err != nil {
			t.Fatalf("record baseline snapshot: %v", err)
		}

		// Snapshot 2 has same deadlock count -> deadlock_delta = 0, and all 5 other counters = 0.
		wr, err := diagRepo.RecordOverviewSnapshot(ctx, service.DBDiagOverviewSnapshotWrite{
			ResourceID:          res.ID,
			ExpectedGeneration:  1,
			Engine:              "postgresql",
			ServerFlavor:        "postgresql",
			CapturedAt:          t2,
			Status:              "healthy",
			ActiveSessions:      &zero,
			BlockedSessions:     &zero,
			MaxLockWaitMs:       &zero,
			MaxTrxAgeSec:        &zero,
			DeadlockTotal:       &deadlocks,
			DeadlockMeasuredAt:  &t2,
			PGInactiveSlotCount: &zero,
			SummaryJSON:         fmt.Sprintf(`{"deadlockTotal":10,"deadlockMeasuredAt":%q}`, service.FormatDBDiagMeasuredAt(t2)),
		})
		if err != nil {
			t.Fatalf("record zero snapshot: %v", err)
		}
		if wr.DeadlockDelta == nil || *wr.DeadlockDelta != 0 {
			t.Fatalf("wr.DeadlockDelta = %v, want 0", wr.DeadlockDelta)
		}

		items, total, err := diagRepo.ListSnapshots(ctx, res.ID, 1, 1, 10)
		if err != nil || total != 2 || len(items) != 2 {
			t.Fatalf("ListSnapshots = (%d, %d, %v), want 2", len(items), total, err)
		}
		latest := items[0]
		if latest.ActiveSessions == nil || *latest.ActiveSessions != 0 ||
			latest.BlockedSessions == nil || *latest.BlockedSessions != 0 ||
			latest.MaxLockWaitMs == nil || *latest.MaxLockWaitMs != 0 ||
			latest.MaxTrxAgeSec == nil || *latest.MaxTrxAgeSec != 0 ||
			latest.DeadlockDelta == nil || *latest.DeadlockDelta != 0 ||
			latest.PGInactiveSlotCount == nil || *latest.PGInactiveSlotCount != 0 {
			t.Fatalf("expected non-nil 0 metrics in ListSnapshots, got %+v", latest)
		}
	})

	// 2. Data Export worker terminal events record actor_user_id = NULL with requesterUserId & workerId in changes.
	t.Run("data export worker audit attribution", func(t *testing.T) {
		exportRepo := mysql.NewDataExportRepository(db)
		now := time.Now().UTC().Truncate(time.Microsecond)

		seedRunning := func(suffix, worker string, leaseExpires time.Time) uint64 {
			t.Helper()
			tk, err := exportRepo.CreateWithAudit(ctx, service.DataExportCreateRecord{
				TargetResourceID: res.ID, Engine: model.DataExportEngineMySQL, DatabaseName: "orders",
				Statement: "SELECT 1", StatementSHA256: strings.Repeat(suffix, 64), StatementPreview: "SELECT 1",
				SpecSHA256: strings.Repeat(suffix, 64), Format: model.DataExportFormatCSV, MaxRows: 100,
				MaskingMode: model.DataExportMaskingModeRedactMasked, TTLHours: 24, MaxDownloads: 1,
				Reason: "v1121 worker audit test", ProjectedColumns: []string{"1"}, MaskedColumns: []string{},
				RequesterUserID: reqUserID,
			}, now)
			if err != nil {
				t.Fatalf("create export %s: %v", suffix, err)
			}
			mustExec(t, db, `
				UPDATE data_export_requests
				   SET status = 'running', approved_at = ?, reviewer_user_id = ?,
				       lease_owner = ?, lease_expires_at = ?
				 WHERE id = ?
			`, now, adminID, worker, leaseExpires, tk.ID)
			return tk.ID
		}

		idReady := seedRunning("1", "worker-ready-1", now.Add(time.Minute))
		idFail := seedRunning("2", "worker-fail-2", now.Add(time.Minute))
		idReap := seedRunning("3", "worker-stale-3", now.Add(-time.Minute))

		ok, err := exportRepo.CompleteWithArtifact(ctx, idReady, "worker-ready-1", "k1", []byte("CHB1payload"), strings.Repeat("a", 64), 11, 1, false, []string{"id"}, []string{}, now)
		if err != nil || !ok {
			t.Fatalf("CompleteWithArtifact = (%v, %v), want (true, nil)", ok, err)
		}
		ok, err = exportRepo.FailRunning(ctx, idFail, "worker-fail-2", "query_timeout", "timed out", now)
		if err != nil || !ok {
			t.Fatalf("FailRunning = (%v, %v), want (true, nil)", ok, err)
		}
		engines, err := exportRepo.SweepExpiredRunningLeases(ctx, now)
		if err != nil || len(engines) != 1 {
			t.Fatalf("SweepExpiredRunningLeases = (%v, %v), want 1 engine", engines, err)
		}
		_ = idReap

		// Verify DB actor_user_id IS NULL and changes contain requesterUserId & workerId.
		for _, tc := range []struct {
			eventType string
			workerID  string
		}{
			{"data_export.ready", "worker-ready-1"},
			{"data_export.failed", "worker-fail-2"},
			{"data_export.failed", "worker-stale-3"},
		} {
			var actorID sql.NullInt64
			var changesRaw string
			if err := db.QueryRow(`
				SELECT actor_user_id, changes
				  FROM audit_events
				 WHERE event_type = ?
				   AND changes LIKE ?
				 ORDER BY id DESC
				 LIMIT 1
			`, tc.eventType, "%"+tc.workerID+"%").Scan(&actorID, &changesRaw); err != nil {
				t.Fatalf("query audit %s/%s: %v", tc.eventType, tc.workerID, err)
			}
			if actorID.Valid {
				t.Fatalf("%s/%s actor_user_id = %d, want NULL (system worker)", tc.eventType, tc.workerID, actorID.Int64)
			}
			if !strings.Contains(changesRaw, `"requesterUserId"`) || !strings.Contains(changesRaw, tc.workerID) {
				t.Fatalf("%s/%s changes_json = %s, want requesterUserId and %q", tc.eventType, tc.workerID, changesRaw, tc.workerID)
			}
		}

		// Verify GET /audit-events returns nil ActorEmail for system worker events.
		deps, parts := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret})
		defer parts.Close()
		router := api.NewRouter(deps)
		adminToken := mustLogin(t, router, adminEmail, "secret123")
		rec := doWave2JSON(t, router, http.MethodGet, "/audit-events?eventType=data_export.ready", adminToken, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /audit-events data_export.ready = %d body=%s", rec.Code, rec.Body.String())
		}
		var list struct {
			Items []model.AuditEvent `json:"items"`
		}
		_ = json.NewDecoder(rec.Body).Decode(&list)
		if len(list.Items) == 0 {
			t.Fatal("missing data_export.ready audit event")
		}
		if list.Items[0].ActorUserID != nil || list.Items[0].ActorEmail != nil {
			t.Fatalf("system worker audit event should have nil actorUserId & actorEmail, got %+v", list.Items[0])
		}
	})
}

func TestV1121UXPolish_PGUnknownColumnBlockedDetailsAndBulkPolicy(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v1121_pg_it")
	pgFix := newPGDiscFixture(t)

	adminEmail := "v1121-pg-admin@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")

	var stagingEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("find nonprod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}

	resRepo := mysql.NewResourceRepository(db)
	pgRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1121-staging-pg", DisplayName: "Orders Staging PG", ResourceType: "database_instance",
		EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create pg resource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, pgRes.ID, "postgresql", "16", pgFix.host, pgFix.port, "primary"); err != nil {
		t.Fatalf("upsert pg profile: %v", err)
	}

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:     authzIntegrationSecret,
		PGHTTPEntries: true,
	})
	defer parts.Close()
	router := api.NewRouter(deps)
	adminToken := mustLogin(t, router, adminEmail, "secret123")

	const pgCredRef = "V1121_PG_WB_RO"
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
		t.Fatalf("bind pg cred = %d body=%s", rec.Code, rec.Body.String())
	}

	// 1. PG unknown column returns 400 validation_failed (NEVER 500 internal_error, NO pgsql/42P prefix).
	rec = doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", pgRes.ID), adminToken, map[string]any{
		"database":          pgFix.db,
		"schema":            "app",
		"clientExecutionId": "v1121-pg-unknown-col-1",
		"statement":         "SELECT no_such_pg_col FROM orders",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PG unknown column = %d body=%s, want 400", rec.Code, rec.Body.String())
	}
	bodyLower := strings.ToLower(rec.Body.String())
	if !strings.Contains(bodyLower, `"validation_failed"`) || !strings.Contains(bodyLower, "no_such_pg_col") || strings.Contains(bodyLower, "pgsql") || strings.Contains(bodyLower, "42p") {
		t.Fatalf("PG unknown column unexpected body: %s", rec.Body.String())
	}

	// 2. PG unconfigured columns return 403 query_result_disclosure_blocked with schema.table.column details.
	rec = doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", pgRes.ID), adminToken, map[string]any{
		"database":          pgFix.db,
		"schema":            "app",
		"clientExecutionId": "v1121-pg-blocked-cols-2",
		"statement":         "SELECT id, note FROM orders ORDER BY id",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("PG blocked columns = %d body=%s, want 403", rec.Code, rec.Body.String())
	}
	var errBody struct {
		Error   string            `json:"error"`
		Message string            `json:"message"`
		Details map[string]string `json:"details"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&errBody); err != nil {
		t.Fatalf("decode PG blocked error: %v", err)
	}
	if errBody.Error != "query_result_disclosure_blocked" {
		t.Fatalf("error = %q, want query_result_disclosure_blocked", errBody.Error)
	}
	if errBody.Details["app.orders.id"] != "missing_policy" || errBody.Details["app.orders.note"] != "missing_policy" {
		t.Fatalf("PG blocked details = %+v, want app.orders.id & app.orders.note missing_policy", errBody.Details)
	}

	// 3. Bulk configure PG policies via PUT /query-disclosure-policies/bulk with schemaName="app", then query succeeds.
	rec = doWave2JSON(t, router, http.MethodPut, "/query-disclosure-policies/bulk", adminToken, map[string]any{
		"targetResourceId": pgRes.ID,
		"databaseName":     pgFix.db,
		"schemaName":       "app",
		"items": []map[string]any{
			{"objectName": "orders", "columnName": "id", "mode": "raw_copy_allowed"},
			{"objectName": "orders", "columnName": "note", "mode": "masked_no_copy"},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PG bulk disclosure = %d body=%s", rec.Code, rec.Body.String())
	}
	rec = doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", pgRes.ID), adminToken, map[string]any{
		"database":          pgFix.db,
		"schema":            "app",
		"clientExecutionId": "v1121-pg-allowed-3",
		"statement":         "SELECT id, note FROM orders ORDER BY id",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PG execute after bulk disclosure = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestV1121UXPolish_PlanChangeTypeGuardRollbackPlanHashAndSlowQueryRegexSQL(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v1121_plan_rb_sq_it")
	adminDB := setupTestDB(t)

	const (
		targetSchema = "ch_v1121_exec_target"
		execUser     = "ch_v1121_exec_rw"
		execPass     = "exec-rw-secret-v1121"
	)
	dropDatabase(t, adminDB, targetSchema)
	createDatabase(t, adminDB, targetSchema)
	t.Cleanup(func() { dropDatabase(t, adminDB, targetSchema) })

	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id BIGINT NOT NULL PRIMARY KEY,
			status VARCHAR(32) NOT NULL,
			information_schema_version INT NOT NULL DEFAULT 1
		) ENGINE=InnoDB
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		INSERT INTO %s.orders (id, status, information_schema_version) VALUES (1, 'pending', 1)
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.performance_schema_history (
			id BIGINT NOT NULL PRIMARY KEY,
			note VARCHAR(64) NOT NULL
		) ENGINE=InnoDB
	`, targetSchema))

	mustExec(t, adminDB, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, execUser))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, execUser, execPass))
	t.Cleanup(func() { _, _ = adminDB.Exec(fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, execUser)) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT, UPDATE, DELETE ON %s.* TO '%s'@'%%'`, targetSchema, execUser))

	dsnCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse test dsn: %v", err)
	}
	dsnHost, dsnPortStr, err := net.SplitHostPort(dsnCfg.Addr)
	if err != nil {
		t.Fatalf("split dsn addr: %v", err)
	}
	dsnPort, _ := strconv.Atoi(dsnPortStr)

	rwCfg := *dsnCfg
	rwCfg.User = execUser
	rwCfg.Passwd = execPass
	rwCfg.DBName = targetSchema
	rwCfg.MultiStatements = false
	rwDSN := rwCfg.FormatDSN()

	adminEmail := "v1121-plan-admin@example.com"
	editorEmail := "v1121-plan-editor@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	_ = insertAuthzTestUser(t, db, editorEmail, "editor")

	var stagingEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("find staging env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}

	keyBytes := []byte("0123456789abcdef0123456789abcdef")
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k1",
		CredentialEncryptionKey:   keyBytes,
		SQLExec: config.SQLExecConfig{
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
		},
	})
	defer parts.Close()
	router := api.NewRouter(deps)
	adminToken := mustLogin(t, router, adminEmail, "secret123")
	editorToken := mustLogin(t, router, editorEmail, "secret123")

	resRepo := mysql.NewResourceRepository(db)
	stagingRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1121-plan-staging-mysql", DisplayName: "Plan Staging MySQL", ResourceType: "database_instance",
		EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create staging resource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, stagingRes.ID, "mysql", "8.0.40", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("upsert staging profile: %v", err)
	}

	credRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-execution-credentials", adminToken, map[string]any{
		"name": "v1121-staging-exec-rw", "resourceId": stagingRes.ID, "engine": "mysql",
		"allowedDatabases": []string{targetSchema}, "allowedModes": []string{"dml_single_tx"},
		"maxDmlRowsPerChange": 100, "dsn": rwDSN,
	})
	if credRec.Code != http.StatusCreated {
		t.Fatalf("create exec cred = %d body=%s", credRec.Code, credRec.Body.String())
	}
	var cred model.DBExecCredential
	if err := json.Unmarshal(credRec.Body.Bytes(), &cred); err != nil {
		t.Fatalf("decode exec cred: %v", err)
	}

	// 1. P1 #2: Manual non-SQL (config) draft MUST refuse POST /changes/{id}/execution-plans without mutating DB state.
	t.Run("non-SQL change refuses execution plan compilation without side effects", func(t *testing.T) {
		rec := doWave2JSON(t, router, http.MethodPost, "/changes", editorToken, map[string]any{
			"title":              "Non-SQL config tweak",
			"description":        "Must refuse SQL plan compilation",
			"changeType":         "config",
			"riskLevel":          "low",
			"resourceId":         stagingRes.ID,
			"scopeEnvironmentId": stagingEnvID,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create config change = %d body=%s", rec.Code, rec.Body.String())
		}
		var cfgChg model.ChangeRequest
		if err := json.Unmarshal(rec.Body.Bytes(), &cfgChg); err != nil {
			t.Fatalf("decode config change: %v", err)
		}

		planRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", cfgChg.ID), editorToken, map[string]any{
			"execCredentialId": cred.ID,
			"databaseName":     targetSchema,
			"executionMode":    "dml_single_tx",
			"sql":              "UPDATE orders SET status = 'archived' WHERE id = 1",
			"maxAffectedRows":  10,
		})
		if planRec.Code != http.StatusBadRequest || !strings.Contains(planRec.Body.String(), `"validation_failed"`) {
			t.Fatalf("compile plan on config change = %d body=%s, want 400 validation_failed", planRec.Code, planRec.Body.String())
		}

		var kind string
		var ver uint64
		var planCount, precheckCount int
		if err := db.QueryRow(`SELECT execution_kind, version FROM change_requests WHERE id = ?`, cfgChg.ID).Scan(&kind, &ver); err != nil {
			t.Fatalf("read change_requests: %v", err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM change_sql_execution_plans WHERE change_request_id = ?`, cfgChg.ID).Scan(&planCount); err != nil {
			t.Fatalf("count plans: %v", err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM change_sql_prechecks WHERE change_request_id = ?`, cfgChg.ID).Scan(&precheckCount); err != nil {
			t.Fatalf("count prechecks: %v", err)
		}
		if kind != model.ChangeExecutionKindManual || ver != cfgChg.Version || planCount != 0 || precheckCount != 0 {
			t.Fatalf("refused compile mutated state: kind=%q ver=%d (want %d) plans=%d prechecks=%d", kind, ver, cfgChg.Version, planCount, precheckCount)
		}
	})

	// 2. P2 #10: Canonical rollbackPlan hashing across omitted, whitespace, cleared, and non-empty values through compile -> submit -> approve.
	t.Run("rollbackPlan canonicalization across create patch compile submit approve", func(t *testing.T) {
		cases := []struct {
			name         string
			createRB     *string
			patchRB      *string
			wantFinalNil bool
			wantFinalVal string
		}{
			{
				name:         "whitespace rollbackPlan on create",
				createRB:     strPtr("   \t\n  "),
				wantFinalNil: true,
			},
			{
				name:         "non-empty create cleared to empty on patch",
				createRB:     strPtr("restore from snapshot"),
				patchRB:      strPtr(""),
				wantFinalNil: true,
			},
			{
				name:         "omitted create set to non-empty on patch",
				createRB:     nil,
				patchRB:      strPtr("run inverse update"),
				wantFinalNil: false,
				wantFinalVal: "run inverse update",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				payload := map[string]any{
					"title":              "Rollback hash test: " + tc.name,
					"description":        "Verify spec_sha256 stability through approval",
					"changeType":         "database_dml",
					"executionKind":      "managed_sql",
					"riskLevel":          "low",
					"resourceId":         stagingRes.ID,
					"scopeEnvironmentId": stagingEnvID,
				}
				if tc.createRB != nil {
					payload["rollbackPlan"] = *tc.createRB
				}
				rec := doWave2JSON(t, router, http.MethodPost, "/changes", editorToken, payload)
				if rec.Code != http.StatusCreated {
					t.Fatalf("create change = %d body=%s", rec.Code, rec.Body.String())
				}
				var chg model.ChangeRequest
				if err := json.Unmarshal(rec.Body.Bytes(), &chg); err != nil {
					t.Fatalf("decode change: %v", err)
				}

				if tc.patchRB != nil {
					pRec := doWave2JSON(t, router, http.MethodPatch, fmt.Sprintf("/changes/%d", chg.ID), editorToken, map[string]any{
						"rollbackPlan": *tc.patchRB,
					})
					if pRec.Code != http.StatusOK {
						t.Fatalf("patch rollbackPlan = %d body=%s", pRec.Code, pRec.Body.String())
					}
				}

				planRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", chg.ID), editorToken, map[string]any{
					"execCredentialId": cred.ID,
					"databaseName":     targetSchema,
					"executionMode":    "dml_single_tx",
					"sql":              "UPDATE orders SET status = 'archived' WHERE id = 1",
					"maxAffectedRows":  10,
				})
				if planRec.Code != http.StatusCreated {
					t.Fatalf("compile plan = %d body=%s", planRec.Code, planRec.Body.String())
				}
				var plan model.ChangeSQLExecutionPlan
				if err := json.Unmarshal(planRec.Body.Bytes(), &plan); err != nil {
					t.Fatalf("decode plan: %v", err)
				}

				subRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", chg.ID), editorToken, nil)
				if subRec.Code != http.StatusOK {
					t.Fatalf("submit change = %d body=%s", subRec.Code, subRec.Body.String())
				}

				appRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", chg.ID), adminToken, map[string]any{
					"expectedPrecheckId": plan.PrecheckID,
					"expectedPlanSha256": plan.PlanSHA256,
				})
				if appRec.Code != http.StatusOK {
					t.Fatalf("approve change = %d body=%s (must not return 409 change_spec_changed)", appRec.Code, appRec.Body.String())
				}
				var approved model.ChangeRequest
				if err := json.Unmarshal(appRec.Body.Bytes(), &approved); err != nil {
					t.Fatalf("decode approved change: %v", err)
				}
				if tc.wantFinalNil {
					if approved.RollbackPlan != nil {
						t.Fatalf("approved.RollbackPlan = %q, want nil", *approved.RollbackPlan)
					}
				} else if approved.RollbackPlan == nil || *approved.RollbackPlan != tc.wantFinalVal {
					t.Fatalf("approved.RollbackPlan = %v, want %q", approved.RollbackPlan, tc.wantFinalVal)
				}
			})
		}
	})

	// 3. P2 #7: Live MySQL 8.0 SQL slow-query filter keeps similarly named business identifiers and excludes qualified system probes.
	t.Run("live MySQL slow-query REGEXP filter alignment", func(t *testing.T) {
		targetConnCfg := *dsnCfg
		targetConnCfg.DBName = targetSchema
		targetDB, err := sql.Open("mysql", targetConnCfg.FormatDSN())
		if err != nil {
			t.Fatalf("open target db: %v", err)
		}
		defer targetDB.Close()

		// Execute real business statements with system-like identifier names AND a qualified mysql.user probe in targetSchema.
		if _, err := targetDB.ExecContext(ctx, `UPDATE orders SET information_schema_version = 2 WHERE id = 1`); err != nil {
			t.Fatalf("exec business update: %v", err)
		}
		if _, err := targetDB.ExecContext(ctx, `DELETE FROM performance_schema_history WHERE id = 999`); err != nil {
			t.Fatalf("exec business delete: %v", err)
		}
		var u string
		if err := targetDB.QueryRowContext(ctx, `SELECT user FROM mysql.user LIMIT 1`).Scan(&u); err != nil {
			t.Fatalf("exec qualified mysql.user probe: %v", err)
		}

		filtered, err := dbdiag.CollectMySQLSlowDigestsWithOptions(ctx, adminDB, dbdiag.SlowQueryCollectOptions{
			SortBy:        model.DBSlowQuerySortTotalLatency,
			SchemaFilter:  targetSchema,
			Limit:         50,
			IncludeSystem: false,
		})
		if err != nil {
			t.Fatalf("CollectMySQLSlowDigestsWithOptions(includeSystem=false): %v", err)
		}
		var sawBizUpdate, sawBizDelete, sawMysqlUser bool
		for _, it := range filtered.Items {
			if it.DigestText == nil {
				continue
			}
			low := strings.ToLower(*it.DigestText)
			if strings.Contains(low, "information_schema_version") {
				sawBizUpdate = true
			}
			if strings.Contains(low, "performance_schema_history") {
				sawBizDelete = true
			}
			if strings.Contains(low, "mysql") && strings.Contains(low, "user") {
				sawMysqlUser = true
			}
		}
		if !sawBizUpdate || !sawBizDelete {
			t.Fatalf("includeSystem=false dropped real business statements (sawBizUpdate=%v sawBizDelete=%v items=%+v)", sawBizUpdate, sawBizDelete, filtered.Items)
		}
		if sawMysqlUser {
			t.Fatalf("includeSystem=false failed to exclude qualified mysql.user probe: %+v", filtered.Items)
		}

		withSys, err := dbdiag.CollectMySQLSlowDigestsWithOptions(ctx, adminDB, dbdiag.SlowQueryCollectOptions{
			SortBy:        model.DBSlowQuerySortTotalLatency,
			SchemaFilter:  targetSchema,
			Limit:         50,
			IncludeSystem: true,
		})
		if err != nil {
			t.Fatalf("CollectMySQLSlowDigestsWithOptions(includeSystem=true): %v", err)
		}
		sawMysqlUserWithSys := false
		for _, it := range withSys.Items {
			if it.DigestText != nil {
				low := strings.ToLower(*it.DigestText)
				if strings.Contains(low, "mysql") && strings.Contains(low, "user") {
					sawMysqlUserWithSys = true
					if model.IsEligibleFullTableScanDigest(it) {
						t.Fatalf("qualified mysql.user digest must never be eligible for full_table_scan: %+v", it)
					}
				}
			}
		}
		if !sawMysqlUserWithSys {
			t.Fatalf("includeSystem=true should surface qualified mysql.user probe in %s", targetSchema)
		}
	})
}

func strPtr(s string) *string { return &s }
