package sqlexec

import (
	"fmt"
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/pgsql"
)

// PGRepackDirectiveOptions captures explicitly specified flags parsed from a
// controlled `pg_repack` CLI directive (e.g. `pg_repack --table public.orders
// --only-indexes --wait-timeout 10 --jobs 3 --no-kill-backend`).
type PGRepackDirectiveOptions struct {
	IsCLIDirective bool
	OnlyIndexes    *bool
	WaitTimeoutSec *uint32
	Jobs           *uint32
	NoKillBackend  *bool
}

// ParsePGRepackTarget extracts and strictly validates the single PostgreSQL
// target ("schema"."table") from an explicit pgRepackOptions.targetTable and/or
// controlled SQL / pg_repack directive text before live metadata inspection.
func ParsePGRepackTarget(databaseName, defaultSchema, rawSQL, explicitTarget string) (ParsedDDLTarget, error) {
	target, _, err := ParsePGRepackInput(databaseName, defaultSchema, rawSQL, explicitTarget)
	return target, err
}

// ParsePGRepackInput extracts and strictly validates the single PostgreSQL
// target ("schema"."table") together with any supported CLI directive options
// (`--only-indexes`, `--wait-timeout`, `--jobs`, `--no-kill-backend`). Unknown
// or unconsumed directive tokens are rejected fail-closed.
func ParsePGRepackInput(databaseName, defaultSchema, rawSQL, explicitTarget string) (ParsedDDLTarget, *PGRepackDirectiveOptions, error) {
	normDefaultSchema := defaultSchema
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
			return ParsedDDLTarget{}, nil, err
		}
		hasExplicit = true
		expSchema = s
		expTable = t
	}

	var (
		hasSQL   bool
		sqlSch   string
		sqlTable string
		dirOpts  *PGRepackDirectiveOptions
	)
	if strings.TrimSpace(rawSQL) != "" {
		s, t, opts, err := parsePGRepackTargetAndOptionsFromSQL(rawSQL, normDefaultSchema)
		if err != nil {
			return ParsedDDLTarget{}, nil, err
		}
		hasSQL = true
		sqlSch = s
		sqlTable = t
		dirOpts = opts
	}

	if !hasExplicit && !hasSQL {
		return ParsedDDLTarget{}, nil, fmt.Errorf("%w: pg_repack requires a single target PostgreSQL table", ErrPlanRejected)
	}

	finalSchema := expSchema
	finalTable := expTable
	if hasExplicit && hasSQL {
		if expSchema != sqlSch || expTable != sqlTable {
			return ParsedDDLTarget{}, nil, fmt.Errorf("%w: pgRepackOptions.targetTable %q.%q does not match SQL target %q.%q", ErrPlanRejected, expSchema, expTable, sqlSch, sqlTable)
		}
	} else if hasSQL {
		finalSchema = sqlSch
		finalTable = sqlTable
	}

	if isForbiddenPGSystemSchema(finalSchema) {
		return ParsedDDLTarget{}, nil, fmt.Errorf("%w: system schema %q is forbidden for pg_repack", ErrPlanRejected, finalSchema)
	}
	quotedTarget, ok := model.FormatPGRepackTarget(finalSchema, finalTable)
	if !ok {
		return ParsedDDLTarget{}, nil, fmt.Errorf("%w: invalid PostgreSQL target table identifier", ErrPlanRejected)
	}

	return ParsedDDLTarget{
		DatabaseName: databaseName,
		SchemaName:   finalSchema,
		TableName:    finalTable,
		ObjectName:   quotedTarget,
		DDLSubKind:   model.SQLExecModePGRepack,
	}, dirOpts, nil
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
	if hasDirectivePrefix(lower, "pg_repack") ||
		hasDirectivePrefix(lower, "repack table") ||
		hasDirectivePrefix(lower, "-- pg_repack") {
		return true
	}
	if _, _, err := parsePGQualifiedRelation(stripSingleTrailingUnquotedSemicolon(trimmed), "public"); err == nil {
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

	schemaName := in.TableMeta.SchemaName
	if schemaName == "" {
		schemaName = in.SchemaName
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

func parsePGRepackTargetAndOptionsFromSQL(rawSQL, defaultSchema string) (string, string, *PGRepackDirectiveOptions, error) {
	if len(rawSQL) > maxExecSQLBytes {
		return "", "", nil, fmt.Errorf("%w: SQL exceeds maximum size", ErrPlanRejected)
	}
	for i := 0; i < len(rawSQL); i++ {
		b := rawSQL[i]
		if b == 0 || (b < 0x20 && b != '\t' && b != '\n' && b != '\r') || b == 0x7f {
			return "", "", nil, fmt.Errorf("%w: SQL contains forbidden control bytes", ErrPlanRejected)
		}
	}
	trimmed := strings.TrimSpace(rawSQL)
	if trimmed == "" {
		return "", "", nil, fmt.Errorf("%w: empty pg_repack target", ErrPlanRejected)
	}
	lower := strings.ToLower(trimmed)

	// 1. Controlled pg_repack CLI/directive forms (no multi-statement, no shell metachars,
	// strict option parsing with zero silently discarded trailing tokens).
	if hasDirectivePrefix(lower, "-- pg_repack") {
		rest := strings.TrimSpace(trimmed[len("-- pg_repack"):])
		return parsePGRepackCLIDirective(rest, defaultSchema, true)
	}
	if hasDirectivePrefix(lower, "pg_repack") {
		rest := strings.TrimSpace(trimmed[len("pg_repack"):])
		return parsePGRepackCLIDirective(rest, defaultSchema, false)
	}
	if hasDirectivePrefix(lower, "repack table") {
		rest := strings.TrimSpace(trimmed[len("repack table"):])
		rest = stripSingleTrailingUnquotedSemicolon(rest)
		s, t, err := parsePGQualifiedRelation(rest, defaultSchema)
		return s, t, nil, err
	}

	// 2. Bare qualified/unqualified single relation identifier (including quoted names containing spaces).
	if s, t, err := parsePGQualifiedRelation(stripSingleTrailingUnquotedSemicolon(trimmed), defaultSchema); err == nil {
		return s, t, nil, nil
	}

	// 3. Standard single-table PostgreSQL maintenance statement parsed via pg_query.
	cleanSQL, err := preValidateSQLText(model.DBExecEnginePostgreSQL, rawSQL)
	if err != nil {
		return "", "", nil, err
	}
	if err := pgsql.EnsureInitialized(); err != nil {
		return "", "", nil, fmt.Errorf("%w: postgresql parser initialization failed", ErrPlanRejected)
	}
	tree, err := pgquery.Parse(cleanSQL)
	if err != nil || tree == nil || len(tree.Stmts) != 1 || tree.Stmts[0].GetStmt() == nil {
		return "", "", nil, fmt.Errorf("%w: invalid PostgreSQL target specification for pg_repack", ErrPlanRejected)
	}
	root := tree.Stmts[0].GetStmt()
	switch n := root.Node.(type) {
	case *pg.Node_VacuumStmt:
		rels := n.VacuumStmt.GetRels()
		if len(rels) != 1 || rels[0].GetVacuumRelation() == nil || rels[0].GetVacuumRelation().GetRelation() == nil {
			return "", "", nil, fmt.Errorf("%w: pg_repack requires exactly one target table", ErrPlanRejected)
		}
		rv := rels[0].GetVacuumRelation().GetRelation()
		s, t, rErr := extractPGRepackRangeVar(rv, defaultSchema)
		return s, t, nil, rErr
	case *pg.Node_ReindexStmt:
		if n.ReindexStmt.GetKind() != pg.ReindexObjectType_REINDEX_OBJECT_TABLE || n.ReindexStmt.GetRelation() == nil {
			return "", "", nil, fmt.Errorf("%w: pg_repack REINDEX syntax requires REINDEX TABLE on a single table", ErrPlanRejected)
		}
		s, t, rErr := extractPGRepackRangeVar(n.ReindexStmt.GetRelation(), defaultSchema)
		return s, t, nil, rErr
	case *pg.Node_ClusterStmt:
		if n.ClusterStmt.GetRelation() == nil {
			return "", "", nil, fmt.Errorf("%w: pg_repack CLUSTER syntax requires a single target table", ErrPlanRejected)
		}
		s, t, rErr := extractPGRepackRangeVar(n.ClusterStmt.GetRelation(), defaultSchema)
		return s, t, nil, rErr
	default:
		return "", "", nil, fmt.Errorf("%w: pg_repack accepts only a single target PostgreSQL table (e.g. pgRepackOptions.targetTable, VACUUM, REINDEX TABLE, or pg_repack --table)", ErrPlanRejected)
	}
}

func parsePGRepackCLIDirective(rest, defaultSchema string, allowBareLeadingTarget bool) (string, string, *PGRepackDirectiveOptions, error) {
	cleaned := stripSingleTrailingUnquotedSemicolon(strings.TrimSpace(rest))
	tokens, err := tokenizePGRepackDirective(cleaned)
	if err != nil {
		return "", "", nil, err
	}
	if len(tokens) == 0 {
		return "", "", nil, fmt.Errorf("%w: pg_repack directive must specify --table \"schema\".\"table\"", ErrPlanRejected)
	}

	opts := &PGRepackDirectiveOptions{IsCLIDirective: true}
	var (
		hasTarget bool
		targetRaw string
		startIdx  int
	)

	if allowBareLeadingTarget && !strings.HasPrefix(tokens[0], "-") {
		hasTarget = true
		targetRaw = tokens[0]
		startIdx = 1
	}

	for i := startIdx; i < len(tokens); i++ {
		tok := tokens[i]
		lowerTok := strings.ToLower(tok)
		switch {
		case lowerTok == "--table" || lowerTok == "-t":
			if hasTarget {
				return "", "", nil, fmt.Errorf("%w: duplicate --table option in pg_repack directive", ErrPlanRejected)
			}
			if i+1 >= len(tokens) {
				return "", "", nil, fmt.Errorf("%w: %s requires a target relation argument", ErrPlanRejected, tok)
			}
			i++
			hasTarget = true
			targetRaw = tokens[i]

		case strings.HasPrefix(lowerTok, "--table="):
			if hasTarget {
				return "", "", nil, fmt.Errorf("%w: duplicate --table option in pg_repack directive", ErrPlanRejected)
			}
			val := tok[len("--table="):]
			if val == "" {
				return "", "", nil, fmt.Errorf("%w: --table= requires a target relation argument", ErrPlanRejected)
			}
			hasTarget = true
			targetRaw = val

		case strings.HasPrefix(lowerTok, "-t="):
			if hasTarget {
				return "", "", nil, fmt.Errorf("%w: duplicate --table option in pg_repack directive", ErrPlanRejected)
			}
			val := tok[len("-t="):]
			if val == "" {
				return "", "", nil, fmt.Errorf("%w: -t= requires a target relation argument", ErrPlanRejected)
			}
			hasTarget = true
			targetRaw = val

		case lowerTok == "--only-indexes":
			if opts.OnlyIndexes != nil {
				return "", "", nil, fmt.Errorf("%w: duplicate --only-indexes option in pg_repack directive", ErrPlanRejected)
			}
			v := true
			opts.OnlyIndexes = &v

		case lowerTok == "--no-kill-backend":
			if opts.NoKillBackend != nil {
				return "", "", nil, fmt.Errorf("%w: duplicate --no-kill-backend option in pg_repack directive", ErrPlanRejected)
			}
			v := true
			opts.NoKillBackend = &v

		case lowerTok == "--wait-timeout" || strings.HasPrefix(lowerTok, "--wait-timeout="):
			if opts.WaitTimeoutSec != nil {
				return "", "", nil, fmt.Errorf("%w: duplicate --wait-timeout option in pg_repack directive", ErrPlanRejected)
			}
			var valStr string
			if lowerTok == "--wait-timeout" {
				if i+1 >= len(tokens) {
					return "", "", nil, fmt.Errorf("%w: --wait-timeout requires an integer value between %d and %d", ErrPlanRejected, model.MinPGRepackWaitTimeoutSec, model.MaxPGRepackWaitTimeoutSec)
				}
				i++
				valStr = tokens[i]
			} else {
				valStr = tok[len("--wait-timeout="):]
			}
			val, pErr := parseBoundedPGRepackUint32(valStr, model.MinPGRepackWaitTimeoutSec, model.MaxPGRepackWaitTimeoutSec, "--wait-timeout")
			if pErr != nil {
				return "", "", nil, pErr
			}
			opts.WaitTimeoutSec = &val

		case lowerTok == "--jobs" || strings.HasPrefix(lowerTok, "--jobs="):
			if opts.Jobs != nil {
				return "", "", nil, fmt.Errorf("%w: duplicate --jobs option in pg_repack directive", ErrPlanRejected)
			}
			var valStr string
			if lowerTok == "--jobs" {
				if i+1 >= len(tokens) {
					return "", "", nil, fmt.Errorf("%w: --jobs requires an integer value between %d and %d", ErrPlanRejected, model.MinPGRepackJobs, model.MaxPGRepackJobs)
				}
				i++
				valStr = tokens[i]
			} else {
				valStr = tok[len("--jobs="):]
			}
			val, pErr := parseBoundedPGRepackUint32(valStr, model.MinPGRepackJobs, model.MaxPGRepackJobs, "--jobs")
			if pErr != nil {
				return "", "", nil, pErr
			}
			opts.Jobs = &val

		default:
			return "", "", nil, fmt.Errorf("%w: unsupported pg_repack directive token %q", ErrPlanRejected, tok)
		}
	}

	if !hasTarget {
		return "", "", nil, fmt.Errorf("%w: pg_repack directive must specify --table \"schema\".\"table\"", ErrPlanRejected)
	}
	s, t, rErr := parsePGQualifiedRelation(targetRaw, defaultSchema)
	if rErr != nil {
		return "", "", nil, rErr
	}
	return s, t, opts, nil
}

func parseBoundedPGRepackUint32(raw string, minVal, maxVal uint32, flagName string) (uint32, error) {
	if raw == "" {
		return 0, fmt.Errorf("%w: %s value must be between %d and %d", ErrPlanRejected, flagName, minVal, maxVal)
	}
	var acc uint64
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, fmt.Errorf("%w: %s requires a positive integer between %d and %d", ErrPlanRejected, flagName, minVal, maxVal)
		}
		acc = acc*10 + uint64(raw[i]-'0')
		if acc > uint64(maxVal) {
			return 0, fmt.Errorf("%w: %s must be between %d and %d", ErrPlanRejected, flagName, minVal, maxVal)
		}
	}
	if acc < uint64(minVal) || acc > uint64(maxVal) {
		return 0, fmt.Errorf("%w: %s must be between %d and %d", ErrPlanRejected, flagName, minVal, maxVal)
	}
	return uint32(acc), nil
}

func hasDirectivePrefix(lower, prefix string) bool {
	if !strings.HasPrefix(lower, prefix) {
		return false
	}
	if len(lower) == len(prefix) {
		return true
	}
	next := lower[len(prefix)]
	return next == ' ' || next == '\t' || next == '\r' || next == '\n'
}

func stripSingleTrailingUnquotedSemicolon(s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) == 0 || trimmed[len(trimmed)-1] != ';' {
		return trimmed
	}
	inQuote := false
	for i := 0; i < len(trimmed)-1; i++ {
		if trimmed[i] == '"' {
			if inQuote && i+1 < len(trimmed)-1 && trimmed[i+1] == '"' {
				i++
				continue
			}
			inQuote = !inQuote
		}
	}
	if inQuote {
		return trimmed
	}
	return strings.TrimSpace(trimmed[:len(trimmed)-1])
}

// tokenizePGRepackDirective splits a pg_repack directive into whitespace-separated
// tokens while preserving exact bytes inside double-quoted PostgreSQL identifiers
// (including spaces and escaped "" double quotes).
func tokenizePGRepackDirective(s string) ([]string, error) {
	var tokens []string
	n := len(s)
	i := 0
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
			i++
		}
		if i >= n {
			break
		}
		start := i
		inQuote := false
		for i < n {
			ch := s[i]
			if ch == '"' {
				if inQuote && i+1 < n && s[i+1] == '"' {
					i += 2
					continue
				}
				inQuote = !inQuote
				i++
				continue
			}
			if !inQuote && (ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n') {
				break
			}
			if !inQuote && (ch == ';' || ch == '\'' || ch == '\\' || ch == '|' || ch == '&' || ch == '`' || ch == '$') {
				return nil, fmt.Errorf("%w: pg_repack directive contains forbidden character %q", ErrPlanRejected, ch)
			}
			i++
		}
		if inQuote {
			return nil, fmt.Errorf("%w: unterminated quoted PostgreSQL identifier in pg_repack directive", ErrPlanRejected)
		}
		tokens = append(tokens, s[start:i])
	}
	return tokens, nil
}

func extractPGRepackRangeVar(rv *pg.RangeVar, defaultSchema string) (string, string, error) {
	if rv == nil || rv.GetRelname() == "" {
		return "", "", fmt.Errorf("%w: target table name is required", ErrPlanRejected)
	}
	if rv.GetCatalogname() != "" {
		return "", "", fmt.Errorf("%w: cross-database catalog qualifiers are forbidden", ErrPlanRejected)
	}
	schema := rv.GetSchemaname()
	if schema == "" {
		schema = defaultSchema
	}
	return schema, rv.GetRelname(), nil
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
