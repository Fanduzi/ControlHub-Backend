package opscli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/mail"
	"strings"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/readmodel"
)

const (
	resetMFAAuditEventType = "user.mfa_reset"
	maxResetMFAEmailLen    = 255
)

// ErrResetMFAUserNotFound reports that no user row matched the normalized email.
var ErrResetMFAUserNotFound = errors.New("user not found")

// ResetMFAResult summarizes one rescue CLI MFA reset without leaking secrets.
type ResetMFAResult struct {
	Email                string
	MFADisabled          bool
	RecoveryCodesCleared int64
	SessionsRevoked      bool
}

// ParseResetMFAArgs parses `controlhub reset-mfa [--email=<email>]`, falling
// back to RESET_MFA_EMAIL from getenv when --email is omitted. Missing or
// malformed emails fail closed.
func ParseResetMFAArgs(args []string, getenv func(string) string) (string, error) {
	fs := flag.NewFlagSet("reset-mfa", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	emailFlag := fs.String("email", "", "operator email address to reset MFA for (or set RESET_MFA_EMAIL)")
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if fs.NArg() > 0 {
		return "", fmt.Errorf("unexpected positional arguments for reset-mfa: %s", strings.Join(fs.Args(), " "))
	}
	rawEmail := strings.TrimSpace(*emailFlag)
	if rawEmail == "" && getenv != nil {
		rawEmail = strings.TrimSpace(getenv("RESET_MFA_EMAIL"))
	}
	return ValidateResetMFAEmail(rawEmail)
}

// ValidateResetMFAEmail normalizes and strictly validates the target user email.
func ValidateResetMFAEmail(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", errors.New("--email must be valid UTF-8")
	}
	normalized := strings.TrimSpace(strings.ToLower(raw))
	if normalized == "" || len(normalized) > maxResetMFAEmailLen {
		return "", errors.New("--email (or RESET_MFA_EMAIL) is required and must be a valid email address")
	}
	for _, r := range normalized {
		if r < 0x20 || r == 0x7f || r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return "", errors.New("--email must not contain whitespace or control characters")
		}
	}
	addr, err := mail.ParseAddress(normalized)
	if err != nil || addr.Name != "" || addr.Address != normalized {
		return "", errors.New("--email must be a valid email address")
	}
	local, domain, ok := strings.Cut(normalized, "@")
	if !ok || local == "" || domain == "" || !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return "", errors.New("--email must include a valid domain")
	}
	return normalized, nil
}

// RunResetMFA executes a single-transaction rescue MFA reset for the user
// identified by email: deletes user_mfa_totp and user_mfa_recovery_codes rows,
// increments users.authorization_version to revoke all active sessions, and
// inserts an attributed CLI user.mfa_reset audit event with actor_user_id=NULL
// and zero secret material.
func RunResetMFA(ctx context.Context, db *sql.DB, email string) (ResetMFAResult, error) {
	if db == nil {
		return ResetMFAResult{}, errors.New("database handle is required")
	}
	normalizedEmail, err := ValidateResetMFAEmail(email)
	if err != nil {
		return ResetMFAResult{}, err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return ResetMFAResult{}, fmt.Errorf("begin reset-mfa tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		userID    uint64
		userEmail string
	)
	err = tx.QueryRowContext(ctx, `
		select id, email
		from users
		where lower(email) = ?
		limit 1
		for update
	`, normalizedEmail).Scan(&userID, &userEmail)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ResetMFAResult{}, fmt.Errorf("%w: %s", ErrResetMFAUserNotFound, normalizedEmail)
		}
		return ResetMFAResult{}, fmt.Errorf("look up user for reset-mfa: %w", err)
	}

	var enabledInt int
	mfaWasEnabled := false
	err = tx.QueryRowContext(ctx, `select enabled from user_mfa_totp where user_id = ? for update`, userID).Scan(&enabledInt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ResetMFAResult{}, fmt.Errorf("check user mfa state: %w", err)
	}
	if err == nil && enabledInt != 0 {
		mfaWasEnabled = true
	}

	if _, err := tx.ExecContext(ctx, `delete from user_mfa_totp where user_id = ?`, userID); err != nil {
		return ResetMFAResult{}, fmt.Errorf("delete user mfa totp: %w", err)
	}

	recRes, err := tx.ExecContext(ctx, `delete from user_mfa_recovery_codes where user_id = ?`, userID)
	if err != nil {
		return ResetMFAResult{}, fmt.Errorf("delete user mfa recovery codes: %w", err)
	}
	recoveryCodesCleared, err := recRes.RowsAffected()
	if err != nil {
		return ResetMFAResult{}, fmt.Errorf("read cleared recovery code count: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		update users
		set authorization_version = authorization_version + 1
		where id = ?
	`, userID); err != nil {
		return ResetMFAResult{}, fmt.Errorf("bump authorization version on reset-mfa: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "user.email", Operation: model.AuditChangeUpdate, Before: userEmail, After: userEmail},
		{Field: "user.mfaReset", Operation: model.AuditChangeUpdate, After: true},
		{Field: "user.sessionsRevoked", Operation: model.AuditChangeUpdate, After: true},
		{Field: "source", Operation: model.AuditChangeAdd, After: "cli"},
	}
	encodedChanges, err := json.Marshal(changes)
	if err != nil {
		return ResetMFAResult{}, fmt.Errorf("marshal reset-mfa audit changes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		insert into audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		values (null, null, null, ?, 'succeeded', ?, utc_timestamp())
	`, resetMFAAuditEventType, string(encodedChanges)); err != nil {
		return ResetMFAResult{}, fmt.Errorf("insert user.mfa_reset audit event: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return ResetMFAResult{}, fmt.Errorf("commit reset-mfa tx: %w", err)
	}
	_ = readmodel.NotifyDB(ctx, db)

	return ResetMFAResult{
		Email:                userEmail,
		MFADisabled:          mfaWasEnabled,
		RecoveryCodesCleared: recoveryCodesCleared,
		SessionsRevoked:      true,
	}, nil
}

// PrintResetMFAReport writes a password- and secret-free summary of a reset-mfa run.
func PrintResetMFAReport(w io.Writer, res ResetMFAResult) {
	fmt.Fprintln(w, "reset-mfa")
	fmt.Fprintf(w, "  email:                %s\n", res.Email)
	fmt.Fprintf(w, "  mfaDisabled:          %t\n", res.MFADisabled)
	fmt.Fprintf(w, "  recoveryCodesCleared: %d\n", res.RecoveryCodesCleared)
	fmt.Fprintf(w, "  sessionsRevoked:      %t\n", res.SessionsRevoked)
}
