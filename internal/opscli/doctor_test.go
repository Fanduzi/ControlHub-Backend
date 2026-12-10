package opscli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestCheckDoctorWorkbookEngines_ProductionGraduatedAndManagedConfigs(t *testing.T) {
	t.Run("reports ok in production mode with file paths and DB-managed counts without leaking paths or secrets", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		tmpDir := t.TempDir()
		redisFile := filepath.Join(tmpDir, "secret-redis-config.json")
		redisBody, err := json.Marshal(map[string]any{
			"targetId":      101,
			"environment":   "Staging",
			"address":       "127.0.0.1:6379",
			"user":          "redis_secret_user",
			"credentialRef": "REDIS_STG_RO",
			"caPem":         "SENTINEL-CA-PEM-DO-NOT-LEAK",
			"users":         []uint64{1},
			"keys":          map[string]string{"order:1": "raw_copy_allowed"},
		})
		if err != nil {
			t.Fatalf("marshal redis file: %v", err)
		}
		if err := os.WriteFile(redisFile, redisBody, 0o600); err != nil {
			t.Fatalf("write redis file: %v", err)
		}

		mock.ExpectQuery(`select engine, count\(\*\) from workbook_engine_configs where enabled = 1 group by engine`).
			WillReturnRows(sqlmock.NewRows([]string{"engine", "c"}).
				AddRow("clickhouse", 2).
				AddRow("mongodb", 1))

		env := map[string]string{
			"CONTROLHUB_ENVIRONMENT":            "production",
			"CONTROLHUB_REDIS_WORKSHEET_CONFIG": redisFile,
		}
		chk := checkDoctorWorkbookEngines(context.Background(), func(k string) string { return env[k] }, db)
		if chk.Status != DoctorOK {
			t.Fatalf("status = %s, want ok: %+v", chk.Status, chk)
		}
		if got := chk.Details["managedTargetCount"]; got != 3 {
			t.Fatalf("managedTargetCount = %v, want 3", got)
		}

		var buf bytes.Buffer
		if err := PrintDoctorReport(&buf, DoctorReport{Status: chk.Status, Checks: []DoctorCheck{chk}}, true); err != nil {
			t.Fatalf("PrintDoctorReport: %v", err)
		}
		out := buf.String()
		for _, secret := range []string{tmpDir, "secret-redis-config.json", "SENTINEL-CA-PEM-DO-NOT-LEAK", "redis_secret_user"} {
			if strings.Contains(out, secret) {
				t.Fatalf("doctor output leaked %q:\n%s", secret, out)
			}
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("fails closed on relative path in production mode", func(t *testing.T) {
		env := map[string]string{
			"CONTROLHUB_ENVIRONMENT":            "production",
			"CONTROLHUB_MONGO_WORKSHEET_CONFIG": "relative/mongo.json",
		}
		chk := checkDoctorWorkbookEngines(context.Background(), func(k string) string { return env[k] }, nil)
		if chk.Status != DoctorFail {
			t.Fatalf("status = %s, want fail: %+v", chk.Status, chk)
		}
		if strings.Contains(chk.Message, "relative/mongo.json") {
			t.Fatalf("error message must not echo host path: %q", chk.Message)
		}
	})

	t.Run("warns on invalid file in production mode without failing environment gate", func(t *testing.T) {
		tmpDir := t.TempDir()
		badFile := filepath.Join(tmpDir, "broken.json")
		if err := os.WriteFile(badFile, []byte("{bad"), 0o600); err != nil {
			t.Fatalf("write bad file: %v", err)
		}
		env := map[string]string{
			"CONTROLHUB_ENVIRONMENT":            "",
			"CONTROLHUB_MONGO_WORKSHEET_CONFIG": badFile,
		}
		chk := checkDoctorWorkbookEngines(context.Background(), func(k string) string { return env[k] }, nil)
		if chk.Status != DoctorWarn {
			t.Fatalf("status = %s, want warn: %+v", chk.Status, chk)
		}
		if strings.Contains(chk.Message, tmpDir) || strings.Contains(chk.Message, "broken.json") {
			t.Fatalf("warning message leaked path/filename: %q", chk.Message)
		}
	})
}

func TestCheckDoctorRuntimeCapabilities_GraduatedFlagsAndWebhookGuard(t *testing.T) {
	t.Run("graduated capabilities pass in production with verified dedicated collector principal and zero secret leak", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`select owner_user_id from machine_principals where id = \?`).
			WithArgs(uint64(42)).
			WillReturnRows(sqlmock.NewRows([]string{"owner_user_id"}).AddRow(nil))

		env := map[string]string{
			"CONTROLHUB_ENVIRONMENT":                    "production",
			"CONTROLHUB_DEPLOYMENT_INVESTIGATION":       "on",
			"CONTROLHUB_INVESTIGATION_PROMETHEUS_URL":   "https://prom.internal.example.com",
			"CONTROLHUB_INVESTIGATION_PROMETHEUS_TOKEN": "SENTINEL-PROM-BEARER-TOKEN",
			"CONTROLHUB_PERSONAL_QUERY_TOKENS":          "on",
			"CONTROLHUB_PG_HTTP_ENTRIES":                "on",
			"CONTROLHUB_PG_LOCK_EVIDENCE":               "on",
			"CONTROLHUB_CATALOG_COLLECTOR_ID":           "42",
		}
		chk := checkDoctorRuntimeCapabilities(context.Background(), func(k string) string { return env[k] }, db)
		if chk.Status != DoctorOK {
			t.Fatalf("status = %s, want ok: %+v", chk.Status, chk)
		}
		if chk.Details["catalogCollectorVerified"] != true {
			t.Fatalf("expected catalogCollectorVerified=true, got %+v", chk.Details)
		}
		var buf bytes.Buffer
		if err := PrintDoctorReport(&buf, DoctorReport{Status: chk.Status, Checks: []DoctorCheck{chk}}, true); err != nil {
			t.Fatalf("PrintDoctorReport: %v", err)
		}
		for _, secret := range []string{"SENTINEL-PROM-BEARER-TOKEN", "prom.internal.example.com"} {
			if strings.Contains(buf.String(), secret) {
				t.Fatalf("doctor runtime_capabilities output leaked %q:\n%s", secret, buf.String())
			}
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("rejects personal principal as CONTROLHUB_CATALOG_COLLECTOR_ID", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`select owner_user_id from machine_principals where id = \?`).
			WithArgs(uint64(99)).
			WillReturnRows(sqlmock.NewRows([]string{"owner_user_id"}).AddRow(uint64(7)))

		env := map[string]string{
			"CONTROLHUB_ENVIRONMENT":          "production",
			"CONTROLHUB_CATALOG_COLLECTOR_ID": "99",
		}
		chk := checkDoctorRuntimeCapabilities(context.Background(), func(k string) string { return env[k] }, db)
		if chk.Status != DoctorFail {
			t.Fatalf("personal principal collector must fail: %+v", chk)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("fails closed on invalid collector ID and private webhook URLs in production", func(t *testing.T) {
		invalidCollector := checkDoctorRuntimeCapabilities(context.Background(), func(k string) string {
			if k == "CONTROLHUB_CATALOG_COLLECTOR_ID" {
				return "not-a-uint"
			}
			return ""
		}, nil)
		if invalidCollector.Status != DoctorFail {
			t.Fatalf("invalid collector ID must fail: %+v", invalidCollector)
		}

		prodPrivateWebhook := checkDoctorRuntimeCapabilities(context.Background(), func(k string) string {
			if k == "CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS" {
				return "on"
			}
			return ""
		}, nil)
		if prodPrivateWebhook.Status != DoctorFail {
			t.Fatalf("CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS=on must fail closed in production: %+v", prodPrivateWebhook)
		}

		nonProdPrivateWebhook := checkDoctorRuntimeCapabilities(context.Background(), func(k string) string {
			switch k {
			case "CONTROLHUB_ENVIRONMENT":
				return "nonproduction"
			case "CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS":
				return "on"
			default:
				return ""
			}
		}, nil)
		if nonProdPrivateWebhook.Status != DoctorOK {
			t.Fatalf("CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS=on should pass in nonproduction: %+v", nonProdPrivateWebhook)
		}
	})
}
