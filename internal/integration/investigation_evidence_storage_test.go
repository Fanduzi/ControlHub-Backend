//go:build integration

package integration

import (
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
)

// MySQL's native JSON rendering can round one of two adjacent float64 samples.
// A stored capture must reproduce both numbers exactly when the user reopens it.
func TestInvestigationEvidenceStorage(t *testing.T) {
	db := freshClaimMigrationDB(t, uniqueImportDBName("investigation_capture_storage"), 39)
	const insert = `insert into service_investigation_runs
		(service_resource_id,environment_id,owner_user_id,conclusion,evidence,captured_at)
		values (101,2,7,'A recorded observation',?,utc_timestamp(6))`
	const oldCapture = `{"service":{"name":"Orders","captureToken":"retired-fixture-token"},"execution":{"executionId":"77"}}`
	mustExec(t, db, insert, oldCapture)
	if err := goose.Up(db, resolveMigrationsDir()); err != nil {
		t.Fatal(err)
	}
	var oldName, oldID string
	var hasToken int
	if err := db.QueryRow(`select json_unquote(json_extract(evidence,'$.service.name')),
		json_unquote(json_extract(evidence,'$.execution.executionId')),json_contains_path(evidence,'one','$.service.captureToken')
		from service_investigation_runs where id=1`).Scan(&oldName, &oldID, &hasToken); err != nil {
		t.Fatal(err)
	}
	const sample = `{"service":{"latency":{"points":[{"seconds":0.09500000000000001},{"seconds":0.095}]}}}`
	mustExec(t, db, insert, sample)
	var reopened string
	if err := db.QueryRow(`select evidence from service_investigation_runs where id=2`).Scan(&reopened); err != nil {
		t.Fatal(err)
	}
	if reopened != sample {
		t.Errorf("saved precision changed: got %s, want %s", reopened, sample)
	}
	if hasToken != 0 || oldName != "Orders" || oldID != "77" {
		t.Fatal("migration must remove the old review token and preserve its evidence")
	}
	if _, err := db.Exec(insert, oldCapture); err == nil {
		t.Fatal("the storage constraint must refuse a new capture containing a review token")
	}
	if err := goose.DownTo(db, resolveMigrationsDir(), 39); err == nil || !strings.Contains(err.Error(), "45000") {
		t.Fatalf("downgrade with recorded samples must refuse conversion, got %v", err)
	}
	empty := freshClaimMigrationDB(t, uniqueImportDBName("investigation_capture_rollback"), 40)
	if err := goose.DownTo(empty, resolveMigrationsDir(), 39); err != nil {
		t.Fatalf("empty storage must support rollback: %v", err)
	}
	var dataType string
	if err := empty.QueryRow(`select data_type from information_schema.columns where table_schema=database()
		and table_name='service_investigation_runs' and column_name='evidence'`).Scan(&dataType); err != nil || dataType != "json" {
		t.Fatalf("rollback evidence type = %q, error %v", dataType, err)
	}
}
