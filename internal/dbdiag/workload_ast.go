package dbdiag

import (
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
	"google.golang.org/protobuf/reflect/protoreflect"
	"vitess.io/vitess/go/vt/sqlparser"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/pgsql"
)

// WorkloadTableRef identifies a physical business table resolved from SQL AST.
type WorkloadTableRef struct {
	DatabaseName string
	TableName    string
}

// Key returns the canonical "<db>.<table>" or "<table>" representation.
func (r WorkloadTableRef) Key() string {
	return model.FormatTableKey(r.DatabaseName, r.TableName)
}

// WorkloadASTAttribution holds deterministic AST write-target vs read-only
// table attribution for one SQL statement digest.
type WorkloadASTAttribution struct {
	OpType                   string
	WriteTargets             []WorkloadTableRef
	ModifyingCTEWriteTargets []WorkloadTableRef
	ReadOnlyJoinedTables     []WorkloadTableRef
	ReadTables               []WorkloadTableRef
	WriteTargetConfirmed     bool
	Parsed                   bool
}

var (
	reMySQLDigestEllipsisIn      = regexp.MustCompile(`(?i)\bIN\s*\(\s*(?:\?\s*,?\s*)?(?:/\*[^*]*\*/\s*)?\.\.\.\s*\)`)
	reMySQLDigestPlusPlaceholder = regexp.MustCompile(`\(\s*\?\+\s*\)`)
	reMySQLDigestTrailingDots    = regexp.MustCompile(`,\s*\.\.\.\s*\)`)
	reMySQLDigestBareDots        = regexp.MustCompile(`\(\s*\.\.\.\s*\)`)
	reMySQLValuesDots            = regexp.MustCompile(`(?i)\bVALUES\s*\([^)]*\)\s*(?:,\s*\.\.\.)+`)
	reLeadingCommentStrip        = regexp.MustCompile(`(?s)/\*.*?\*/`)
)

// IsWorkloadSystemSchemaForEngine reports whether schemaName is an
// engine-internal system schema for engine that must be excluded from business
// workload attribution. Evaluated strictly against AST-resolved schema
// qualifiers (not table aliases such as `SELECT sys.id FROM systems AS sys`).
func IsWorkloadSystemSchemaForEngine(engine, schemaName string) bool {
	s := strings.ToLower(strings.TrimSpace(schemaName))
	if s == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBDiagEnginePostgreSQL:
		if s == "pg_catalog" || s == "information_schema" || s == "pg_toast" {
			return true
		}
		return strings.HasPrefix(s, "pg_toast") || strings.HasPrefix(s, "pg_temp")
	case model.DBDiagEngineMySQL, model.DBDiagEngineTiDB:
		switch s {
		case "mysql", "information_schema", "performance_schema", "sys", "metrics_schema":
			return true
		}
		return false
	default:
		return IsWorkloadSystemSchema(schemaName)
	}
}

// IsWorkloadSystemSchema reports whether schemaName is an engine-internal
// system schema in any supported engine family. Prefer
// IsWorkloadSystemSchemaForEngine whenever the engine is known.
func IsWorkloadSystemSchema(schemaName string) bool {
	s := strings.ToLower(strings.TrimSpace(schemaName))
	if s == "" {
		return false
	}
	switch s {
	case "mysql", "information_schema", "performance_schema", "sys",
		"pg_catalog", "pg_toast", "metrics_schema":
		return true
	}
	return strings.HasPrefix(s, "pg_toast") || strings.HasPrefix(s, "pg_temp")
}

// SanitizeWorkloadDigestText strips comments, masks all residual string,
// numeric, bit, hex, and dollar-quoted SQL literals, collapses whitespace, and
// truncates to max 512 runes so raw parameter values are never persisted or
// returned.
func SanitizeWorkloadDigestText(engine, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if lower == "<insufficient privilege>" || lower == "<query string not available>" {
		return ""
	}
	placeholder := "?"
	isPG := strings.EqualFold(strings.TrimSpace(engine), model.DBDiagEnginePostgreSQL)
	if isPG {
		placeholder = "$?"
	}

	var b strings.Builder
	b.Grow(min(len(trimmed), model.MaxDBWorkloadDigestText))

	n := len(trimmed)
	i := 0
	for i < n {
		ch := trimmed[i]

		// Strip block comments /* ... */.
		if ch == '/' && i+1 < n && trimmed[i+1] == '*' {
			end := strings.Index(trimmed[i+2:], "*/")
			if end < 0 {
				break
			}
			b.WriteByte(' ')
			i += 2 + end + 2
			continue
		}
		// Strip -- line comments.
		if ch == '-' && i+1 < n && trimmed[i+1] == '-' {
			nl := strings.IndexByte(trimmed[i+2:], '\n')
			if nl < 0 {
				break
			}
			b.WriteByte(' ')
			i += 2 + nl + 1
			continue
		}
		// Strip MySQL/TiDB # line comments.
		if !isPG && ch == '#' {
			nl := strings.IndexByte(trimmed[i+1:], '\n')
			if nl < 0 {
				break
			}
			b.WriteByte(' ')
			i += 1 + nl + 1
			continue
		}

		// Preserve backtick-quoted identifiers (MySQL/TiDB).
		if ch == '`' {
			start := i
			i++
			for i < n {
				if trimmed[i] == '`' {
					if i+1 < n && trimmed[i+1] == '`' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			b.WriteString(trimmed[start:i])
			continue
		}

		// Preserve double-quoted identifiers in PostgreSQL; mask double-quoted
		// strings in MySQL/TiDB unless ANSI_QUOTES is unknown (masking is safer).
		if ch == '"' {
			if isPG {
				start := i
				i++
				for i < n {
					if trimmed[i] == '"' {
						if i+1 < n && trimmed[i+1] == '"' {
							i += 2
							continue
						}
						i++
						break
					}
					i++
				}
				b.WriteString(trimmed[start:i])
				continue
			}
			// In MySQL/TiDB, double-quoted literals can carry PII.
			i++
			for i < n {
				if trimmed[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if trimmed[i] == '"' {
					if i+1 < n && trimmed[i+1] == '"' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			b.WriteString(placeholder)
			continue
		}

		// Mask single-quoted string literals (and E'...' / X'...' / B'...' / N'...').
		if (ch == 'x' || ch == 'X' || ch == 'b' || ch == 'B' || ch == 'e' || ch == 'E' || ch == 'n' || ch == 'N') &&
			i+1 < n && trimmed[i+1] == '\'' && (i == 0 || !isIdentChar(trimmed[i-1])) {
			i += 2
			for i < n {
				if trimmed[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if trimmed[i] == '\'' {
					if i+1 < n && trimmed[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			b.WriteString(placeholder)
			continue
		}
		if ch == '\'' {
			i++
			for i < n {
				if trimmed[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if trimmed[i] == '\'' {
					if i+1 < n && trimmed[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			b.WriteString(placeholder)
			continue
		}

		// PostgreSQL positional params ($1, $2) vs dollar-quoted strings ($$...$$, $tag$...$tag$).
		if isPG && ch == '$' {
			// Check positional parameter $123.
			if i+1 < n && trimmed[i+1] >= '0' && trimmed[i+1] <= '9' {
				start := i
				i += 2
				for i < n && trimmed[i] >= '0' && trimmed[i] <= '9' {
					i++
				}
				b.WriteString(trimmed[start:i])
				continue
			}
			// Check dollar-quoted string $tag$...$tag$.
			j := i + 1
			for j < n && (isIdentChar(trimmed[j]) && trimmed[j] != '$') {
				j++
			}
			if j < n && trimmed[j] == '$' {
				tag := trimmed[i : j+1]
				end := strings.Index(trimmed[j+1:], tag)
				if end < 0 {
					b.WriteString(placeholder)
					break
				}
				b.WriteString(placeholder)
				i = j + 1 + end + len(tag)
				continue
			}
		}

		// Mask hex literals 0x... and numeric literals (not part of identifiers).
		if ch >= '0' && ch <= '9' && (i == 0 || !isIdentChar(trimmed[i-1])) {
			if ch == '0' && i+1 < n && (trimmed[i+1] == 'x' || trimmed[i+1] == 'X') {
				i += 2
				for i < n && isHexDigit(trimmed[i]) {
					i++
				}
				b.WriteString(placeholder)
				continue
			}
			i++
			for i < n && ((trimmed[i] >= '0' && trimmed[i] <= '9') || trimmed[i] == '.') {
				i++
			}
			if i < n && (trimmed[i] == 'e' || trimmed[i] == 'E') {
				j := i + 1
				if j < n && (trimmed[j] == '+' || trimmed[j] == '-') {
					j++
				}
				if j < n && trimmed[j] >= '0' && trimmed[j] <= '9' {
					i = j
					for i < n && trimmed[i] >= '0' && trimmed[i] <= '9' {
						i++
					}
				}
			}
			b.WriteString(placeholder)
			continue
		}

		// Replace control characters with space.
		if ch < 0x20 || ch == 0x7f {
			b.WriteByte(' ')
			i++
			continue
		}

		b.WriteByte(ch)
		i++
	}

	collapsed := strings.Join(strings.Fields(b.String()), " ")
	return truncateRunes(collapsed, model.MaxDBWorkloadDigestText)
}

func isIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$'
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var out strings.Builder
	out.Grow(maxRunes)
	count := 0
	for _, r := range s {
		if unicode.IsControl(r) {
			continue
		}
		if count >= maxRunes {
			break
		}
		out.WriteRune(r)
		count++
	}
	return strings.TrimSpace(out.String())
}

// normalizeDigestForAST rewrites MySQL/TiDB/PG digest ellipsis forms such as
// `IN ( ... )`, `IN (?, ...)`, `VALUES (?+)`, and `VALUES (...), ...` into
// syntactically valid SQL before passing to the engine-native AST parser.
func normalizeDigestForAST(engine, raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	isPG := strings.EqualFold(strings.TrimSpace(engine), model.DBDiagEnginePostgreSQL)
	ph := "?"
	if isPG {
		ph = "$1"
	}
	// Remove engine ellipsis comments like `/* , ... */` first.
	s = reLeadingCommentStrip.ReplaceAllString(s, " ")
	s = reMySQLDigestEllipsisIn.ReplaceAllString(s, "IN ("+ph+")")
	s = reMySQLDigestPlusPlaceholder.ReplaceAllString(s, "("+ph+")")
	s = reMySQLValuesDots.ReplaceAllString(s, "VALUES ("+ph+")")
	s = reMySQLDigestTrailingDots.ReplaceAllString(s, ")")
	s = reMySQLDigestBareDots.ReplaceAllString(s, "("+ph+")")
	// Replace any standalone `...` trailing token (e.g. engine-truncated digest).
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "..."))
	return s
}

// AnalyzeSQLWorkloadAST parses a normalized SQL digest using the engine's
// native AST parser (vitess sqlparser for MySQL/TiDB, wasilibs/go-pgquery for
// PostgreSQL) and cleanly separates true write-target tables from read-only
// joined or source tables, filtering out engine system schemas without ever
// dropping business table aliases like `systems AS sys`.
func AnalyzeSQLWorkloadAST(engine, digestSQL, defaultSchema string) WorkloadASTAttribution {
	eng := strings.ToLower(strings.TrimSpace(engine))
	defSchema := strings.TrimSpace(defaultSchema)
	if IsWorkloadSystemSchemaForEngine(eng, defSchema) {
		defSchema = ""
	}
	normalized := normalizeDigestForAST(eng, digestSQL)
	if normalized == "" {
		return WorkloadASTAttribution{}
	}
	switch eng {
	case model.DBDiagEnginePostgreSQL:
		return analyzePGWorkloadAST(normalized, defSchema)
	case model.DBDiagEngineMySQL, model.DBDiagEngineTiDB:
		return analyzeMySQLWorkloadAST(eng, normalized, defSchema)
	default:
		return WorkloadASTAttribution{}
	}
}

var (
	workloadMySQLParserOnce sync.Once
	workloadMySQLParser     *sqlparser.Parser
	workloadMySQLParserErr  error
)

func getWorkloadMySQLParser() (*sqlparser.Parser, error) {
	workloadMySQLParserOnce.Do(func() {
		workloadMySQLParser, workloadMySQLParserErr = sqlparser.New(sqlparser.Options{MySQLServerVersion: "8.0.40"})
	})
	return workloadMySQLParser, workloadMySQLParserErr
}

func analyzeMySQLWorkloadAST(engine, normalizedSQL, defaultSchema string) WorkloadASTAttribution {
	parser, err := getWorkloadMySQLParser()
	if err != nil || parser == nil {
		return WorkloadASTAttribution{}
	}
	stmt, err := parser.Parse(normalizedSQL)
	if err != nil || stmt == nil {
		return WorkloadASTAttribution{}
	}

	out := WorkloadASTAttribution{Parsed: true}
	var writeRaw, readRaw []WorkloadTableRef

	switch s := stmt.(type) {
	case *sqlparser.Update:
		out.OpType = model.DBWorkloadOpUpdate
		w, r, confirmed := extractMySQLUpdateTargets(engine, s, defaultSchema)
		writeRaw = w
		readRaw = r
		out.WriteTargetConfirmed = confirmed && len(w) > 0

	case *sqlparser.Delete:
		out.OpType = model.DBWorkloadOpDelete
		w, r, confirmed := extractMySQLDeleteTargets(engine, s, defaultSchema)
		writeRaw = w
		readRaw = r
		out.WriteTargetConfirmed = confirmed && len(w) > 0

	case *sqlparser.Insert:
		// Both INSERT and REPLACE parse as *sqlparser.Insert in vitess.
		out.OpType = model.DBWorkloadOpInsert
		if s.Table != nil {
			if tn, ok := s.Table.Expr.(sqlparser.TableName); ok {
				if ref, ok := resolveMySQLTableRef(engine, tn, defaultSchema, nil); ok {
					writeRaw = append(writeRaw, ref)
				}
			}
		}
		if ts, ok := s.Rows.(sqlparser.TableStatement); ok {
			readRaw = append(readRaw, extractMySQLTableStatementReads(engine, ts, defaultSchema, nil)...)
		} else {
			readRaw = append(readRaw, extractMySQLSubqueryReads(engine, s.Rows, defaultSchema, nil)...)
		}
		readRaw = append(readRaw, extractMySQLSubqueryReads(engine, s.OnDup, defaultSchema, nil)...)
		out.WriteTargetConfirmed = len(writeRaw) > 0

	case *sqlparser.Select:
		out.OpType = model.DBWorkloadOpSelect
		out.ReadTables = dedupWorkloadTableRefs(extractMySQLTableStatementReads(engine, s, defaultSchema, nil))
		return out

	case *sqlparser.Union:
		out.OpType = model.DBWorkloadOpSelect
		out.ReadTables = dedupWorkloadTableRefs(extractMySQLTableStatementReads(engine, s, defaultSchema, nil))
		return out

	default:
		// Ignore DDL/admin/transaction statements (SHOW, SET, BEGIN, ALTER, etc.).
		return WorkloadASTAttribution{Parsed: true}
	}

	out.WriteTargets = dedupWorkloadTableRefs(writeRaw)
	writeSet := make(map[string]struct{}, len(out.WriteTargets))
	for _, w := range out.WriteTargets {
		writeSet[w.Key()] = struct{}{}
	}
	filteredReadOnly := make([]WorkloadTableRef, 0, len(readRaw))
	for _, r := range dedupWorkloadTableRefs(readRaw) {
		if _, isWrite := writeSet[r.Key()]; isWrite {
			continue
		}
		filteredReadOnly = append(filteredReadOnly, r)
	}
	out.ReadOnlyJoinedTables = filteredReadOnly
	return out
}

type mysqlTableEntry struct {
	ate *sqlparser.AliasedTableExpr
	tn  sqlparser.TableName
	ref WorkloadTableRef
}

func extractMySQLUpdateTargets(engine string, u *sqlparser.Update, defaultSchema string) ([]WorkloadTableRef, []WorkloadTableRef, bool) {
	if u == nil {
		return nil, nil, false
	}
	var reads []WorkloadTableRef
	ctes := cloneWorkloadCTESet(nil)
	if u.With != nil {
		if u.With.Recursive {
			ctes = collectMySQLCTENames(u.With, ctes)
		}
		for _, cte := range u.With.CTEs {
			if cte == nil {
				continue
			}
			if cte.Subquery != nil {
				reads = append(reads, extractMySQLTableStatementReads(engine, cte.Subquery, defaultSchema, ctes)...)
			}
			if name := strings.ToLower(strings.TrimSpace(cte.ID.String())); name != "" {
				ctes[name] = true
			}
		}
	}

	entries, extraReads := collectMySQLTableExprEntries(engine, u.TableExprs, defaultSchema, ctes)
	reads = append(reads, extraReads...)
	reads = append(reads, extractMySQLSubqueryReads(engine, u.Exprs, defaultSchema, ctes)...)
	reads = append(reads, extractMySQLSubqueryReads(engine, u.Where, defaultSchema, ctes)...)
	reads = append(reads, extractMySQLSubqueryReads(engine, u.OrderBy, defaultSchema, ctes)...)

	if len(entries) == 0 {
		return nil, reads, false
	}
	if len(entries) == 1 {
		return []WorkloadTableRef{entries[0].ref}, reads, true
	}

	mutatedKeys := make(map[string]bool)
	hasUnqualified := len(u.Exprs) == 0
	for _, expr := range u.Exprs {
		if expr == nil || expr.Name == nil {
			hasUnqualified = true
			continue
		}
		if expr.Name.Qualifier.IsEmpty() {
			hasUnqualified = true
			continue
		}
		for _, k := range workloadMySQLTableKeys(expr.Name.Qualifier) {
			mutatedKeys[k] = true
		}
	}

	var writes []WorkloadTableRef
	var unmatched []WorkloadTableRef
	for _, e := range entries {
		if workloadMySQLAliasedMatches(e.ate, e.tn, mutatedKeys) {
			writes = append(writes, e.ref)
		} else {
			unmatched = append(unmatched, e.ref)
		}
	}
	// When a joined UPDATE contains unqualified SET assignments, column
	// ownership cannot be uniquely resolved without schema metadata. Never
	// guess the leftmost table and never label unresolved joined tables as
	// read-only.
	if hasUnqualified {
		if len(writes) == 0 {
			return nil, reads, false
		}
		return writes, reads, false
	}
	reads = append(reads, unmatched...)
	return writes, reads, len(writes) > 0
}

func extractMySQLDeleteTargets(engine string, d *sqlparser.Delete, defaultSchema string) ([]WorkloadTableRef, []WorkloadTableRef, bool) {
	if d == nil {
		return nil, nil, false
	}
	var reads []WorkloadTableRef
	ctes := cloneWorkloadCTESet(nil)
	if d.With != nil {
		if d.With.Recursive {
			ctes = collectMySQLCTENames(d.With, ctes)
		}
		for _, cte := range d.With.CTEs {
			if cte == nil {
				continue
			}
			if cte.Subquery != nil {
				reads = append(reads, extractMySQLTableStatementReads(engine, cte.Subquery, defaultSchema, ctes)...)
			}
			if name := strings.ToLower(strings.TrimSpace(cte.ID.String())); name != "" {
				ctes[name] = true
			}
		}
	}

	entries, extraReads := collectMySQLTableExprEntries(engine, d.TableExprs, defaultSchema, ctes)
	reads = append(reads, extraReads...)
	reads = append(reads, extractMySQLSubqueryReads(engine, d.Where, defaultSchema, ctes)...)
	reads = append(reads, extractMySQLSubqueryReads(engine, d.OrderBy, defaultSchema, ctes)...)

	if len(entries) == 0 {
		return nil, reads, false
	}
	if len(d.Targets) == 0 {
		if len(entries) == 1 {
			return []WorkloadTableRef{entries[0].ref}, reads, true
		}
		writes := make([]WorkloadTableRef, 0, len(entries))
		for _, e := range entries {
			writes = append(writes, e.ref)
		}
		return writes, reads, true
	}

	targetKeys := make(map[string]bool, len(d.Targets)*2)
	for _, tn := range d.Targets {
		for _, k := range workloadMySQLTableKeys(tn) {
			targetKeys[k] = true
		}
	}
	var writes []WorkloadTableRef
	for _, e := range entries {
		if workloadMySQLAliasedMatches(e.ate, e.tn, targetKeys) {
			writes = append(writes, e.ref)
		} else {
			reads = append(reads, e.ref)
		}
	}
	return writes, reads, len(writes) > 0
}

func collectMySQLTableExprEntries(engine string, exprs sqlparser.TableExprs, defaultSchema string, ctes map[string]bool) ([]mysqlTableEntry, []WorkloadTableRef) {
	var entries []mysqlTableEntry
	var extraReads []WorkloadTableRef
	for _, te := range exprs {
		e, r := collectMySQLTableExprEntry(engine, te, defaultSchema, ctes)
		entries = append(entries, e...)
		extraReads = append(extraReads, r...)
	}
	return entries, extraReads
}

func collectMySQLTableExprEntry(engine string, te sqlparser.TableExpr, defaultSchema string, ctes map[string]bool) ([]mysqlTableEntry, []WorkloadTableRef) {
	if te == nil {
		return nil, nil
	}
	switch n := te.(type) {
	case *sqlparser.AliasedTableExpr:
		switch inner := n.Expr.(type) {
		case sqlparser.TableName:
			if ref, ok := resolveMySQLTableRef(engine, inner, defaultSchema, ctes); ok {
				return []mysqlTableEntry{{ate: n, tn: inner, ref: ref}}, nil
			}
			return nil, nil
		case *sqlparser.DerivedTable:
			return nil, extractMySQLTableStatementReads(engine, inner.Select, defaultSchema, ctes)
		}
	case *sqlparser.JoinTableExpr:
		le, lr := collectMySQLTableExprEntry(engine, n.LeftExpr, defaultSchema, ctes)
		re, rr := collectMySQLTableExprEntry(engine, n.RightExpr, defaultSchema, ctes)
		entries := append(le, re...)
		reads := append(lr, rr...)
		if n.Condition != nil {
			reads = append(reads, extractMySQLSubqueryReads(engine, n.Condition.On, defaultSchema, ctes)...)
		}
		return entries, reads
	case *sqlparser.ParenTableExpr:
		return collectMySQLTableExprEntries(engine, n.Exprs, defaultSchema, ctes)
	}
	return nil, nil
}

func extractMySQLTableStatementReads(engine string, ts sqlparser.TableStatement, defaultSchema string, parentCTEs map[string]bool) []WorkloadTableRef {
	if ts == nil {
		return nil
	}
	switch s := ts.(type) {
	case *sqlparser.Select:
		var reads []WorkloadTableRef
		ctes := cloneWorkloadCTESet(parentCTEs)
		if s.With != nil {
			if s.With.Recursive {
				ctes = collectMySQLCTENames(s.With, ctes)
			}
			for _, cte := range s.With.CTEs {
				if cte == nil {
					continue
				}
				if cte.Subquery != nil {
					reads = append(reads, extractMySQLTableStatementReads(engine, cte.Subquery, defaultSchema, ctes)...)
				}
				if name := strings.ToLower(strings.TrimSpace(cte.ID.String())); name != "" {
					ctes[name] = true
				}
			}
		}
		entries, extra := collectMySQLTableExprEntries(engine, s.From, defaultSchema, ctes)
		for _, e := range entries {
			reads = append(reads, e.ref)
		}
		reads = append(reads, extra...)
		reads = append(reads, extractMySQLSubqueryReads(engine, s.SelectExprs, defaultSchema, ctes)...)
		reads = append(reads, extractMySQLSubqueryReads(engine, s.Where, defaultSchema, ctes)...)
		reads = append(reads, extractMySQLSubqueryReads(engine, s.Having, defaultSchema, ctes)...)
		reads = append(reads, extractMySQLSubqueryReads(engine, s.OrderBy, defaultSchema, ctes)...)
		return reads
	case *sqlparser.Union:
		var reads []WorkloadTableRef
		ctes := cloneWorkloadCTESet(parentCTEs)
		if s.With != nil {
			if s.With.Recursive {
				ctes = collectMySQLCTENames(s.With, ctes)
			}
			for _, cte := range s.With.CTEs {
				if cte == nil {
					continue
				}
				if cte.Subquery != nil {
					reads = append(reads, extractMySQLTableStatementReads(engine, cte.Subquery, defaultSchema, ctes)...)
				}
				if name := strings.ToLower(strings.TrimSpace(cte.ID.String())); name != "" {
					ctes[name] = true
				}
			}
		}
		reads = append(reads, extractMySQLTableStatementReads(engine, s.Left, defaultSchema, ctes)...)
		reads = append(reads, extractMySQLTableStatementReads(engine, s.Right, defaultSchema, ctes)...)
		reads = append(reads, extractMySQLSubqueryReads(engine, s.OrderBy, defaultSchema, ctes)...)
		return reads
	}
	return nil
}

func extractMySQLSubqueryReads(engine string, node sqlparser.SQLNode, defaultSchema string, ctes map[string]bool) []WorkloadTableRef {
	if node == nil {
		return nil
	}
	var reads []WorkloadTableRef
	_ = sqlparser.Walk(func(n sqlparser.SQLNode) (bool, error) {
		switch sub := n.(type) {
		case *sqlparser.Subquery:
			if sub.Select != nil {
				reads = append(reads, extractMySQLTableStatementReads(engine, sub.Select, defaultSchema, ctes)...)
			}
			return false, nil
		case *sqlparser.DerivedTable:
			if sub.Select != nil {
				reads = append(reads, extractMySQLTableStatementReads(engine, sub.Select, defaultSchema, ctes)...)
			}
			return false, nil
		}
		return true, nil
	}, node)
	return reads
}

func collectMySQLCTENames(w *sqlparser.With, parent map[string]bool) map[string]bool {
	next := cloneWorkloadCTESet(parent)
	if w != nil {
		for _, cte := range w.CTEs {
			if cte != nil {
				if name := strings.ToLower(strings.TrimSpace(cte.ID.String())); name != "" {
					next[name] = true
				}
			}
		}
	}
	return next
}

func cloneWorkloadCTESet(parent map[string]bool) map[string]bool {
	next := make(map[string]bool, len(parent))
	for k, v := range parent {
		next[k] = v
	}
	return next
}

func resolveMySQLTableRef(engine string, tn sqlparser.TableName, defaultSchema string, ctes map[string]bool) (WorkloadTableRef, bool) {
	name := strings.TrimSpace(tn.Name.String())
	if name == "" || strings.EqualFold(name, "dual") {
		return WorkloadTableRef{}, false
	}
	qual := strings.TrimSpace(tn.Qualifier.String())
	if qual == "" && ctes != nil && ctes[strings.ToLower(name)] {
		return WorkloadTableRef{}, false
	}
	if qual != "" {
		if IsWorkloadSystemSchemaForEngine(engine, qual) {
			return WorkloadTableRef{}, false
		}
		return WorkloadTableRef{DatabaseName: qual, TableName: name}, true
	}
	if IsWorkloadSystemSchemaForEngine(engine, defaultSchema) {
		return WorkloadTableRef{}, false
	}
	return WorkloadTableRef{DatabaseName: defaultSchema, TableName: name}, true
}

func workloadMySQLTableKeys(tn sqlparser.TableName) []string {
	name := strings.ToLower(strings.TrimSpace(tn.Name.String()))
	if name == "" {
		return nil
	}
	qual := strings.ToLower(strings.TrimSpace(tn.Qualifier.String()))
	if qual != "" {
		return []string{qual + "." + name}
	}
	return []string{name}
}

func workloadMySQLAliasedMatches(ate *sqlparser.AliasedTableExpr, tn sqlparser.TableName, keys map[string]bool) bool {
	if ate != nil && !ate.As.IsEmpty() {
		return keys[strings.ToLower(strings.TrimSpace(ate.As.String()))]
	}
	name := strings.ToLower(strings.TrimSpace(tn.Name.String()))
	qual := strings.ToLower(strings.TrimSpace(tn.Qualifier.String()))
	if qual != "" {
		return keys[qual+"."+name] || keys[name]
	}
	if keys[name] {
		return true
	}
	suffix := "." + name
	for k := range keys {
		if strings.HasSuffix(k, suffix) {
			return true
		}
	}
	return false
}

func analyzePGWorkloadAST(normalizedSQL, defaultSchema string) WorkloadASTAttribution {
	if err := pgsql.EnsureInitialized(); err != nil {
		return WorkloadASTAttribution{}
	}
	tree, err := pgquery.Parse(normalizedSQL)
	if err != nil || tree == nil || len(tree.GetStmts()) == 0 {
		return WorkloadASTAttribution{}
	}
	raw := tree.GetStmts()[0].GetStmt()
	if raw == nil {
		return WorkloadASTAttribution{}
	}

	out := WorkloadASTAttribution{Parsed: true}
	var writeRaw, modWriteRaw, readRaw []WorkloadTableRef

	switch n := raw.Node.(type) {
	case *pg.Node_UpdateStmt:
		out.OpType = model.DBWorkloadOpUpdate
		u := n.UpdateStmt
		withReads, withModWrites, ctes := collectPGWorkloadWith(u.GetWithClause(), defaultSchema, nil)
		readRaw = append(readRaw, withReads...)
		modWriteRaw = append(modWriteRaw, withModWrites...)
		if ref, ok := resolvePGRangeVar(u.GetRelation(), defaultSchema, ctes); ok {
			writeRaw = append(writeRaw, ref)
		}
		for _, f := range u.GetFromClause() {
			r, mw := collectPGWorkloadFromItem(f, defaultSchema, ctes)
			readRaw = append(readRaw, r...)
			modWriteRaw = append(modWriteRaw, mw...)
		}
		r, mw := collectPGWorkloadSublinks(u.GetWhereClause(), defaultSchema, ctes)
		readRaw = append(readRaw, r...)
		modWriteRaw = append(modWriteRaw, mw...)
		for _, target := range u.GetTargetList() {
			tr, tmw := collectPGWorkloadSublinks(target, defaultSchema, ctes)
			readRaw = append(readRaw, tr...)
			modWriteRaw = append(modWriteRaw, tmw...)
		}
		out.WriteTargetConfirmed = len(writeRaw) > 0

	case *pg.Node_DeleteStmt:
		out.OpType = model.DBWorkloadOpDelete
		d := n.DeleteStmt
		withReads, withModWrites, ctes := collectPGWorkloadWith(d.GetWithClause(), defaultSchema, nil)
		readRaw = append(readRaw, withReads...)
		modWriteRaw = append(modWriteRaw, withModWrites...)
		if ref, ok := resolvePGRangeVar(d.GetRelation(), defaultSchema, ctes); ok {
			writeRaw = append(writeRaw, ref)
		}
		for _, f := range d.GetUsingClause() {
			r, mw := collectPGWorkloadFromItem(f, defaultSchema, ctes)
			readRaw = append(readRaw, r...)
			modWriteRaw = append(modWriteRaw, mw...)
		}
		r, mw := collectPGWorkloadSublinks(d.GetWhereClause(), defaultSchema, ctes)
		readRaw = append(readRaw, r...)
		modWriteRaw = append(modWriteRaw, mw...)
		out.WriteTargetConfirmed = len(writeRaw) > 0

	case *pg.Node_InsertStmt:
		out.OpType = model.DBWorkloadOpInsert
		ins := n.InsertStmt
		withReads, withModWrites, ctes := collectPGWorkloadWith(ins.GetWithClause(), defaultSchema, nil)
		readRaw = append(readRaw, withReads...)
		modWriteRaw = append(modWriteRaw, withModWrites...)
		if ref, ok := resolvePGRangeVar(ins.GetRelation(), defaultSchema, ctes); ok {
			writeRaw = append(writeRaw, ref)
		}
		r, mw := collectPGWorkloadNodeRefs(ins.GetSelectStmt(), defaultSchema, ctes)
		readRaw = append(readRaw, r...)
		modWriteRaw = append(modWriteRaw, mw...)
		out.WriteTargetConfirmed = len(writeRaw) > 0

	case *pg.Node_MergeStmt:
		out.OpType = model.DBWorkloadOpUpdate
		m := n.MergeStmt
		withReads, withModWrites, ctes := collectPGWorkloadWith(m.GetWithClause(), defaultSchema, nil)
		readRaw = append(readRaw, withReads...)
		modWriteRaw = append(modWriteRaw, withModWrites...)
		if ref, ok := resolvePGRangeVar(m.GetRelation(), defaultSchema, ctes); ok {
			writeRaw = append(writeRaw, ref)
		}
		r, mw := collectPGWorkloadFromItem(m.GetSourceRelation(), defaultSchema, ctes)
		readRaw = append(readRaw, r...)
		modWriteRaw = append(modWriteRaw, mw...)
		jr, jmw := collectPGWorkloadSublinks(m.GetJoinCondition(), defaultSchema, ctes)
		readRaw = append(readRaw, jr...)
		modWriteRaw = append(modWriteRaw, jmw...)
		out.WriteTargetConfirmed = len(writeRaw) > 0

	case *pg.Node_SelectStmt:
		out.OpType = model.DBWorkloadOpSelect
		r, mw := collectPGWorkloadNodeRefs(raw, defaultSchema, nil)
		out.ModifyingCTEWriteTargets = dedupWorkloadTableRefs(mw)
		modSet := make(map[string]struct{}, len(out.ModifyingCTEWriteTargets))
		for _, w := range out.ModifyingCTEWriteTargets {
			modSet[w.Key()] = struct{}{}
		}
		filteredReads := make([]WorkloadTableRef, 0, len(r))
		for _, ref := range dedupWorkloadTableRefs(r) {
			if _, isModWrite := modSet[ref.Key()]; isModWrite {
				continue
			}
			filteredReads = append(filteredReads, ref)
		}
		out.ReadTables = filteredReads
		return out

	default:
		return WorkloadASTAttribution{Parsed: true}
	}

	out.WriteTargets = dedupWorkloadTableRefs(writeRaw)
	out.ModifyingCTEWriteTargets = dedupWorkloadTableRefs(modWriteRaw)
	writeSet := make(map[string]struct{}, len(out.WriteTargets)+len(out.ModifyingCTEWriteTargets))
	for _, w := range out.WriteTargets {
		writeSet[w.Key()] = struct{}{}
	}
	for _, w := range out.ModifyingCTEWriteTargets {
		writeSet[w.Key()] = struct{}{}
	}
	filtered := make([]WorkloadTableRef, 0, len(readRaw))
	for _, r := range dedupWorkloadTableRefs(readRaw) {
		if _, isWrite := writeSet[r.Key()]; isWrite {
			continue
		}
		filtered = append(filtered, r)
	}
	out.ReadOnlyJoinedTables = filtered
	return out
}

func collectPGWorkloadWith(wc *pg.WithClause, defaultSchema string, parentCTEs map[string]bool) ([]WorkloadTableRef, []WorkloadTableRef, map[string]bool) {
	if wc == nil {
		return nil, nil, parentCTEs
	}
	ctes := cloneWorkloadCTESet(parentCTEs)
	if wc.GetRecursive() {
		for _, n := range wc.GetCtes() {
			if cte := n.GetCommonTableExpr(); cte != nil {
				if name := strings.TrimSpace(cte.GetCtename()); name != "" {
					ctes[name] = true
				}
			}
		}
	}
	var reads, modWrites []WorkloadTableRef
	for _, n := range wc.GetCtes() {
		cte := n.GetCommonTableExpr()
		if cte == nil {
			continue
		}
		if cte.GetCtequery() != nil {
			r, mw := collectPGWorkloadNodeRefs(cte.GetCtequery(), defaultSchema, ctes)
			reads = append(reads, r...)
			modWrites = append(modWrites, mw...)
		}
		if name := strings.TrimSpace(cte.GetCtename()); name != "" {
			ctes[name] = true
		}
	}
	return reads, modWrites, ctes
}

func resolvePGRangeVar(rv *pg.RangeVar, defaultSchema string, ctes map[string]bool) (WorkloadTableRef, bool) {
	if rv == nil {
		return WorkloadTableRef{}, false
	}
	name := strings.TrimSpace(rv.GetRelname())
	if name == "" {
		return WorkloadTableRef{}, false
	}
	schema := strings.TrimSpace(rv.GetSchemaname())
	if schema == "" && ctes != nil && ctes[name] {
		return WorkloadTableRef{}, false
	}
	if schema != "" {
		if IsWorkloadSystemSchemaForEngine(model.DBDiagEnginePostgreSQL, schema) {
			return WorkloadTableRef{}, false
		}
		return WorkloadTableRef{DatabaseName: schema, TableName: name}, true
	}
	if IsWorkloadSystemSchemaForEngine(model.DBDiagEnginePostgreSQL, defaultSchema) {
		return WorkloadTableRef{}, false
	}
	return WorkloadTableRef{DatabaseName: defaultSchema, TableName: name}, true
}

func collectPGWorkloadNodeRefs(node *pg.Node, defaultSchema string, parentCTEs map[string]bool) ([]WorkloadTableRef, []WorkloadTableRef) {
	if node == nil {
		return nil, nil
	}
	switch n := node.Node.(type) {
	case *pg.Node_SelectStmt:
		s := n.SelectStmt
		reads, modWrites, ctes := collectPGWorkloadWith(s.GetWithClause(), defaultSchema, parentCTEs)
		for _, f := range s.GetFromClause() {
			r, mw := collectPGWorkloadFromItem(f, defaultSchema, ctes)
			reads = append(reads, r...)
			modWrites = append(modWrites, mw...)
		}
		for _, t := range s.GetTargetList() {
			r, mw := collectPGWorkloadSublinks(t, defaultSchema, ctes)
			reads = append(reads, r...)
			modWrites = append(modWrites, mw...)
		}
		r, mw := collectPGWorkloadSublinks(s.GetWhereClause(), defaultSchema, ctes)
		reads = append(reads, r...)
		modWrites = append(modWrites, mw...)
		hr, hmw := collectPGWorkloadSublinks(s.GetHavingClause(), defaultSchema, ctes)
		reads = append(reads, hr...)
		modWrites = append(modWrites, hmw...)
		if s.GetLarg() != nil {
			lr, lmw := collectPGWorkloadNodeRefs(&pg.Node{Node: &pg.Node_SelectStmt{SelectStmt: s.GetLarg()}}, defaultSchema, ctes)
			reads = append(reads, lr...)
			modWrites = append(modWrites, lmw...)
		}
		if s.GetRarg() != nil {
			rr, rmw := collectPGWorkloadNodeRefs(&pg.Node{Node: &pg.Node_SelectStmt{SelectStmt: s.GetRarg()}}, defaultSchema, ctes)
			reads = append(reads, rr...)
			modWrites = append(modWrites, rmw...)
		}
		return reads, modWrites
	case *pg.Node_UpdateStmt:
		u := n.UpdateStmt
		reads, modWrites, ctes := collectPGWorkloadWith(u.GetWithClause(), defaultSchema, parentCTEs)
		if ref, ok := resolvePGRangeVar(u.GetRelation(), defaultSchema, ctes); ok {
			modWrites = append(modWrites, ref)
		}
		for _, f := range u.GetFromClause() {
			r, mw := collectPGWorkloadFromItem(f, defaultSchema, ctes)
			reads = append(reads, r...)
			modWrites = append(modWrites, mw...)
		}
		r, mw := collectPGWorkloadSublinks(u.GetWhereClause(), defaultSchema, ctes)
		reads = append(reads, r...)
		modWrites = append(modWrites, mw...)
		for _, target := range u.GetTargetList() {
			tr, tmw := collectPGWorkloadSublinks(target, defaultSchema, ctes)
			reads = append(reads, tr...)
			modWrites = append(modWrites, tmw...)
		}
		return reads, modWrites
	case *pg.Node_DeleteStmt:
		d := n.DeleteStmt
		reads, modWrites, ctes := collectPGWorkloadWith(d.GetWithClause(), defaultSchema, parentCTEs)
		if ref, ok := resolvePGRangeVar(d.GetRelation(), defaultSchema, ctes); ok {
			modWrites = append(modWrites, ref)
		}
		for _, f := range d.GetUsingClause() {
			r, mw := collectPGWorkloadFromItem(f, defaultSchema, ctes)
			reads = append(reads, r...)
			modWrites = append(modWrites, mw...)
		}
		r, mw := collectPGWorkloadSublinks(d.GetWhereClause(), defaultSchema, ctes)
		reads = append(reads, r...)
		modWrites = append(modWrites, mw...)
		return reads, modWrites
	case *pg.Node_InsertStmt:
		ins := n.InsertStmt
		reads, modWrites, ctes := collectPGWorkloadWith(ins.GetWithClause(), defaultSchema, parentCTEs)
		if ref, ok := resolvePGRangeVar(ins.GetRelation(), defaultSchema, ctes); ok {
			modWrites = append(modWrites, ref)
		}
		r, mw := collectPGWorkloadNodeRefs(ins.GetSelectStmt(), defaultSchema, ctes)
		reads = append(reads, r...)
		modWrites = append(modWrites, mw...)
		return reads, modWrites
	case *pg.Node_MergeStmt:
		m := n.MergeStmt
		reads, modWrites, ctes := collectPGWorkloadWith(m.GetWithClause(), defaultSchema, parentCTEs)
		if ref, ok := resolvePGRangeVar(m.GetRelation(), defaultSchema, ctes); ok {
			modWrites = append(modWrites, ref)
		}
		r, mw := collectPGWorkloadFromItem(m.GetSourceRelation(), defaultSchema, ctes)
		reads = append(reads, r...)
		modWrites = append(modWrites, mw...)
		jr, jmw := collectPGWorkloadSublinks(m.GetJoinCondition(), defaultSchema, ctes)
		reads = append(reads, jr...)
		modWrites = append(modWrites, jmw...)
		return reads, modWrites
	}
	return nil, nil
}

func collectPGWorkloadFromItem(node *pg.Node, defaultSchema string, ctes map[string]bool) ([]WorkloadTableRef, []WorkloadTableRef) {
	if node == nil {
		return nil, nil
	}
	switch n := node.Node.(type) {
	case *pg.Node_RangeVar:
		if ref, ok := resolvePGRangeVar(n.RangeVar, defaultSchema, ctes); ok {
			return []WorkloadTableRef{ref}, nil
		}
	case *pg.Node_JoinExpr:
		lr, lmw := collectPGWorkloadFromItem(n.JoinExpr.GetLarg(), defaultSchema, ctes)
		rr, rmw := collectPGWorkloadFromItem(n.JoinExpr.GetRarg(), defaultSchema, ctes)
		qr, qmw := collectPGWorkloadSublinks(n.JoinExpr.GetQuals(), defaultSchema, ctes)
		return append(append(lr, rr...), qr...), append(append(lmw, rmw...), qmw...)
	case *pg.Node_RangeSubselect:
		return collectPGWorkloadNodeRefs(n.RangeSubselect.GetSubquery(), defaultSchema, ctes)
	}
	return nil, nil
}

func collectPGWorkloadSublinks(node *pg.Node, defaultSchema string, ctes map[string]bool) ([]WorkloadTableRef, []WorkloadTableRef) {
	if node == nil {
		return nil, nil
	}
	var reads, modWrites []WorkloadTableRef
	walkWorkloadProtoStop(node.ProtoReflect(), func(m protoreflect.Message) bool {
		if sl, ok := m.Interface().(*pg.SubLink); ok {
			if sl.GetTestexpr() != nil {
				r, mw := collectPGWorkloadSublinks(sl.GetTestexpr(), defaultSchema, ctes)
				reads = append(reads, r...)
				modWrites = append(modWrites, mw...)
			}
			if sl.GetSubselect() != nil {
				r, mw := collectPGWorkloadNodeRefs(sl.GetSubselect(), defaultSchema, ctes)
				reads = append(reads, r...)
				modWrites = append(modWrites, mw...)
			}
			return false
		}
		return true
	})
	return reads, modWrites
}

func walkWorkloadProtoStop(m protoreflect.Message, fn func(protoreflect.Message) bool) {
	if !m.IsValid() {
		return
	}
	if !fn(m) {
		return
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.IsList() {
			if fd.Kind() == protoreflect.MessageKind {
				list := v.List()
				for i := 0; i < list.Len(); i++ {
					walkWorkloadProtoStop(list.Get(i).Message(), fn)
				}
			}
			return true
		}
		if fd.Kind() == protoreflect.MessageKind {
			walkWorkloadProtoStop(v.Message(), fn)
		}
		return true
	})
}

func dedupWorkloadTableRefs(in []WorkloadTableRef) []WorkloadTableRef {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]WorkloadTableRef, 0, len(in))
	for _, ref := range in {
		if strings.TrimSpace(ref.TableName) == "" {
			continue
		}
		k := ref.Key()
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Key() < out[j].Key()
	})
	return out
}
