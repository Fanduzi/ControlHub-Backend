package mysql

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

var toctouChangeRequestCols = []string{
	"id", "change_key", "title", "description", "change_type", "execution_kind", "risk_level", "status",
	"resource_id", "scope_environment_id", "scope_owner_id", "owning_team_id",
	"planned_start_at", "planned_end_at", "rollback_plan", "spec_sha256", "approved_sql_precheck_id",
	"approved_sql_execution_plan_id",
	"requester_user_id", "actor_machine_principal_id", "approved_by_user_id", "approved_at", "approval_expires_at",
	"rejected_by_user_id", "rejection_reason",
	"freeze_override", "freeze_override_window_id", "freeze_override_by_user_id",
	"freeze_override_reason", "freeze_override_at",
	"linked_incident_id", "started_at", "completed_at", "outcome_summary",
	"version", "created_at", "updated_at",
	"env_name", "env_tier", "team_slug", "team_name",
	"req_email", "req_display_name",
	"app_email", "app_display_name",
	"rej_email", "rej_display_name",
	"res_name", "res_display_name",
	"rollout_run_id",
	"schedule_status", "scheduled_execute_at", "scheduled_window_id", "sched_window_name",
	"schedule_status_reason", "scheduled_by_user_id", "sched_by_name", "scheduled_expected_plan_sha256",
}

var toctouDataExportCols = []string{
	"id", "target_resource_id", "display_name", "env_slug", "env_tier",
	"engine", "database_name", "schema_name", "statement_text", "statement_sha256", "statement_preview",
	"spec_sha256", "format", "max_rows", "masking_mode", "ttl_hours", "max_downloads", "reason", "status",
	"projected_columns_json", "masked_columns_json",
	"requester_user_id", "req_email", "req_name",
	"reviewer_user_id", "rev_email", "rev_name",
	"decision_note",
	"approved_at", "rejected_at", "cancelled_at", "revoked_at",
	"started_at", "completed_at", "expires_at",
	"row_count", "truncated", "artifact_bytes", "artifact_sha256",
	"download_count", "last_downloaded_at",
	"error_code", "error_message", "version", "created_at", "updated_at",
}

var toctouApprovalStepCols = []string{
	"id", "ticket_kind", "ticket_id", "workflow_round",
	"policy_id", "policy_name", "stage_order", "stage_label",
	"approver_kind", "approver_team_id", "allow_admin_fallback",
	"require_distinct_approver", "status",
	"decided_by_user_id", "decided_at", "decision_note",
}

var toctouBatchHydrateStepCols = []string{
	"id", "ticket_id", "workflow_round",
	"policy_id", "policy_name", "stage_order", "stage_label",
	"approver_kind", "approver_team_id", "team_name", "allow_admin_fallback",
	"require_distinct_approver", "status",
	"decided_by_user_id", "decided_by_name", "decided_at", "decision_note",
}

var toctouGovernanceWindowCols = []string{
	"id", "window_kind", "name", "reason", "suppress_alerts", "block_changes", "allow_emergency_override",
	"scope_environment_id", "scope_owner_id", "team_id", "resource_id",
	"starts_at", "ends_at", "created_by_user_id", "cancelled_by_user_id", "cancelled_at",
	"created_at", "updated_at",
}

func makeStaleStagingChangeRow(id, resourceID, stagingEnvID, ownerID, teamID, requesterID uint64, status string, now time.Time, approvalExpiresAt *time.Time) *sqlmock.Rows {
	spec := model.ComputeChangeSpecSHA256(model.ChangeSpecHashInput{
		Title:              "Staging Config Change",
		Description:        "Update config",
		ChangeType:         model.ChangeTypeConfig,
		RiskLevel:          model.ChangeRiskLow,
		ResourceID:         &resourceID,
		ScopeEnvironmentID: &stagingEnvID,
		ScopeOwnerID:       &ownerID,
		OwningTeamID:       &teamID,
	})
	var expVal any
	if approvalExpiresAt != nil {
		expVal = *approvalExpiresAt
	}
	return sqlmock.NewRows(toctouChangeRequestCols).AddRow(
		id, "CHG-000101", "Staging Config Change", "Update config", model.ChangeTypeConfig, model.ChangeExecutionKindManual, model.ChangeRiskLow, status,
		resourceID, stagingEnvID, ownerID, teamID,
		nil, nil, nil, spec[:], nil,
		nil,
		requesterID, nil, nil, nil, expVal,
		nil, nil,
		0, nil, nil,
		nil, nil,
		nil, nil, nil, nil,
		uint64(1), now, now,
		"Staging", model.EnvironmentTierStaging, "core-team", "Core Team",
		"req@example.com", "Requester",
		nil, nil,
		nil, nil,
		"orders-db", "Orders DB",
		nil,
		model.ChangeScheduleStatusNone, nil, nil, nil,
		nil, nil, nil, nil,
	)
}

func makeStaleStagingExportRow(id, resourceID, requesterID uint64, status, specSHA string, now time.Time, expiresAt *time.Time) *sqlmock.Rows {
	var expVal any
	if expiresAt != nil {
		expVal = *expiresAt
	}
	return sqlmock.NewRows(toctouDataExportCols).AddRow(
		id, resourceID, "Orders DB", "staging", model.EnvironmentTierStaging,
		model.DataExportEngineMySQL, "orders", "", "SELECT id FROM orders", specSHA, "SELECT id FROM orders",
		specSHA, model.DataExportFormatCSV, 100, model.DataExportMaskingModeRedactMasked, 24, 1, "audit export", status,
		`["id"]`, `[]`,
		requesterID, "req@example.com", "Requester",
		nil, "", "",
		"",
		nil, nil, nil, nil,
		nil, nil, expVal,
		uint64(10), 0, uint64(256), specSHA,
		0, nil,
		"", "", uint64(1), now, now,
	)
}

type outboxPayloadCheckArg struct {
	wantIMEligible bool
	wantEnvTier    string
	t              *testing.T
}

func (a outboxPayloadCheckArg) Match(v driver.Value) bool {
	var raw []byte
	switch val := v.(type) {
	case string:
		raw = []byte(val)
	case []byte:
		raw = val
	default:
		return false
	}
	var payload struct {
		Summary map[string]any `json:"summary"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		a.t.Errorf("unmarshal outbox payload: %v", err)
		return false
	}
	gotTier, _ := payload.Summary["environmentTier"].(string)
	gotEligible, _ := payload.Summary["imApprovalEligible"].(bool)
	if gotTier != a.wantEnvTier || gotEligible != a.wantIMEligible {
		a.t.Errorf("outbox payload summary mismatch: environmentTier=%q (want %q), imApprovalEligible=%v (want %v)",
			gotTier, a.wantEnvTier, gotEligible, a.wantIMEligible)
		return false
	}
	return true
}

func TestConservativeEffectiveTier(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	cases := []struct {
		name      string
		change    *string
		live      *string
		wantNil   bool
		wantValue string
	}{
		{"staging + prod -> production", strPtr("staging"), strPtr("production"), false, model.EnvironmentTierProduction},
		{"prod + staging -> production", strPtr("production"), strPtr("staging"), false, model.EnvironmentTierProduction},
		{"staging + nil -> nil fail-closed", strPtr("staging"), nil, true, ""},
		{"staging + empty -> nil fail-closed", strPtr("staging"), strPtr("  "), true, ""},
		{"nil + staging -> nil fail-closed", nil, strPtr("staging"), true, ""},
		{"nil + prod -> production", nil, strPtr("production"), false, model.EnvironmentTierProduction},
		{"staging + unknown -> nil fail-closed", strPtr("staging"), strPtr("custom_tier"), true, ""},
		{"staging + staging -> staging", strPtr("staging"), strPtr("staging"), false, model.EnvironmentTierStaging},
		{"development + staging -> development", strPtr("development"), strPtr("staging"), false, model.EnvironmentTierDevelopment},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := conservativeEffectiveTier(tc.change, tc.live)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("got %q, want nil", *got)
				}
				return
			}
			if got == nil || *got != tc.wantValue {
				t.Fatalf("got %v, want %q", got, tc.wantValue)
			}
		})
	}
}

func TestProcessIMChangeDecision_BlocksPromotedLiveProductionResourceAndLocksForShare(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	const (
		changeID     = uint64(101)
		resourceID   = uint64(202)
		stagingEnvID = uint64(1)
		prodEnvID    = uint64(2)
		ownerID      = uint64(10)
		teamID       = uint64(20)
	)

	mock.ExpectBegin()
	// 1. Lock change_requests FOR UPDATE OF c (stale scope_environment_id=staging)
	mock.ExpectQuery(`select .* from change_requests c .* where c\.id = \? for update of c`).
		WithArgs(changeID).
		WillReturnRows(makeStaleStagingChangeRow(changeID, resourceID, stagingEnvID, ownerID, teamID, 1, model.ChangeStatusPendingApproval, now, nil))
	// 2. Lock live resource FOR SHARE OF r (now points to prodEnvID)
	mock.ExpectQuery(`SELECT r\.environment_id, r\.owner_id, r\.archived_at\s+FROM resources r\s+WHERE r\.id = \?\s+FOR SHARE OF r`).
		WithArgs(resourceID).
		WillReturnRows(sqlmock.NewRows([]string{"environment_id", "owner_id", "archived_at"}).AddRow(prodEnvID, ownerID, nil))
	// 3. Lock live environment FOR SHARE (tier = production)
	mock.ExpectQuery(`SELECT tier\s+FROM environments\s+WHERE id = \?\s+FOR SHARE`).
		WithArgs(prodEnvID).
		WillReturnRows(sqlmock.NewRows([]string{"tier"}).AddRow(model.EnvironmentTierProduction))
	// 4. Owning team lookup on live resource
	mock.ExpectQuery(`SELECT tm\.id\s+FROM resources r\s+JOIN teams tm`).
		WithArgs(resourceID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(teamID))
	mock.ExpectRollback()

	repo := NewIMApprovalRepository(db)
	_, err = repo.ProcessIMChangeDecision(
		context.Background(),
		service.AuthenticatedUser{ID: 2, Role: "admin"},
		changeID,
		1,
		model.IMCallbackActionApprove,
		"looks good",
		service.IMApprovalAuditContext{Provider: "slack"},
		now,
	)
	if !errors.Is(err, service.ErrIMCallbackProductionForbidden) {
		t.Fatalf("ProcessIMChangeDecision err = %v, want ErrIMCallbackProductionForbidden", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

func TestProcessIMChangeDecision_RejectsArchivedAndOutOfScopeLiveResource(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	const (
		changeID     = uint64(102)
		resourceID   = uint64(203)
		stagingEnvID = uint64(1)
		prodEnvID    = uint64(2)
		ownerID      = uint64(10)
		teamID       = uint64(20)
	)

	t.Run("archived resource fails closed with ErrChangeRequestNotFound", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(`select .* from change_requests c .* where c\.id = \? for update of c`).
			WithArgs(changeID).
			WillReturnRows(makeStaleStagingChangeRow(changeID, resourceID, stagingEnvID, ownerID, teamID, 1, model.ChangeStatusPendingApproval, now, nil))
		mock.ExpectQuery(`SELECT r\.environment_id, r\.owner_id, r\.archived_at\s+FROM resources r\s+WHERE r\.id = \?\s+FOR SHARE OF r`).
			WithArgs(resourceID).
			WillReturnRows(sqlmock.NewRows([]string{"environment_id", "owner_id", "archived_at"}).AddRow(stagingEnvID, ownerID, now))
		mock.ExpectQuery(`SELECT tier\s+FROM environments\s+WHERE id = \?\s+FOR SHARE`).
			WithArgs(stagingEnvID).
			WillReturnRows(sqlmock.NewRows([]string{"tier"}).AddRow(model.EnvironmentTierStaging))
		mock.ExpectRollback()

		_, err = NewIMApprovalRepository(db).ProcessIMChangeDecision(
			context.Background(),
			service.AuthenticatedUser{ID: 2, Role: "admin"},
			changeID, 1, model.IMCallbackActionApprove, "", service.IMApprovalAuditContext{Provider: "slack"}, now,
		)
		if !errors.Is(err, service.ErrChangeRequestNotFound) {
			t.Fatalf("err = %v, want ErrChangeRequestNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("scoped staging-only caller fails closed when live resource moved to production", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		stgID := stagingEnvID
		scopedCtx := model.WithAccessScope(context.Background(), model.ScopedAccessScope([]model.AccessScopeRule{
			{EnvironmentID: &stgID},
		}))

		mock.ExpectBegin()
		mock.ExpectQuery(`select .* from change_requests c .* where c\.id = \? and .* for update of c`).
			WithArgs(changeID, stagingEnvID).
			WillReturnRows(makeStaleStagingChangeRow(changeID, resourceID, stagingEnvID, ownerID, teamID, 1, model.ChangeStatusPendingApproval, now, nil))
		mock.ExpectQuery(`SELECT r\.environment_id, r\.owner_id, r\.archived_at\s+FROM resources r\s+WHERE r\.id = \?\s+FOR SHARE OF r`).
			WithArgs(resourceID).
			WillReturnRows(sqlmock.NewRows([]string{"environment_id", "owner_id", "archived_at"}).AddRow(prodEnvID, ownerID, nil))
		mock.ExpectQuery(`SELECT tier\s+FROM environments\s+WHERE id = \?\s+FOR SHARE`).
			WithArgs(prodEnvID).
			WillReturnRows(sqlmock.NewRows([]string{"tier"}).AddRow(model.EnvironmentTierProduction))
		mock.ExpectQuery(`SELECT tm\.id\s+FROM resources r\s+JOIN teams tm`).
			WithArgs(resourceID).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(teamID))
		mock.ExpectRollback()

		_, err = NewIMApprovalRepository(db).ProcessIMChangeDecision(
			scopedCtx,
			service.AuthenticatedUser{ID: 2, Role: "editor"},
			changeID, 1, model.IMCallbackActionApprove, "", service.IMApprovalAuditContext{Provider: "slack"}, now,
		)
		if !errors.Is(err, service.ErrChangeRequestNotFound) {
			t.Fatalf("err = %v, want ErrChangeRequestNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})
}

func TestApproveAndRejectChangeRequest_PromotedLiveProductionGuards(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	const (
		changeID     = uint64(301)
		resourceID   = uint64(401)
		stagingEnvID = uint64(1)
		prodEnvID    = uint64(2)
		ownerID      = uint64(10)
		teamID       = uint64(20)
	)

	expectLockStaleChangeAndLiveProd := func(mock sqlmock.Sqlmock) {
		mock.ExpectBegin()
		mock.ExpectQuery(`select .* from change_requests c .* where c\.id = \? for update of c`).
			WithArgs(changeID).
			WillReturnRows(makeStaleStagingChangeRow(changeID, resourceID, stagingEnvID, ownerID, teamID, 1, model.ChangeStatusPendingApproval, now, nil))
		mock.ExpectQuery(`SELECT r\.environment_id, r\.owner_id, r\.archived_at\s+FROM resources r\s+WHERE r\.id = \?\s+FOR SHARE OF r`).
			WithArgs(resourceID).
			WillReturnRows(sqlmock.NewRows([]string{"environment_id", "owner_id", "archived_at"}).AddRow(prodEnvID, ownerID, nil))
		mock.ExpectQuery(`SELECT tier\s+FROM environments\s+WHERE id = \?\s+FOR SHARE`).
			WithArgs(prodEnvID).
			WillReturnRows(sqlmock.NewRows([]string{"tier"}).AddRow(model.EnvironmentTierProduction))
		mock.ExpectQuery(`SELECT tm\.id\s+FROM resources r\s+JOIN teams tm`).
			WithArgs(resourceID).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(teamID))
	}

	t.Run("single-stage Approve rejects non-admin editor on promoted prod resource", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		expectLockStaleChangeAndLiveProd(mock)
		mock.ExpectQuery(`SELECT MAX\(workflow_round\)\s+FROM approval_workflow_steps`).
			WithArgs(model.ApprovalTicketKindChangeRequest, changeID).
			WillReturnRows(sqlmock.NewRows([]string{"max_round"}).AddRow(nil))
		mock.ExpectRollback()

		_, err = NewChangeRequestRepository(db).ApproveChangeRequestWithAudit(
			context.Background(),
			service.AuthenticatedUser{ID: 2, Role: "editor"},
			changeID,
			time.Hour,
			model.ChangeRequestApproveRequest{},
			now,
		)
		if !errors.Is(err, service.ErrQueryCredentialForbidden) {
			t.Fatalf("Approve editor err = %v, want ErrQueryCredentialForbidden", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("single-stage Approve rejects unenrolled admin on promoted prod resource", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		expectLockStaleChangeAndLiveProd(mock)
		mock.ExpectQuery(`SELECT MAX\(workflow_round\)\s+FROM approval_workflow_steps`).
			WithArgs(model.ApprovalTicketKindChangeRequest, changeID).
			WillReturnRows(sqlmock.NewRows([]string{"max_round"}).AddRow(nil))
		mock.ExpectRollback()

		ctx := service.WithActorMFAState(context.Background(), false, true)
		_, err = NewChangeRequestRepository(db).ApproveChangeRequestWithAudit(
			ctx,
			service.AuthenticatedUser{ID: 2, Role: "admin"},
			changeID,
			time.Hour,
			model.ChangeRequestApproveRequest{},
			now,
		)
		if !errors.Is(err, service.ErrMFAEnrollmentRequired) {
			t.Fatalf("Approve unenrolled admin err = %v, want ErrMFAEnrollmentRequired", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("single-stage Reject rejects non-admin editor on promoted prod resource", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		expectLockStaleChangeAndLiveProd(mock)
		mock.ExpectQuery(`select .* from change_sql_prechecks`).
			WithArgs(changeID).
			WillReturnRows(sqlmock.NewRows([]string{"id", "created_by_user_id", "has_critical_findings", "sql_sha256", "created_at"}))
		mock.ExpectQuery(`select .* from change_sql_execution_plans`).
			WithArgs(changeID).
			WillReturnRows(sqlmock.NewRows([]string{"id", "precheck_id", "change_spec_sha256", "plan_sha256", "target_resource_id", "target_environment_tier", "external_audit_verdict", "created_by_user_id"}))
		mock.ExpectQuery(`SELECT MAX\(workflow_round\)\s+FROM approval_workflow_steps`).
			WithArgs(model.ApprovalTicketKindChangeRequest, changeID).
			WillReturnRows(sqlmock.NewRows([]string{"max_round"}).AddRow(nil))
		mock.ExpectRollback()

		_, err = NewChangeRequestRepository(db).RejectChangeRequestWithAudit(
			context.Background(),
			service.AuthenticatedUser{ID: 2, Role: "editor"},
			changeID,
			"nope",
			now,
		)
		if !errors.Is(err, service.ErrQueryCredentialForbidden) {
			t.Fatalf("Reject editor err = %v, want ErrQueryCredentialForbidden", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("multi-stage Approve emits imApprovalEligible=false and environmentTier=production", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		expectLockStaleChangeAndLiveProd(mock)
		// 2-stage workflow: stage 1 pending (team_lead with admin fallback), stage 2 pending (admin)
		mock.ExpectQuery(`SELECT MAX\(workflow_round\)\s+FROM approval_workflow_steps`).
			WithArgs(model.ApprovalTicketKindChangeRequest, changeID).
			WillReturnRows(sqlmock.NewRows([]string{"max_round"}).AddRow(uint32(1)))
		mock.ExpectQuery(`SELECT s\.id, s\.ticket_kind.*FROM approval_workflow_steps s.*FOR UPDATE`).
			WithArgs(model.ApprovalTicketKindChangeRequest, changeID, uint32(1)).
			WillReturnRows(sqlmock.NewRows(toctouApprovalStepCols).
				AddRow(uint64(11), model.ApprovalTicketKindChangeRequest, changeID, uint32(1), uint64(5), "Two-Stage", 1, "Team Lead", model.ApprovalApproverKindTeamLead, teamID, 1, 1, model.ApprovalStepStatusPending, nil, nil, "").
				AddRow(uint64(12), model.ApprovalTicketKindChangeRequest, changeID, uint32(1), uint64(5), "Two-Stage", 2, "Admin Final", model.ApprovalApproverKindAdmin, nil, 1, 1, model.ApprovalStepStatusPending, nil, nil, ""))
		mock.ExpectQuery(`SELECT tm\.team_id, tm\.role\s+FROM team_members tm`).
			WithArgs(uint64(2)).
			WillReturnRows(sqlmock.NewRows([]string{"team_id", "role"}))
		mock.ExpectQuery(`select .* from change_sql_prechecks`).
			WithArgs(changeID).
			WillReturnRows(sqlmock.NewRows([]string{"id", "created_by_user_id", "has_critical_findings", "sql_sha256", "created_at"}))
		mock.ExpectQuery(`select date_format\(utc_timestamp\(6\)`).
			WillReturnRows(sqlmock.NewRows([]string{"ts"}).AddRow("2027-01-01 12:00:00.000000"))
		mock.ExpectExec(`update approval_workflow_steps\s+set status = 'approved'`).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`update change_requests\s+set version = \?, updated_at = \?`).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`insert into audit_events`).
			WillReturnResult(sqlmock.NewResult(1, 1))
		// Assert outbox payload explicitly has environmentTier="production" and imApprovalEligible=false.
		mock.ExpectExec(`insert into ops_event_outbox`).
			WithArgs(
				sqlmock.AnyArg(),
				model.WebhookEventChangeSubmitted,
				"change_request",
				changeID,
				uint64(2),
				"change:301:submitted:v2:s2",
				teamID,
				outboxPayloadCheckArg{wantIMEligible: false, wantEnvTier: model.EnvironmentTierProduction, t: t},
				sqlmock.AnyArg(),
			).
			WillReturnResult(sqlmock.NewResult(1, 1))
		// Reload updated change & hydrate summary + workflow
		mock.ExpectQuery(`select .* from change_requests c .* where c\.id = \?`).
			WithArgs(changeID).
			WillReturnRows(makeStaleStagingChangeRow(changeID, resourceID, stagingEnvID, ownerID, teamID, 1, model.ChangeStatusPendingApproval, now, nil))
		mock.ExpectQuery(`select .* from change_sql_prechecks`).
			WithArgs(changeID).
			WillReturnRows(sqlmock.NewRows([]string{"id"}))
		mock.ExpectQuery(`select .* from change_sql_execution_plans`).
			WithArgs(changeID).
			WillReturnRows(sqlmock.NewRows([]string{"id"}))
		mock.ExpectQuery(`SELECT s\.id, s\.ticket_id, s\.workflow_round.*FROM approval_workflow_steps s`).
			WillReturnRows(sqlmock.NewRows(toctouBatchHydrateStepCols).
				AddRow(uint64(11), changeID, uint32(1), uint64(5), "Two-Stage", 1, "Team Lead", model.ApprovalApproverKindTeamLead, teamID, "Core Team", 1, 1, model.ApprovalStepStatusApproved, uint64(2), "Admin", now, "").
				AddRow(uint64(12), changeID, uint32(1), uint64(5), "Two-Stage", 2, "Admin Final", model.ApprovalApproverKindAdmin, nil, nil, 1, 1, model.ApprovalStepStatusPending, nil, nil, nil, ""))
		mock.ExpectQuery(`SELECT tm\.team_id, tm\.role\s+FROM team_members tm`).
			WithArgs(uint64(2)).
			WillReturnRows(sqlmock.NewRows([]string{"team_id", "role"}))
		mock.ExpectCommit()

		ctx := service.WithActorMFAState(context.Background(), true, true)
		updated, err := NewChangeRequestRepository(db).ApproveChangeRequestWithAudit(
			ctx,
			service.AuthenticatedUser{ID: 2, Role: "admin"},
			changeID,
			time.Hour,
			model.ChangeRequestApproveRequest{},
			now,
		)
		if err != nil {
			t.Fatalf("multi-stage Approve err = %v", err)
		}
		if updated.Status != model.ChangeStatusPendingApproval {
			t.Fatalf("status = %q, want pending_approval", updated.Status)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})
}

func TestStartChangeRequest_BlocksActiveProductionFreezeAndMissingMFAOnPromotedResource(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	exp := now.Add(time.Hour)
	const (
		changeID     = uint64(501)
		resourceID   = uint64(601)
		stagingEnvID = uint64(1)
		prodEnvID    = uint64(2)
		ownerID      = uint64(10)
		teamID       = uint64(20)
	)

	t.Run("active production change freeze blocks stale staging change via live resource scope merge", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(`select date_format\(utc_timestamp\(6\)`).
			WillReturnRows(sqlmock.NewRows([]string{"ts"}).AddRow("2027-01-01 12:00:00.000000"))
		mock.ExpectQuery(`select .* from change_requests c .* where c\.id = \? for update of c`).
			WithArgs(changeID).
			WillReturnRows(makeStaleStagingChangeRow(changeID, resourceID, stagingEnvID, ownerID, teamID, 1, model.ChangeStatusApproved, now, &exp))
		mock.ExpectQuery(`SELECT r\.environment_id, r\.owner_id, r\.archived_at\s+FROM resources r\s+WHERE r\.id = \?\s+FOR SHARE OF r`).
			WithArgs(resourceID).
			WillReturnRows(sqlmock.NewRows([]string{"environment_id", "owner_id", "archived_at"}).AddRow(prodEnvID, ownerID, nil))
		mock.ExpectQuery(`SELECT tier\s+FROM environments\s+WHERE id = \?\s+FOR SHARE`).
			WithArgs(prodEnvID).
			WillReturnRows(sqlmock.NewRows([]string{"tier"}).AddRow(model.EnvironmentTierProduction))
		mock.ExpectQuery(`SELECT tm\.id\s+FROM resources r\s+JOIN teams tm`).
			WithArgs(resourceID).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(teamID))
		// Freeze targets ONLY prodEnvID (would NOT match stale staging cur.Scope())
		mock.ExpectQuery(`select .* from governance_windows .* for share`).
			WillReturnRows(sqlmock.NewRows(toctouGovernanceWindowCols).AddRow(
				uint64(77), model.GovernanceWindowKindChangeFreeze, "Prod Freeze", "Peak traffic",
				0, 1, 1,
				prodEnvID, nil, nil, nil,
				now.Add(-time.Hour), now.Add(time.Hour), uint64(99), nil, nil,
				now, now,
			))
		mock.ExpectRollback()

		ctx := service.WithActorMFAState(context.Background(), true, true)
		_, err = NewChangeRequestRepository(db).StartChangeRequestWithAudit(
			ctx,
			service.AuthenticatedUser{ID: 1, Role: "editor"},
			changeID,
			model.ChangeRequestStartRequest{},
		)
		if !errors.Is(err, service.ErrChangeFreezeActive) {
			t.Fatalf("StartChangeRequestWithAudit err = %v, want ErrChangeFreezeActive", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("unenrolled actor blocked by live production MFA on StartChangeRequestWithAudit", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(`select date_format\(utc_timestamp\(6\)`).
			WillReturnRows(sqlmock.NewRows([]string{"ts"}).AddRow("2027-01-01 12:00:00.000000"))
		mock.ExpectQuery(`select .* from change_requests c .* where c\.id = \? for update of c`).
			WithArgs(changeID).
			WillReturnRows(makeStaleStagingChangeRow(changeID, resourceID, stagingEnvID, ownerID, teamID, 1, model.ChangeStatusApproved, now, &exp))
		mock.ExpectQuery(`SELECT r\.environment_id, r\.owner_id, r\.archived_at\s+FROM resources r\s+WHERE r\.id = \?\s+FOR SHARE OF r`).
			WithArgs(resourceID).
			WillReturnRows(sqlmock.NewRows([]string{"environment_id", "owner_id", "archived_at"}).AddRow(prodEnvID, ownerID, nil))
		mock.ExpectQuery(`SELECT tier\s+FROM environments\s+WHERE id = \?\s+FOR SHARE`).
			WithArgs(prodEnvID).
			WillReturnRows(sqlmock.NewRows([]string{"tier"}).AddRow(model.EnvironmentTierProduction))
		mock.ExpectQuery(`SELECT tm\.id\s+FROM resources r\s+JOIN teams tm`).
			WithArgs(resourceID).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(teamID))
		mock.ExpectRollback()

		ctx := service.WithActorMFAState(context.Background(), false, true)
		_, err = NewChangeRequestRepository(db).StartChangeRequestWithAudit(
			ctx,
			service.AuthenticatedUser{ID: 1, Role: "editor"},
			changeID,
			model.ChangeRequestStartRequest{},
		)
		if !errors.Is(err, service.ErrMFAEnrollmentRequired) {
			t.Fatalf("StartChangeRequestWithAudit unenrolled err = %v, want ErrMFAEnrollmentRequired", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})
}

func TestDataExportRepository_ApproveAndDownloadAndCreate_LiveTierTOCTOU(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	exp := now.Add(time.Hour)
	specSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const (
		ticketID   = uint64(801)
		resourceID = uint64(901)
		prodEnvID  = uint64(2)
	)

	expectLockExportThenLiveProd := func(mock sqlmock.Sqlmock, status string) {
		mock.ExpectBegin()
		// 1. Lock data_export_requests FOR UPDATE OF d (initial unlocked join saw staging)
		mock.ExpectQuery(`SELECT .* FROM data_export_requests d .* WHERE d\.id = \? FOR UPDATE OF d`).
			WithArgs(ticketID).
			WillReturnRows(makeStaleStagingExportRow(ticketID, resourceID, 10, status, specSHA, now, &exp))
		// 2. Lock resources FOR SHARE OF r (live row points to prodEnvID)
		mock.ExpectQuery(`SELECT r\.environment_id, r\.archived_at, COALESCE\(r\.display_name, ''\)\s+FROM resources r\s+WHERE r\.id = \?\s+FOR SHARE OF r`).
			WithArgs(resourceID).
			WillReturnRows(sqlmock.NewRows([]string{"environment_id", "archived_at", "display_name"}).AddRow(prodEnvID, nil, "Orders DB"))
		// 3. Lock environments FOR SHARE (tier = production)
		mock.ExpectQuery(`SELECT COALESCE\(slug, ''\), COALESCE\(tier, ''\)\s+FROM environments\s+WHERE id = \?\s+FOR SHARE`).
			WithArgs(prodEnvID).
			WillReturnRows(sqlmock.NewRows([]string{"slug", "tier"}).AddRow("production", model.EnvironmentTierProduction))
	}

	t.Run("ApproveWithAudit refuses stepUpVerified=false when live tier is production", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		expectLockExportThenLiveProd(mock, model.DataExportStatusPendingApproval)
		mock.ExpectRollback()

		ctx := service.WithActorMFAState(context.Background(), true, true)
		_, err = NewDataExportRepository(db).ApproveWithAudit(
			ctx,
			service.AuthenticatedUser{ID: 20, Role: "admin"},
			ticketID, specSHA, "approve", false, now,
		)
		if !errors.Is(err, service.ErrDataExportStepUpRequired) {
			t.Fatalf("ApproveWithAudit stepUp=false err = %v, want ErrDataExportStepUpRequired", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("ApproveWithAudit succeeds with stepUpVerified=true and MFA enrolled when live tier is production", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		expectLockExportThenLiveProd(mock, model.DataExportStatusPendingApproval)
		mock.ExpectQuery(`SELECT tm\.id\s+FROM resources r\s+JOIN teams tm`).
			WithArgs(resourceID).
			WillReturnRows(sqlmock.NewRows([]string{"id"}))
		mock.ExpectQuery(`SELECT MAX\(workflow_round\)\s+FROM approval_workflow_steps`).
			WithArgs(model.ApprovalTicketKindDataExport, ticketID).
			WillReturnRows(sqlmock.NewRows([]string{"max_round"}).AddRow(nil))
		mock.ExpectExec(`UPDATE data_export_requests\s+SET status = 'approved'`).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`insert into audit_events`).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
		// Post-commit GetByID + workflow hydration
		mock.ExpectQuery(`SELECT .* FROM data_export_requests d .* WHERE d\.id = \?`).
			WithArgs(ticketID).
			WillReturnRows(makeStaleStagingExportRow(ticketID, resourceID, 10, model.DataExportStatusApproved, specSHA, now, &exp))
		mock.ExpectQuery(`SELECT r\.id, tm\.id\s+FROM resources r\s+JOIN teams tm`).
			WithArgs(resourceID).
			WillReturnRows(sqlmock.NewRows([]string{"id", "tid"}))
		mock.ExpectQuery(`SELECT s\.id, s\.ticket_id, s\.workflow_round.*FROM approval_workflow_steps s`).
			WillReturnRows(sqlmock.NewRows(toctouBatchHydrateStepCols))

		ctx := service.WithActorMFAState(context.Background(), true, true)
		approved, err := NewDataExportRepository(db).ApproveWithAudit(
			ctx,
			service.AuthenticatedUser{ID: 20, Role: "admin"},
			ticketID, specSHA, "approved with totp", true, now,
		)
		if err != nil {
			t.Fatalf("ApproveWithAudit stepUp=true err = %v", err)
		}
		if approved.Status != model.DataExportStatusApproved {
			t.Fatalf("status = %q, want approved", approved.Status)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("ConsumeDownloadWithAudit blocks unenrolled requester on live production tier without touching quota or artifact", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		expectLockExportThenLiveProd(mock, model.DataExportStatusReady)
		mock.ExpectRollback()

		decryptCalled := false
		ctx := service.WithActorMFAState(context.Background(), false, true)
		_, _, err = NewDataExportRepository(db).ConsumeDownloadWithAudit(
			ctx,
			service.AuthenticatedUser{ID: 10, Role: "editor"},
			ticketID,
			now,
			func(context.Context, uint64, string, []byte) ([]byte, error) {
				decryptCalled = true
				return nil, nil
			},
		)
		if !errors.Is(err, service.ErrMFAEnrollmentRequired) {
			t.Fatalf("ConsumeDownloadWithAudit err = %v, want ErrMFAEnrollmentRequired", err)
		}
		if decryptCalled {
			t.Fatal("decryptFn must not be called when live production MFA check fails")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("CreateWithAudit blocks unenrolled requester when locked live resource is production", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT COALESCE\(r\.display_name, ''\),\s+r\.environment_id,\s+r\.archived_at\s+FROM resources r\s+WHERE r\.id = \?\s+FOR SHARE OF r`).
			WithArgs(resourceID).
			WillReturnRows(sqlmock.NewRows([]string{"display_name", "environment_id", "archived_at"}).AddRow("Orders DB", prodEnvID, nil))
		mock.ExpectQuery(`SELECT tier\s+FROM environments\s+WHERE id = \?\s+FOR SHARE`).
			WithArgs(prodEnvID).
			WillReturnRows(sqlmock.NewRows([]string{"tier"}).AddRow(model.EnvironmentTierProduction))
		mock.ExpectRollback()

		ctx := service.WithActorMFAState(context.Background(), false, true)
		_, err = NewDataExportRepository(db).CreateWithAudit(ctx, service.DataExportCreateRecord{
			TargetResourceID: resourceID,
			Engine:           model.DataExportEngineMySQL,
			DatabaseName:     "orders",
			Statement:        "SELECT 1",
			StatementSHA256:  specSHA,
			StatementPreview: "SELECT 1",
			SpecSHA256:       specSHA,
			Format:           model.DataExportFormatCSV,
			MaxRows:          100,
			MaskingMode:      model.DataExportMaskingModeRedactMasked,
			TTLHours:         24,
			MaxDownloads:     1,
			Reason:           "test export",
			RequesterUserID:  10,
		}, now)
		if !errors.Is(err, service.ErrMFAEnrollmentRequired) {
			t.Fatalf("CreateWithAudit unenrolled err = %v, want ErrMFAEnrollmentRequired", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})
}
