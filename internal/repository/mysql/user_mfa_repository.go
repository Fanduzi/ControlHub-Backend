package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/readmodel"
	"github.com/fan/controlhub/internal/service"
)

const (
	auditEventAuthMFAEnabled                 = "auth.mfa.enabled"
	auditEventAuthMFADisabled                = "auth.mfa.disabled"
	auditEventAuthMFARecoveryCodesRegenerate = "auth.mfa.recovery_codes_regenerated"
	auditEventUserMFAReset                   = "user.mfa_reset"
)

// UserMFARepository persists encrypted RFC 6238 TOTP enrollments, atomic replay
// step tracking, and MFA lifecycle audits in MySQL.
type UserMFARepository struct {
	db        *sql.DB
	readModel *readmodel.Store
}

// NewUserMFARepository constructs a MySQL-backed TOTP MFA repository.
func NewUserMFARepository(db *sql.DB) *UserMFARepository {
	return &UserMFARepository{db: db}
}

// WithReadModel attaches the RCU control-plane store for epoch notifications
// after admin MFA resets that rotate authorization_version.
func (r *UserMFARepository) WithReadModel(store *readmodel.Store) *UserMFARepository {
	r.readModel = store
	return r
}

// GetByUserID loads one user's TOTP row, returning (nil, nil) if not enrolled.
func (r *UserMFARepository) GetByUserID(ctx context.Context, userID uint64) (*model.UserMFATOTPRecord, error) {
	var (
		rec        model.UserMFATOTPRecord
		enabledInt int
		verifiedAt sql.NullTime
		lastStep   sql.NullInt64
	)
	err := r.db.QueryRowContext(ctx, `
		select user_id, secret_ciphertext, enabled, enrolled_at, verified_at, last_used_step, updated_at
		from user_mfa_totp
		where user_id = ?
	`, userID).Scan(
		&rec.UserID,
		&rec.SecretCiphertext,
		&enabledInt,
		&rec.EnrolledAt,
		&verifiedAt,
		&lastStep,
		&rec.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get user mfa totp: %w", err)
	}
	rec.Enabled = enabledInt != 0
	rec.EnrolledAt = rec.EnrolledAt.UTC()
	rec.UpdatedAt = rec.UpdatedAt.UTC()
	if verifiedAt.Valid {
		t := verifiedAt.Time.UTC()
		rec.VerifiedAt = &t
	}
	if lastStep.Valid {
		s := lastStep.Int64
		rec.LastUsedStep = &s
	}
	return &rec, nil
}

// CountUnusedRecoveryCodes returns the count of unconsumed one-time recovery
// codes for userID.
func (r *UserMFARepository) CountUnusedRecoveryCodes(ctx context.Context, userID uint64) (int, error) {
	var count int
	if err := r.db.QueryRowContext(ctx, `
		select count(*)
		from user_mfa_recovery_codes
		where user_id = ? and used_at is null
	`, userID).Scan(&count); err != nil {
		return 0, fmt.Errorf("count unused mfa recovery codes: %w", err)
	}
	return count, nil
}

// UpsertPendingEnrollment stores an unverified (enabled=0) encrypted TOTP seed
// for userID, refusing with service.ErrMFAAlreadyEnabled if TOTP is already active.
func (r *UserMFARepository) UpsertPendingEnrollment(
	ctx context.Context,
	userID uint64,
	secretCiphertext string,
	now time.Time,
) (model.UserMFATOTPRecord, error) {
	nowUTC := now.UTC()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.UserMFATOTPRecord{}, fmt.Errorf("begin mfa enroll tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var enabledInt int
	err = tx.QueryRowContext(ctx, `select enabled from user_mfa_totp where user_id = ? for update`, userID).Scan(&enabledInt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return model.UserMFATOTPRecord{}, fmt.Errorf("lock user mfa totp for enroll: %w", err)
	}
	if err == nil && enabledInt != 0 {
		return model.UserMFATOTPRecord{}, service.ErrMFAAlreadyEnabled
	}

	if _, err := tx.ExecContext(ctx, `
		insert into user_mfa_totp (user_id, secret_ciphertext, enabled, enrolled_at, verified_at, last_used_step)
		values (?, ?, 0, ?, null, null)
		on duplicate key update
			secret_ciphertext = values(secret_ciphertext),
			enabled = 0,
			enrolled_at = values(enrolled_at),
			verified_at = null,
			last_used_step = null
	`, userID, secretCiphertext, nowUTC); err != nil {
		return model.UserMFATOTPRecord{}, fmt.Errorf("upsert pending user mfa totp: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.UserMFATOTPRecord{}, fmt.Errorf("commit mfa enroll tx: %w", err)
	}
	return model.UserMFATOTPRecord{
		UserID:           userID,
		SecretCiphertext: secretCiphertext,
		Enabled:          false,
		EnrolledAt:       nowUTC,
		UpdatedAt:        nowUTC,
	}, nil
}

// EnableWithAudit atomically activates a pending TOTP enrollment, replaces
// recovery code hashes with fresh one-time codes, records last_used_step, and
// inserts an auth.mfa.enabled audit event.
func (r *UserMFARepository) EnableWithAudit(
	ctx context.Context,
	userID uint64,
	matchedStep int64,
	recoveryCodeHashes []string,
	now time.Time,
) (model.UserMFATOTPRecord, error) {
	nowUTC := now.UTC()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.UserMFATOTPRecord{}, fmt.Errorf("begin mfa enable tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		enabledInt int
		enrolledAt time.Time
	)
	err = tx.QueryRowContext(ctx, `
		select enabled, enrolled_at
		from user_mfa_totp
		where user_id = ?
		for update
	`, userID).Scan(&enabledInt, &enrolledAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.UserMFATOTPRecord{}, service.ErrMFANotEnrolled
		}
		return model.UserMFATOTPRecord{}, fmt.Errorf("lock user mfa totp for enable: %w", err)
	}
	if enabledInt != 0 {
		return model.UserMFATOTPRecord{}, service.ErrMFAAlreadyEnabled
	}

	if _, err := tx.ExecContext(ctx, `
		update user_mfa_totp
		set enabled = 1, verified_at = ?, last_used_step = ?
		where user_id = ?
	`, nowUTC, matchedStep, userID); err != nil {
		return model.UserMFATOTPRecord{}, fmt.Errorf("enable user mfa totp: %w", err)
	}
	if err := replaceRecoveryCodesTx(ctx, tx, userID, recoveryCodeHashes, nowUTC); err != nil {
		return model.UserMFATOTPRecord{}, err
	}

	changes := []model.AuditChange{
		{Field: "mfa.method", Operation: model.AuditChangeAdd, After: "totp"},
		{Field: "mfa.recoveryCodesCount", Operation: model.AuditChangeAdd, After: len(recoveryCodeHashes)},
	}
	if err := insertAuditEventWithChanges(ctx, tx, userID, 0, auditEventAuthMFAEnabled, "succeeded", changes); err != nil {
		return model.UserMFATOTPRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.UserMFATOTPRecord{}, fmt.Errorf("commit mfa enable tx: %w", err)
	}

	stepCopy := matchedStep
	return model.UserMFATOTPRecord{
		UserID:       userID,
		Enabled:      true,
		EnrolledAt:   enrolledAt.UTC(),
		VerifiedAt:   &nowUTC,
		LastUsedStep: &stepCopy,
		UpdatedAt:    nowUTC,
	}, nil
}

// RegenerateRecoveryCodesWithAudit atomically advances last_used_step to block
// TOTP replay, replaces all recovery code hashes for userID, and inserts a
// counts-only auth.mfa.recovery_codes_regenerated audit event.
func (r *UserMFARepository) RegenerateRecoveryCodesWithAudit(
	ctx context.Context,
	userID uint64,
	matchedStep int64,
	recoveryCodeHashes []string,
	now time.Time,
) (int, error) {
	nowUTC := now.UTC()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin mfa regenerate recovery codes tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		enabledInt int
		lastStep   sql.NullInt64
	)
	err = tx.QueryRowContext(ctx, `
		select enabled, last_used_step
		from user_mfa_totp
		where user_id = ?
		for update
	`, userID).Scan(&enabledInt, &lastStep)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, service.ErrMFANotEnabled
		}
		return 0, fmt.Errorf("lock user mfa totp for regenerate: %w", err)
	}
	if enabledInt == 0 {
		return 0, service.ErrMFANotEnabled
	}
	if lastStep.Valid && matchedStep <= lastStep.Int64 {
		return 0, service.ErrInvalidMFACode
	}

	if _, err := tx.ExecContext(ctx, `
		update user_mfa_totp
		set last_used_step = ?
		where user_id = ?
	`, matchedStep, userID); err != nil {
		return 0, fmt.Errorf("advance user mfa step on regenerate: %w", err)
	}
	if err := replaceRecoveryCodesTx(ctx, tx, userID, recoveryCodeHashes, nowUTC); err != nil {
		return 0, err
	}

	changes := []model.AuditChange{
		{Field: "mfa.recoveryCodesCount", Operation: model.AuditChangeUpdate, After: len(recoveryCodeHashes)},
	}
	if err := insertAuditEventWithChanges(ctx, tx, userID, 0, auditEventAuthMFARecoveryCodesRegenerate, "succeeded", changes); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit mfa regenerate recovery codes tx: %w", err)
	}
	return len(recoveryCodeHashes), nil
}

// ConsumeRecoveryCode atomically marks one matching unused recovery code hash
// as used and returns true iff exactly one row was consumed.
func (r *UserMFARepository) ConsumeRecoveryCode(
	ctx context.Context,
	userID uint64,
	codeHash string,
	now time.Time,
) (bool, error) {
	res, err := r.db.ExecContext(ctx, `
		update user_mfa_recovery_codes
		set used_at = ?
		where user_id = ?
		  and code_hash = ?
		  and used_at is null
	`, now.UTC(), userID, codeHash)
	if err != nil {
		return false, fmt.Errorf("consume mfa recovery code: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read consume mfa recovery code affected rows: %w", err)
	}
	return n == 1, nil
}

func replaceRecoveryCodesTx(ctx context.Context, tx *sql.Tx, userID uint64, hashes []string, nowUTC time.Time) error {
	if _, err := tx.ExecContext(ctx, `delete from user_mfa_recovery_codes where user_id = ?`, userID); err != nil {
		return fmt.Errorf("delete existing user mfa recovery codes: %w", err)
	}
	for _, h := range hashes {
		if _, err := tx.ExecContext(ctx, `
			insert into user_mfa_recovery_codes (user_id, code_hash, used_at, created_at)
			values (?, ?, null, ?)
		`, userID, h, nowUTC); err != nil {
			return fmt.Errorf("insert user mfa recovery code: %w", err)
		}
	}
	return nil
}

// AdvanceLoginStep atomically advances last_used_step during login only when
// TOTP is enabled and last_used_step is NULL or strictly less than matchedStep,
// preventing concurrent TOTP code replay.
func (r *UserMFARepository) AdvanceLoginStep(ctx context.Context, userID uint64, matchedStep int64) (bool, error) {
	res, err := r.db.ExecContext(ctx, `
		update user_mfa_totp
		set last_used_step = ?
		where user_id = ?
		  and enabled = 1
		  and (last_used_step is null or last_used_step < ?)
	`, matchedStep, userID, matchedStep)
	if err != nil {
		return false, fmt.Errorf("advance mfa login step: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read advance mfa login step affected rows: %w", err)
	}
	return n == 1, nil
}

// ConsumeStepUpStep atomically locks user_mfa_totp FOR UPDATE and advances
// last_used_step only when MFA is enabled and matchedStep > last_used_step,
// guaranteeing single-use step-up TOTP enforcement across concurrent replicas.
func (r *UserMFARepository) ConsumeStepUpStep(ctx context.Context, userID uint64, matchedStep int64) (bool, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, fmt.Errorf("begin mfa step-up consume tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		enabledInt int
		lastStep   sql.NullInt64
	)
	err = tx.QueryRowContext(ctx, `
		select enabled, last_used_step
		from user_mfa_totp
		where user_id = ?
		for update
	`, userID).Scan(&enabledInt, &lastStep)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, service.ErrMFANotEnabled
		}
		return false, fmt.Errorf("lock user mfa totp for step-up: %w", err)
	}
	if enabledInt == 0 {
		return false, service.ErrMFANotEnabled
	}
	if lastStep.Valid && matchedStep <= lastStep.Int64 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `
		update user_mfa_totp
		set last_used_step = ?
		where user_id = ?
	`, matchedStep, userID); err != nil {
		return false, fmt.Errorf("advance user mfa step-up step: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit mfa step-up consume tx: %w", err)
	}
	return true, nil
}

// DisableWithAudit atomically deletes the user's enabled TOTP row and records
// an auth.mfa.disabled audit event.
func (r *UserMFARepository) DisableWithAudit(ctx context.Context, userID uint64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin mfa disable tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var enabledInt int
	err = tx.QueryRowContext(ctx, `select enabled from user_mfa_totp where user_id = ? for update`, userID).Scan(&enabledInt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrMFANotEnabled
		}
		return fmt.Errorf("lock user mfa totp for disable: %w", err)
	}
	if enabledInt == 0 {
		return service.ErrMFANotEnabled
	}

	if _, err := tx.ExecContext(ctx, `delete from user_mfa_recovery_codes where user_id = ?`, userID); err != nil {
		return fmt.Errorf("delete user mfa recovery codes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `delete from user_mfa_totp where user_id = ?`, userID); err != nil {
		return fmt.Errorf("delete user mfa totp: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "mfa.method", Operation: model.AuditChangeRemove, Before: "totp"},
	}
	if err := insertAuditEventWithChanges(ctx, tx, userID, 0, auditEventAuthMFADisabled, "succeeded", changes); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit mfa disable tx: %w", err)
	}
	return nil
}

// AdminResetMFAWithAudit atomically deletes targetUserID's TOTP enrollment,
// increments users.authorization_version to invalidate existing sessions, and
// records a user.mfa_reset audit event.
func (r *UserMFARepository) AdminResetMFAWithAudit(ctx context.Context, adminUserID, targetUserID uint64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin admin reset mfa tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var email string
	if err := tx.QueryRowContext(ctx, `select email from users where id = ? for update`, targetUserID).Scan(&email); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrUserNotFound
		}
		return fmt.Errorf("lock target user for mfa reset: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `delete from user_mfa_recovery_codes where user_id = ?`, targetUserID); err != nil {
		return fmt.Errorf("delete target user mfa recovery codes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `delete from user_mfa_totp where user_id = ?`, targetUserID); err != nil {
		return fmt.Errorf("delete target user mfa totp: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		update users
		set authorization_version = authorization_version + 1
		where id = ?
	`, targetUserID); err != nil {
		return fmt.Errorf("bump authorization version on mfa reset: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "user.email", Operation: model.AuditChangeUpdate, Before: email, After: email},
		{Field: "user.mfaReset", Operation: model.AuditChangeUpdate, After: true},
		{Field: "user.sessionsRevoked", Operation: model.AuditChangeUpdate, After: true},
	}
	if err := insertAuditEventWithChanges(ctx, tx, adminUserID, 0, auditEventUserMFAReset, "succeeded", changes); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit admin reset mfa tx: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)
	return nil
}
