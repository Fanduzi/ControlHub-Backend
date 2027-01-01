package dbdiag

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

type mysqlTiDBRuntimeEntrypoint struct {
	name             string
	isTiDB           bool
	isOverview       bool
	nextQueryPattern string
	call             func(ctx context.Context, db *sql.DB, policy DSNPolicy) error
}

func allMySQLTiDBRuntimeEntrypoints() []mysqlTiDBRuntimeEntrypoint {
	mysqlPin := TargetPin{Host: "10.0.0.10", Port: 3306}
	tidbPin := TargetPin{Host: "10.0.0.20", Port: 4000}

	newMySQL := func(db *sql.DB) *MySQLCollector {
		return &MySQLCollector{
			openDB: func(context.Context, string, DSNPolicy, *TargetPin) (*sql.DB, error) { return db, nil },
			now:    time.Now,
		}
	}
	newTiDB := func(db *sql.DB) *TiDBCollector {
		return &TiDBCollector{
			openDB: func(context.Context, string, DSNPolicy, *TargetPin) (*sql.DB, error) { return db, nil },
			now:    time.Now,
		}
	}

	return []mysqlTiDBRuntimeEntrypoint{
		{
			name:             "MySQL/CollectOverview",
			isOverview:       true,
			nextQueryPattern: `FROM information_schema\.PROCESSLIST`,
			call: func(ctx context.Context, db *sql.DB, policy DSNPolicy) error {
				_, err := newMySQL(db).CollectOverview(ctx, "ignored", policy, mysqlPin, model.DefaultDBDiagThresholds())
				return err
			},
		},
		{
			name:             "MySQL/CollectSlowQueries",
			nextQueryPattern: `SELECT @@performance_schema`,
			call: func(ctx context.Context, db *sql.DB, policy DSNPolicy) error {
				_, err := newMySQL(db).CollectSlowQueries(ctx, "ignored", policy, mysqlPin, SlowQueryCollectOptions{Limit: 10})
				return err
			},
		},
		{
			name:             "MySQL/CollectTableWorkload",
			nextQueryPattern: `SELECT @@performance_schema`,
			call: func(ctx context.Context, db *sql.DB, policy DSNPolicy) error {
				_, err := newMySQL(db).CollectTableWorkload(ctx, "ignored", policy, mysqlPin)
				return err
			},
		},
		{
			name:             "MySQL/CollectHealthProfile",
			nextQueryPattern: `FROM information_schema\.TABLES`,
			call: func(ctx context.Context, db *sql.DB, policy DSNPolicy) error {
				_, err := newMySQL(db).CollectHealthProfile(ctx, "ignored", policy, mysqlPin)
				return err
			},
		},
		{
			name:             "MySQL/CollectSingleTableSnapshot",
			nextQueryPattern: `FROM information_schema\.TABLES`,
			call: func(ctx context.Context, db *sql.DB, policy DSNPolicy) error {
				_, err := newMySQL(db).CollectSingleTableSnapshot(ctx, "ignored", policy, mysqlPin, "appdb", "orders")
				return err
			},
		},
		{
			name:             "TiDB/CollectOverview",
			isTiDB:           true,
			isOverview:       true,
			nextQueryPattern: `FROM INFORMATION_SCHEMA\.CLUSTER_PROCESSLIST`,
			call: func(ctx context.Context, db *sql.DB, policy DSNPolicy) error {
				_, err := newTiDB(db).CollectOverview(ctx, "ignored", policy, tidbPin, model.DefaultDBDiagThresholds(), CollectOptions{})
				return err
			},
		},
		{
			name:             "TiDB/CollectSlowQueries",
			isTiDB:           true,
			nextQueryPattern: `FROM INFORMATION_SCHEMA\.CLUSTER_STATEMENTS_SUMMARY`,
			call: func(ctx context.Context, db *sql.DB, policy DSNPolicy) error {
				_, err := newTiDB(db).CollectSlowQueries(ctx, "ignored", policy, tidbPin, SlowQueryCollectOptions{Limit: 10})
				return err
			},
		},
		{
			name:             "TiDB/CollectTableWorkload",
			isTiDB:           true,
			nextQueryPattern: `FROM INFORMATION_SCHEMA\.CLUSTER_STATEMENTS_SUMMARY`,
			call: func(ctx context.Context, db *sql.DB, policy DSNPolicy) error {
				_, err := newTiDB(db).CollectTableWorkload(ctx, "ignored", policy, tidbPin)
				return err
			},
		},
		{
			name:             "TiDB/CollectHealthProfile",
			isTiDB:           true,
			nextQueryPattern: `FROM information_schema\.TABLES`,
			call: func(ctx context.Context, db *sql.DB, policy DSNPolicy) error {
				_, err := newTiDB(db).CollectHealthProfile(ctx, "ignored", policy, tidbPin)
				return err
			},
		},
		{
			name:             "TiDB/CollectSingleTableSnapshot",
			isTiDB:           true,
			nextQueryPattern: `FROM information_schema\.TABLES`,
			call: func(ctx context.Context, db *sql.DB, policy DSNPolicy) error {
				_, err := newTiDB(db).CollectSingleTableSnapshot(ctx, "ignored", policy, tidbPin, "appdb", "orders")
				return err
			},
		},
	}
}

func expectFlavorDetection(mock sqlmock.Sqlmock, isTiDB bool) {
	if isTiDB {
		mock.ExpectQuery(`SELECT @@version, @@version_comment`).
			WillReturnRows(sqlmock.NewRows([]string{"v", "c"}).AddRow("8.0.11-TiDB-v8.5.0", "TiDB Server (Apache License 2.0) Community Edition"))
	} else {
		mock.ExpectQuery(`SELECT @@version, @@version_comment`).
			WillReturnRows(sqlmock.NewRows([]string{"v", "c"}).AddRow("8.0.40", "MySQL Community Server - GPL"))
	}
	mock.ExpectQuery(`SHOW VARIABLES LIKE 'wsrep_on'`).
		WillReturnRows(sqlmock.NewRows([]string{"k", "v"}))
}

func TestMySQLTiDBRuntimeLeastPrivilege(t *testing.T) {
	entrypoints := allMySQLTiDBRuntimeEntrypoints()

	t.Run("production_overprivileged_rejected_before_telemetry", func(t *testing.T) {
		for _, ep := range entrypoints {
			t.Run(ep.name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				if err != nil {
					t.Fatalf("sqlmock: %v", err)
				}
				defer db.Close()

				expectFlavorDetection(mock, ep.isTiDB)
				mock.ExpectQuery(`SHOW GRANTS`).
					WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("GRANT ALL PRIVILEGES ON *.* TO 'diag'@'%'"))

				callErr := ep.call(context.Background(), db, DSNPolicy{IsProduction: true})
				if !errors.Is(callErr, ErrCredentialOverprivileged) {
					t.Fatalf("%s error = %v, want ErrCredentialOverprivileged", ep.name, callErr)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatalf("%s unexpected queries after overprivileged SHOW GRANTS: %v", ep.name, err)
				}
			})
		}
	})

	t.Run("production_indeterminate_access_denied_fails_closed", func(t *testing.T) {
		for _, ep := range entrypoints {
			t.Run(ep.name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				if err != nil {
					t.Fatalf("sqlmock: %v", err)
				}
				defer db.Close()

				expectFlavorDetection(mock, ep.isTiDB)
				mock.ExpectQuery(`SHOW GRANTS`).
					WillReturnError(&mysqldriver.MySQLError{Number: 1142, Message: "Access denied"})

				callErr := ep.call(context.Background(), db, DSNPolicy{IsProduction: true})
				if !errors.Is(callErr, ErrCredentialOverprivileged) {
					t.Fatalf("%s error = %v, want ErrCredentialOverprivileged", ep.name, callErr)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatalf("%s unexpected queries after denied SHOW GRANTS: %v", ep.name, err)
				}
			})
		}
	})

	t.Run("production_indeterminate_empty_grants_fails_closed", func(t *testing.T) {
		for _, ep := range entrypoints {
			t.Run(ep.name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				if err != nil {
					t.Fatalf("sqlmock: %v", err)
				}
				defer db.Close()

				expectFlavorDetection(mock, ep.isTiDB)
				mock.ExpectQuery(`SHOW GRANTS`).
					WillReturnRows(sqlmock.NewRows([]string{"g"}))

				callErr := ep.call(context.Background(), db, DSNPolicy{IsProduction: true})
				if !errors.Is(callErr, ErrCredentialOverprivileged) {
					t.Fatalf("%s error = %v, want ErrCredentialOverprivileged", ep.name, callErr)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatalf("%s unexpected queries after empty SHOW GRANTS: %v", ep.name, err)
				}
			})
		}
	})

	t.Run("production_show_grants_transport_error_returns_unreachable", func(t *testing.T) {
		for _, ep := range entrypoints {
			t.Run(ep.name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				if err != nil {
					t.Fatalf("sqlmock: %v", err)
				}
				defer db.Close()

				expectFlavorDetection(mock, ep.isTiDB)
				mock.ExpectQuery(`SHOW GRANTS`).WillReturnError(io.EOF)

				callErr := ep.call(context.Background(), db, DSNPolicy{IsProduction: true})
				if !errors.Is(callErr, ErrTargetUnreachable) || errors.Is(callErr, ErrCredentialOverprivileged) {
					t.Fatalf("%s error = %v, want ErrTargetUnreachable (not ErrCredentialOverprivileged)", ep.name, callErr)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatalf("%s expectations: %v", ep.name, err)
				}
			})
		}
	})

	t.Run("production_least_privilege_proceeds_past_gate", func(t *testing.T) {
		for _, ep := range entrypoints {
			t.Run(ep.name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				if err != nil {
					t.Fatalf("sqlmock: %v", err)
				}
				defer db.Close()

				expectFlavorDetection(mock, ep.isTiDB)
				mock.ExpectQuery(`SHOW GRANTS`).
					WillReturnRows(sqlmock.NewRows([]string{"g"}).
						AddRow("GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'diag'@'%'").
						AddRow("GRANT SELECT ON performance_schema.* TO 'diag'@'%'"))
				if ep.isTiDB && ep.isOverview {
					// Verifies CollectOverview reuses grantLines without issuing a second SHOW GRANTS.
					mock.ExpectQuery(`SELECT @@tidb_config`).
						WillReturnRows(sqlmock.NewRows([]string{"cfg"}).AddRow(`{"advertise-address":"10.0.0.20","port":4000,"enable-global-kill":true}`))
				}
				mock.ExpectQuery(ep.nextQueryPattern).WillReturnError(io.EOF)

				callErr := ep.call(context.Background(), db, DSNPolicy{IsProduction: true})
				if errors.Is(callErr, ErrCredentialOverprivileged) {
					t.Fatalf("%s unexpectedly rejected least-privilege production grants: %v", ep.name, callErr)
				}
				if !errors.Is(callErr, ErrTargetUnreachable) {
					t.Fatalf("%s error = %v, want sentinel ErrTargetUnreachable from first telemetry query", ep.name, callErr)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatalf("%s expectations: %v", ep.name, err)
				}
			})
		}
	})

	t.Run("non_production_allows_overprivileged_grants", func(t *testing.T) {
		for _, ep := range entrypoints {
			t.Run(ep.name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				if err != nil {
					t.Fatalf("sqlmock: %v", err)
				}
				defer db.Close()

				expectFlavorDetection(mock, ep.isTiDB)
				if ep.isOverview {
					if ep.isTiDB {
						mock.ExpectQuery(`SELECT @@tidb_config`).
							WillReturnRows(sqlmock.NewRows([]string{"cfg"}).AddRow(`{"advertise-address":"10.0.0.20","port":4000,"enable-global-kill":true}`))
					}
					mock.ExpectQuery(`SHOW GRANTS`).
						WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("GRANT ALL PRIVILEGES ON *.* TO 'diag'@'%'"))
				}
				mock.ExpectQuery(ep.nextQueryPattern).WillReturnError(io.EOF)

				callErr := ep.call(context.Background(), db, DSNPolicy{IsProduction: false})
				if errors.Is(callErr, ErrCredentialOverprivileged) {
					t.Fatalf("%s must not block overprivileged grants when IsProduction=false: %v", ep.name, callErr)
				}
				if !errors.Is(callErr, ErrTargetUnreachable) {
					t.Fatalf("%s error = %v, want sentinel ErrTargetUnreachable from first telemetry query", ep.name, callErr)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatalf("%s expectations: %v", ep.name, err)
				}
			})
		}
	})
}
