package opscli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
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
