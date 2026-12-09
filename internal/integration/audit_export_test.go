//go:build integration

package integration

import (
	"bytes"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
)

func TestAuditExport_RealMySQL_CSVJSONSelfAuditAndFailClosed(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	adminID := insertAuthzTestUser(t, db, "audit-export-admin@example.com", "admin")
	editorID := insertAuthzTestUser(t, db, "audit-export-editor@example.com", "editor")
	t.Cleanup(func() {
		deleteAuthzTestUser(t, db, adminID)
		deleteAuthzTestUser(t, db, editorID)
	})

	// Update admin display name with a spreadsheet formula prefix to prove CSV neutralization end-to-end.
	if _, err := db.Exec(`update users set display_name = '=SUM(A1:A2)' where id = ?`, adminID); err != nil {
		t.Fatalf("update formula display_name: %v", err)
	}

	// Seed a distinct audit event for filtering.
	res, err := db.Exec(
		`insert into audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		 values (?, null, null, 'audit.export.it.probe', 'succeeded', '[{"field":"note","operation":"add","after":"+1+2"}]', utc_timestamp())`,
		adminID,
	)
	if err != nil {
		t.Fatalf("insert probe audit row: %v", err)
	}
	probeID, _ := res.LastInsertId()
	t.Cleanup(func() {
		_, _ = db.Exec(`delete from audit_events where id = ? or (actor_user_id = ? and event_type = 'audit.exported')`, probeID, adminID)
	})

	authSvc := service.NewAuthService(mysql.NewUserRepository(db), authzIntegrationSecret)
	machines := service.NewMachinePrincipalService(mysql.NewMachinePrincipalRepository(db))
	router := api.NewRouter(api.Dependencies{
		AuthService:              authSvc,
		AuditService:             service.NewAuditService(mysql.NewAuditRepository(db)),
		MachinePrincipalService:  machines,
		MachineCredentialService: machines,
		QueryExecutionAuth:       api.QueryExecutionAuthConfig{Clock: time.Now},
	})

	adminToken := mustLogin(t, router, "audit-export-admin@example.com", "secret123")
	editorToken := mustLogin(t, router, "audit-export-editor@example.com", "secret123")

	// 1. Editor is rejected with 403.
	edRec := doBearer(t, router, http.MethodGet, "/audit-events/export?format=csv", editorToken)
	if edRec.Code != http.StatusForbidden {
		t.Fatalf("editor export = %d, want 403", edRec.Code)
	}

	// 2. Machine credential even with audit:read scope is rejected with 403 machine_scope_denied.
	issued, err := machines.Create(t.Context(), service.AuthenticatedUser{ID: adminID, Role: "admin"}, model.MachinePrincipalCreateRequest{
		Name:   "audit-export-denied-machine",
		Scopes: []model.MachineScope{model.MachineScopeAuditRead},
	})
	if err != nil {
		t.Fatalf("create machine principal: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`delete from machine_credentials where machine_principal_id = ?`, issued.Principal.ID)
		_, _ = db.Exec(`delete from machine_principals where id = ?`, issued.Principal.ID)
	})
	machRec := doBearer(t, router, http.MethodGet, "/audit-events/export?format=csv", issued.Secret)
	if machRec.Code != http.StatusForbidden || !strings.Contains(machRec.Body.String(), "machine_scope_denied") {
		t.Fatalf("machine audit:read export = %d %s, want 403 machine_scope_denied", machRec.Code, machRec.Body.String())
	}

	// 3. Admin CSV export returns neutralized formula cell and records audit.exported row.
	csvRec := doBearer(t, router, http.MethodGet, "/audit-events/export?format=csv&eventType=audit.export.it.probe&limit=10", adminToken)
	if csvRec.Code != http.StatusOK {
		t.Fatalf("admin csv export = %d %s, want 200", csvRec.Code, csvRec.Body.String())
	}
	rows, err := csv.NewReader(bytes.NewReader(csvRec.Body.Bytes())).ReadAll()
	if err != nil {
		t.Fatalf("parse CSV export: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("CSV rows = %d, want 2; body=%s", len(rows), csvRec.Body.String())
	}
	if rows[1][6] != "'=SUM(A1:A2)" {
		t.Fatalf("expected formula-neutralized actor_name '=SUM(A1:A2), got %q", rows[1][6])
	}

	var exportedCount int
	var rawChanges sql.NullString
	if err := db.QueryRow(
		`select count(*), max(changes) from audit_events where actor_user_id = ? and event_type = 'audit.exported' and result = 'succeeded'`,
		adminID,
	).Scan(&exportedCount, &rawChanges); err != nil {
		t.Fatalf("query audit.exported: %v", err)
	}
	if exportedCount < 1 || !rawChanges.Valid || !strings.Contains(rawChanges.String, `"format"`) {
		t.Fatalf("expected audit.exported row with structured changes, got count=%d changes=%+v", exportedCount, rawChanges)
	}

	// 4. Admin JSON export respects limit cap and truncation header.
	jsonRec := doBearer(t, router, http.MethodGet, "/audit-events/export?format=json&limit=1", adminToken)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("admin json export = %d %s, want 200", jsonRec.Code, jsonRec.Body.String())
	}
	var payload struct {
		Format        string             `json:"format"`
		Limit         int                `json:"limit"`
		ExportedCount int                `json:"exportedCount"`
		TotalMatched  int                `json:"totalMatched"`
		Truncated     bool               `json:"truncated"`
		Items         []model.AuditEvent `json:"items"`
	}
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode JSON export: %v", err)
	}
	if payload.Format != "json" || payload.Limit != 1 || payload.ExportedCount != 1 || payload.TotalMatched < 2 || !payload.Truncated {
		t.Fatalf("unexpected JSON export envelope: %+v", payload)
	}

	// 5. Fail-closed proof: BEFORE INSERT trigger blocks audit.exported -> HTTP 500 with zero rows leaked.
	if _, err := db.Exec(`
		create trigger trg_block_audit_export_it before insert on audit_events
		for each row begin
			if NEW.event_type = 'audit.exported' then
				signal sqlstate '45000' set message_text = 'blocked by test trigger';
			end if;
		end
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`drop trigger if exists trg_block_audit_export_it`)
	})

	blockedRec := doBearer(t, router, http.MethodGet, "/audit-events/export?format=csv&eventType=audit.export.it.probe", adminToken)
	if blockedRec.Code != http.StatusInternalServerError {
		t.Fatalf("trigger-blocked export = %d %s, want 500", blockedRec.Code, blockedRec.Body.String())
	}
	if strings.Contains(blockedRec.Body.String(), "audit.export.it.probe") {
		t.Fatal("fail-closed export must not leak audit rows when self-audit write fails")
	}
}
