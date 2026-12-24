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
	OpType               string
	WriteTargets         []WorkloadTableRef
	ReadOnlyJoinedTables []WorkloadTableRef
	ReadTables           []WorkloadTableRef
	WriteTargetConfirmed bool
	Parsed               bool
}

var (
	reMySQLDigestEllipsisIn      = regexp.MustCompile(`(?i)\bIN\s*\(\s*(?:\?\s*,?\s*)?(?:/\*[^*]*\*/\s*)?\.\.\.\s*\)`)
	reMySQLDigestPlusPlaceholder = regexp.MustCompile(`\(\s*\?\+\s*\)`)
	reMySQLDigestTrailingDots    = regexp.MustCompile(`,\s*\.\.\.\s*\)`)
	reMySQLDigestBareDots        = regexp.MustCompile(`\(\s*\.\.\.\s*\)`)
	reMySQLValuesDots            = regexp.MustCompile(`(?i)\bVALUES\s*\([^)]*\)\s*(?:,\s*\.\.\.)+`)
	reLeadingCommentStrip        = regexp.MustCompile(`(?s)/\*.*?\*/`)
)

// IsWorkloadSystemSchema reports whether schemaName is an engine-internal
// system schema that must be excluded from business workload attribution.
// This check is evaluated strictly against AST-resolved schema qualifiers (not
// table aliases such as `SELECT sys.id FROM systems AS sys`).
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
	if IsWorkloadSystemSchema(defSchema) {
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
		return analyzeMySQLWorkloadAST(normalized, defSchema)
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

func analyzeMySQLWorkloadAST(normalizedSQL, defaultSchema string) WorkloadASTAttribution {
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
		w, r, confirmed := extractMySQLUpdateTargets(s, defaultSchema)
		writeRaw = w
		readRaw = r
		out.WriteTargetConfirmed = confirmed && len(w) > 0

	case *sqlparser.Delete:
		out.OpType = model.DBWorkloadOpDelete
		w, r, confirmed := extractMySQLDeleteTargets(s, defaultSchema)
		writeRaw = w
		readRaw = r
		out.WriteTargetConfirmed = confirmed && len(w) > 0

	case *sqlparser.Insert:
		// Both INSERT and REPLACE parse as *sqlparser.Insert in vitess.
		out.OpType = model.DBWorkloadOpInsert
		if s.Table != nil {
			if tn, ok := s.Table.Expr.(sqlparser.TableName); ok {
				if ref, ok := resolveMySQLTableRef(tn, defaultSchema, nil); ok {
					writeRaw = append(writeRaw, ref)
				}
			}
		}
		if ts, ok := s.Rows.(sqlparser.TableStatement); ok {
			readRaw = append(readRaw, extractMySQLTableStatementReads(ts, defaultSchema, nil)...)
		} else {
			readRaw = append(readRaw, extractMySQLSubqueryReads(s.Rows, defaultSchema, nil)...)
		}
		readRaw = append(readRaw, extractMySQLSubqueryReads(s.OnDup, defaultSchema, nil)...)
		out.WriteTargetConfirmed = len(writeRaw) > 0

	case *sqlparser.Select:
		out.OpType = model.DBWorkloadOpSelect
		out.ReadTables = dedupWorkloadTableRefs(extractMySQLTableStatementReads(s, defaultSchema, nil))
		return out

	case *sqlparser.Union:
		out.OpType = model.DBWorkloadOpSelect
		out.ReadTables = dedupWorkloadTableRefs(extractMySQLTableStatementReads(s, defaultSchema, nil))
		return out

	default:
		// Ignore DDL/admin/transaction statements (SHOW, SET, BEGIN, ALTER, etc.).
		return WorkloadASTAttribution{Parsed: true}
	}

	out.WriteTargets = dedupWorkloadTableRefs(writeRaw)
	writeSet := make(map[string]struct{}, len(out.WriteTargets))
	for _, w := range out.WriteTargets {
		writeSet[strings.ToLower(w.Key())] = struct{}{}
	}
	filteredReadOnly := make([]WorkloadTableRef, 0, len(readRaw))
	for _, r := range dedupWorkloadTableRefs(readRaw) {
		if _, isWrite := writeSet[strings.ToLower(r.Key())]; isWrite {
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

func extractMySQLUpdateTargets(u *sqlparser.Update, defaultSchema string) ([]WorkloadTableRef, []WorkloadTableRef, bool) {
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
				reads = append(reads, extractMySQLTableStatementReads(cte.Subquery, defaultSchema, ctes)...)
			}
			if name := strings.ToLower(strings.TrimSpace(cte.ID.String())); name != "" {
				ctes[name] = true
			}
		}
	}

	entries, extraReads := collectMySQLTableExprEntries(u.TableExprs, defaultSchema, ctes)
	reads = append(reads, extraReads...)
	reads = append(reads, extractMySQLSubqueryReads(u.Exprs, defaultSchema, ctes)...)
	reads = append(reads, extractMySQLSubqueryReads(u.Where, defaultSchema, ctes)...)
	reads = append(reads, extractMySQLSubqueryReads(u.OrderBy, defaultSchema, ctes)...)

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
	for _, e := range entries {
		if workloadMySQLAliasedMatches(e.ate, e.tn, mutatedKeys) {
			writes = append(writes, e.ref)
		} else {
			reads = append(reads, e.ref)
		}
	}
	if len(writes) > 0 {
		return writes, reads, !hasUnqualified
	}
	// Fallback when multi-table UPDATE uses exclusively unqualified SET columns:
	// conservatively treat the leftmost table as unconfirmed write target.
	writes = append(writes, entries[0].ref)
	for _, e := range entries[1:] {
		reads = append(reads, e.ref)
	}
	return writes, reads, false
}

func extractMySQLDeleteTargets(d *sqlparser.Delete, defaultSchema string) ([]WorkloadTableRef, []WorkloadTableRef, bool) {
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
				reads = append(reads, extractMySQLTableStatementReads(cte.Subquery, defaultSchema, ctes)...)
			}
			if name := strings.ToLower(strings.TrimSpace(cte.ID.String())); name != "" {
				ctes[name] = true
			}
		}
	}

	entries, extraReads := collectMySQLTableExprEntries(d.TableExprs, defaultSchema, ctes)
	reads = append(reads, extraReads...)
	reads = append(reads, extractMySQLSubqueryReads(d.Where, defaultSchema, ctes)...)
	reads = append(reads, extractMySQLSubqueryReads(d.OrderBy, defaultSchema, ctes)...)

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

func collectMySQLTableExprEntries(exprs sqlparser.TableExprs, defaultSchema string, ctes map[string]bool) ([]mysqlTableEntry, []WorkloadTableRef) {
	var entries []mysqlTableEntry
	var extraReads []WorkloadTableRef
	for _, te := range exprs {
		e, r := collectMySQLTableExprEntry(te, defaultSchema, ctes)
		entries = append(entries, e...)
		extraReads = append(extraReads, r...)
	}
	return entries, extraReads
}

func collectMySQLTableExprEntry(te sqlparser.TableExpr, defaultSchema string, ctes map[string]bool) ([]mysqlTableEntry, []WorkloadTableRef) {
	if te == nil {
		return nil, nil
	}
	switch n := te.(type) {
	case *sqlparser.AliasedTableExpr:
		switch inner := n.Expr.(type) {
		case sqlparser.TableName:
			if ref, ok := resolveMySQLTableRef(inner, defaultSchema, ctes); ok {
				return []mysqlTableEntry{{ate: n, tn: inner, ref: ref}}, nil
			}
			return nil, nil
		case *sqlparser.DerivedTable:
			return nil, extractMySQLTableStatementReads(inner.Select, defaultSchema, ctes)
		}
	case *sqlparser.JoinTableExpr:
		le, lr := collectMySQLTableExprEntry(n.LeftExpr, defaultSchema, ctes)
		re, rr := collectMySQLTableExprEntry(n.RightExpr, defaultSchema, ctes)
		entries := append(le, re...)
		reads := append(lr, rr...)
		if n.Condition != nil {
			reads = append(reads, extractMySQLSubqueryReads(n.Condition.On, defaultSchema, ctes)...)
		}
		return entries, reads
	case *sqlparser.ParenTableExpr:
		return collectMySQLTableExprEntries(n.Exprs, defaultSchema, ctes)
	}
	return nil, nil
}

func extractMySQLTableStatementReads(ts sqlparser.TableStatement, defaultSchema string, parentCTEs map[string]bool) []WorkloadTableRef {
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
					reads = append(reads, extractMySQLTableStatementReads(cte.Subquery, defaultSchema, ctes)...)
				}
				if name := strings.ToLower(strings.TrimSpace(cte.ID.String())); name != "" {
					ctes[name] = true
				}
			}
		}
		entries, extra := collectMySQLTableExprEntries(s.From, defaultSchema, ctes)
		for _, e := range entries {
			reads = append(reads, e.ref)
		}
		reads = append(reads, extra...)
		reads = append(reads, extractMySQLSubqueryReads(s.SelectExprs, defaultSchema, ctes)...)
		reads = append(reads, extractMySQLSubqueryReads(s.Where, defaultSchema, ctes)...)
		reads = append(reads, extractMySQLSubqueryReads(s.Having, defaultSchema, ctes)...)
		reads = append(reads, extractMySQLSubqueryReads(s.OrderBy, defaultSchema, ctes)...)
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
					reads = append(reads, extractMySQLTableStatementReads(cte.Subquery, defaultSchema, ctes)...)
				}
				if name := strings.ToLower(strings.TrimSpace(cte.ID.String())); name != "" {
					ctes[name] = true
				}
			}
		}
		reads = append(reads, extractMySQLTableStatementReads(s.Left, defaultSchema, ctes)...)
		reads = append(reads, extractMySQLTableStatementReads(s.Right, defaultSchema, ctes)...)
		reads = append(reads, extractMySQLSubqueryReads(s.OrderBy, defaultSchema, ctes)...)
		return reads
	}
	return nil
}

func extractMySQLSubqueryReads(node sqlparser.SQLNode, defaultSchema string, ctes map[string]bool) []WorkloadTableRef {
	if node == nil {
		return nil
	}
	var reads []WorkloadTableRef
	_ = sqlparser.Walk(func(n sqlparser.SQLNode) (bool, error) {
		switch sub := n.(type) {
		case *sqlparser.Subquery:
			if sub.Select != nil {
				reads = append(reads, extractMySQLTableStatementReads(sub.Select, defaultSchema, ctes)...)
			}
			return false, nil
		case *sqlparser.DerivedTable:
			if sub.Select != nil {
				reads = append(reads, extractMySQLTableStatementReads(sub.Select, defaultSchema, ctes)...)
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

func resolveMySQLTableRef(tn sqlparser.TableName, defaultSchema string, ctes map[string]bool) (WorkloadTableRef, bool) {
	name := strings.TrimSpace(tn.Name.String())
	if name == "" || strings.EqualFold(name, "dual") {
		return WorkloadTableRef{}, false
	}
	qual := strings.TrimSpace(tn.Qualifier.String())
	if qual == "" && ctes != nil && ctes[strings.ToLower(name)] {
		return WorkloadTableRef{}, false
	}
	if qual != "" {
		if IsWorkloadSystemSchema(qual) {
			return WorkloadTableRef{}, false
		}
		return WorkloadTableRef{DatabaseName: qual, TableName: name}, true
	}
	if IsWorkloadSystemSchema(defaultSchema) {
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
	var writeRaw, readRaw []WorkloadTableRef

	switch n := raw.Node.(type) {
	case *pg.Node_UpdateStmt:
		out.OpType = model.DBWorkloadOpUpdate
		u := n.UpdateStmt
		withReads, ctes := collectPGWorkloadWith(u.GetWithClause(), defaultSchema, nil)
		readRaw = append(readRaw, withReads...)
		if ref, ok := resolvePGRangeVar(u.GetRelation(), defaultSchema, ctes); ok {
			writeRaw = append(writeRaw, ref)
		}
		for _, f := range u.GetFromClause() {
			readRaw = append(readRaw, collectPGWorkloadFromItem(f, defaultSchema, ctes)...)
		}
		readRaw = append(readRaw, collectPGWorkloadSublinks(u.GetWhereClause(), defaultSchema, ctes)...)
		for _, target := range u.GetTargetList() {
			readRaw = append(readRaw, collectPGWorkloadSublinks(target, defaultSchema, ctes)...)
		}
		out.WriteTargetConfirmed = len(writeRaw) > 0

	case *pg.Node_DeleteStmt:
		out.OpType = model.DBWorkloadOpDelete
		d := n.DeleteStmt
		withReads, ctes := collectPGWorkloadWith(d.GetWithClause(), defaultSchema, nil)
		readRaw = append(readRaw, withReads...)
		if ref, ok := resolvePGRangeVar(d.GetRelation(), defaultSchema, ctes); ok {
			writeRaw = append(writeRaw, ref)
		}
		for _, f := range d.GetUsingClause() {
			readRaw = append(readRaw, collectPGWorkloadFromItem(f, defaultSchema, ctes)...)
		}
		readRaw = append(readRaw, collectPGWorkloadSublinks(d.GetWhereClause(), defaultSchema, ctes)...)
		out.WriteTargetConfirmed = len(writeRaw) > 0

	case *pg.Node_InsertStmt:
		out.OpType = model.DBWorkloadOpInsert
		ins := n.InsertStmt
		withReads, ctes := collectPGWorkloadWith(ins.GetWithClause(), defaultSchema, nil)
		readRaw = append(readRaw, withReads...)
		if ref, ok := resolvePGRangeVar(ins.GetRelation(), defaultSchema, ctes); ok {
			writeRaw = append(writeRaw, ref)
		}
		readRaw = append(readRaw, collectPGWorkloadNodeReads(ins.GetSelectStmt(), defaultSchema, ctes)...)
		out.WriteTargetConfirmed = len(writeRaw) > 0

	case *pg.Node_MergeStmt:
		out.OpType = model.DBWorkloadOpUpdate
		m := n.MergeStmt
		withReads, ctes := collectPGWorkloadWith(m.GetWithClause(), defaultSchema, nil)
		readRaw = append(readRaw, withReads...)
		if ref, ok := resolvePGRangeVar(m.GetRelation(), defaultSchema, ctes); ok {
			writeRaw = append(writeRaw, ref)
		}
		readRaw = append(readRaw, collectPGWorkloadFromItem(m.GetSourceRelation(), defaultSchema, ctes)...)
		readRaw = append(readRaw, collectPGWorkloadSublinks(m.GetJoinCondition(), defaultSchema, ctes)...)
		out.WriteTargetConfirmed = len(writeRaw) > 0

	case *pg.Node_SelectStmt:
		out.OpType = model.DBWorkloadOpSelect
		out.ReadTables = dedupWorkloadTableRefs(collectPGWorkloadNodeReads(raw, defaultSchema, nil))
		return out

	default:
		return WorkloadASTAttribution{Parsed: true}
	}

	out.WriteTargets = dedupWorkloadTableRefs(writeRaw)
	writeSet := make(map[string]struct{}, len(out.WriteTargets))
	for _, w := range out.WriteTargets {
		writeSet[strings.ToLower(w.Key())] = struct{}{}
	}
	filtered := make([]WorkloadTableRef, 0, len(readRaw))
	for _, r := range dedupWorkloadTableRefs(readRaw) {
		if _, isWrite := writeSet[strings.ToLower(r.Key())]; isWrite {
			continue
		}
		filtered = append(filtered, r)
	}
	out.ReadOnlyJoinedTables = filtered
	return out
}

func collectPGWorkloadWith(wc *pg.WithClause, defaultSchema string, parentCTEs map[string]bool) ([]WorkloadTableRef, map[string]bool) {
	if wc == nil {
		return nil, parentCTEs
	}
	ctes := cloneWorkloadCTESet(parentCTEs)
	if wc.GetRecursive() {
		for _, n := range wc.GetCtes() {
			if cte := n.GetCommonTableExpr(); cte != nil {
				if name := strings.ToLower(strings.TrimSpace(cte.GetCtename())); name != "" {
					ctes[name] = true
				}
			}
		}
	}
	var reads []WorkloadTableRef
	for _, n := range wc.GetCtes() {
		cte := n.GetCommonTableExpr()
		if cte == nil {
			continue
		}
		if cte.GetCtequery() != nil {
			reads = append(reads, collectPGWorkloadNodeReads(cte.GetCtequery(), defaultSchema, ctes)...)
		}
		if name := strings.ToLower(strings.TrimSpace(cte.GetCtename())); name != "" {
			ctes[name] = true
		}
	}
	return reads, ctes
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
	if schema == "" && ctes != nil && ctes[strings.ToLower(name)] {
		return WorkloadTableRef{}, false
	}
	if schema != "" {
		if IsWorkloadSystemSchema(schema) {
			return WorkloadTableRef{}, false
		}
		return WorkloadTableRef{DatabaseName: schema, TableName: name}, true
	}
	if IsWorkloadSystemSchema(defaultSchema) {
		return WorkloadTableRef{}, false
	}
	return WorkloadTableRef{DatabaseName: defaultSchema, TableName: name}, true
}

func collectPGWorkloadNodeReads(node *pg.Node, defaultSchema string, parentCTEs map[string]bool) []WorkloadTableRef {
	if node == nil {
		return nil
	}
	switch n := node.Node.(type) {
	case *pg.Node_SelectStmt:
		s := n.SelectStmt
		reads, ctes := collectPGWorkloadWith(s.GetWithClause(), defaultSchema, parentCTEs)
		for _, f := range s.GetFromClause() {
			reads = append(reads, collectPGWorkloadFromItem(f, defaultSchema, ctes)...)
		}
		for _, t := range s.GetTargetList() {
			reads = append(reads, collectPGWorkloadSublinks(t, defaultSchema, ctes)...)
		}
		reads = append(reads, collectPGWorkloadSublinks(s.GetWhereClause(), defaultSchema, ctes)...)
		reads = append(reads, collectPGWorkloadSublinks(s.GetHavingClause(), defaultSchema, ctes)...)
		if s.GetLarg() != nil {
			reads = append(reads, collectPGWorkloadNodeReads(&pg.Node{Node: &pg.Node_SelectStmt{SelectStmt: s.GetLarg()}}, defaultSchema, ctes)...)
		}
		if s.GetRarg() != nil {
			reads = append(reads, collectPGWorkloadNodeReads(&pg.Node{Node: &pg.Node_SelectStmt{SelectStmt: s.GetRarg()}}, defaultSchema, ctes)...)
		}
		return reads
	case *pg.Node_UpdateStmt:
		u := n.UpdateStmt
		reads, ctes := collectPGWorkloadWith(u.GetWithClause(), defaultSchema, parentCTEs)
		if ref, ok := resolvePGRangeVar(u.GetRelation(), defaultSchema, ctes); ok {
			reads = append(reads, ref)
		}
		for _, f := range u.GetFromClause() {
			reads = append(reads, collectPGWorkloadFromItem(f, defaultSchema, ctes)...)
		}
		reads = append(reads, collectPGWorkloadSublinks(u.GetWhereClause(), defaultSchema, ctes)...)
		return reads
	case *pg.Node_DeleteStmt:
		d := n.DeleteStmt
		reads, ctes := collectPGWorkloadWith(d.GetWithClause(), defaultSchema, parentCTEs)
		if ref, ok := resolvePGRangeVar(d.GetRelation(), defaultSchema, ctes); ok {
			reads = append(reads, ref)
		}
		for _, f := range d.GetUsingClause() {
			reads = append(reads, collectPGWorkloadFromItem(f, defaultSchema, ctes)...)
		}
		reads = append(reads, collectPGWorkloadSublinks(d.GetWhereClause(), defaultSchema, ctes)...)
		return reads
	case *pg.Node_InsertStmt:
		ins := n.InsertStmt
		reads, ctes := collectPGWorkloadWith(ins.GetWithClause(), defaultSchema, parentCTEs)
		if ref, ok := resolvePGRangeVar(ins.GetRelation(), defaultSchema, ctes); ok {
			reads = append(reads, ref)
		}
		reads = append(reads, collectPGWorkloadNodeReads(ins.GetSelectStmt(), defaultSchema, ctes)...)
		return reads
	}
	return nil
}

func collectPGWorkloadFromItem(node *pg.Node, defaultSchema string, ctes map[string]bool) []WorkloadTableRef {
	if node == nil {
		return nil
	}
	switch n := node.Node.(type) {
	case *pg.Node_RangeVar:
		if ref, ok := resolvePGRangeVar(n.RangeVar, defaultSchema, ctes); ok {
			return []WorkloadTableRef{ref}
		}
	case *pg.Node_JoinExpr:
		reads := collectPGWorkloadFromItem(n.JoinExpr.GetLarg(), defaultSchema, ctes)
		reads = append(reads, collectPGWorkloadFromItem(n.JoinExpr.GetRarg(), defaultSchema, ctes)...)
		reads = append(reads, collectPGWorkloadSublinks(n.JoinExpr.GetQuals(), defaultSchema, ctes)...)
		return reads
	case *pg.Node_RangeSubselect:
		return collectPGWorkloadNodeReads(n.RangeSubselect.GetSubquery(), defaultSchema, ctes)
	}
	return nil
}

func collectPGWorkloadSublinks(node *pg.Node, defaultSchema string, ctes map[string]bool) []WorkloadTableRef {
	if node == nil {
		return nil
	}
	var reads []WorkloadTableRef
	walkWorkloadProtoStop(node.ProtoReflect(), func(m protoreflect.Message) bool {
		if sl, ok := m.Interface().(*pg.SubLink); ok {
			if sl.GetTestexpr() != nil {
				reads = append(reads, collectPGWorkloadSublinks(sl.GetTestexpr(), defaultSchema, ctes)...)
			}
			if sl.GetSubselect() != nil {
				reads = append(reads, collectPGWorkloadNodeReads(sl.GetSubselect(), defaultSchema, ctes)...)
			}
			return false
		}
		return true
	})
	return reads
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
		k := strings.ToLower(ref.Key())
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Key()) < strings.ToLower(out[j].Key())
	})
	return out
}
