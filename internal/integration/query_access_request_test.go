//go:build integration

// Package integration provides real-MySQL coverage for controlled query access and export approvals.
package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
)

func TestQueryAccessRequestMigration00043UpDownReUp(t *testing.T) {
	db := freshClaimMigrationDB(t, "controlhub_m15_2_mig", 42)

	if err := goose.UpTo(db, resolveMigrationsDir(), 43); err != nil {
		t.Fatalf("migration 00043 up: %v", err)
	}
	if !columnExists(t, db, "query_access_requests", "approved_duration_minutes") ||
		!indexExists(t, db, "query_access_requests", "ix_qar_requester_status") ||
		!indexExists(t, db, "query_access_requests", "ix_qar_target_active") ||
		!indexExists(t, db, "query_access_requests", "ix_qar_status_created") {
		t.Fatal("query_access_requests columns or indexes missing after migration 00043")
	}

	if err := goose.DownTo(db, resolveMigrationsDir(), 42); err != nil {
		t.Fatalf("migration 00043 down: %v", err)
	}
	if err := goose.UpTo(db, resolveMigrationsDir(), 43); err != nil {
		t.Fatalf("migration 00043 re-up: %v", err)
	}
}

func TestQueryAccessRequestLifecycleAndAudit(t *testing.T) {
	db := setupTestDB(t)
	resourceRepo := mysql.NewResourceRepository(db)
	targetID := createBoundaryQueryTarget(t, resourceRepo)
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM query_access_requests WHERE target_resource_id = ?`, targetID)
	})

	authSvc := service.NewAuthService(mysql.NewUserRepository(db), authzIntegrationSecret)
	qtRepo := mysql.NewQueryTargetRepository(db)
	accessRepo := mysql.NewQueryAccessRequestRepository(db)
	accessSvc := service.NewQueryAccessRequestService(accessRepo, accessRepo, wallClock{})

	router := api.NewRouter(api.Dependencies{
		AuthService:               authSvc,
		QueryTargetService:        service.NewQueryTargetService(qtRepo),
		QueryAccessRequestService: accessSvc,
		QueryExecutionAuth:        api.QueryExecutionAuthConfig{Clock: time.Now},
	})

	suffix := time.Now().UnixNano()
	admin1ID := insertAuthzTestUser(t, db, fmt.Sprintf("qar-admin1-%d@example.com", suffix), "admin")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, admin1ID) })
	admin2ID := insertAuthzTestUser(t, db, fmt.Sprintf("qar-admin2-%d@example.com", suffix), "admin")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, admin2ID) })
	editorID := insertAuthzTestUser(t, db, fmt.Sprintf("qar-editor-%d@example.com", suffix), "editor")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, editorID) })

	admin1Token := mustLogin(t, router, fmt.Sprintf("qar-admin1-%d@example.com", suffix), "secret123")
	admin2Token := mustLogin(t, router, fmt.Sprintf("qar-admin2-%d@example.com", suffix), "secret123")
	editorToken := mustLogin(t, router, fmt.Sprintf("qar-editor-%d@example.com", suffix), "secret123")

	// 1. Submit target_access and export_exception as editor, plus one request as admin1.
	submit := func(token, kind, reason string, mins int) model.QueryAccessRequest {
		t.Helper()
		body := fmt.Sprintf(`{"kind":%q,"targetResourceId":%d,"databaseName":"orders","reason":%q,"requestedDurationMinutes":%d}`, kind, targetID, reason, mins)
		rec := doBearerWithBody(t, router, http.MethodPost, "/query-access-requests", token, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("submit status = %d body=%s", rec.Code, rec.Body.String())
		}
		var out model.QueryAccessRequest
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode created request: %v", err)
		}
		return out
	}

	accessReq := submit(editorToken, "target_access", "Diagnose production read lag", 240)
	exportReq := submit(editorToken, "export_exception", "Export incident evidence", 60)
	adminReq := submit(admin1Token, "target_access", "Admin troubleshooting", 60)
	cancelReq := submit(editorToken, "target_access", "No longer needed", 60)

	// 2. Editor listing with scope=all stays isolated to editor's requests.
	listRec := doBearer(t, router, http.MethodGet, "/query-access-requests?scope=all", editorToken)
	if listRec.Code != http.StatusOK {
		t.Fatalf("editor list = %d %s", listRec.Code, listRec.Body.String())
	}
	var editorList model.QueryAccessRequestListResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &editorList); err != nil {
		t.Fatal(err)
	}
	for _, item := range editorList.Items {
		if item.RequesterUserID != editorID {
			t.Fatalf("editor list leaked request from user %d", item.RequesterUserID)
		}
	}

	// 3. Anti-self-approval: admin1 cannot approve or reject adminReq.
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/approve", adminReq.ID), admin1Token); rec.Code != http.StatusForbidden {
		t.Fatalf("self approve = %d %s, want 403", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/reject", adminReq.ID), admin1Token, `{"decisionNote":"self"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("self reject = %d %s, want 403", rec.Code, rec.Body.String())
	}

	// 4. Admin1 approves editor's two requests; duplicate approve conflicts with 409.
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/approve", accessReq.ID), admin1Token, `{"approvedDurationMinutes":60,"decisionNote":"Approved for 1h"}`); rec.Code != http.StatusOK {
		t.Fatalf("approve accessReq = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/approve", exportReq.ID), admin1Token); rec.Code != http.StatusOK {
		t.Fatalf("approve exportReq = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/approve", accessReq.ID), admin2Token); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate approve = %d %s, want 409", rec.Code, rec.Body.String())
	}

	// 5. GET /query-targets attaches both active grants for editor.
	targetsRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/query-targets?targetId=%d", targetID), editorToken)
	if targetsRec.Code != http.StatusOK {
		t.Fatalf("GET /query-targets = %d %s", targetsRec.Code, targetsRec.Body.String())
	}
	var targetsResp model.QueryTargetListResponse
	if err := json.Unmarshal(targetsRec.Body.Bytes(), &targetsResp); err != nil {
		t.Fatal(err)
	}
	if len(targetsResp.Items) != 1 ||
		targetsResp.Items[0].Governance.ActiveAccessGrant == nil ||
		targetsResp.Items[0].Governance.ActiveAccessGrant.RequestID != accessReq.ID ||
		targetsResp.Items[0].Governance.ActiveExportGrant == nil ||
		targetsResp.Items[0].Governance.ActiveExportGrant.RequestID != exportReq.ID {
		t.Fatalf("expected active access and export grants on target, got %+v", targetsResp.Items)
	}

	// 6. Revoke accessReq, reject adminReq (by admin2), and cancel cancelReq (by editor).
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/revoke", accessReq.ID), admin1Token, `{"decisionNote":"Done"}`); rec.Code != http.StatusOK {
		t.Fatalf("revoke accessReq = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/revoke", accessReq.ID), admin1Token); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate revoke = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/reject", adminReq.ID), admin2Token, `{"decisionNote":"Use staging first"}`); rec.Code != http.StatusOK {
		t.Fatalf("reject adminReq = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/cancel", cancelReq.ID), admin1Token); rec.Code != http.StatusNotFound {
		t.Fatalf("foreign cancel = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/cancel", cancelReq.ID), editorToken); rec.Code != http.StatusOK {
		t.Fatalf("own cancel = %d %s", rec.Code, rec.Body.String())
	}

	// 7. Verify all 5 audit_events types exist for targetID.
	auditRepo := mysql.NewAuditRepository(db)
	events, err := auditRepo.ListByResourceID(targetID)
	if err != nil {
		t.Fatalf("ListByResourceID: %v", err)
	}
	seen := make(map[string]string)
	for _, ev := range events {
		seen[ev.EventType] = ev.Result
	}
	for eventType, wantResult := range map[string]string{
		"query_access_request.submitted": "submitted",
		"query_access_request.approved":  "approved",
		"query_access_request.rejected":  "rejected",
		"query_access_request.revoked":   "revoked",
		"query_access_request.canceled":  "canceled",
	} {
		if seen[eventType] != wantResult {
			t.Errorf("audit event %q result = %q, want %q", eventType, seen[eventType], wantResult)
		}
	}
	_ = context.Background()
}
