// Package opscli implements explicit operator-invoked database maintenance
// subcommands shared by `controlhub` and standalone maintenance tools.
package opscli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/fan/controlhub/internal/service"
)

// BootstrapAdminConfig carries the two operator-supplied credentials. The
// password is presence-validated only; its exact bytes are hashed and never
// echoed.
type BootstrapAdminConfig struct {
	Email    string
	Password string
}

// BootstrapAdminOutcome reports whether the upsert created a new operator or
// reactivated an existing account (rotating authorization_version).
type BootstrapAdminOutcome string

const (
	OutcomeCreated     BootstrapAdminOutcome = "created"
	OutcomeReactivated BootstrapAdminOutcome = "reactivated"
)

// ResolveBootstrapAdminConfig requires BOTH credentials from getenv. Missing
// or blank values fail closed; email is trimmed and lowercased while the
// password's exact bytes are preserved.
func ResolveBootstrapAdminConfig(getenv func(string) string) (BootstrapAdminConfig, error) {
	email := strings.TrimSpace(getenv("BOOTSTRAP_ADMIN_EMAIL"))
	if email == "" {
		return BootstrapAdminConfig{}, errors.New("BOOTSTRAP_ADMIN_EMAIL is not set (supply the administrator email explicitly)")
	}
	password := getenv("BOOTSTRAP_ADMIN_PASSWORD")
	if strings.TrimSpace(password) == "" {
		return BootstrapAdminConfig{}, errors.New("BOOTSTRAP_ADMIN_PASSWORD is not set (supply the administrator password explicitly)")
	}
	return BootstrapAdminConfig{
		Email:    strings.ToLower(email),
		Password: password,
	}, nil
}

// HashBootstrapPassword produces an Argon2id hash compatible with AuthService.
func HashBootstrapPassword(password string) string {
	return service.HashPasswordArgon2id(password)
}

// RunBootstrapAdmin creates the administrator or reactivates an existing
// account while rotating authorization_version so previously issued Bearer
// credentials are invalidated immediately.
func RunBootstrapAdmin(ctx context.Context, db *sql.DB, cfg BootstrapAdminConfig) (BootstrapAdminOutcome, error) {
	var adminRoleID uint64
	err := db.QueryRowContext(ctx, `select id from roles where name = 'admin' limit 1`).Scan(&adminRoleID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errors.New("admin role not found in roles table")
	}
	if err != nil {
		return "", fmt.Errorf("look up admin role: %w", err)
	}

	res, err := db.ExecContext(ctx, `
		insert into users (email, password_hash, display_name, role_id)
		values (?, ?, 'ControlHub Admin', ?)
		on duplicate key update
			password_hash = values(password_hash),
			display_name = values(display_name),
			role_id = values(role_id),
			is_active = 1,
			authorization_version = authorization_version + 1`,
		cfg.Email, HashBootstrapPassword(cfg.Password), adminRoleID,
	)
	if err != nil {
		return "", fmt.Errorf("upsert admin: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return "", err
	}
	switch affected {
	case 1:
		return OutcomeCreated, nil
	case 2:
		return OutcomeReactivated, nil
	default:
		return "", fmt.Errorf("upsert admin: unexpected affected rows %d", affected)
	}
}

// PrintBootstrapAdminReport writes ONLY the identity and outcome. Passwords
// and password hashes are never included.
func PrintBootstrapAdminReport(w io.Writer, email string, outcome BootstrapAdminOutcome) {
	fmt.Fprintln(w, "bootstrap-admin")
	fmt.Fprintf(w, "  email:   %s\n", email)
	fmt.Fprintf(w, "  role:    admin\n")
	fmt.Fprintf(w, "  outcome: %s\n", outcome)
	if outcome == OutcomeReactivated {
		fmt.Fprintln(w, "  prior credentials invalidated (authorization version rotated)")
	}
}
