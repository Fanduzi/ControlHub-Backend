package sqlexec

import (
	"fmt"
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/pgsql"
)

// ParsePGRepackTarget extracts and strictly validates the single PostgreSQL
// target ("schema"."table") from an explicit pgRepackOptions.targetTable and/or
// controlled SQL / pg_repack directive text before live metadata inspection.
func ParsePGRepackTarget(databaseName, defaultSchema, rawSQL, explicitTarget string) (ParsedDDLTarget, error) {
	normDefaultSchema := strings.TrimSpace(defaultSchema)
	if normDefaultSchema == "" {
		normDefaultSchema = "public"
	}

	var (
		hasExplicit bool
		expSchema   string
		expTable    string
	)
	if strings.TrimSpace(explicitTarget) != "" {
		s, t, err := parsePGQualifiedRelation(explicitTarget, normDefaultSchema)
		if err != nil {
			return ParsedDDLTarget{}, err
		}
		hasExplicit = true
		expSchema = s
		expTable = t
	}

	var (
		hasSQL   bool
		sqlSch   string
		sqlTable string
	)
	if strings.TrimSpace(rawSQL) != "" {
		s, t, err := parsePGRepackTargetFromSQL(rawSQL, normDefaultSchema)
		if err != nil {
			return ParsedDDLTarget{}, err
		}
		hasSQL = true
		sqlSch = s
		sqlTable = t
	}

	if !hasExplicit && !hasSQL {
		return ParsedDDLTarget{}, fmt.Errorf("%w: pg_repack requires a single target PostgreSQL table", ErrPlanRejected)
	}

	finalSchema := expSchema
	finalTable := expTable
	if hasExplicit && hasSQL {
		if expSchema != sqlSch || expTable != sqlTable {
			return ParsedDDLTarget{}, fmt.Errorf("%w: pgRepackOptions.targetTable %q.%q does not match SQL target %q.%q", ErrPlanRejected, expSchema, expTable, sqlSch, sqlTable)
		}
	} else if hasSQL {
		finalSchema = sqlSch
		finalTable = sqlTable
	}

	if isForbiddenPGSystemSchema(finalSchema) {
		return ParsedDDLTarget{}, fmt.Errorf("%w: system schema %q is forbidden for pg_repack", ErrPlanRejected, finalSchema)
	}
	quotedTarget, ok := model.FormatPGRepackTarget(finalSchema, finalTable)
	if !ok {
		return ParsedDDLTarget{}, fmt.Errorf("%w: invalid PostgreSQL target table identifier", ErrPlanRejected)
	}

	return ParsedDDLTarget{
		DatabaseName: databaseName,
		SchemaName:   finalSchema,
		TableName:    finalTable,
		ObjectName:   quotedTarget,
		DDLSubKind:   model.SQLExecModePGRepack,
	}, nil
}

// IsPGRepackDirectiveText reports whether rawSQL is a non-SQL pg_repack
// directive (e.g. `pg_repack --table ...`, `-- pg_repack ...`, `REPACK TABLE ...`,
// or a bare `"schema"."table"` target) rather than standard PostgreSQL SQL.
func IsPGRepackDirectiveText(rawSQL string) bool {
	trimmed := strings.TrimSpace(rawSQL)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "pg_repack ") ||
		strings.HasPrefix(lower, "repack table ") ||
		strings.HasPrefix(lower, "-- pg_repack") {
		return true
	}
	if _, _, err := parsePGQualifiedRelation(strings.TrimSuffix(trimmed, ";"), "public"); err == nil {
		return true
	}
	return false
}

// CompilePGRepackPlan validates the PostgreSQL target, live safety metadata
// (primary, pg_repack extension installed, PK or NOT NULL UNIQUE index), and
// server-enforced bounds (noKillBackend ALWAYS true), emitting one immutable
// pg_repack execution plan step.
func CompilePGRepackPlan(in CompileInput) ([]model.SQLExecPlanStep, error) {
	if !strings.EqualFold(strings.TrimSpace(in.Engine), model.DBExecEnginePostgreSQL) {
		return nil, fmt.Errorf("%w: pg_repack is only supported on PostgreSQL targets", ErrPlanRejected)
	}
	opts := in.Bounds.PGRepackOptions
	if opts == nil {
		opts = &model.SQLExecPGRepackBounds{
			WaitTimeoutSec: model.DefaultPGRepackWaitTimeoutSec,
			Jobs:           model.DefaultPGRepackJobs,
			NoKillBackend:  true,
		}
	}
	// Defense in depth: noKillBackend is ALWAYS server-forced true.
	normalizedOpts := model.SQLExecPGRepackBounds{
		OnlyIndexes:    opts.OnlyIndexes,
		WaitTimeoutSec: opts.WaitTimeoutSec,
		Jobs:           opts.Jobs,
		NoKillBackend:  true,
	}
	in.Bounds.PGRepackOptions = &normalizedOpts

	if err := VerifyPGRepackLiveSafety(in.TableMeta, in.Bounds); err != nil {
		return nil, err
	}

	schemaName := strings.TrimSpace(in.TableMeta.SchemaName)
	if schemaName == "" {
		schemaName = strings.TrimSpace(in.SchemaName)
	}
	if schemaName == "" {
		schemaName = "public"
	}
	if isForbiddenPGSystemSchema(schemaName) {
		return nil, fmt.Errorf("%w: system schema %q is forbidden for pg_repack", ErrPlanRejected, schemaName)
	}
	quotedTarget, ok := model.FormatPGRepackTarget(schemaName, in.TableMeta.TableName)
	if !ok {
		return nil, fmt.Errorf("%w: invalid PostgreSQL table identifier", ErrPlanRejected)
	}

	subKind := "pg_repack_table"
	rendered := fmt.Sprintf(
		"pg_repack --table %s --wait-timeout %d --jobs %d --no-kill-backend",
		quotedTarget, normalizedOpts.WaitTimeoutSec, normalizedOpts.Jobs,
	)
	if normalizedOpts.OnlyIndexes {
		subKind = "pg_repack_indexes"
		rendered += " --only-indexes"
	}

	step := model.SQLExecPlanStep{
		Ordinal:       1,
		Kind:          model.SQLExecModePGRepack,
		DDLSubKind:    subKind,
		DatabaseName:  in.DatabaseName,
		SchemaName:    schemaName,
		TableName:     in.TableMeta.TableName,
		ObjectName:    quotedTarget,
		StorageEngine: in.TableMeta.StorageEngine,
		RenderedSQL:   rendered,
	}
	return []model.SQLExecPlanStep{step}, nil
}

// VerifyPGRepackLiveSafety enforces every live PostgreSQL safety gate required
// by pg_repack at both compile time and runner pre-execution time:
//  1. Target is PostgreSQL primary (NOT pg_is_in_recovery()).
//  2. pg_repack extension is installed in the target database (pg_extension).
//  3. Target table exists, is a permanent base table, and has a PRIMARY KEY or
//     NOT NULL UNIQUE index.
//  4. Bounded pgRepackOptions (waitTimeoutSec 10..300, jobs 1..4, noKillBackend=true).
func VerifyPGRepackLiveSafety(meta TableSafetyMetadata, bounds model.SQLExecPlanBounds) error {
	if !strings.EqualFold(strings.TrimSpace(meta.Engine), model.DBExecEnginePostgreSQL) {
		return fmt.Errorf("%w: pg_repack is only supported on PostgreSQL (got %q)", ErrPlanRejected, meta.Engine)
	}
	if strings.TrimSpace(meta.PGRecoveryProbeError) != "" {
		return fmt.Errorf("%w: %s", ErrPlanRejected, meta.PGRecoveryProbeError)
	}
	if meta.IsReplica {
		return fmt.Errorf("%w: pg_repack requires a writable PostgreSQL primary (target is in recovery)", ErrPlanRejected)
	}
	if strings.TrimSpace(meta.PGRepackExtVersion) == "" {
		return fmt.Errorf("%w: pg_repack extension is not installed in target database %q", ErrPlanRejected, meta.DatabaseName)
	}
	if !meta.Exists {
		return fmt.Errorf("%w: target table %q.%q does not exist in %q", ErrPlanRejected, meta.SchemaName, meta.TableName, meta.DatabaseName)
	}
	if !meta.IsBaseTable {
		return fmt.Errorf("%w: target %q.%q must be an ordinary base table", ErrPlanRejected, meta.SchemaName, meta.TableName)
	}
	if meta.StorageEngine != "permanent" {
		return fmt.Errorf("%w: target table %q.%q must be a permanent table (got %q)", ErrPlanRejected, meta.SchemaName, meta.TableName, meta.StorageEngine)
	}
	if len(effectiveNonNullUniqueKeys(meta)) == 0 {
		return fmt.Errorf("%w: pg_repack requires a PRIMARY KEY or NOT NULL UNIQUE index on %q.%q", ErrPlanRejected, meta.SchemaName, meta.TableName)
	}
	if bounds.PGRepackOptions != nil {
		if bounds.PGRepackOptions.WaitTimeoutSec < model.MinPGRepackWaitTimeoutSec || bounds.PGRepackOptions.WaitTimeoutSec > model.MaxPGRepackWaitTimeoutSec {
			return fmt.Errorf("%w: pgRepackOptions.waitTimeoutSec must be between %d and %d", ErrPlanRejected, model.MinPGRepackWaitTimeoutSec, model.MaxPGRepackWaitTimeoutSec)
		}
		if bounds.PGRepackOptions.Jobs < model.MinPGRepackJobs || bounds.PGRepackOptions.Jobs > model.MaxPGRepackJobs {
			return fmt.Errorf("%w: pgRepackOptions.jobs must be between %d and %d", ErrPlanRejected, model.MinPGRepackJobs, model.MaxPGRepackJobs)
		}
		if !bounds.PGRepackOptions.NoKillBackend {
			return fmt.Errorf("%w: pgRepackOptions.noKillBackend must be true", ErrPlanRejected)
		}
	}
	return nil
}

func parsePGRepackTargetFromSQL(rawSQL, defaultSchema string) (string, string, error) {
	if len(rawSQL) > maxExecSQLBytes {
		return "", "", fmt.Errorf("%w: SQL exceeds maximum size", ErrPlanRejected)
	}
	for i := 0; i < len(rawSQL); i++ {
		b := rawSQL[i]
		if b == 0 || (b < 0x20 && b != '\t' && b != '\n' && b != '\r') || b == 0x7f {
			return "", "", fmt.Errorf("%w: SQL contains forbidden control bytes", ErrPlanRejected)
		}
	}
	trimmed := strings.TrimSpace(rawSQL)
	if trimmed == "" {
		return "", "", fmt.Errorf("%w: empty pg_repack target", ErrPlanRejected)
	}
	lower := strings.ToLower(trimmed)

	// 1. Controlled pg_repack CLI/directive forms (no multi-statement, no shell metachars).
	if strings.HasPrefix(lower, "-- pg_repack") {
		rest := strings.TrimSpace(trimmed[len("-- pg_repack"):])
		rest = strings.TrimSpace(strings.TrimSuffix(rest, ";"))
		if strings.HasPrefix(strings.ToLower(rest), "--table=") {
			rest = strings.TrimSpace(rest[len("--table="):])
		} else if strings.HasPrefix(strings.ToLower(rest), "--table ") {
			rest = strings.TrimSpace(rest[len("--table "):])
		}
		if idx := findPGTargetTokenEnd(rest); idx > 0 {
			rest = strings.TrimSpace(rest[:idx])
		}
		return parsePGQualifiedRelation(rest, defaultSchema)
	}
	if strings.HasPrefix(lower, "pg_repack ") {
		rest := strings.TrimSpace(trimmed[len("pg_repack "):])
		rest = strings.TrimSpace(strings.TrimSuffix(rest, ";"))
		lowerRest := strings.ToLower(rest)
		switch {
		case strings.HasPrefix(lowerRest, "--table="):
			rest = strings.TrimSpace(rest[len("--table="):])
		case strings.HasPrefix(lowerRest, "--table "):
			rest = strings.TrimSpace(rest[len("--table "):])
		case strings.HasPrefix(lowerRest, "-t "):
			rest = strings.TrimSpace(rest[len("-t "):])
		default:
			return "", "", fmt.Errorf("%w: pg_repack directive must specify --table \"schema\".\"table\"", ErrPlanRejected)
		}
		if idx := findPGTargetTokenEnd(rest); idx > 0 {
			rest = strings.TrimSpace(rest[:idx])
		}
		return parsePGQualifiedRelation(rest, defaultSchema)
	}
	if strings.HasPrefix(lower, "repack table ") {
		rest := strings.TrimSpace(trimmed[len("repack table "):])
		rest = strings.TrimSpace(strings.TrimSuffix(rest, ";"))
		return parsePGQualifiedRelation(rest, defaultSchema)
	}

	// 2. Bare qualified/unqualified single relation identifier.
	if !strings.ContainsAny(trimmed, " \t\n\r") {
		if s, t, err := parsePGQualifiedRelation(strings.TrimSuffix(trimmed, ";"), defaultSchema); err == nil {
			return s, t, nil
		}
	}

	// 3. Standard single-table PostgreSQL maintenance statement parsed via pg_query.
	cleanSQL, err := preValidateSQLText(model.DBExecEnginePostgreSQL, rawSQL)
	if err != nil {
		return "", "", err
	}
	if err := pgsql.EnsureInitialized(); err != nil {
		return "", "", fmt.Errorf("%w: postgresql parser initialization failed", ErrPlanRejected)
	}
	tree, err := pgquery.Parse(cleanSQL)
	if err != nil || tree == nil || len(tree.Stmts) != 1 || tree.Stmts[0].GetStmt() == nil {
		return "", "", fmt.Errorf("%w: invalid PostgreSQL target specification for pg_repack", ErrPlanRejected)
	}
	root := tree.Stmts[0].GetStmt()
	switch n := root.Node.(type) {
	case *pg.Node_VacuumStmt:
		rels := n.VacuumStmt.GetRels()
		if len(rels) != 1 || rels[0].GetVacuumRelation() == nil || rels[0].GetVacuumRelation().GetRelation() == nil {
			return "", "", fmt.Errorf("%w: pg_repack requires exactly one target table", ErrPlanRejected)
		}
		rv := rels[0].GetVacuumRelation().GetRelation()
		return extractPGRepackRangeVar(rv, defaultSchema)
	case *pg.Node_ReindexStmt:
		if n.ReindexStmt.GetKind() != pg.ReindexObjectType_REINDEX_OBJECT_TABLE || n.ReindexStmt.GetRelation() == nil {
			return "", "", fmt.Errorf("%w: pg_repack REINDEX syntax requires REINDEX TABLE on a single table", ErrPlanRejected)
		}
		return extractPGRepackRangeVar(n.ReindexStmt.GetRelation(), defaultSchema)
	case *pg.Node_ClusterStmt:
		if n.ClusterStmt.GetRelation() == nil {
			return "", "", fmt.Errorf("%w: pg_repack CLUSTER syntax requires a single target table", ErrPlanRejected)
		}
		return extractPGRepackRangeVar(n.ClusterStmt.GetRelation(), defaultSchema)
	default:
		return "", "", fmt.Errorf("%w: pg_repack accepts only a single target PostgreSQL table (e.g. pgRepackOptions.targetTable, VACUUM, REINDEX TABLE, or pg_repack --table)", ErrPlanRejected)
	}
}

func extractPGRepackRangeVar(rv *pg.RangeVar, defaultSchema string) (string, string, error) {
	if rv == nil || strings.TrimSpace(rv.GetRelname()) == "" {
		return "", "", fmt.Errorf("%w: target table name is required", ErrPlanRejected)
	}
	if strings.TrimSpace(rv.GetCatalogname()) != "" {
		return "", "", fmt.Errorf("%w: cross-database catalog qualifiers are forbidden", ErrPlanRejected)
	}
	schema := strings.TrimSpace(rv.GetSchemaname())
	if schema == "" {
		schema = defaultSchema
	}
	return schema, rv.GetRelname(), nil
}

// findPGTargetTokenEnd locates the first unquoted whitespace (e.g. before
// `--wait-timeout`) in a pg_repack --table <target> [flags...] directive.
func findPGTargetTokenEnd(s string) int {
	inQuote := false
	for i := 0; i < len(s); i++ {
		if s[i] == '"' {
			if inQuote && i+1 < len(s) && s[i+1] == '"' {
				i++
				continue
			}
			inQuote = !inQuote
			continue
		}
		if !inQuote && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
			return i
		}
	}
	return len(s)
}

// parsePGQualifiedRelation strictly parses a single PostgreSQL relation
// identifier: `"schema"."table"`, `schema.table`, `"table"`, or `table`.
func parsePGQualifiedRelation(raw, defaultSchema string) (string, string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", fmt.Errorf("%w: target table is empty", ErrPlanRejected)
	}
	for i := 0; i < len(s); i++ {
		if s[i] == 0 || s[i] < 0x20 || s[i] == 0x7f || s[i] == ';' {
			return "", "", fmt.Errorf("%w: target table contains forbidden characters", ErrPlanRejected)
		}
	}
	first, rest, err := readPGIdentPart(s)
	if err != nil {
		return "", "", err
	}
	if rest == "" {
		if first == "" {
			return "", "", fmt.Errorf("%w: target table name is empty", ErrPlanRejected)
		}
		return defaultSchema, first, nil
	}
	if rest[0] != '.' {
		return "", "", fmt.Errorf("%w: invalid qualified PostgreSQL table %q", ErrPlanRejected, raw)
	}
	second, tail, err := readPGIdentPart(rest[1:])
	if err != nil {
		return "", "", err
	}
	if tail != "" {
		return "", "", fmt.Errorf("%w: cross-database or multi-part target %q is forbidden", ErrPlanRejected, raw)
	}
	if first == "" || second == "" {
		return "", "", fmt.Errorf("%w: schema and table names must be non-empty", ErrPlanRejected)
	}
	return first, second, nil
}

func readPGIdentPart(s string) (ident string, rest string, err error) {
	if s == "" {
		return "", "", fmt.Errorf("%w: empty PostgreSQL identifier", ErrPlanRejected)
	}
	if s[0] == '"' {
		var b strings.Builder
		i := 1
		closed := false
		for i < len(s) {
			if s[i] == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					b.WriteByte('"')
					i += 2
					continue
				}
				closed = true
				i++
				break
			}
			b.WriteByte(s[i])
			i++
		}
		if !closed {
			return "", "", fmt.Errorf("%w: unterminated quoted PostgreSQL identifier", ErrPlanRejected)
		}
		val := b.String()
		if val == "" || len(val) > 128 {
			return "", "", fmt.Errorf("%w: PostgreSQL identifier length out of bounds", ErrPlanRejected)
		}
		return val, s[i:], nil
	}
	// Unquoted PG identifier: [A-Za-z_][A-Za-z0-9_$]* folded to lowercase per PG rules.
	if !((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z') || s[0] == '_') {
		return "", "", fmt.Errorf("%w: invalid unquoted PostgreSQL identifier %q", ErrPlanRejected, s)
	}
	i := 1
	for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= '0' && s[i] <= '9') || s[i] == '_' || s[i] == '$') {
		i++
	}
	val := strings.ToLower(s[:i])
	if len(val) > 128 {
		return "", "", fmt.Errorf("%w: PostgreSQL identifier length out of bounds", ErrPlanRejected)
	}
	return val, s[i:], nil
}

func isForbiddenPGSystemSchema(schema string) bool {
	return schema == "pg_catalog" ||
		schema == "information_schema" ||
		strings.HasPrefix(schema, "pg_toast") ||
		strings.HasPrefix(schema, "pg_temp")
}
