package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func TestWorkbookEngineConfigRepository_DuplicateKeyMapsToConflict(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery(`select engine, credential_ref, environment_policy, enabled, version\s+from workbook_engine_configs\s+where resource_id = \?\s+for update`).
		WithArgs(uint64(42)).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(`insert into workbook_engine_configs`).
		WillReturnError(&mysqldriver.MySQLError{Number: 1062, Message: "Duplicate entry '42' for key 'PRIMARY'"})
	mock.ExpectRollback()

	repo := NewWorkbookEngineConfigRepository(db)
	_, _, err = repo.UpsertWorkbookEngineConfigWithAudit(context.Background(), model.WorkbookEngineConfig{
		ResourceID:        42,
		Engine:            model.WorkbookEngineTypeRedis,
		CredentialRef:     "ORDERS_REDIS_RO",
		EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
		Enabled:           true,
		Config:            json.RawMessage(`{"address":"127.0.0.1:6379"}`),
	}, 1)
	if !errors.Is(err, service.ErrConflict) {
		t.Fatalf("UpsertWorkbookEngineConfigWithAudit duplicate key err = %v, want service.ErrConflict", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
