package service

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	drivermysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/pgsql"
)

const (
	dataExportTimeoutNonProd = 60 * time.Second
	dataExportTimeoutProd    = 30 * time.Second
	dataExportPreflightTime  = 15 * time.Second
	dataExportMaxColumns     = 100
	dataExportMaxCellBytes   = 4 * 1024 * 1024 // 4 MiB hard ceiling per cell; fails closed rather than silently truncating
)

// ErrDataExportTooLarge indicates the deterministic ZIP archive exceeded 12 MiB.
var ErrDataExportTooLarge = errors.New("data export archive exceeds 12 MiB limit; narrow filters or reduce maxRows")

// DataExportPreflightInput carries validated submission fields for synchronous
// SQL guard + disclosure projection preflight.
type DataExportPreflightInput struct {
	ActorUserID      uint64
	TargetResourceID uint64
	DatabaseName     string
	SchemaName       string
	Statement        string
	MaxRows          int
}

// DataExportPreflightResult summarizes the resolved target and disclosure plan.
type DataExportPreflightResult struct {
	Target             model.QueryTarget
	Engine             string
	CanonicalStatement string
	StatementSHA256    string
	ProjectedColumns   []string
	MaskedColumns      []string
}

// DataExportExecutionResult carries the built deterministic ZIP archive and metadata.
type DataExportExecutionResult struct {
	ZipBytes         []byte
	ArtifactSHA256   string
	RowCount         uint64
	Truncated        bool
	ProjectedColumns []string
	MaskedColumns    []string
}

// DataExportRunner abstracts live target SQL guard, disclosure preflight, and
// bounded read-only streaming export execution for MySQL/TiDB and PostgreSQL.
type DataExportRunner interface {
	Preflight(ctx context.Context, in DataExportPreflightInput) (DataExportPreflightResult, error)
	Execute(ctx context.Context, ticket model.DataExportTicket, generatedAt time.Time) (DataExportExecutionResult, error)
}

// DefaultDataExportRunner executes governed exports using ControlHub's existing
// TargetAccessResolver, QueryGuard, QueryDisclosureService, and pgsql pipeline.
type DefaultDataExportRunner struct {
	access          *TargetAccessResolver
	mysqlGuard      *QueryGuard
	mysqlDisclosure QueryDisclosurePlanner
	pgPolicies      QueryDisclosureReader
	poolCache       *TargetPoolCache
	maxArchiveBytes int
}

// NewDefaultDataExportRunner constructs the production multi-engine export runner.
func NewDefaultDataExportRunner(
	access *TargetAccessResolver,
	mysqlDisclosure QueryDisclosurePlanner,
	pgPolicies QueryDisclosureReader,
	poolCache *TargetPoolCache,
) *DefaultDataExportRunner {
	return &DefaultDataExportRunner{
		access: access,
		mysqlGuard: NewQueryGuard(QueryGuardConfig{
			DefaultMaxRows: model.DefaultDataExportMaxRowsNonProd,
			HardMaxRows:    model.MaxDataExportMaxRowsNonProd,
		}),
		mysqlDisclosure: mysqlDisclosure,
		pgPolicies:      pgPolicies,
		poolCache:       poolCache,
		maxArchiveBytes: model.MaxDataExportArchiveBytes,
	}
}

// normalizeDataExportEngineFamily maps concrete database instance engine names
// onto the governed data_export_requests.engine family allowlist (mysql, tidb,
// postgresql) so MySQL-family variants (mariadb, percona) share MySQL preflight,
// execution, and schema-v72 storage without requiring a new migration.
func normalizeDataExportEngineFamily(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case model.DataExportEngineMySQL, "mariadb", "percona":
		return model.DataExportEngineMySQL, true
	case model.DataExportEngineTiDB:
		return model.DataExportEngineTiDB, true
	case model.DataExportEnginePostgreSQL:
		return model.DataExportEnginePostgreSQL, true
	default:
		return "", false
	}
}

// Preflight validates target access, engine, SQL guard, and live column
// disclosure policies synchronously before a ticket is persisted.
func (r *DefaultDataExportRunner) Preflight(ctx context.Context, in DataExportPreflightInput) (DataExportPreflightResult, error) {
	if r == nil || r.access == nil {
		return DataExportPreflightResult{}, ErrQueryBackendFailure
	}
	target, err := r.access.ResolveTarget(ctx, in.TargetResourceID)
	if err != nil {
		return DataExportPreflightResult{}, err
	}
	rawEngine := strings.ToLower(strings.TrimSpace(target.ConnectionContext.Engine))
	exportEngine, ok := normalizeDataExportEngineFamily(rawEngine)
	if !ok {
		return DataExportPreflightResult{}, fmt.Errorf("%w: engine %q is not supported for governed data exports", ErrQueryNotAllowed, rawEngine)
	}

	preCtx, cancel := context.WithTimeout(ctx, dataExportPreflightTime)
	defer cancel()

	if exportEngine == model.DataExportEnginePostgreSQL {
		return r.preflightPostgreSQL(preCtx, target, in)
	}
	return r.preflightMySQL(preCtx, target, exportEngine, in)
}

// Execute re-validates target access, SQL guard, and live disclosure policies at
// worker execution time, streams up to maxRows+1 rows inside a READ ONLY
// transaction, applies masking, and returns a deterministic 12 MiB-capped ZIP.
func (r *DefaultDataExportRunner) Execute(ctx context.Context, ticket model.DataExportTicket, generatedAt time.Time) (DataExportExecutionResult, error) {
	if r == nil || r.access == nil {
		return DataExportExecutionResult{}, ErrQueryBackendFailure
	}
	timeout := dataExportTimeoutNonProd
	if ticket.TargetTier == "" || ticket.TargetTier == model.EnvironmentTierProduction {
		timeout = dataExportTimeoutProd
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if ticket.Engine == model.DataExportEnginePostgreSQL {
		return r.executePostgreSQL(execCtx, ticket, generatedAt)
	}
	return r.executeMySQL(execCtx, ticket, generatedAt)
}

func (r *DefaultDataExportRunner) preflightMySQL(ctx context.Context, target model.QueryTarget, exportEngine string, in DataExportPreflightInput) (DataExportPreflightResult, error) {
	engine := strings.ToLower(strings.TrimSpace(target.ConnectionContext.Engine))
	if in.SchemaName != "" {
		return DataExportPreflightResult{}, fmt.Errorf("%w: schemaName must be empty for %s data exports", ErrValidationFailed, engine)
	}
	if err := model.ValidateLegacyScopeIdentifier("databaseName", in.DatabaseName); err != nil {
		return DataExportPreflightResult{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if r.mysqlDisclosure == nil {
		return DataExportPreflightResult{}, ErrQueryBackendFailure
	}
	bound, err := r.access.Resolve(ctx, in.ActorUserID, in.TargetResourceID)
	if err != nil {
		return DataExportPreflightResult{}, mapDataExportAccessErr(err)
	}
	guarded, err := r.mysqlGuard.GuardExportSelect(in.Statement, in.MaxRows)
	if err != nil {
		return DataExportPreflightResult{}, mapMySQLGuardErr(err)
	}
	dsnWithDB, err := withMySQLDatabase(bound.dsn, in.DatabaseName)
	if err != nil {
		return DataExportPreflightResult{}, err
	}
	plan, err := r.mysqlDisclosure.Preflight(ctx, dsnWithDB, in.TargetResourceID, guarded)
	if err != nil {
		return DataExportPreflightResult{}, err
	}
	if len(plan.Columns) > dataExportMaxColumns {
		return DataExportPreflightResult{}, ErrQueryResultTooLarge
	}

	projected, masked := extractMySQLDisclosureColumnNames(plan)
	return DataExportPreflightResult{
		Target:             target,
		Engine:             exportEngine,
		CanonicalStatement: guarded.OriginalStatement,
		StatementSHA256:    sha256HexString(guarded.OriginalStatement),
		ProjectedColumns:   projected,
		MaskedColumns:      masked,
	}, nil
}

func (r *DefaultDataExportRunner) executeMySQL(ctx context.Context, ticket model.DataExportTicket, generatedAt time.Time) (DataExportExecutionResult, error) {
	if r.mysqlDisclosure == nil {
		return DataExportExecutionResult{}, ErrQueryBackendFailure
	}
	bound, err := r.access.Resolve(ctx, ticket.RequesterUserID, ticket.TargetResourceID)
	if err != nil {
		return DataExportExecutionResult{}, mapDataExportAccessErr(err)
	}
	boundFamily, ok := normalizeDataExportEngineFamily(bound.Target.ConnectionContext.Engine)
	if !ok || boundFamily != ticket.Engine {
		return DataExportExecutionResult{}, fmt.Errorf("%w: target engine changed since submission", ErrQueryNotAllowed)
	}
	guarded, err := r.mysqlGuard.GuardExportSelect(ticket.Statement, ticket.MaxRows)
	if err != nil {
		return DataExportExecutionResult{}, mapMySQLGuardErr(err)
	}
	dsnWithDB, err := withMySQLDatabase(bound.dsn, ticket.DatabaseName)
	if err != nil {
		return DataExportExecutionResult{}, err
	}

	// Re-evaluate live disclosure policies at execution time (fail-closed if tightened!).
	plan, err := r.mysqlDisclosure.Preflight(ctx, dsnWithDB, ticket.TargetResourceID, guarded)
	if err != nil {
		return DataExportExecutionResult{}, err
	}
	if len(plan.Columns) == 0 {
		return DataExportExecutionResult{}, ErrQueryDisclosureBlocked
	}
	if len(plan.Columns) > dataExportMaxColumns {
		return DataExportExecutionResult{}, ErrQueryResultTooLarge
	}

	var (
		db      *sql.DB
		release func()
	)
	if r.poolCache != nil {
		db, release, err = r.poolCache.AcquireMySQL(dsnWithDB)
	} else {
		db, err = sql.Open("mysql", dsnWithDB)
		if err == nil {
			db.SetMaxOpenConns(1)
			release = func() { _ = db.Close() }
		}
	}
	if err != nil {
		return DataExportExecutionResult{}, fmt.Errorf("%w: open mysql target", ErrQueryBackendFailure)
	}
	defer release()

	tx, err := beginMySQLReadOnlyTx(ctx, db)
	if err != nil {
		return DataExportExecutionResult{}, classifyExportExecErr(ctx, err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, guarded.ExecutableSQL)
	if err != nil {
		return DataExportExecutionResult{}, classifyExportExecErr(ctx, err)
	}
	defer func() { _ = rows.Close() }()

	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return DataExportExecutionResult{}, classifyExportExecErr(ctx, err)
	}
	if len(colTypes) > dataExportMaxColumns {
		return DataExportExecutionResult{}, ErrQueryResultTooLarge
	}
	if len(colTypes) != len(plan.Columns) {
		if ds, ok := r.mysqlDisclosure.(*QueryDisclosureService); ok {
			ds.InvalidateTargetSchemaCache(ticket.TargetResourceID)
		}
		return DataExportExecutionResult{}, fmt.Errorf("%w: result column count drifted from disclosure plan", ErrQueryDisclosureBlocked)
	}

	colNames := make([]string, len(colTypes))
	colModes := make([]model.ResultDisclosureMode, len(plan.Columns))
	colMasked := make([]bool, len(colTypes))
	colNumeric := make([]bool, len(colTypes))
	maskedCols := make([]string, 0)
	for i, cd := range plan.Columns {
		if err := validateWildcardColumnName(i, cd, colTypes[i].Name()); err != nil {
			if ds, ok := r.mysqlDisclosure.(*QueryDisclosureService); ok {
				ds.InvalidateTargetSchemaCache(ticket.TargetResourceID)
			}
			return DataExportExecutionResult{}, err
		}
		if err := cd.Mode.Validate(); err != nil {
			return DataExportExecutionResult{}, ErrQueryDisclosureBlocked
		}
		name := colTypes[i].Name()
		if name == "" {
			name = cd.Provenance.OutputName
		}
		if name == "" {
			name = fmt.Sprintf("col_%d", i+1)
		}
		colNames[i] = name
		colModes[i] = cd.Mode
		colNumeric[i] = isMySQLNumericDatabaseType(colTypes[i].DatabaseTypeName())
		if cd.Mode == model.ResultDisclosureMaskedNoCopy {
			colMasked[i] = true
			maskedCols = append(maskedCols, name)
		}
	}

	writer, err := newExportArchiveBuilderWithMeta(ticket, colNames, maskedCols, colMasked, colNumeric, generatedAt, r.archiveLimit())
	if err != nil {
		return DataExportExecutionResult{}, err
	}

	rowLimit := uint64(guarded.LimitApplied)
	if rowLimit == 0 || rowLimit > uint64(ticket.MaxRows) {
		rowLimit = uint64(ticket.MaxRows)
	}

	rawVals := make([]any, len(colTypes))
	scanPtrs := make([]any, len(colTypes))
	for i := range rawVals {
		scanPtrs[i] = &rawVals[i]
	}

	var (
		exportedRows uint64
		truncated    bool
	)
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return DataExportExecutionResult{}, classifyExportExecErr(ctx, err)
		}
		if exportedRows >= rowLimit {
			truncated = true
			break
		}
		for i := range rawVals {
			rawVals[i] = nil
		}
		if err := rows.Scan(scanPtrs...); err != nil {
			return DataExportExecutionResult{}, classifyExportExecErr(ctx, err)
		}
		cells := make([]*string, len(colTypes))
		rowNumeric := make([]bool, len(colTypes))
		for i, v := range rawVals {
			if v == nil {
				continue
			}
			if colModes[i] == model.ResultDisclosureMaskedNoCopy {
				m := maskedReplacement
				cells[i] = &m
				continue
			}
			rowNumeric[i] = colNumeric[i] || isNativeGoNumeric(v)
			s, fErr := formatExportCellValue(v)
			if fErr != nil {
				return DataExportExecutionResult{}, fErr
			}
			cells[i] = &s
		}
		if err := writer.WriteRowTyped(cells, rowNumeric); err != nil {
			return DataExportExecutionResult{}, err
		}
		exportedRows++
	}
	if err := rows.Err(); err != nil {
		return DataExportExecutionResult{}, classifyExportExecErr(ctx, err)
	}

	zipBytes, artifactSHA, err := writer.Finish(exportedRows, truncated)
	if err != nil {
		return DataExportExecutionResult{}, err
	}
	return DataExportExecutionResult{
		ZipBytes:         zipBytes,
		ArtifactSHA256:   artifactSHA,
		RowCount:         exportedRows,
		Truncated:        truncated,
		ProjectedColumns: colNames,
		MaskedColumns:    maskedCols,
	}, nil
}

func (r *DefaultDataExportRunner) preflightPostgreSQL(ctx context.Context, target model.QueryTarget, in DataExportPreflightInput) (DataExportPreflightResult, error) {
	if in.SchemaName == "" {
		return DataExportPreflightResult{}, fmt.Errorf("%w: schemaName is required for postgresql data exports", ErrValidationFailed)
	}
	if r.pgPolicies == nil {
		return DataExportPreflightResult{}, ErrQueryBackendFailure
	}
	bound, err := r.access.ResolvePGExecution(ctx, in.TargetResourceID, in.DatabaseName)
	if err != nil {
		return DataExportPreflightResult{}, mapDataExportAccessErr(err)
	}
	trimmed := strings.TrimSpace(in.Statement)
	gr, err := pgsql.GuardPG(trimmed)
	if err != nil {
		return DataExportPreflightResult{}, mapPGExportErr(ctx, err)
	}
	if err := pgsql.ValidateParameterBindings(gr, 0); err != nil {
		return DataExportPreflightResult{}, mapPGExportErr(ctx, err)
	}

	pool, release, err := r.acquirePGPool(ctx, bound.pgConfig)
	if err != nil {
		return DataExportPreflightResult{}, classifyExportExecErr(ctx, err)
	}
	defer release()

	conn, err := pool.Acquire(ctx)
	if err != nil {
		return DataExportPreflightResult{}, classifyExportExecErr(ctx, err)
	}
	defer conn.Release()

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return DataExportPreflightResult{}, classifyExportExecErr(ctx, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if err := configurePGExportSession(ctx, tx, in.SchemaName, dataExportPreflightTime); err != nil {
		return DataExportPreflightResult{}, classifyExportExecErr(ctx, err)
	}
	bind, err := PGBind(ctx, PGBindInput{
		Tx:                  tx,
		Database:            in.DatabaseName,
		PinnedSchema:        in.SchemaName,
		Guard:               gr,
		requirePinnedSchema: true,
	})
	if err != nil {
		return DataExportPreflightResult{}, mapPGExportErr(ctx, err)
	}
	rw, _, err := pgsql.RewriteFromGuardCapped(trimmed, in.SchemaName, gr, bind.Resolver, in.MaxRows)
	if err != nil {
		return DataExportPreflightResult{}, mapPGExportErr(ctx, err)
	}
	if err := verifyPGExpectedLayout(rw, bind); err != nil {
		return DataExportPreflightResult{}, mapPGExportErr(ctx, err)
	}
	plan, err := resolvePGDisclosurePlan(ctx, r.pgPolicies, in.TargetResourceID, in.DatabaseName, rw, bind)
	if err != nil {
		return DataExportPreflightResult{}, mapPGExportErr(ctx, err)
	}
	if len(plan.columns) > dataExportMaxColumns {
		return DataExportPreflightResult{}, ErrQueryResultTooLarge
	}

	projected, masked := extractPGDisclosureColumnNames(rw, plan)
	return DataExportPreflightResult{
		Target:             target,
		Engine:             model.DataExportEnginePostgreSQL,
		CanonicalStatement: trimmed,
		StatementSHA256:    sha256HexString(trimmed),
		ProjectedColumns:   projected,
		MaskedColumns:      masked,
	}, nil
}

func (r *DefaultDataExportRunner) executePostgreSQL(ctx context.Context, ticket model.DataExportTicket, generatedAt time.Time) (DataExportExecutionResult, error) {
	if r.pgPolicies == nil {
		return DataExportExecutionResult{}, ErrQueryBackendFailure
	}
	bound, err := r.access.ResolvePGExecution(ctx, ticket.TargetResourceID, ticket.DatabaseName)
	if err != nil {
		return DataExportExecutionResult{}, mapDataExportAccessErr(err)
	}
	trimmed := strings.TrimSpace(ticket.Statement)
	gr, err := pgsql.GuardPG(trimmed)
	if err != nil {
		return DataExportExecutionResult{}, mapPGExportErr(ctx, err)
	}
	if err := pgsql.ValidateParameterBindings(gr, 0); err != nil {
		return DataExportExecutionResult{}, mapPGExportErr(ctx, err)
	}

	pool, release, err := r.acquirePGPool(ctx, bound.pgConfig)
	if err != nil {
		return DataExportExecutionResult{}, classifyExportExecErr(ctx, err)
	}
	defer release()

	conn, err := pool.Acquire(ctx)
	if err != nil {
		return DataExportExecutionResult{}, classifyExportExecErr(ctx, err)
	}
	defer conn.Release()

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return DataExportExecutionResult{}, classifyExportExecErr(ctx, err)
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), pgExecCleanupWindow)
		defer cancel()
		_ = tx.Rollback(cleanCtx)
	}()

	timeout := dataExportTimeoutNonProd
	if ticket.TargetTier == "" || ticket.TargetTier == model.EnvironmentTierProduction {
		timeout = dataExportTimeoutProd
	}
	if err := configurePGExportSession(ctx, tx, ticket.SchemaName, timeout); err != nil {
		return DataExportExecutionResult{}, classifyExportExecErr(ctx, err)
	}
	bind, err := PGBind(ctx, PGBindInput{
		Tx:                  tx,
		Database:            ticket.DatabaseName,
		PinnedSchema:        ticket.SchemaName,
		Guard:               gr,
		requirePinnedSchema: true,
	})
	if err != nil {
		return DataExportExecutionResult{}, mapPGExportErr(ctx, err)
	}
	rw, win, err := pgsql.RewriteFromGuardCapped(trimmed, ticket.SchemaName, gr, bind.Resolver, ticket.MaxRows)
	if err != nil {
		return DataExportExecutionResult{}, mapPGExportErr(ctx, err)
	}
	if err := verifyPGExpectedLayout(rw, bind); err != nil {
		return DataExportExecutionResult{}, mapPGExportErr(ctx, err)
	}
	plan, err := resolvePGDisclosurePlan(ctx, r.pgPolicies, ticket.TargetResourceID, ticket.DatabaseName, rw, bind)
	if err != nil {
		return DataExportExecutionResult{}, mapPGExportErr(ctx, err)
	}
	if len(plan.columns) == 0 {
		return DataExportExecutionResult{}, ErrQueryDisclosureBlocked
	}
	if len(plan.columns) > dataExportMaxColumns {
		return DataExportExecutionResult{}, ErrQueryResultTooLarge
	}

	rr := tx.Conn().PgConn().ExecParams(ctx, rw.SQL, nil, nil, nil, []int16{0})
	rawFDs := rr.FieldDescriptions()
	fds := make([]pgconn.FieldDescription, len(rawFDs))
	copy(fds, rawFDs)

	if err := verifyPGPositions(fds, rw, bind); err != nil {
		_, _ = rr.Close()
		return DataExportExecutionResult{}, mapPGExportErr(ctx, err)
	}

	witnessSet := make(map[int]bool, len(rw.WitnessPositions))
	for _, pos := range rw.WitnessPositions {
		witnessSet[pos] = true
	}
	publicPositions := make([]int, 0, len(rw.Public))
	for idx := range fds {
		if !witnessSet[idx] {
			publicPositions = append(publicPositions, idx)
		}
	}
	if len(publicPositions) != len(plan.columns) {
		_, _ = rr.Close()
		return DataExportExecutionResult{}, ErrQueryDisclosureBlocked
	}

	colNames := make([]string, len(publicPositions))
	colMasked := make([]bool, len(publicPositions))
	colNumeric := make([]bool, len(publicPositions))
	maskedCols := make([]string, 0)
	for i, pos := range publicPositions {
		name := fds[pos].Name
		if name == "" && i < len(rw.Public) {
			name = rw.Public[i]
		}
		if name == "" {
			name = fmt.Sprintf("col_%d", i+1)
		}
		colNames[i] = name
		colNumeric[i] = isPGNumericOID(fds[pos].DataTypeOID)
		if plan.columns[i].mode == model.ResultDisclosureMaskedNoCopy {
			colMasked[i] = true
			maskedCols = append(maskedCols, name)
		}
	}

	writer, err := newExportArchiveBuilderWithMeta(ticket, colNames, maskedCols, colMasked, colNumeric, generatedAt, r.archiveLimit())
	if err != nil {
		_, _ = rr.Close()
		return DataExportExecutionResult{}, err
	}

	var (
		exportedRows uint64
		truncated    bool
		streamErr    error
	)
	for rr.NextRow() {
		if err := ctx.Err(); err != nil {
			streamErr = classifyExportExecErr(ctx, err)
			break
		}
		if int64(exportedRows) >= win.RowLimit {
			truncated = true
			break
		}
		vals := rr.Values()
		cells := make([]*string, len(publicPositions))
		for i, pos := range publicPositions {
			if pos >= len(vals) || vals[pos] == nil {
				continue
			}
			if plan.columns[i].mode == model.ResultDisclosureMaskedNoCopy {
				m := maskedReplacement
				cells[i] = &m
				continue
			}
			s, fErr := formatExportBytes(vals[pos])
			if fErr != nil {
				streamErr = fErr
				break
			}
			cells[i] = &s
		}
		if streamErr != nil {
			break
		}
		if err := writer.WriteRow(cells); err != nil {
			streamErr = err
			break
		}
		exportedRows++
	}
	_, closeErr := rr.Close()
	if streamErr != nil {
		return DataExportExecutionResult{}, streamErr
	}
	if closeErr != nil {
		return DataExportExecutionResult{}, classifyExportExecErr(ctx, closeErr)
	}

	zipBytes, artifactSHA, err := writer.Finish(exportedRows, truncated)
	if err != nil {
		return DataExportExecutionResult{}, err
	}
	return DataExportExecutionResult{
		ZipBytes:         zipBytes,
		ArtifactSHA256:   artifactSHA,
		RowCount:         exportedRows,
		Truncated:        truncated,
		ProjectedColumns: colNames,
		MaskedColumns:    maskedCols,
	}, nil
}

func (r *DefaultDataExportRunner) acquirePGPool(ctx context.Context, cfg *pgx.ConnConfig) (*pgxpool.Pool, func(), error) {
	if r.poolCache != nil {
		return r.poolCache.AcquirePG(ctx, cfg)
	}
	pool, err := OpenPostgresPool(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	return pool, pool.Close, nil
}

func (r *DefaultDataExportRunner) archiveLimit() int {
	if r.maxArchiveBytes > 0 {
		return r.maxArchiveBytes
	}
	return model.MaxDataExportArchiveBytes
}

func configurePGExportSession(ctx context.Context, tx pgx.Tx, pinnedSchema string, timeout time.Duration) error {
	ms := timeout.Milliseconds()
	if ms < 1000 {
		ms = 1000
	}
	_, err := tx.Exec(ctx,
		`SELECT pg_catalog.set_config('search_path', $1, true),
		        pg_catalog.set_config('TimeZone', 'UTC', true),
		        pg_catalog.set_config('statement_timeout', $2, true)`,
		pgQuoteIdent(pinnedSchema)+",pg_catalog",
		strconv.FormatInt(ms, 10)+"ms",
	)
	return err
}

func withMySQLDatabase(rawDSN, databaseName string) (string, error) {
	cfg, err := drivermysql.ParseDSN(rawDSN)
	if err != nil {
		return "", ErrQueryBackendFailure
	}
	// If the bound MySQL credential DSN explicitly pins a database, refuse to
	// switch to a different database (matching SchemaDiff's fail-closed contract).
	if cfg.DBName != "" && cfg.DBName != databaseName {
		return "", fmt.Errorf("%w: databaseName must match bound MySQL connection database", ErrValidationFailed)
	}
	cfg.DBName = databaseName
	if cfg.Timeout == 0 {
		cfg.Timeout = 10 * time.Second
	}
	return cfg.FormatDSN(), nil
}

func extractMySQLDisclosureColumnNames(plan DisclosurePlan) ([]string, []string) {
	projected := make([]string, 0, len(plan.Columns))
	masked := make([]string, 0)
	for i, cd := range plan.Columns {
		name := cd.Provenance.OutputName
		if name == "" {
			name = cd.Provenance.SourceColumn
		}
		if name == "" {
			name = fmt.Sprintf("col_%d", i+1)
		}
		projected = append(projected, name)
		if cd.Mode == model.ResultDisclosureMaskedNoCopy {
			masked = append(masked, name)
		}
	}
	return projected, masked
}

func extractPGDisclosureColumnNames(rw *pgsql.RewriteResult, plan *pgDisclosurePlan) ([]string, []string) {
	projected := make([]string, 0, len(plan.columns))
	masked := make([]string, 0)
	for i, dec := range plan.columns {
		name := ""
		if i < len(rw.Public) {
			name = rw.Public[i]
		}
		if name == "" {
			name = fmt.Sprintf("col_%d", i+1)
		}
		projected = append(projected, name)
		if dec.mode == model.ResultDisclosureMaskedNoCopy {
			masked = append(masked, name)
		}
	}
	return projected, masked
}

func formatExportCellValue(v any) (string, error) {
	switch x := v.(type) {
	case nil:
		return "", nil
	case []byte:
		return formatExportBytes(x)
	case string:
		return checkExportCellSize(x)
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano), nil
	case bool:
		if x {
			return "true", nil
		}
		return "false", nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case uint64:
		return strconv.FormatUint(x, 10), nil
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), nil
	default:
		return checkExportCellSize(fmt.Sprint(x))
	}
}

func formatExportBytes(b []byte) (string, error) {
	if utf8.Valid(b) {
		return checkExportCellSize(string(b))
	}
	if 2+len(b)*2 > dataExportMaxCellBytes {
		return "", ErrDataExportTooLarge
	}
	return "0x" + hex.EncodeToString(b), nil
}

func checkExportCellSize(s string) (string, error) {
	if len(s) > dataExportMaxCellBytes {
		return "", ErrDataExportTooLarge
	}
	return s, nil
}

func sha256HexString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func mapDataExportAccessErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrQueryTargetNotFound) {
		return ErrQueryTargetNotFound
	}
	var accessErr *TargetAccessError
	if errors.As(err, &accessErr) {
		return fmt.Errorf("%w: %s", ErrQueryNotAllowed, accessErr.Error())
	}
	if errors.Is(err, ErrSchemaConnectionNotFound) || errors.Is(err, ErrSchemaConnectionDisabled) {
		return fmt.Errorf("%w: target database connection is not enabled", ErrQueryNotAllowed)
	}
	if errors.Is(err, ErrSchemaValidationFailed) {
		return fmt.Errorf("%w: databaseName is invalid", ErrValidationFailed)
	}
	return ErrQueryBackendFailure
}

func mapMySQLGuardErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrQueryLimitInvalid) || errors.Is(err, ErrQueryStatementEmpty) {
		return fmt.Errorf("%w: %s", ErrValidationFailed, err.Error())
	}
	return fmt.Errorf("%w: %s", ErrQueryNotAllowed, err.Error())
}

func mapPGExportErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrQueryDisclosureBlocked) {
		return err
	}
	if errors.Is(err, ErrQueryDisclosureBackendFailure) {
		return ErrQueryBackendFailure
	}
	if errors.Is(err, ErrQueryTimeout) || errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ErrQueryTimeout
	}
	var rej *pgsql.RejectError
	if errors.As(err, &rej) {
		if rej.Code == "validation_failed" {
			return fmt.Errorf("%w: %s", ErrValidationFailed, rej.Message)
		}
		return fmt.Errorf("%w: %s", ErrQueryNotAllowed, rej.Message)
	}
	return ErrQueryBackendFailure
}

func classifyExportExecErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrDataExportTooLarge) {
		return ErrDataExportTooLarge
	}
	if errors.Is(err, ErrQueryDisclosureBlocked) {
		return ErrQueryDisclosureBlocked
	}
	if errors.Is(err, ErrQueryResultTooLarge) {
		return ErrQueryResultTooLarge
	}
	if errors.Is(err, ErrQueryTimeout) || errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ErrQueryTimeout
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "57014" {
		return ErrQueryTimeout
	}
	return ErrQueryBackendFailure
}

// exportArchiveBuilder streams rows directly into a 12 MiB-bounded
// deterministic ZIP archive (export.csv, export.ndjson, or export.xlsx +
// manifest.json) without buffering raw uncompressed export data in memory.
type exportArchiveBuilder struct {
	ticket       model.DataExportTicket
	columns      []string
	jsonKeys     []string
	maskedCols   []string
	generatedAt  time.Time
	modTime      time.Time
	maxBytes     int
	dataFileName string

	zipBuf      bytes.Buffer
	bw          *boundedExportWriter
	zw          *zip.Writer
	dataHasher  hash.Hash
	dataBytes   int64
	entryWriter io.Writer
	xlsxWriter  *xlsxStreamWriter
}

type boundedExportWriter struct {
	buf *bytes.Buffer
	max int
}

func (w *boundedExportWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > w.max {
		return 0, ErrDataExportTooLarge
	}
	return w.buf.Write(p)
}

type countingHashWriter struct {
	dst   io.Writer
	h     hash.Hash
	total *int64
}

func (c *countingHashWriter) Write(p []byte) (int, error) {
	n, err := c.dst.Write(p)
	if n > 0 {
		_, _ = c.h.Write(p[:n])
		*c.total += int64(n)
	}
	return n, err
}

func newExportArchiveBuilder(
	ticket model.DataExportTicket,
	columns []string,
	maskedCols []string,
	generatedAt time.Time,
	maxBytes int,
) (*exportArchiveBuilder, error) {
	maskedSet := make(map[string]bool, len(maskedCols))
	for _, name := range maskedCols {
		maskedSet[name] = true
	}
	colMasked := make([]bool, len(columns))
	for i, col := range columns {
		colMasked[i] = maskedSet[col]
	}
	return newExportArchiveBuilderWithMeta(ticket, columns, maskedCols, colMasked, nil, generatedAt, maxBytes)
}

func newExportArchiveBuilderWithMeta(
	ticket model.DataExportTicket,
	columns []string,
	maskedCols []string,
	colMasked []bool,
	colNumeric []bool,
	generatedAt time.Time,
	maxBytes int,
) (*exportArchiveBuilder, error) {
	if maxBytes <= 0 {
		maxBytes = model.MaxDataExportArchiveBytes
	}
	dataFileName := "export.csv"
	outerMethod := zip.Deflate
	switch ticket.Format {
	case model.DataExportFormatJSON:
		dataFileName = "export.ndjson"
	case model.DataExportFormatXLSX:
		dataFileName = "export.xlsx"
		// Inner OOXML entries are already deflate-compressed; store outer entry directly.
		outerMethod = zip.Store
	}
	b := &exportArchiveBuilder{
		ticket:       ticket,
		columns:      append([]string(nil), columns...),
		jsonKeys:     uniqueNDJSONKeys(columns),
		maskedCols:   append([]string(nil), maskedCols...),
		generatedAt:  generatedAt.UTC(),
		modTime:      generatedAt.UTC().Truncate(2 * time.Second),
		maxBytes:     maxBytes,
		dataFileName: dataFileName,
		dataHasher:   sha256.New(),
	}
	b.bw = &boundedExportWriter{buf: &b.zipBuf, max: maxBytes}
	b.zw = zip.NewWriter(b.bw)

	fh := &zip.FileHeader{
		Name:     dataFileName,
		Method:   outerMethod,
		Modified: b.modTime,
	}
	fh.SetMode(0o644)
	ew, err := b.zw.CreateHeader(fh)
	if err != nil {
		_ = b.zw.Close()
		return nil, mapArchiveWriteErr(err)
	}
	b.entryWriter = &countingHashWriter{dst: ew, h: b.dataHasher, total: &b.dataBytes}

	switch ticket.Format {
	case model.DataExportFormatCSV:
		safeHeader := make([]string, len(columns))
		for i, col := range columns {
			safeHeader[i] = NeutralizeCSVFormula(col)
		}
		if err := writeRFC4180Record(b.entryWriter, safeHeader); err != nil {
			_ = b.zw.Close()
			return nil, mapArchiveWriteErr(err)
		}
	case model.DataExportFormatXLSX:
		xw, err := newXLSXStreamWriter(b.entryWriter, columns, colMasked, colNumeric, b.modTime)
		if err != nil {
			_ = b.zw.Close()
			return nil, mapArchiveWriteErr(err)
		}
		b.xlsxWriter = xw
	}
	return b, nil
}

// writeRFC4180Record writes one RFC 4180 CSV record with CRLF line termination
// while preserving embedded CR/LF bytes inside quoted fields verbatim.
// Single-column empty records emit `""\r\n` so standard CSV readers (which
// skip bare blank lines) preserve empty/NULL single-column rows accurately.
func writeRFC4180Record(w io.Writer, record []string) error {
	var buf bytes.Buffer
	singleEmpty := len(record) == 1 && record[0] == ""
	for i, field := range record {
		if i > 0 {
			buf.WriteByte(',')
		}
		needsQuote := singleEmpty || strings.ContainsAny(field, ",\"\r\n")
		if !needsQuote {
			buf.WriteString(field)
			continue
		}
		buf.WriteByte('"')
		for j := 0; j < len(field); j++ {
			if field[j] == '"' {
				buf.WriteString(`""`)
			} else {
				buf.WriteByte(field[j])
			}
		}
		buf.WriteByte('"')
	}
	buf.WriteString("\r\n")
	_, err := w.Write(buf.Bytes())
	return err
}

func (b *exportArchiveBuilder) WriteRow(cells []*string) error {
	return b.WriteRowTyped(cells, nil)
}

func (b *exportArchiveBuilder) WriteRowTyped(cells []*string, cellNumeric []bool) error {
	if b.ticket.Format == model.DataExportFormatXLSX {
		if b.xlsxWriter == nil {
			return ErrQueryBackendFailure
		}
		return b.xlsxWriter.WriteRow(cells, cellNumeric)
	}
	if b.ticket.Format == model.DataExportFormatCSV {
		record := make([]string, len(cells))
		for i, cell := range cells {
			if cell == nil {
				record[i] = ""
				continue
			}
			record[i] = NeutralizeCSVFormula(*cell)
		}
		if err := writeRFC4180Record(b.entryWriter, record); err != nil {
			return mapArchiveWriteErr(err)
		}
		return nil
	}

	// Deterministic NDJSON object preserving exact column order.
	var line bytes.Buffer
	line.WriteByte('{')
	for i, key := range b.jsonKeys {
		if i > 0 {
			line.WriteByte(',')
		}
		keyBytes, err := json.Marshal(key)
		if err != nil {
			return err
		}
		line.Write(keyBytes)
		line.WriteByte(':')
		if i >= len(cells) || cells[i] == nil {
			line.WriteString("null")
		} else {
			valBytes, err := json.Marshal(*cells[i])
			if err != nil {
				return err
			}
			line.Write(valBytes)
		}
	}
	line.WriteString("}\n")
	if _, err := b.entryWriter.Write(line.Bytes()); err != nil {
		return mapArchiveWriteErr(err)
	}
	return nil
}

func (b *exportArchiveBuilder) Finish(rowCount uint64, truncated bool) ([]byte, string, error) {
	if b.xlsxWriter != nil {
		if err := b.xlsxWriter.Close(); err != nil {
			_ = b.zw.Close()
			return nil, "", mapArchiveWriteErr(err)
		}
	}
	var reviewerID uint64
	if b.ticket.ReviewerUserID != nil {
		reviewerID = *b.ticket.ReviewerUserID
	}
	masked := b.maskedCols
	if masked == nil {
		masked = []string{}
	}
	manifest := model.DataExportManifest{
		SchemaVersion:    model.DataExportManifestSchemaVersion,
		ExportID:         b.ticket.ID,
		TargetResourceID: b.ticket.TargetResourceID,
		Engine:           b.ticket.Engine,
		DatabaseName:     b.ticket.DatabaseName,
		SchemaName:       b.ticket.SchemaName,
		StatementSHA256:  b.ticket.StatementSHA256,
		SpecSHA256:       b.ticket.SpecSHA256,
		Format:           b.ticket.Format,
		DataFile:         b.dataFileName,
		DataFileSHA256:   hex.EncodeToString(b.dataHasher.Sum(nil)),
		DataFileBytes:    b.dataBytes,
		RowCount:         rowCount,
		MaxRows:          b.ticket.MaxRows,
		Truncated:        truncated,
		MaskingMode:      b.ticket.MaskingMode,
		ProjectedColumns: b.columns,
		MaskedColumns:    masked,
		RequesterUserID:  b.ticket.RequesterUserID,
		ReviewerUserID:   reviewerID,
		GeneratedAt:      b.generatedAt,
	}
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		_ = b.zw.Close()
		return nil, "", fmt.Errorf("marshal export manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')

	mfh := &zip.FileHeader{
		Name:     "manifest.json",
		Method:   zip.Deflate,
		Modified: b.modTime,
	}
	mfh.SetMode(0o644)
	mw, err := b.zw.CreateHeader(mfh)
	if err != nil {
		_ = b.zw.Close()
		return nil, "", mapArchiveWriteErr(err)
	}
	if _, err := mw.Write(manifestBytes); err != nil {
		_ = b.zw.Close()
		return nil, "", mapArchiveWriteErr(err)
	}
	if err := b.zw.Close(); err != nil {
		return nil, "", mapArchiveWriteErr(err)
	}
	zipBytes := b.zipBuf.Bytes()
	if len(zipBytes) > b.maxBytes {
		return nil, "", ErrDataExportTooLarge
	}
	sum := sha256.Sum256(zipBytes)
	return zipBytes, hex.EncodeToString(sum[:]), nil
}

func mapArchiveWriteErr(err error) error {
	if errors.Is(err, ErrDataExportTooLarge) {
		return ErrDataExportTooLarge
	}
	return err
}

func uniqueNDJSONKeys(columns []string) []string {
	used := make(map[string]bool, len(columns))
	out := make([]string, len(columns))
	for i, col := range columns {
		base := col
		if base == "" {
			base = fmt.Sprintf("col_%d", i+1)
		}
		candidate := base
		for suffix := 2; used[candidate]; suffix++ {
			candidate = fmt.Sprintf("%s_%d", base, suffix)
		}
		used[candidate] = true
		out[i] = candidate
	}
	return out
}
