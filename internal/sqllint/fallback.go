package sqllint

import "strings"

var pgUntrustedLanguages = map[string]bool{
	"C":          true,
	"INTERNAL":   true,
	"PLPYTHONU":  true,
	"PLPYTHON2U": true,
	"PLPYTHON3U": true,
	"PLPERLU":    true,
	"PLSH":       true,
	"SH":         true,
	"PLTCLU":     true,
}

// scanFallbackTokens runs a fail-closed, comment-stripped token scan for critical
// and high-severity security/destructive constructs. Used both when an engine
// parser rejects vendor syntax (e.g. INSTALL PLUGIN, LOAD DATA INFILE, GRANT,
// CREATE USER) and on unclosed/multi-statement payloads by partitioning on ';'
// so every segment is evaluated independently.
func scanFallbackTokens(sqlText, engine string, stmtIdx int) []Finding {
	toks := tokenizeSQL(sqlText, engine)
	if len(toks) == 0 {
		return nil
	}
	var findings []Finding
	segStart := 0
	for i := 0; i <= len(toks); i++ {
		if i == len(toks) || (toks[i].kind == tokSymbol && toks[i].raw == ";") {
			if i > segStart {
				findings = append(findings, scanFallbackSegment(toks[segStart:i], engine, stmtIdx)...)
			}
			segStart = i + 1
		}
	}
	return findings
}

func scanFallbackSegment(toks []sqlToken, engine string, stmtIdx int) []Finding {
	if len(toks) == 0 {
		return nil
	}
	var findings []Finding
	first := toks[0].upper

	// Helper for consecutive word matches anywhere in segment.
	hasSeq := func(words ...string) bool {
		if len(words) == 0 || len(toks) < len(words) {
			return false
		}
		for i := 0; i <= len(toks)-len(words); i++ {
			ok := true
			for j, w := range words {
				if toks[i+j].kind != tokWord || toks[i+j].upper != w {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
		return false
	}

	// Helper for funcName( call pattern.
	hasFuncCall := func(names ...string) bool {
		set := make(map[string]bool, len(names))
		for _, n := range names {
			set[n] = true
		}
		for i := 0; i+1 < len(toks); i++ {
			if toks[i].kind == tokWord && set[toks[i].upper] && toks[i+1].kind == tokSymbol && toks[i+1].raw == "(" {
				return true
			}
		}
		return false
	}

	// 1. RCE / File Exfiltration (critical)
	if isMySQLDialect(engine) {
		if (first == "LOAD" && (hasSeq("LOAD", "DATA") || hasSeq("LOAD", "XML"))) ||
			hasSeq("INTO", "OUTFILE") || hasSeq("INTO", "DUMPFILE") ||
			hasSeq("INSTALL", "PLUGIN") || hasSeq("INSTALL", "COMPONENT") ||
			hasFuncCall("LOAD_FILE") {
			findings = append(findings, Finding{
				RuleCode:       RuleRCEFileExfil,
				Severity:       SeverityCritical,
				Category:       CategorySecurity,
				StatementIndex: stmtIdx,
				Message:        "Statement attempts server-side file I/O or plugin loading (RCE/exfiltration risk)",
				Suggestion:     "Remove LOAD DATA/OUTFILE/DUMPFILE/LOAD_FILE/INSTALL PLUGIN constructs.",
			})
		}
	} else {
		if first == "LOAD" && len(toks) >= 2 && toks[1].kind == tokString {
			findings = append(findings, Finding{
				RuleCode:       RuleRCEFileExfil,
				Severity:       SeverityCritical,
				Category:       CategorySecurity,
				StatementIndex: stmtIdx,
				Message:        "PostgreSQL LOAD loads arbitrary shared libraries into the database server process",
				Suggestion:     "Remove LOAD statements from governed change scripts.",
			})
		}
		if first == "COPY" || hasSeq("COPY") {
			for i, tk := range toks {
				if tk.kind == tokWord && tk.upper == "PROGRAM" {
					findings = append(findings, Finding{
						RuleCode:       RuleRCEFileExfil,
						Severity:       SeverityCritical,
						Category:       CategorySecurity,
						StatementIndex: stmtIdx,
						Message:        "PostgreSQL COPY ... PROGRAM executes arbitrary OS commands on the database host",
						Suggestion:     "Remove COPY ... PROGRAM; use client-side STDIN/STDOUT streaming instead.",
					})
					break
				}
				if tk.kind == tokWord && (tk.upper == "TO" || tk.upper == "FROM") && i+1 < len(toks) && toks[i+1].kind == tokString {
					findings = append(findings, Finding{
						RuleCode:       RuleRCEFileExfil,
						Severity:       SeverityCritical,
						Category:       CategorySecurity,
						StatementIndex: stmtIdx,
						Message:        "PostgreSQL server-side COPY TO/FROM file path accesses host filesystem",
						Suggestion:     "Remove server-side file paths from COPY statements.",
					})
					break
				}
			}
		}
		if hasSeq("CREATE", "EXTENSION") || hasSeq("CREATE", "LANGUAGE") || hasSeq("CREATE", "TRUSTED", "LANGUAGE") ||
			hasSeq("CREATE", "PROCEDURAL", "LANGUAGE") || hasSeq("CREATE", "TRUSTED", "PROCEDURAL", "LANGUAGE") ||
			hasFuncCall("LO_IMPORT", "LO_EXPORT", "PG_READ_FILE", "PG_READ_BINARY_FILE", "PG_LS_DIR", "PG_STAT_FILE", "DBLINK", "DBLINK_EXEC") {
			findings = append(findings, Finding{
				RuleCode:       RuleRCEFileExfil,
				Severity:       SeverityCritical,
				Category:       CategorySecurity,
				StatementIndex: stmtIdx,
				Message:        "Statement invokes PostgreSQL file I/O, extension/language installation, or remote execution primitive",
				Suggestion:     "Remove extension/language installation and server-side filesystem/dblink calls.",
			})
		}
		for i := 0; i+1 < len(toks); i++ {
			if toks[i].kind == tokWord && toks[i].upper == "LANGUAGE" {
				lang := strings.Trim(toks[i+1].upper, "'\"")
				if pgUntrustedLanguages[lang] {
					findings = append(findings, Finding{
						RuleCode:       RuleRCEFileExfil,
						Severity:       SeverityCritical,
						Category:       CategorySecurity,
						StatementIndex: stmtIdx,
						Message:        "Untrusted PostgreSQL procedural language (" + lang + ") poses host RCE risk",
						Suggestion:     "Use trusted SQL or PL/pgSQL functions instead of untrusted C/Python/Perl/shell languages.",
					})
					break
				}
			}
		}
	}

	// 2. Privilege Escalation (critical)
	privEscalation := first == "GRANT" || first == "REVOKE" ||
		hasSeq("CREATE", "USER") || hasSeq("ALTER", "USER") || hasSeq("DROP", "USER") || hasSeq("RENAME", "USER") ||
		hasSeq("CREATE", "ROLE") || hasSeq("ALTER", "ROLE") || hasSeq("DROP", "ROLE") ||
		hasSeq("SET", "DEFAULT", "ROLE") || hasSeq("SET", "PASSWORD") || hasSeq("ALTER", "SYSTEM") ||
		hasSeq("SET", "GLOBAL") || hasSeq("SET", "PERSIST") || hasSeq("SET", "PERSIST_ONLY") ||
		hasSeq("SECURITY", "DEFINER") || hasSeq("SET", "ROLE") || hasSeq("RESET", "ROLE") ||
		hasSeq("SET", "SESSION", "AUTHORIZATION") ||
		hasSeq("ALTER", "DEFAULT", "PRIVILEGES") || hasSeq("OWNER", "TO") || hasSeq("DROP", "OWNED") || hasSeq("REASSIGN", "OWNED")
	if !privEscalation && isMySQLDialect(engine) && (first == "CREATE" || first == "ALTER") && hasSeq("DEFINER") && !hasSeq("SQL", "SECURITY", "INVOKER") {
		privEscalation = true
	}
	if !privEscalation && first == "SET" {
		for _, tk := range toks[1:] {
			if tk.kind == tokWord && (strings.HasPrefix(tk.upper, "@@GLOBAL") || strings.HasPrefix(tk.upper, "@@PERSIST")) {
				privEscalation = true
				break
			}
		}
	}
	if privEscalation {
		findings = append(findings, Finding{
			RuleCode:       RulePrivilegeEscalation,
			Severity:       SeverityCritical,
			Category:       CategorySecurity,
			StatementIndex: stmtIdx,
			Message:        "Statement modifies database privileges, roles, global settings, or SECURITY DEFINER context",
			Suggestion:     "Manage database accounts, roles, and server-wide parameters through dedicated IAM/parameter governance.",
		})
	}

	// 3. Destructive DROP DATABASE / DROP SCHEMA (critical)
	if hasSeq("DROP", "DATABASE") || hasSeq("DROP", "SCHEMA") {
		findings = append(findings, Finding{
			RuleCode:       RuleDestructiveDropDatabase,
			Severity:       SeverityCritical,
			Category:       CategoryDestructive,
			StatementIndex: stmtIdx,
			Message:        "Statement drops an entire database or schema",
			Suggestion:     "Verify target environment and backups; database/schema drops require explicit admin acknowledgement.",
		})
	}

	// 4. Destructive DROP TABLE / DROP PARTITION / DROP OWNED / TRUNCATE (critical)
	if hasSeq("DROP", "TABLE") || hasSeq("DROP", "TEMPORARY", "TABLE") || hasSeq("DROP", "PARTITION") ||
		hasSeq("DROP", "OWNED") || hasSeq("TRUNCATE") {
		findings = append(findings, Finding{
			RuleCode:       RuleDestructiveDropOrTruncate,
			Severity:       SeverityCritical,
			Category:       CategoryDestructive,
			StatementIndex: stmtIdx,
			Message:        "Statement drops a table/partition/owned objects or truncates all rows destructively",
			Suggestion:     "Confirm backup snapshot and rollback strategy before approving destructive table operations.",
		})
	}

	// 5. Unfiltered UPDATE / DELETE (critical), including embedded DML inside malformed
	// WITH / EXPLAIN ANALYZE / COPY (...) / CREATE RULE wrappers.
	if first == "UPDATE" || first == "DELETE" || first == "WITH" || first == "EXPLAIN" || first == "COPY" || first == "CREATE" {
		for i, tk := range toks {
			if tk.kind != tokWord || (tk.upper != "UPDATE" && tk.upper != "DELETE") {
				continue
			}
			// Ignore ON DELETE / ON UPDATE referential clauses and RULE triggers (ON DELETE TO).
			if i > 0 && toks[i-1].kind == tokWord && toks[i-1].upper == "ON" {
				continue
			}
			// Check whether a WHERE clause exists within the same parenthesized scope (or remainder).
			depth := 0
			hasWhere := false
			for j := i + 1; j < len(toks); j++ {
				if toks[j].kind == tokSymbol && toks[j].raw == "(" {
					depth++
					continue
				}
				if toks[j].kind == tokSymbol && toks[j].raw == ")" {
					if depth == 0 {
						break
					}
					depth--
					continue
				}
				if depth == 0 && toks[j].kind == tokWord && toks[j].upper == "WHERE" {
					hasWhere = true
					break
				}
			}
			if !hasWhere {
				findings = append(findings, Finding{
					RuleCode:       RuleDMLMissingWhere,
					Severity:       SeverityCritical,
					Category:       CategoryDestructive,
					StatementIndex: stmtIdx,
					Message:        tk.upper + " statement is missing a WHERE clause and will affect every row",
					Suggestion:     "Add an explicit indexed WHERE filter predicate before running this DML change.",
				})
				break
			}
		}
	}
	if first == "EXPLAIN" && hasSeq("ANALYZE") &&
		(hasSeq("INSERT") || hasSeq("UPDATE") || hasSeq("DELETE") || hasSeq("MERGE") || hasSeq("CREATE") || hasSeq("ALTER") || hasSeq("DROP") || hasSeq("TRUNCATE")) {
		findings = append(findings, Finding{
			RuleCode:       RuleDDLLockRisk,
			Severity:       SeverityHigh,
			Category:       CategoryDestructive,
			StatementIndex: stmtIdx,
			Message:        "EXPLAIN ANALYZE actually executes the wrapped mutating statement on the target database",
			Suggestion:     "Remove ANALYZE from EXPLAIN before reviewing mutating SQL statements.",
		})
	}

	// 6. Dynamic SQL / DO block (high)
	if first == "PREPARE" || first == "EXECUTE" || first == "CALL" || (engine == EnginePostgreSQL && first == "DO") {
		findings = append(findings, Finding{
			RuleCode:       RuleDynamicSQLOrDoBlock,
			Severity:       SeverityHigh,
			Category:       CategorySecurity,
			StatementIndex: stmtIdx,
			Message:        "Dynamic SQL execution, stored procedure CALL, or DO block hides effective statements from static review",
			Suggestion:     "Expand dynamic SQL or anonymous DO blocks into explicit reviewable statements.",
		})
	}

	return findings
}

func inferStatementKindFromTokens(sqlText, engine string) StatementKind {
	toks := tokenizeSQL(sqlText, engine)
	if len(toks) == 0 {
		return StatementKindOther
	}
	switch toks[0].upper {
	case "CREATE", "ALTER", "DROP", "TRUNCATE", "RENAME", "VACUUM", "CLUSTER", "REINDEX":
		return StatementKindDDL
	case "INSERT", "UPDATE", "DELETE", "REPLACE", "MERGE":
		return StatementKindDML
	case "SELECT", "WITH", "TABLE", "VALUES":
		return StatementKindSelect
	case "GRANT", "REVOKE", "SET":
		return StatementKindDCL
	default:
		return StatementKindOther
	}
}
