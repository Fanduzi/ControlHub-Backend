package opscli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/fan/controlhub/migrations"
)

func TestResetMFA_ParseAndSQLMock(t *testing.T) {
	// Parse --email flag and normalize lowercase.
	email, err := ParseResetMFAArgs([]string{"--email=  Admin@Example.COM "}, nil)
	if err != nil || email != "admin@example.com" {
		t.Fatalf("ParseResetMFAArgs flag = (%q, %v)", email, err)
	}
	// Fallback to RESET_MFA_EMAIL when --email omitted.
	email, err = ParseResetMFAArgs(nil, func(k string) string {
		if k == "RESET_MFA_EMAIL" {
			return "Ops@Example.ORG"
		}
		return ""
	})
	if err != nil || email != "ops@example.org" {
		t.Fatalf("ParseResetMFAArgs env = (%q, %v)", email, err)
	}
	for _, bad := range [][]string{
		nil,
		{"--email="},
		{"--email=not-an-email"},
		{"--email=user@localhost"},
		{"--email=user@example.com", "extra"},
		{"--unknown"},
	} {
		if _, err := ParseResetMFAArgs(bad, func(string) string { return "" }); err == nil {
			t.Fatalf("ParseResetMFAArgs(%v) expected error", bad)
		}
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	// Happy path: enabled MFA + 8 recovery codes cleared + auth_version bumped + CLI audit written.
	mock.ExpectBegin()
	mock.ExpectQuery(`select id, email\s+from users\s+where lower\(email\) = \?`).
		WithArgs("admin@example.com").
		WillReturnRows(sqlmock.NewRows([]string{"id", "email"}).AddRow(uint64(42), "admin@example.com"))
	mock.ExpectQuery(`select enabled from user_mfa_totp where user_id = \? for update`).
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"enabled"}).AddRow(1))
	mock.ExpectExec(`delete from user_mfa_totp where user_id = \?`).
		WithArgs(uint64(42)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`delete from user_mfa_recovery_codes where user_id = \?`).
		WithArgs(uint64(42)).
		WillReturnResult(sqlmock.NewResult(0, 8))
	mock.ExpectExec(`update users\s+set authorization_version = authorization_version \+ 1\s+where id = \?`).
		WithArgs(uint64(42)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`insert into audit_events`).
		WithArgs("user.mfa_reset", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(100, 1))
	mock.ExpectCommit()

	res, err := RunResetMFA(context.Background(), db, "Admin@Example.com")
	if err != nil {
		t.Fatalf("RunResetMFA: %v", err)
	}
	if res.Email != "admin@example.com" || !res.MFADisabled || res.RecoveryCodesCleared != 8 || !res.SessionsRevoked {
		t.Fatalf("unexpected reset result: %+v", res)
	}

	var buf bytes.Buffer
	PrintResetMFAReport(&buf, res)
	out := buf.String()
	for _, want := range []string{"admin@example.com", "mfaDisabled:          true", "recoveryCodesCleared: 8", "sessionsRevoked:      true"} {
		if !strings.Contains(out, want) {
			t.Fatalf("report missing %q:\n%s", want, out)
		}
	}

	// Missing user returns ErrResetMFAUserNotFound.
	mock.ExpectBegin()
	mock.ExpectQuery(`select id, email\s+from users\s+where lower\(email\) = \?`).
		WithArgs("ghost@example.com").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()
	if _, err := RunResetMFA(context.Background(), db, "ghost@example.com"); !errors.Is(err, ErrResetMFAUserNotFound) {
		t.Fatalf("missing user err = %v, want ErrResetMFAUserNotFound", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestDoctor_ParseSQLMockStatusesAndZeroSecretLeakage(t *testing.T) {
	opts, err := ParseDoctorArgs([]string{"--json"})
	if err != nil || !opts.JSON {
		t.Fatalf("ParseDoctorArgs(--json) = (%+v, %v)", opts, err)
	}
	if _, err := ParseDoctorArgs([]string{"positional"}); err == nil {
		t.Fatal("expected error for positional argument")
	}

	latestVersion, err := migrations.LatestVersion()
	if err != nil {
		t.Fatalf("LatestVersion: %v", err)
	}

	jwtSecret := "super-secret-jwt-signing-value-at-least-32-bytes"
	vaultKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x12, 0x34}, 16))
	legacyKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x56, 0x78}, 16))
	bffKey := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789ABCDEF"))
	rawDSN := "controlhub:db-super-secret-password@tcp(127.0.0.1:3306)/controlhub"

	t.Run("all checks ok with explicit vault key, replica id, and clean schema", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectPing()
		mock.ExpectQuery(`select coalesce\(max\(version_id\), 0\) from goose_db_version where is_applied = 1`).
			WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(latestVersion))
		expectSevenVaultTables(mock, 0, 0)
		mock.ExpectQuery(`select count\(\*\)\s+from information_schema\.tables`).
			WithArgs("active_query_leases").
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
		mock.ExpectQuery(`select count\(\*\)\s+from information_schema\.tables`).
			WithArgs("auth_login_rate_limits").
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
		mock.ExpectQuery(`select engine, count\(\*\) from workbook_engine_configs where enabled = 1 group by engine`).
			WillReturnRows(sqlmock.NewRows([]string{"engine", "c"}))
		mock.ExpectQuery(`select require_mfa_for_admins, require_mfa_for_production_access, require_mfa_for_all_users\s+from security_policies\s+where id = 1`).
			WillReturnRows(sqlmock.NewRows([]string{"a", "p", "u"}).AddRow(0, 0, 0))
		mock.ExpectQuery(`select\s+count\(\*\).*from ops_scheduled_jobs`).
			WillReturnRows(sqlmock.NewRows([]string{"total", "enabled", "stuck"}).AddRow(0, 0, 0))
		mock.ExpectQuery(`select count\(\*\) from resource_tls_certificates`).
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
		mock.ExpectQuery(`select count\(\*\) from expiry_alert_dispatches`).
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))

		env := map[string]string{
			"DATABASE_DSN":                                 rawDSN,
			"JWT_SECRET":                                   jwtSecret,
			"CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY":         vaultKey,
			"CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID":      "k2",
			"CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS": "k1=" + legacyKey,
			"CONTROLHUB_REPLICA_ID":                        "replica-a",
		}
		report := RunDoctor(context.Background(), func(k string) string { return env[k] }, DoctorOptions{DB: db})
		if report.Status != DoctorOK || report.HasFailure() || len(report.Checks) != 11 {
			t.Fatalf("unexpected report: %+v", report)
		}

		// Verify both JSON and human output leak zero secrets.
		var jsonBuf, textBuf bytes.Buffer
		if err := PrintDoctorReport(&jsonBuf, report, true); err != nil {
			t.Fatalf("PrintDoctorReport json: %v", err)
		}
		if err := PrintDoctorReport(&textBuf, report, false); err != nil {
			t.Fatalf("PrintDoctorReport text: %v", err)
		}
		var parsed DoctorReport
		if err := json.Unmarshal(jsonBuf.Bytes(), &parsed); err != nil || parsed.Status != DoctorOK {
			t.Fatalf("unmarshal JSON doctor report: %v %+v", err, parsed)
		}
		for _, secret := range []string{jwtSecret, vaultKey, legacyKey, bffKey, "db-super-secret-password", rawDSN} {
			if strings.Contains(jsonBuf.String(), secret) || strings.Contains(textBuf.String(), secret) {
				t.Fatalf("doctor output leaked secret %q", secret)
			}
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("warns on legacy vault secrets, derived production vault key, unset replica id, and invalid workbook file", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		tmpDir := t.TempDir()
		badRedisFile := filepath.Join(tmpDir, "redis-bad.json")
		if err := os.WriteFile(badRedisFile, []byte("{not-json"), 0o600); err != nil {
			t.Fatalf("write bad redis file: %v", err)
		}

		mock.ExpectPing()
		mock.ExpectQuery(`select coalesce\(max\(version_id\), 0\) from goose_db_version where is_applied = 1`).
			WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(latestVersion))
		expectSevenVaultTables(mock, 3, 0)
		mock.ExpectQuery(`select count\(\*\)\s+from information_schema\.tables`).
			WithArgs("active_query_leases").
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
		mock.ExpectQuery(`select count\(\*\)\s+from information_schema\.tables`).
			WithArgs("auth_login_rate_limits").
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
		mock.ExpectQuery(`select engine, count\(\*\) from workbook_engine_configs where enabled = 1 group by engine`).
			WillReturnRows(sqlmock.NewRows([]string{"engine", "c"}))
		mock.ExpectQuery(`select require_mfa_for_admins, require_mfa_for_production_access, require_mfa_for_all_users\s+from security_policies\s+where id = 1`).
			WillReturnRows(sqlmock.NewRows([]string{"a", "p", "u"}).AddRow(0, 0, 0))
		mock.ExpectQuery(`select\s+count\(\*\).*from ops_scheduled_jobs`).
			WillReturnRows(sqlmock.NewRows([]string{"total", "enabled", "stuck"}).AddRow(0, 0, 0))
		mock.ExpectQuery(`select count\(\*\) from resource_tls_certificates`).
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
		mock.ExpectQuery(`select count\(\*\) from expiry_alert_dispatches`).
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))

		env := map[string]string{
			"CONTROLHUB_ENVIRONMENT":            "nonproduction",
			"JWT_SECRET":                        jwtSecret,
			"CONTROLHUB_REDIS_WORKSHEET_CONFIG": badRedisFile,
			"CONTROLHUB_BFF_SESSION_KEY":        bffKey,
			"CONTROLHUB_BFF_CONSOLE_ORIGIN":     "http://localhost:8080",
			"CONTROLHUB_BFF_SECURE_COOKIES":     "false",
		}
		report := RunDoctor(context.Background(), func(k string) string { return env[k] }, DoctorOptions{DB: db, EmbeddedConsole: true})
		if report.Status != DoctorWarn || report.HasFailure() {
			t.Fatalf("expected overall warn (not fail), got %+v", report)
		}
		byName := make(map[string]DoctorCheck, len(report.Checks))
		for _, c := range report.Checks {
			byName[c.Name] = c
		}
		if byName["credential_vault"].Status != DoctorWarn || !strings.Contains(byName["credential_vault"].Message, "controlhub vault rewrap") {
			t.Fatalf("credential_vault check = %+v, want warn with rewrap hint", byName["credential_vault"])
		}
		if byName["ha_readiness"].Status != DoctorWarn {
			t.Fatalf("ha_readiness check = %+v, want warn", byName["ha_readiness"])
		}
		if byName["workbook_engines"].Status != DoctorWarn {
			t.Fatalf("workbook_engines check = %+v, want warn", byName["workbook_engines"])
		}
		if byName["console_bff"].Status != DoctorOK {
			t.Fatalf("console_bff check = %+v, want ok", byName["console_bff"])
		}
	})

	t.Run("fails when JWT_SECRET is invalid, schema is behind, or BFF config is broken", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectPing()
		mock.ExpectQuery(`select coalesce\(max\(version_id\), 0\) from goose_db_version where is_applied = 1`).
			WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(latestVersion - 1))
		mock.ExpectQuery(`select count\(\*\)\s+from information_schema\.tables`).
			WithArgs("active_query_leases").
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
		mock.ExpectQuery(`select count\(\*\)\s+from information_schema\.tables`).
			WithArgs("auth_login_rate_limits").
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
		mock.ExpectQuery(`select engine, count\(\*\) from workbook_engine_configs where enabled = 1 group by engine`).
			WillReturnError(errors.New("table workbook_engine_configs missing"))

		env := map[string]string{
			"JWT_SECRET":                 "short",
			"CONTROLHUB_BFF_SESSION_KEY": "bad-key",
		}
		report := RunDoctor(context.Background(), func(k string) string { return env[k] }, DoctorOptions{DB: db, EmbeddedConsole: true})
		if report.Status != DoctorFail || !report.HasFailure() {
			t.Fatalf("expected fail report, got %+v", report)
		}
		byName := make(map[string]DoctorCheck, len(report.Checks))
		for _, c := range report.Checks {
			byName[c.Name] = c
		}
		for _, name := range []string{"jwt_secret", "schema", "console_bff", "ha_readiness"} {
			if byName[name].Status != DoctorFail {
				t.Fatalf("check %s = %+v, want fail", name, byName[name])
			}
		}
	})
}

func TestRunResetSecurityPolicy_ClearsFlagsAndAudits(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery(`select require_mfa_for_admins, require_mfa_for_production_access, require_mfa_for_all_users\s+from security_policies\s+where id = 1\s+for update`).
		WillReturnRows(sqlmock.NewRows([]string{"a", "p", "u"}).AddRow(1, 1, 1))
	mock.ExpectExec(`update security_policies\s+set require_mfa_for_admins = 0,\s+require_mfa_for_production_access = 0,\s+require_mfa_for_all_users = 0,\s+updated_by_user_id = null\s+where id = 1`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`insert into audit_events`).
		WithArgs("security_policy.updated", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	res, err := RunResetSecurityPolicy(context.Background(), db)
	if err != nil {
		t.Fatalf("RunResetSecurityPolicy: %v", err)
	}
	if !res.PreviousRequireMFAForAdmins || !res.PreviousRequireMFAForProductionAccess || !res.PreviousRequireMFAForAllUsers {
		t.Fatalf("unexpected previous flags: %+v", res)
	}
	var out bytes.Buffer
	PrintSecurityPolicyResetReport(&out, res)
	if !strings.Contains(out.String(), "true -> false") {
		t.Fatalf("unexpected reset report: %s", out.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestDoctor_SecurityPolicyWarnsWhenZeroEnrolledAdmins(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`select require_mfa_for_admins, require_mfa_for_production_access, require_mfa_for_all_users\s+from security_policies\s+where id = 1`).
		WillReturnRows(sqlmock.NewRows([]string{"a", "p", "u"}).AddRow(1, 0, 0))
	mock.ExpectQuery(`select count\(\*\)\s+from users u\s+join roles r on r\.id = u\.role_id\s+join user_mfa_totp m on m\.user_id = u\.id\s+where u\.is_active = 1 and r\.name = 'admin' and m\.enabled = 1`).
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))

	check := checkDoctorSecurityPolicy(context.Background(), db)
	if check.Status != DoctorWarn || !strings.Contains(check.Message, "controlhub security-policy reset") {
		t.Fatalf("expected warn with reset hint when 0 enrolled admins, got %+v", check)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
