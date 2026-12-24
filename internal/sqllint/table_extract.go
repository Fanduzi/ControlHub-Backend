package sqllint

import (
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
	"vitess.io/vitess/go/vt/sqlparser"

	"github.com/fan/controlhub/internal/pgsql"
)

// ExtractTableRefs parses SQL text using the engine's AST parser (Vitess for
// MySQL/TiDB, libpg_query for PostgreSQL) and returns deduplicated structured
// base-table references. Comments, string literals, column names, and CTE
// aliases are never misclassified as table references.
func ExtractTableRefs(rawEngine, sqlText string) []TableRef {
	if strings.TrimSpace(sqlText) == "" {
		return nil
	}
	engine, err := NormalizeEngine(rawEngine)
	if err != nil {
		engine = EngineMySQL
	}

	stmts, _, _ := splitStatements(sqlText, engine)
	if len(stmts) == 0 {
		return nil
	}

	var all []TableRef
	seen := make(map[string]struct{})
	add := func(ref TableRef) {
		tbl := strings.TrimSpace(ref.Table)
		if tbl == "" {
			return
		}
		sch := strings.TrimSpace(ref.Schema)
		var key string
		if engine == EnginePostgreSQL {
			key = sch + "\x00" + tbl
		} else {
			key = strings.ToLower(sch) + "\x00" + strings.ToLower(tbl)
		}
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		all = append(all, TableRef{
			Schema: sch,
			Table:  tbl,
		})
	}

	if engine == EnginePostgreSQL {
		if err := pgsql.EnsureInitialized(); err != nil {
			return nil
		}
		for i, st := range stmts {
			if strings.TrimSpace(st.effectiveSQL) == "" {
				continue
			}
			tree, pErr := pgquery.Parse(st.effectiveSQL)
			if pErr != nil || tree == nil {
				continue
			}
			for _, rawStmt := range tree.Stmts {
				if rawStmt == nil || rawStmt.GetStmt() == nil {
					continue
				}
				root := rawStmt.GetStmt()
				for _, ref := range collectPGTables(root, i+1) {
					add(ref)
				}
				for _, ref := range collectPGExtraRelationRefs(root, i+1) {
					add(ref)
				}
			}
		}
		return all
	}

	parser, pErr := getMySQLParser()
	if pErr != nil {
		return nil
	}
	for i, st := range stmts {
		if strings.TrimSpace(st.effectiveSQL) == "" {
			continue
		}
		stmt, parseErr := parser.Parse(st.effectiveSQL)
		if parseErr != nil {
			for _, ref := range extractMySQLFallbackTableRefs(st.effectiveSQL) {
				add(ref)
			}
			continue
		}
		refs := extractMySQLASTTableRefs(stmt, st.effectiveSQL, i+1)
		for _, ref := range refs {
			add(ref)
		}
	}
	return all
}

func collectPGExtraRelationRefs(root *pg.Node, idx int) []TableRef {
	if root == nil {
		return nil
	}
	if cs := root.GetCommentStmt(); cs != nil && cs.GetObjtype() == pg.ObjectType_OBJECT_TABLE {
		list := cs.GetObject().GetList()
		if list == nil {
			return nil
		}
		var parts []string
		for _, it := range list.GetItems() {
			if s := it.GetString_(); s != nil && strings.TrimSpace(s.GetSval()) != "" {
				parts = append(parts, strings.TrimSpace(s.GetSval()))
			}
		}
		switch len(parts) {
		case 1:
			return []TableRef{{Table: parts[0], StmtIndex: idx}}
		case 2:
			return []TableRef{{Schema: parts[0], Table: parts[1], StmtIndex: idx}}
		case 3:
			return []TableRef{{Schema: parts[1], Table: parts[2], StmtIndex: idx}}
		}
	}
	return nil
}

func extractMySQLASTTableRefs(stmt sqlparser.Statement, rawStmtSQL string, idx int) []TableRef {
	switch s := stmt.(type) {
	case *sqlparser.DropTable:
		var refs []TableRef
		for _, tn := range s.FromTables {
			refs = appendMySQLTableRef(refs, tn, idx, true, true)
		}
		return refs
	case *sqlparser.TruncateTable:
		return appendMySQLTableRef(nil, s.Table, idx, true, true)
	case *sqlparser.AlterTable:
		return appendMySQLTableRef(nil, s.Table, idx, true, true)
	case *sqlparser.CreateTable:
		refs := appendMySQLTableRef(nil, s.Table, idx, true, false)
		if s.Select != nil {
			refs = append(refs, collectMySQLTableStatementRefs(s.Select, idx, nil)...)
		}
		return refs
	case *sqlparser.CreateView:
		return collectMySQLTableStatementRefs(s.Select, idx, nil)
	case *sqlparser.AlterView:
		return collectMySQLTableStatementRefs(s.Select, idx, nil)
	case *sqlparser.RenameTable:
		var refs []TableRef
		for _, pair := range s.TablePairs {
			if pair == nil {
				continue
			}
			refs = appendMySQLTableRef(refs, pair.FromTable, idx, true, true)
			refs = appendMySQLTableRef(refs, pair.ToTable, idx, true, false)
		}
		return refs
	case *sqlparser.Update:
		return collectMySQLUpdateRefs(s, idx)
	case *sqlparser.Delete:
		return collectMySQLDeleteRefs(s, idx)
	case *sqlparser.Insert:
		return collectMySQLInsertRefs(s, idx)
	case *sqlparser.Select:
		return collectMySQLTableStatementRefs(s, idx, nil)
	case *sqlparser.Union:
		return collectMySQLTableStatementRefs(s, idx, nil)
	case *sqlparser.Analyze:
		return appendMySQLTableRef(nil, s.Table, idx, false, true)
	default:
		refs := collectMySQLAliasedTablesOnly(stmt, idx, nil, false, true)
		if len(refs) == 0 {
			refs = extractMySQLFallbackTableRefs(rawStmtSQL)
		}
		return refs
	}
}

type mysqlSimpleTokenKind int

const (
	mysqlTokWord mysqlSimpleTokenKind = iota
	mysqlTokIdent
	mysqlTokDot
	mysqlTokOther
)

type mysqlSimpleToken struct {
	kind mysqlSimpleTokenKind
	text string
}

// tokenizeMySQLCodeOnly scans comment-stripped SQL into tokens while skipping
// ALL string literals ('...' / "...") so literal contents can NEVER appear as
// table identifiers.
func tokenizeMySQLCodeOnly(s string) []mysqlSimpleToken {
	n := len(s)
	out := make([]mysqlSimpleToken, 0, 32)
	for i := 0; i < n; {
		ch := s[i]
		if isMySQLSpaceOrControl(ch) {
			i++
			continue
		}
		// Skip single-quoted and double-quoted string literals completely.
		if ch == '\'' || ch == '"' {
			quote := ch
			i++
			for i < n {
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == quote {
					if i+1 < n && s[i+1] == quote {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			out = append(out, mysqlSimpleToken{kind: mysqlTokOther})
			continue
		}
		// Backtick-quoted identifier.
		if ch == '`' {
			i++
			var b strings.Builder
			for i < n {
				if s[i] == '`' {
					if i+1 < n && s[i+1] == '`' {
						b.WriteByte('`')
						i += 2
						continue
					}
					i++
					break
				}
				b.WriteByte(s[i])
				i++
			}
			out = append(out, mysqlSimpleToken{kind: mysqlTokIdent, text: b.String()})
			continue
		}
		if ch == '.' {
			out = append(out, mysqlSimpleToken{kind: mysqlTokDot, text: "."})
			i++
			continue
		}
		if isIdentStart(ch) {
			start := i
			i++
			for i < n && isIdentPart(s[i]) {
				i++
			}
			out = append(out, mysqlSimpleToken{kind: mysqlTokWord, text: s[start:i]})
			continue
		}
		out = append(out, mysqlSimpleToken{kind: mysqlTokOther, text: string(ch)})
		i++
	}
	return out
}

// extractMySQLFallbackTableRefs extracts table references from valid MySQL/TiDB
// admin/DDL statements that Vitess does not natively parse (such as
// OPTIMIZE TABLE, CHECK TABLE, REPAIR TABLE, CREATE/DROP INDEX ... ON tbl, or
// vendor-specific ALTER TABLE options), strictly matching SQL relation grammar
// slots over string-literal-free tokens.
func extractMySQLFallbackTableRefs(stmtSQL string) []TableRef {
	toks := tokenizeMySQLCodeOnly(stmtSQL)
	if len(toks) < 2 {
		return nil
	}
	wordAt := func(i int) string {
		if i < 0 || i >= len(toks) || toks[i].kind != mysqlTokWord {
			return ""
		}
		return strings.ToUpper(toks[i].text)
	}
	readQualTable := func(pos int) (TableRef, int, bool) {
		if pos >= len(toks) || (toks[pos].kind != mysqlTokWord && toks[pos].kind != mysqlTokIdent) {
			return TableRef{}, pos, false
		}
		first := toks[pos].text
		if pos+2 < len(toks) && toks[pos+1].kind == mysqlTokDot &&
			(toks[pos+2].kind == mysqlTokWord || toks[pos+2].kind == mysqlTokIdent) {
			return TableRef{Schema: first, Table: toks[pos+2].text}, pos + 3, true
		}
		return TableRef{Table: first}, pos + 1, true
	}

	first := wordAt(0)
	var refs []TableRef
	switch first {
	case "ALTER", "TRUNCATE":
		pos := 1
		if wordAt(pos) == "TABLE" {
			pos++
			if ref, _, ok := readQualTable(pos); ok {
				refs = append(refs, ref)
			}
		}
	case "OPTIMIZE", "ANALYZE", "REPAIR", "CHECK":
		pos := 1
		if wordAt(pos) == "NO_WRITE_TO_BINLOG" || wordAt(pos) == "LOCAL" {
			pos++
		}
		if wordAt(pos) == "TABLE" {
			pos++
			for pos < len(toks) {
				ref, next, ok := readQualTable(pos)
				if !ok {
					break
				}
				refs = append(refs, ref)
				if next < len(toks) && toks[next].text == "," {
					pos = next + 1
					continue
				}
				break
			}
		}
	case "CREATE":
		pos := 1
		if wordAt(pos) == "TEMPORARY" {
			pos++
		}
		if wordAt(pos) == "TABLE" {
			pos++
			if wordAt(pos) == "IF" && wordAt(pos+1) == "NOT" && wordAt(pos+2) == "EXISTS" {
				pos += 3
			}
			if ref, _, ok := readQualTable(pos); ok {
				refs = append(refs, ref)
			}
			return refs
		}
		if wordAt(pos) == "UNIQUE" || wordAt(pos) == "FULLTEXT" || wordAt(pos) == "SPATIAL" {
			pos++
		}
		if wordAt(pos) == "INDEX" {
			pos++
			// Skip index name, expect ON <qual.table>
			if pos < len(toks) && (toks[pos].kind == mysqlTokWord || toks[pos].kind == mysqlTokIdent) {
				pos++
			}
			if wordAt(pos) == "USING" && pos+1 < len(toks) {
				pos += 2
			}
			if wordAt(pos) == "ON" {
				if ref, _, ok := readQualTable(pos + 1); ok {
					refs = append(refs, ref)
				}
			}
		}
	case "DROP":
		pos := 1
		if wordAt(pos) == "TEMPORARY" {
			pos++
		}
		if wordAt(pos) == "TABLE" {
			pos++
			if wordAt(pos) == "IF" && wordAt(pos+1) == "EXISTS" {
				pos += 2
			}
			for pos < len(toks) {
				ref, next, ok := readQualTable(pos)
				if !ok {
					break
				}
				refs = append(refs, ref)
				if next < len(toks) && toks[next].text == "," {
					pos = next + 1
					continue
				}
				break
			}
			return refs
		}
		if wordAt(pos) == "INDEX" {
			pos++
			if pos < len(toks) && (toks[pos].kind == mysqlTokWord || toks[pos].kind == mysqlTokIdent) {
				pos++
			}
			if wordAt(pos) == "ON" {
				if ref, _, ok := readQualTable(pos + 1); ok {
					refs = append(refs, ref)
				}
			}
		}
	case "RENAME":
		if wordAt(1) == "TABLE" {
			pos := 2
			for pos < len(toks) {
				fromRef, next, ok := readQualTable(pos)
				if !ok {
					break
				}
				refs = append(refs, fromRef)
				if wordAt(next) != "TO" {
					break
				}
				toRef, next2, ok2 := readQualTable(next + 1)
				if !ok2 {
					break
				}
				refs = append(refs, toRef)
				if next2 < len(toks) && toks[next2].text == "," {
					pos = next2 + 1
					continue
				}
				break
			}
		}
	}
	return refs
}
