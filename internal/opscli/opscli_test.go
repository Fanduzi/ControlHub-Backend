package opscli

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/migrations"
)

func TestParseMigrateAction(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want MigrateAction
	}{
		{[]string{"up"}, MigrateUp},
		{[]string{"status"}, MigrateStatus},
		{[]string{"down-one"}, MigrateDownOne},
	} {
		got, err := ParseMigrateAction(tc.args)
		if err != nil {
			t.Fatalf("ParseMigrateAction(%v) unexpected err: %v", tc.args, err)
		}
		if got != tc.want {
			t.Fatalf("ParseMigrateAction(%v) = %q, want %q", tc.args, got, tc.want)
		}
	}

	for _, bad := range [][]string{
		nil,
		{},
		{"down"},
		{"reset"},
		{"up", "extra"},
		{"UP"},
	} {
		if _, err := ParseMigrateAction(bad); err == nil {
			t.Fatalf("ParseMigrateAction(%v) expected error", bad)
		}
	}
}

func TestNormalizeMySQLDSNForMigrations(t *testing.T) {
	got, err := NormalizeMySQLDSNForMigrations("controlhub:pass@tcp(127.0.0.1:3306)/controlhub?charset=utf8mb4")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !strings.Contains(got, "parseTime=true") {
		t.Fatalf("expected parseTime=true in normalized DSN, got %q", got)
	}
	if !strings.Contains(got, "charset=utf8mb4") {
		t.Fatalf("expected charset=utf8mb4 preserved, got %q", got)
	}

	if _, err := NormalizeMySQLDSNForMigrations("   "); err == nil {
		t.Fatal("expected error for blank DSN")
	}

	secret := "super-secret-db-password"
	_, err = NormalizeMySQLDSNForMigrations("user:" + secret + "@tcp(127.0.0.1:3306/missing-paren")
	if err == nil {
		t.Fatal("expected parse error for malformed DSN")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("malformed DSN error leaked password: %v", err)
	}
}

func TestEmbeddedMigrationsFS_ContainsCanonicalMigrations(t *testing.T) {
	entries, err := migrations.FS.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir embedded migrations: %v", err)
	}
	if len(entries) < 45 {
		t.Fatalf("expected at least 45 embedded SQL migrations, got %d", len(entries))
	}
	foundFirst := false
	foundLatest := false
	for _, e := range entries {
		if e.Name() == "0001_initial_schema.sql" {
			foundFirst = true
		}
		if e.Name() == "00045_control_plane_epoch.sql" {
			foundLatest = true
		}
	}
	if !foundFirst || !foundLatest {
		t.Fatalf("embedded migrations missing expected files (first=%v latest=%v)", foundFirst, foundLatest)
	}
}

func TestResolveBootstrapAdminConfig_AndPasswordSafeReport(t *testing.T) {
	env := map[string]string{
		"BOOTSTRAP_ADMIN_EMAIL":    "  Admin@Example.COM ",
		"BOOTSTRAP_ADMIN_PASSWORD": "s3cret-value",
	}
	cfg, err := ResolveBootstrapAdminConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if cfg.Email != "admin@example.com" || cfg.Password != "s3cret-value" {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}

	var buf bytes.Buffer
	PrintBootstrapAdminReport(&buf, cfg.Email, OutcomeReactivated)
	out := buf.String()
	if !strings.Contains(out, "admin@example.com") || !strings.Contains(out, "reactivated") {
		t.Fatalf("report missing expected fields:\n%s", out)
	}
	if strings.Contains(out, "s3cret-value") || strings.Contains(strings.ToLower(out), "password") {
		t.Fatalf("report leaked secret material:\n%s", out)
	}
}

func TestRunBootstrapAdmin_CreatesAndReactivates(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`select id from roles where name = 'admin' limit 1`).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(1)))
	mock.ExpectExec(`insert into users`).
		WithArgs("admin@example.com", sqlmock.AnyArg(), uint64(1)).
		WillReturnResult(sqlmock.NewResult(10, 1))

	outcome, err := RunBootstrapAdmin(context.Background(), db, BootstrapAdminConfig{
		Email:    "admin@example.com",
		Password: "initial-password",
	})
	if err != nil || outcome != OutcomeCreated {
		t.Fatalf("RunBootstrapAdmin create: outcome=%q err=%v", outcome, err)
	}

	mock.ExpectQuery(`select id from roles where name = 'admin' limit 1`).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(1)))
	mock.ExpectExec(`insert into users`).
		WithArgs("admin@example.com", sqlmock.AnyArg(), uint64(1)).
		WillReturnResult(sqlmock.NewResult(10, 2))

	outcome, err = RunBootstrapAdmin(context.Background(), db, BootstrapAdminConfig{
		Email:    "admin@example.com",
		Password: "rotated-password",
	})
	if err != nil || outcome != OutcomeReactivated {
		t.Fatalf("RunBootstrapAdmin reactivate: outcome=%q err=%v", outcome, err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestAuditPrune_ParseSafetyFloorAndSQLMock(t *testing.T) {
	opts, err := ParseAuditPruneArgs([]string{"--before-days=30", "--batch-size=250", "--dry-run"})
	if err != nil || opts.BeforeDays != 30 || opts.BatchSize != 250 || !opts.DryRun {
		t.Fatalf("ParseAuditPruneArgs valid = (%+v, %v)", opts, err)
	}
	for _, bad := range [][]string{
		{"--before-days=6"},
		{"--before-days=0"},
		{"--before-days=-5"},
		{"--batch-size=0"},
		{"--batch-size=10001"},
		{"extra-positional"},
	} {
		if _, err := ParseAuditPruneArgs(bad); err == nil {
			t.Fatalf("ParseAuditPruneArgs(%v) expected error", bad)
		}
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	wantCutoff := now.AddDate(0, 0, -90)

	// Dry-run counts without deleting.
	mock.ExpectQuery(`select count\(\*\) from audit_events where created_at < \?`).
		WithArgs(wantCutoff).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(42)))

	dryRes, err := RunAuditPrune(context.Background(), db, AuditPruneOptions{BeforeDays: 90, BatchSize: 1000, DryRun: true}, now)
	if err != nil || !dryRes.DryRun || dryRes.EligibleCount != 42 || dryRes.DeletedCount != 0 {
		t.Fatalf("dry-run = (%+v, %v)", dryRes, err)
	}
	var dryBuf bytes.Buffer
	PrintAuditPruneReport(&dryBuf, dryRes)
	if !strings.Contains(dryBuf.String(), "dry-run") || !strings.Contains(dryBuf.String(), "eligible: 42") {
		t.Fatalf("unexpected dry-run report:\n%s", dryBuf.String())
	}

	// Execute loops chunked DELETE until 0 rows affected.
	mock.ExpectExec(`delete from audit_events where created_at < \? order by id limit \?`).
		WithArgs(wantCutoff, 2).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(`delete from audit_events where created_at < \? order by id limit \?`).
		WithArgs(wantCutoff, 2).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`delete from audit_events where created_at < \? order by id limit \?`).
		WithArgs(wantCutoff, 2).
		WillReturnResult(sqlmock.NewResult(0, 0))

	execRes, err := RunAuditPrune(context.Background(), db, AuditPruneOptions{BeforeDays: 90, BatchSize: 2, DryRun: false}, now)
	if err != nil || execRes.DryRun || execRes.DeletedCount != 3 || execRes.Batches != 2 {
		t.Fatalf("execute = (%+v, %v)", execRes, err)
	}
	var execBuf bytes.Buffer
	PrintAuditPruneReport(&execBuf, execRes)
	if !strings.Contains(execBuf.String(), "deleted:  3") || !strings.Contains(execBuf.String(), "batches:  2") {
		t.Fatalf("unexpected execute report:\n%s", execBuf.String())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestResolveVaultKeyringAndReport(t *testing.T) {
	k1 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x11}, credvault.KeySizeBytes))
	k2 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x22}, credvault.KeySizeBytes))
	kr, err := ResolveVaultKeyring(func(k string) string {
		switch k {
		case "CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY":
			return k2
		case "CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID":
			return "k2"
		case "CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS":
			return "k1=" + k1
		default:
			return ""
		}
	})
	if err != nil || kr.PrimaryKeyID() != "k2" {
		t.Fatalf("ResolveVaultKeyring explicit = (%v, %v)", kr, err)
	}

	derived, err := ResolveVaultKeyring(func(k string) string {
		if k == "JWT_SECRET" {
			return strings.Repeat("z", 32)
		}
		return ""
	})
	if err != nil || derived.PrimaryKeyID() != credvault.DerivedKeyID {
		t.Fatalf("ResolveVaultKeyring derived = (%v, %v)", derived, err)
	}

	if _, err := ResolveVaultKeyring(func(string) string { return "" }); err == nil {
		t.Fatal("expected error when neither encryption key nor JWT_SECRET is set")
	}

	var buf bytes.Buffer
	PrintVaultRewrapReport(&buf, model.QueryCredentialSecretRewrapResult{
		PrimaryKeyID:   "k2",
		TotalCount:     5,
		RewrappedCount: 3,
		SkippedCount:   2,
	})
	out := buf.String()
	for _, want := range []string{"primaryKeyId: k2", "total:        5", "rewrapped:    3", "skipped:      2"} {
		if !strings.Contains(out, want) {
			t.Fatalf("report missing %q:\n%s", want, out)
		}
	}
}
