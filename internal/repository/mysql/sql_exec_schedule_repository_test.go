package mysql

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func uint64Ptr(v uint64) *uint64 { return &v }

func stringPtr(v string) *string { return &v }

func TestVerifyScheduledOperatorAuthorityTx(t *testing.T) {
	const (
		operatorQueryPattern = `SELECT u\.is_active, r\.name, u\.access_mode,[\s\S]*FROM users u[\s\S]*WHERE u\.id = \?[\s\S]*FOR SHARE OF u`
		scopeQueryPattern    = `select t\.id, ts\.environment_id, ts\.owner_id[\s\S]*from team_members tm[\s\S]*where tm\.user_id = \?`
	)

	operatorCols := []string{
		"is_active",
		"role_name",
		"access_mode",
		"mfa_enabled",
		"require_mfa_for_admins",
		"require_mfa_for_production_access",
		"require_mfa_for_all_users",
	}
	scopeCols := []string{"team_id", "environment_id", "owner_id"}

	prodTier := model.EnvironmentTierProduction
	stgTier := model.EnvironmentTierStaging
	baseChangeScope := model.ScopeTuple{
		EnvironmentID: uint64Ptr(1),
		OwnerID:       uint64Ptr(5),
		TeamID:        uint64Ptr(10),
	}
	baseTargetScope := model.ScopeTuple{
		EnvironmentID: uint64Ptr(1),
		OwnerID:       uint64Ptr(5),
		TeamID:        uint64Ptr(10),
		ResourceID:    uint64Ptr(22),
	}

	t.Run("inactive user returns scheduler_revoked", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(operatorQueryPattern).
			WithArgs(uint64(7)).
			WillReturnRows(sqlmock.NewRows(operatorCols).AddRow(0, "editor", "global", 1, 0, 1, 0))
		mock.ExpectRollback()

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		reason, err := verifyScheduledOperatorAuthorityTx(context.Background(), tx, 7, baseChangeScope, baseTargetScope, &prodTier, &prodTier)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if reason != "scheduler_revoked" {
			t.Fatalf("reason = %q, want scheduler_revoked", reason)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("missing user row returns scheduler_revoked", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(operatorQueryPattern).
			WithArgs(uint64(99)).
			WillReturnError(sql.ErrNoRows)
		mock.ExpectRollback()

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		reason, err := verifyScheduledOperatorAuthorityTx(context.Background(), tx, 99, baseChangeScope, baseTargetScope, &stgTier, &stgTier)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if reason != "scheduler_revoked" {
			t.Fatalf("reason = %q, want scheduler_revoked", reason)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("demoted viewer returns scheduler_revoked", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(operatorQueryPattern).
			WithArgs(uint64(7)).
			WillReturnRows(sqlmock.NewRows(operatorCols).AddRow(1, "viewer", "global", 1, 0, 0, 0))
		mock.ExpectRollback()

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		reason, err := verifyScheduledOperatorAuthorityTx(context.Background(), tx, 7, baseChangeScope, baseTargetScope, &stgTier, &stgTier)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if reason != "scheduler_revoked" {
			t.Fatalf("reason = %q, want scheduler_revoked", reason)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("MFA disabled under production policy on production target returns scheduler_mfa_required", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(operatorQueryPattern).
			WithArgs(uint64(7)).
			WillReturnRows(sqlmock.NewRows(operatorCols).AddRow(1, "editor", "global", 0, 0, 1, 0))
		mock.ExpectRollback()

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		reason, err := verifyScheduledOperatorAuthorityTx(context.Background(), tx, 7, baseChangeScope, baseTargetScope, &stgTier, &prodTier)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if reason != "scheduler_mfa_required" {
			t.Fatalf("reason = %q, want scheduler_mfa_required", reason)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("MFA disabled under admin policy returns scheduler_mfa_required", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(operatorQueryPattern).
			WithArgs(uint64(1)).
			WillReturnRows(sqlmock.NewRows(operatorCols).AddRow(1, "admin", "global", 0, 1, 0, 0))
		mock.ExpectRollback()

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		reason, err := verifyScheduledOperatorAuthorityTx(context.Background(), tx, 1, baseChangeScope, baseTargetScope, &stgTier, &stgTier)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if reason != "scheduler_mfa_required" {
			t.Fatalf("reason = %q, want scheduler_mfa_required", reason)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("MFA disabled under all-users policy returns scheduler_mfa_required", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(operatorQueryPattern).
			WithArgs(uint64(7)).
			WillReturnRows(sqlmock.NewRows(operatorCols).AddRow(1, "editor", "global", 0, 0, 0, 1))
		mock.ExpectRollback()

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		reason, err := verifyScheduledOperatorAuthorityTx(context.Background(), tx, 7, baseChangeScope, baseTargetScope, &stgTier, &stgTier)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if reason != "scheduler_mfa_required" {
			t.Fatalf("reason = %q, want scheduler_mfa_required", reason)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("scoped user losing target scope returns scheduler_scope_revoked even when owning team matches", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(operatorQueryPattern).
			WithArgs(uint64(7)).
			WillReturnRows(sqlmock.NewRows(operatorCols).AddRow(1, "editor", "scoped", 1, 0, 1, 0))
		// Team 10 still covers staging (env=2, owner=5), no longer covers prod target (env=1, owner=5).
		// Owning team membership (team=10) satisfies changeScope via team_id, but MUST NOT bypass
		// ResourceSQLPredicate on targetScope (env=1, owner=5).
		mock.ExpectQuery(scopeQueryPattern).
			WithArgs(uint64(7)).
			WillReturnRows(sqlmock.NewRows(scopeCols).AddRow(uint64(10), uint64(2), uint64(5)))
		mock.ExpectRollback()

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		reason, err := verifyScheduledOperatorAuthorityTx(context.Background(), tx, 7, baseChangeScope, baseTargetScope, &prodTier, &prodTier)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if reason != "scheduler_scope_revoked" {
			t.Fatalf("reason = %q, want scheduler_scope_revoked", reason)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("active scoped editor with MFA and matching scope succeeds", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(operatorQueryPattern).
			WithArgs(uint64(7)).
			WillReturnRows(sqlmock.NewRows(operatorCols).AddRow(1, "editor", "scoped", 1, 0, 1, 0))
		mock.ExpectQuery(scopeQueryPattern).
			WithArgs(uint64(7)).
			WillReturnRows(sqlmock.NewRows(scopeCols).AddRow(uint64(10), uint64(1), uint64(5)))
		mock.ExpectRollback()

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		reason, err := verifyScheduledOperatorAuthorityTx(context.Background(), tx, 7, baseChangeScope, baseTargetScope, &prodTier, &prodTier)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if reason != "" {
			t.Fatalf("reason = %q, want empty", reason)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("active global editor with MFA succeeds without team_members lookup", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(operatorQueryPattern).
			WithArgs(uint64(7)).
			WillReturnRows(sqlmock.NewRows(operatorCols).AddRow(1, "editor", "global", 1, 0, 1, 0))
		mock.ExpectRollback()

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		reason, err := verifyScheduledOperatorAuthorityTx(context.Background(), tx, 7, baseChangeScope, baseTargetScope, &prodTier, &prodTier)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if reason != "" {
			t.Fatalf("reason = %q, want empty", reason)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("transient DB error on users query returns error and never scheduler_revoked", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		dbErr := errors.New("driver: bad connection")
		mock.ExpectBegin()
		mock.ExpectQuery(operatorQueryPattern).
			WithArgs(uint64(7)).
			WillReturnError(dbErr)
		mock.ExpectRollback()

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		reason, err := verifyScheduledOperatorAuthorityTx(context.Background(), tx, 7, baseChangeScope, baseTargetScope, &prodTier, &prodTier)
		if !errors.Is(err, dbErr) {
			t.Fatalf("err = %v, want wrapped %v", err, dbErr)
		}
		if reason != "" {
			t.Fatalf("transient error must never return an invalid reason, got %q", reason)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("transient DB error on team_members query returns error and never scheduler_scope_revoked", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		dbErr := errors.New("driver: bad connection")
		mock.ExpectBegin()
		mock.ExpectQuery(operatorQueryPattern).
			WithArgs(uint64(7)).
			WillReturnRows(sqlmock.NewRows(operatorCols).AddRow(1, "editor", "scoped", 1, 0, 1, 0))
		mock.ExpectQuery(scopeQueryPattern).
			WithArgs(uint64(7)).
			WillReturnError(dbErr)
		mock.ExpectRollback()

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		reason, err := verifyScheduledOperatorAuthorityTx(context.Background(), tx, 7, baseChangeScope, baseTargetScope, &prodTier, &prodTier)
		if !errors.Is(err, dbErr) {
			t.Fatalf("err = %v, want wrapped %v", err, dbErr)
		}
		if reason != "" {
			t.Fatalf("transient scope query error must never return an invalid reason, got %q", reason)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
}

func TestCancelScheduledExecutionWithAudit_LiveTargetTierMFA(t *testing.T) {
	now := time.Date(2026, 12, 25, 5, 0, 0, 0, time.UTC)
	changeCols := []string{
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

	t.Run("staging change targeting moved production resource rejects unenrolled actor with ErrMFAEnrollmentRequired", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		repo := NewSQLExecRepository(db)
		mock.ExpectBegin()
		mock.ExpectQuery(`select[\s\S]*from change_requests c[\s\S]*where c\.id = \? for update of c`).
			WithArgs(uint64(15)).
			WillReturnRows(sqlmock.NewRows(changeCols).AddRow(
				uint64(15), "CHG-000015", "Scheduled DDL", "desc", "database_ddl", "managed_sql", "high", "approved",
				uint64(22), uint64(2), uint64(5), uint64(10),
				nil, nil, nil, []byte{0xaa}, uint64(3),
				uint64(4),
				uint64(7), nil, uint64(1), now, now.Add(24*time.Hour),
				nil, nil,
				0, nil, nil,
				nil, nil,
				nil, nil, nil, nil,
				uint64(2), now, now,
				"Staging", "staging", "dba", "DBA Team",
				"ed@example.com", "Editor",
				"admin@example.com", "Admin",
				nil, nil,
				"prod-db-22", "Prod DB 22",
				nil,
				"armed", now.Add(time.Hour), nil, nil,
				nil, uint64(7), "Editor", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			))
		mock.ExpectQuery(`SELECT e\.tier[\s\S]*FROM resources r[\s\S]*JOIN environments e ON e\.id = r\.environment_id[\s\S]*WHERE r\.id = \?[\s\S]*FOR SHARE OF r`).
			WithArgs(uint64(22)).
			WillReturnRows(sqlmock.NewRows([]string{"tier"}).AddRow("production"))
		mock.ExpectRollback()

		ctx := model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope())
		ctx = service.WithActorMFAState(ctx, false, true)

		_, err = repo.CancelScheduledExecutionWithAudit(ctx, service.AuthenticatedUser{ID: 7, Role: "editor"}, 15, "cancel", now)
		if !errors.Is(err, service.ErrMFAEnrollmentRequired) {
			t.Fatalf("err = %v, want ErrMFAEnrollmentRequired", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("missing live target resource fails closed for unenrolled actor under production MFA policy", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT e\.tier[\s\S]*FROM resources r[\s\S]*WHERE r\.id = \?[\s\S]*FOR SHARE OF r`).
			WithArgs(uint64(22)).
			WillReturnError(sql.ErrNoRows)
		mock.ExpectRollback()

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		ctx := service.WithActorMFAState(context.Background(), false, true)
		err = enforceCancelScheduledLiveTargetMFATx(ctx, tx, model.ChangeRequest{
			ID:              15,
			ResourceID:      uint64Ptr(22),
			EnvironmentTier: stringPtr(model.EnvironmentTierStaging),
		})
		if !errors.Is(err, service.ErrMFAEnrollmentRequired) {
			t.Fatalf("err = %v, want ErrMFAEnrollmentRequired", err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("staging live target resource allows unenrolled actor under production MFA policy", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT e\.tier[\s\S]*FROM resources r[\s\S]*WHERE r\.id = \?[\s\S]*FOR SHARE OF r`).
			WithArgs(uint64(22)).
			WillReturnRows(sqlmock.NewRows([]string{"tier"}).AddRow("staging"))
		mock.ExpectRollback()

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		ctx := service.WithActorMFAState(context.Background(), false, true)
		if err := enforceCancelScheduledLiveTargetMFATx(ctx, tx, model.ChangeRequest{
			ID:              15,
			ResourceID:      uint64Ptr(22),
			EnvironmentTier: stringPtr(model.EnvironmentTierStaging),
		}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
}
