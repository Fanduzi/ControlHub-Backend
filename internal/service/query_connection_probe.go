package service

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/fan/controlhub/internal/model"
)

const queryConnectionTestTimeout = 3 * time.Second

// TestConnection tests one saved, enabled MySQL or PostgreSQL connection in
// development or staging. A failed probe returns a classified outcome, with
// no raw remote error and no changes to credential or query state.
func (s *QueryCredentialService) TestConnection(ctx context.Context, actor AuthenticatedUser, targetID uint64, database string) (model.QueryConnectionTestResult, error) {
	var empty model.QueryConnectionTestResult
	if !isAdmin(actor) {
		return empty, ErrQueryCredentialForbidden
	}
	probeCtx, cancel := context.WithTimeout(ctx, queryConnectionTestTimeout)
	defer cancel()
	target, err := s.findTarget(probeCtx, targetID)
	if err != nil {
		return empty, err
	}
	if err := validateConnectionSelector(target.ConnectionContext.Engine, database); err != nil {
		return empty, ErrQueryCredentialValidation
	}
	status, err := s.probeSavedCredential(probeCtx, target, database)
	if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
		status, err = "timeout", nil
	}
	if err != nil {
		return empty, err
	}

	// The operator needs attributed evidence even when the network probe
	// exhausts its deadline. Keep both work and evidence independently bounded.
	evidenceCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer finish()
	result := "failed"
	if status == "connected" {
		result = "success"
	}
	if err := s.store.InsertAuditEvent(evidenceCtx, actor.ID, targetID, "query.credential.tested", result); err != nil {
		return empty, ErrQueryBackendFailure
	}
	return model.QueryConnectionTestResult{Status: status}, nil
}

func (s *QueryCredentialService) probeSavedCredential(ctx context.Context, target model.QueryTarget, database string) (string, error) {
	engine := target.ConnectionContext.Engine
	if engine != "mysql" && engine != "postgresql" {
		return "unsupported_target", nil
	}
	if !isNonProductionSQLTarget(target) {
		return "policy_blocked", nil
	}
	credential, err := s.store.GetCredential(ctx, target.ResourceID, database)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "missing_metadata", nil
	case errors.Is(err, model.ErrInvalidCredentialMetadata):
		return "invalid_ref", nil
	case err != nil:
		return "", ErrQueryBackendFailure
	}
	binding := resolveCredentialBinding(ctx, s.resolver, target, &credential, false)
	if !binding.status.IsResolved() {
		if errors.Is(binding.err, errPGDatabaseBindingMismatch) {
			return "database_mismatch", nil
		}
		return string(binding.status), nil
	}
	if binding.pg != nil {
		err = testPostgreSQLConnection(ctx, binding.pg, credential.DefaultSchema)
	} else {
		err = testMySQLConnection(ctx, binding.dsn)
	}
	return classifyConnectionTestError(err), nil
}

func testMySQLConnection(ctx context.Context, dsn string) error {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	return db.PingContext(ctx)
}

var errConnectionSchemaUnavailable = errors.New("default schema is unavailable")

func testPostgreSQLConnection(ctx context.Context, cfg *pgx.ConnConfig, schema string) error {
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	version, err := readPGServerVersionNum(ctx, conn)
	if err != nil {
		return err
	}
	if !pgServerVersionSupported(version) {
		return ErrPGVersionUnsupported
	}
	var usable bool
	err = conn.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM pg_catalog.pg_namespace
WHERE nspname = $1 AND pg_catalog.has_schema_privilege(oid, 'USAGE'))`, schema).Scan(&usable)
	if err == nil && !usable {
		return errConnectionSchemaUnavailable
	}
	return err
}

func classifyConnectionTestError(err error) string {
	if err == nil {
		return "connected"
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return "timeout"
	}
	if errors.Is(err, ErrPGVersionUnsupported) {
		return "version_unsupported"
	}
	if errors.Is(err, errConnectionSchemaUnavailable) {
		return "schema_unavailable"
	}
	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) {
		switch myErr.Number {
		case 1045, 1698:
			return "authentication_failed"
		case 1044, 1049:
			return "database_unavailable"
		}
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "28P01", "28000":
			return "authentication_failed"
		case "3D000", "42501":
			return "database_unavailable"
		}
	}
	return "connection_failed"
}
