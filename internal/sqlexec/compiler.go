package sqlexec

import (
	"fmt"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// ParseDMLTarget extracts the single target base table and referenced columns
// from SQL using the engine's strict AST parser BEFORE live table metadata
// inspection. Any disallowed statement kind, multi-statement script, executable
// comment, join, subquery, CTE, volatile function, ORDER BY/LIMIT, or missing
// WHERE fails closed here with ErrPlanRejected.
func ParseDMLTarget(engine, databaseName, schemaName, rawSQL string) (ParsedDMLTarget, error) {
	normEngine := strings.ToLower(strings.TrimSpace(engine))
	cleanSQL, err := preValidateSQLText(normEngine, rawSQL)
	if err != nil {
		return ParsedDMLTarget{}, err
	}
	switch normEngine {
	case model.DBExecEngineMySQL, model.DBExecEngineTiDB:
		return parseMySQLDMLTarget(databaseName, cleanSQL)
	case model.DBExecEnginePostgreSQL:
		return parsePGDMLTarget(databaseName, schemaName, cleanSQL)
	default:
		return ParsedDMLTarget{}, fmt.Errorf("%w: unsupported engine %q", ErrPlanRejected, engine)
	}
}

// CompileDMLSingleTX validates both the SQL AST and the live read-only table
// safety metadata, and emits an immutable compiled single-transaction DML step
// with canonical lock-select and PK-pinned apply templates.
func CompileDMLSingleTX(in CompileInput) ([]model.SQLExecPlanStep, error) {
	normEngine := strings.ToLower(strings.TrimSpace(in.Engine))
	cleanSQL, err := preValidateSQLText(normEngine, in.SQL)
	if err != nil {
		return nil, err
	}
	if in.Bounds.MaxAffectedRows == 0 || in.Bounds.MaxAffectedRows > model.MaxDBExecDMLRowsCeiling {
		return nil, fmt.Errorf("%w: maxAffectedRows out of bounds", ErrPlanRejected)
	}
	if err := verifyTableSafety(in.Engine, in.TableMeta); err != nil {
		return nil, err
	}

	pkCol := in.TableMeta.PrimaryKeyColumns[0]
	pkType := in.TableMeta.PrimaryKeyDataType

	switch strings.ToLower(strings.TrimSpace(in.Engine)) {
	case model.DBExecEngineMySQL, model.DBExecEngineTiDB:
		step, err := compileMySQLSingleTX(in, cleanSQL, pkCol, pkType)
		if err != nil {
			return nil, err
		}
		return []model.SQLExecPlanStep{step}, nil
	case model.DBExecEnginePostgreSQL:
		step, err := compilePGSingleTX(in, cleanSQL, pkCol, pkType)
		if err != nil {
			return nil, err
		}
		return []model.SQLExecPlanStep{step}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported engine %q", ErrPlanRejected, in.Engine)
	}
}

// CompileDMLBatched validates the SQL AST, live read-only table safety
// metadata, and batched throttling bounds, emitting an immutable compiled
// ascending-PK cursor batched DML plan step.
func CompileDMLBatched(in CompileInput) ([]model.SQLExecPlanStep, error) {
	normEngine := strings.ToLower(strings.TrimSpace(in.Engine))
	cleanSQL, err := preValidateSQLText(normEngine, in.SQL)
	if err != nil {
		return nil, err
	}
	if in.Bounds.MaxAffectedRows == 0 || in.Bounds.MaxAffectedRows > model.MaxDBExecDMLRowsCeiling {
		return nil, fmt.Errorf("%w: maxAffectedRows out of bounds", ErrPlanRejected)
	}
	if in.Bounds.BatchSize < model.MinSQLExecBatchSize || in.Bounds.BatchSize > model.MaxSQLExecBatchSize {
		return nil, fmt.Errorf("%w: batchSize must be between %d and %d", ErrPlanRejected, model.MinSQLExecBatchSize, model.MaxSQLExecBatchSize)
	}
	if in.Bounds.SleepMs > model.MaxSQLExecSleepMs {
		return nil, fmt.Errorf("%w: sleepMs must be between 0 and %d", ErrPlanRejected, model.MaxSQLExecSleepMs)
	}
	if in.Bounds.MaxLagMs > model.MaxSQLExecMaxLagMs {
		return nil, fmt.Errorf("%w: maxLagMs must be between 0 and %d", ErrPlanRejected, model.MaxSQLExecMaxLagMs)
	}
	if in.Bounds.LagCheckMode == model.SQLExecLagCheckRequired && in.Bounds.MaxLagMs == 0 {
		return nil, fmt.Errorf("%w: lagCheckMode=required requires maxLagMs > 0", ErrPlanRejected)
	}
	if in.Bounds.EnableLocalRollback {
		if normEngine != model.DBExecEnginePostgreSQL {
			return nil, fmt.Errorf("%w: enableLocalRollback is only supported on PostgreSQL", ErrPlanRejected)
		}
		if in.Bounds.RollbackTTLHours < 1 || in.Bounds.RollbackTTLHours > model.MaxSQLExecRollbackTTLHours {
			return nil, fmt.Errorf("%w: rollbackTtlHours must be between 1 and %d", ErrPlanRejected, model.MaxSQLExecRollbackTTLHours)
		}
	}
	if err := verifyTableSafety(in.Engine, in.TableMeta); err != nil {
		return nil, err
	}

	pkCol := in.TableMeta.PrimaryKeyColumns[0]
	pkType := in.TableMeta.PrimaryKeyDataType

	switch normEngine {
	case model.DBExecEngineMySQL, model.DBExecEngineTiDB:
		step, err := compileMySQLBatched(in, cleanSQL, pkCol, pkType)
		if err != nil {
			return nil, err
		}
		return []model.SQLExecPlanStep{step}, nil
	case model.DBExecEnginePostgreSQL:
		step, err := compilePGBatched(in, cleanSQL, pkCol, pkType)
		if err != nil {
			return nil, err
		}
		return []model.SQLExecPlanStep{step}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported engine %q", ErrPlanRejected, in.Engine)
	}
}

// ParseDDLTarget extracts target table and optional object name from a single
// native DDL statement prior to live metadata inspection.
func ParseDDLTarget(engine, mode, databaseName, schemaName, rawSQL string) (ParsedDDLTarget, error) {
	normEngine := strings.ToLower(strings.TrimSpace(engine))
	cleanSQL, err := preValidateSQLText(normEngine, rawSQL)
	if err != nil {
		return ParsedDDLTarget{}, err
	}
	switch mode {
	case model.SQLExecModeMySQLInstant, model.SQLExecModeMySQLInplace:
		return parseMySQLDDLTarget(databaseName, cleanSQL)
	case model.SQLExecModeMySQLGhost:
		return parseMySQLGhostDDLTarget(databaseName, cleanSQL)
	case model.SQLExecModeTiDBNative:
		return parseTiDBDDLTarget(databaseName, cleanSQL)
	case model.SQLExecModePGSafeDDL:
		return parsePGDDLTarget(databaseName, schemaName, cleanSQL)
	case model.SQLExecModePGRepack:
		return ParsePGRepackTarget(databaseName, schemaName, rawSQL, "")
	default:
		return ParsedDDLTarget{}, fmt.Errorf("%w: unsupported DDL execution mode %q", ErrPlanRejected, mode)
	}
}

// CompilePlan dispatches closed-grammar plan compilation across all Wave 1, Wave 2 & Wave 3 modes.
func CompilePlan(mode string, in CompileInput) ([]model.SQLExecPlanStep, error) {
	switch mode {
	case model.SQLExecModeDMLSingleTX:
		return CompileDMLSingleTX(in)
	case model.SQLExecModeDMLBatched:
		return CompileDMLBatched(in)
	case model.SQLExecModeMySQLInstant, model.SQLExecModeMySQLInplace:
		return CompileMySQLDDL(mode, in)
	case model.SQLExecModeMySQLGhost:
		return CompileMySQLGhostDDL(in)
	case model.SQLExecModeTiDBNative:
		return CompileTiDBDDL(in)
	case model.SQLExecModePGSafeDDL:
		return CompilePGDDL(in)
	case model.SQLExecModePGRepack:
		return CompilePGRepackPlan(in)
	default:
		return nil, fmt.Errorf("%w: unsupported execution mode %q", ErrPlanRejected, mode)
	}
}

func verifyTableSafety(engine string, meta TableSafetyMetadata) error {
	if !meta.Exists {
		return fmt.Errorf("%w: target table %q does not exist in %q", ErrPlanRejected, meta.TableName, meta.DatabaseName)
	}
	if !meta.IsBaseTable {
		return fmt.Errorf("%w: target %q must be an ordinary base table", ErrPlanRejected, meta.TableName)
	}
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBExecEngineMySQL, model.DBExecEngineTiDB:
		if !strings.EqualFold(meta.StorageEngine, "InnoDB") {
			return fmt.Errorf("%w: target table %q must use transactional InnoDB engine (got %q)", ErrPlanRejected, meta.TableName, meta.StorageEngine)
		}
	case model.DBExecEnginePostgreSQL:
		if meta.StorageEngine != "permanent" {
			return fmt.Errorf("%w: target table %q must be a permanent transactional table (got %q)", ErrPlanRejected, meta.TableName, meta.StorageEngine)
		}
	}
	if len(meta.PrimaryKeyColumns) != 1 {
		return fmt.Errorf("%w: target table %q must have a single-column integer primary key (found %d PK columns)", ErrPlanRejected, meta.TableName, len(meta.PrimaryKeyColumns))
	}
	if meta.PrimaryKeyDataType != "int64" && meta.PrimaryKeyDataType != "uint64" {
		return fmt.Errorf("%w: target table %q primary key must be an integer column", ErrPlanRejected, meta.TableName)
	}
	if meta.TriggerCount > 0 {
		return fmt.Errorf("%w: target table %q has %d trigger(s); triggers are forbidden for managed DML", ErrPlanRejected, meta.TableName, meta.TriggerCount)
	}
	if meta.CascadeChildFKCount > 0 {
		return fmt.Errorf("%w: target table %q has %d child foreign key(s) with mutating referential actions (CASCADE, SET NULL, or SET DEFAULT)", ErrPlanRejected, meta.TableName, meta.CascadeChildFKCount)
	}
	if meta.InheritanceCount > 0 {
		return fmt.Errorf("%w: target table %q participates in table inheritance or partitioning (%d link(s)); unsupported in dml_single_tx", ErrPlanRejected, meta.TableName, meta.InheritanceCount)
	}
	return nil
}

func preValidateSQLText(engine, raw string) (string, error) {
	if len(raw) == 0 || len(raw) > maxExecSQLBytes {
		return "", fmt.Errorf("%w: SQL must be between 1 and %d bytes", ErrPlanRejected, maxExecSQLBytes)
	}
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b == 0 || (b < 0x20 && b != '\t' && b != '\n' && b != '\r') || b == 0x7f {
			return "", fmt.Errorf("%w: SQL contains forbidden control bytes", ErrPlanRejected)
		}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: SQL must not be empty", ErrPlanRejected)
	}
	allowBackslash := engine != model.DBExecEnginePostgreSQL
	if err := scanRejectExecutableCommentsAndMultiStmt(trimmed, allowBackslash); err != nil {
		return "", err
	}
	// Strip at most one single trailing semicolon after trimming whitespace.
	trimmed = strings.TrimSpace(trimmed)
	if strings.HasSuffix(trimmed, ";") {
		trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, ";"))
		if strings.HasSuffix(trimmed, ";") || trimmed == "" {
			return "", fmt.Errorf("%w: multi-statement or empty SQL is forbidden", ErrPlanRejected)
		}
	}
	return trimmed, nil
}

// scanRejectExecutableCommentsAndMultiStmt scans SQL string/comment tokens to
// unconditionally reject MySQL executable comments (/*!...*/), MySQL hint
// comments (/*+...*/), and multiple semicolon-separated statements before
// handing the single statement to the dialect AST parser.
func scanRejectExecutableCommentsAndMultiStmt(s string, allowBackslashEscape bool) error {
	n := len(s)
	inSingle := false
	inDouble := false
	inBacktick := false
	seenSemi := false

	for i := 0; i < n; i++ {
		ch := s[i]
		if inSingle {
			if allowBackslashEscape && ch == '\\' && i+1 < n {
				i++
				continue
			}
			if ch == '\'' {
				if i+1 < n && s[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		if inDouble {
			if allowBackslashEscape && ch == '\\' && i+1 < n {
				i++
				continue
			}
			if ch == '"' {
				if i+1 < n && s[i+1] == '"' {
					i++
					continue
				}
				inDouble = false
			}
			continue
		}
		if inBacktick {
			if ch == '`' {
				if i+1 < n && s[i+1] == '`' {
					i++
					continue
				}
				inBacktick = false
			}
			continue
		}

		// Line comments: -- or #
		if ch == '-' && i+1 < n && s[i+1] == '-' {
			i += 2
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '#' {
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		// Block comments: reject /*! ... */ executable comments and /*+ ... */ optimizer hints!
		if ch == '/' && i+1 < n && s[i+1] == '*' {
			if i+2 < n && (s[i+2] == '!' || s[i+2] == '+') {
				return fmt.Errorf("%w: executable or optimizer hint comments are forbidden", ErrPlanRejected)
			}
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return fmt.Errorf("%w: unterminated block comment", ErrPlanRejected)
			}
			i = i + 2 + end + 1
			continue
		}

		// Dollar-quoted strings on PostgreSQL ($tag$...$tag$) are rejected in
		// the closed constant-DML grammar so callers use standard SQL literals.
		if ch == '$' {
			return fmt.Errorf("%w: dollar-quoted strings and positional parameters are forbidden", ErrPlanRejected)
		}

		if seenSemi && ch != ' ' && ch != '\t' && ch != '\n' && ch != '\r' {
			return fmt.Errorf("%w: multi-statement SQL scripts are forbidden", ErrPlanRejected)
		}

		switch ch {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '`':
			inBacktick = true
		case ';':
			seenSemi = true
		}
	}
	if inSingle || inDouble || inBacktick {
		return fmt.Errorf("%w: unterminated string or identifier literal", ErrPlanRejected)
	}
	return nil
}

func quoteMySQLIdent(ident string) string {
	return "`" + strings.ReplaceAll(ident, "`", "``") + "`"
}

func quotePGIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func quoteMySQLStringLiteral(val string) string {
	escaped := strings.ReplaceAll(val, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `'`, `''`)
	return "'" + escaped + "'"
}

func quotePGStringLiteral(val string) string {
	return "'" + strings.ReplaceAll(val, "'", "''") + "'"
}

func validateTargetColumns(meta TableSafetyMetadata, modified, referenced []string, pkCol string, caseInsensitive bool) error {
	lookup := func(name string) (ColumnMeta, bool) {
		if !caseInsensitive {
			c, ok := meta.Columns[name]
			return c, ok
		}
		for k, v := range meta.Columns {
			if strings.EqualFold(k, name) {
				return v, true
			}
		}
		return ColumnMeta{}, false
	}
	eq := func(a, b string) bool {
		if caseInsensitive {
			return strings.EqualFold(a, b)
		}
		return a == b
	}

	for _, col := range modified {
		if eq(col, pkCol) {
			return fmt.Errorf("%w: modifying primary key column %q is forbidden", ErrPlanRejected, pkCol)
		}
		cm, ok := lookup(col)
		if !ok {
			return fmt.Errorf("%w: column %q does not exist on table %q", ErrPlanRejected, col, meta.TableName)
		}
		if cm.Generated {
			return fmt.Errorf("%w: modifying generated column %q is forbidden", ErrPlanRejected, cm.Name)
		}
	}
	for _, col := range referenced {
		if _, ok := lookup(col); !ok {
			return fmt.Errorf("%w: referenced column %q does not exist on table %q", ErrPlanRejected, col, meta.TableName)
		}
	}
	return nil
}

func buildModifiedColumnTypes(meta TableSafetyMetadata, modified []string, caseInsensitive bool) map[string]string {
	if len(modified) == 0 {
		return nil
	}
	out := make(map[string]string, len(modified))
	for _, col := range modified {
		if cm, ok := lookupColumnMeta(meta.Columns, col, caseInsensitive); ok && cm.DataType != "" {
			out[col] = cm.DataType
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
