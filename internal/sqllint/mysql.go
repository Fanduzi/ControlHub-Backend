package sqllint

import (
	"fmt"
	"strings"
	"sync"

	"vitess.io/vitess/go/vt/sqlparser"
)

var (
	mysqlParserOnce sync.Once
	mysqlParserInst *sqlparser.Parser
	mysqlParserErr  error
)

func getMySQLParser() (*sqlparser.Parser, error) {
	mysqlParserOnce.Do(func() {
		mysqlParserInst, mysqlParserErr = sqlparser.New(sqlparser.Options{MySQLServerVersion: "8.0.36"})
	})
	return mysqlParserInst, mysqlParserErr
}

func analyzeMySQLStatement(stmtSQL, engine string, idx int, policy EffectivePolicy) (StatementSummary, []Finding) {
	summary := StatementSummary{
		Index: idx,
		Kind:  StatementKindOther,
		Candidate: ExplainCandidate{
			StatementIndex: idx,
			Kind:           "other",
			SkipReason:     ExplainSkipUnsupported,
		},
	}

	if strings.TrimSpace(stmtSQL) == "" {
		return summary, nil
	}

	parser, err := getMySQLParser()
	if err != nil {
		return summary, []Finding{{
			RuleCode:       RuleSQLParseError,
			Severity:       SeverityHigh,
			Category:       CategorySyntax,
			StatementIndex: idx,
			Message:        "MySQL parser initialization failed",
		}}
	}

	stmt, parseErr := parser.Parse(stmtSQL)
	if parseErr != nil {
		summary.Kind = inferStatementKindFromTokens(stmtSQL, engine)
		findings := scanFallbackTokens(stmtSQL, engine, idx)
		findings = append(findings, Finding{
			RuleCode:       RuleSQLParseError,
			Severity:       SeverityHigh,
			Category:       CategorySyntax,
			StatementIndex: idx,
			Message:        "MySQL parser could not parse statement (fail-closed inspection applied)",
			Suggestion:     "Verify MySQL 8.0 syntax or split vendor administrative commands.",
		})
		return summary, findings
	}

	var findings []Finding
	// Always scan expressions for RCE functions (LOAD_FILE) and SELECT INTO OUTFILE/DUMPFILE.
	findings = append(findings, inspectMySQLCommonNodes(stmt, idx)...)

	switch s := stmt.(type) {
	case *sqlparser.DropDatabase:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
		findings = append(findings, Finding{
			RuleCode:       RuleDestructiveDropDatabase,
			Severity:       SeverityCritical,
			Category:       CategoryDestructive,
			StatementIndex: idx,
			Message:        "DROP DATABASE permanently deletes the entire database and all tables",
			Suggestion:     "Confirm backup snapshot and environment tier; requires explicit admin acknowledgement.",
		})

	case *sqlparser.DropTable:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
		for _, tn := range s.FromTables {
			summary.Tables = appendMySQLTableRef(summary.Tables, tn, idx, true, true)
		}
		findings = append(findings, Finding{
			RuleCode:       RuleDestructiveDropOrTruncate,
			Severity:       SeverityCritical,
			Category:       CategoryDestructive,
			StatementIndex: idx,
			Message:        "DROP TABLE permanently destroys table schema and data",
			Suggestion:     "Verify backup and rename/soft-retire strategy before dropping tables.",
		})

	case *sqlparser.TruncateTable:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
		summary.Tables = appendMySQLTableRef(summary.Tables, s.Table, idx, true, true)
		findings = append(findings, Finding{
			RuleCode:       RuleDestructiveDropOrTruncate,
			Severity:       SeverityCritical,
			Category:       CategoryDestructive,
			StatementIndex: idx,
			Message:        "TRUNCATE TABLE irrevocably removes all rows and triggers an implicit commit",
			Suggestion:     "Confirm full backup before truncating tables in governed environments.",
		})

	case *sqlparser.AlterTable:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
		summary.Tables = appendMySQLTableRef(summary.Tables, s.Table, idx, true, true)
		if !s.IsFullyParsed() && policyHasMySQLSchemaInspection(policy) {
			findings = append(findings, scanFallbackTokens(stmtSQL, engine, idx)...)
			findings = append(findings, Finding{
				RuleCode:       RuleSQLParseError,
				Severity:       SeverityHigh,
				Category:       CategorySyntax,
				StatementIndex: idx,
				Message:        "MySQL parser only partially parsed ALTER TABLE statement (fail-closed inspection applied)",
				Suggestion:     "Remove unsupported vendor DDL options or review manually so schema governance rules can inspect the full AST.",
			})
		} else {
			findings = append(findings, inspectMySQLAlterTable(s, engine, idx, policy)...)
		}

	case *sqlparser.CreateTable:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
		summary.Tables = appendMySQLTableRef(summary.Tables, s.Table, idx, true, false)
		if s.Select != nil {
			summary.Tables = append(summary.Tables, collectMySQLTableStatementRefs(s.Select, idx, nil)...)
		}
		if !s.IsFullyParsed() && policyHasMySQLSchemaInspection(policy) {
			findings = append(findings, scanFallbackTokens(stmtSQL, engine, idx)...)
			findings = append(findings, Finding{
				RuleCode:       RuleSQLParseError,
				Severity:       SeverityHigh,
				Category:       CategorySyntax,
				StatementIndex: idx,
				Message:        "MySQL parser only partially parsed CREATE TABLE statement (fail-closed inspection applied)",
				Suggestion:     "Remove unsupported vendor DDL options or review manually so schema governance rules can inspect the full AST.",
			})
		} else {
			findings = append(findings, inspectMySQLCreateTable(s, idx, policy)...)
		}

	case *sqlparser.CreateView:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
		summary.Tables = collectMySQLTableStatementRefs(s.Select, idx, nil)
		if (s.Definer != nil && !strings.EqualFold(s.Security, "invoker")) || strings.EqualFold(s.Security, "definer") {
			findings = append(findings, Finding{
				RuleCode:       RulePrivilegeEscalation,
				Severity:       SeverityCritical,
				Category:       CategorySecurity,
				StatementIndex: idx,
				Message:        "CREATE VIEW with explicit DEFINER or SQL SECURITY DEFINER executes with definer privileges",
				Suggestion:     "Use SQL SECURITY INVOKER and omit privileged DEFINER accounts on views.",
			})
		}
		findings = append(findings, scanFallbackSecurityOnly(stmtSQL, engine, idx)...)

	case *sqlparser.AlterView:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
		summary.Tables = collectMySQLTableStatementRefs(s.Select, idx, nil)
		if (s.Definer != nil && !strings.EqualFold(s.Security, "invoker")) || strings.EqualFold(s.Security, "definer") {
			findings = append(findings, Finding{
				RuleCode:       RulePrivilegeEscalation,
				Severity:       SeverityCritical,
				Category:       CategorySecurity,
				StatementIndex: idx,
				Message:        "ALTER VIEW with explicit DEFINER or SQL SECURITY DEFINER executes with definer privileges",
				Suggestion:     "Use SQL SECURITY INVOKER and omit privileged DEFINER accounts on views.",
			})
		}
		findings = append(findings, scanFallbackSecurityOnly(stmtSQL, engine, idx)...)

	case *sqlparser.DropView:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL

	case *sqlparser.RenameTable:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
		for _, pair := range s.TablePairs {
			if pair == nil {
				continue
			}
			summary.Tables = appendMySQLTableRef(summary.Tables, pair.FromTable, idx, true, true)
			summary.Tables = appendMySQLTableRef(summary.Tables, pair.ToTable, idx, true, false)
		}

	case *sqlparser.Update:
		summary.Kind = StatementKindDML
		summary.Candidate.Kind = "update"
		summary.Tables = collectMySQLUpdateRefs(s, idx)
		if s.Where == nil {
			summary.Candidate.SkipReason = ExplainSkipUnfilteredDML
			findings = append(findings, Finding{
				RuleCode:       RuleDMLMissingWhere,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "UPDATE statement is missing a WHERE clause and will modify every row",
				Suggestion:     "Add an explicit selective WHERE predicate before running this UPDATE.",
			})
		} else if isMySQLTautology(s.Where.Expr) {
			summary.Candidate.SkipReason = ExplainSkipUnfilteredDML
			findings = append(findings, Finding{
				RuleCode:       RuleDMLTautologyWhere,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "UPDATE WHERE predicate is a tautology (always true) and will match every row",
				Suggestion:     "Replace the tautological WHERE condition with a selective filter.",
			})
		} else {
			if s.Limit == nil {
				findings = append(findings, Finding{
					RuleCode:       RuleDMLUnboundedBatch,
					Severity:       SeverityMedium,
					Category:       CategoryPerformance,
					StatementIndex: idx,
					Message:        "Filtered MySQL UPDATE omits LIMIT; large updates can cause lock contention and replication lag",
					Suggestion:     "Consider batching with ORDER BY ... LIMIT for large tables.",
				})
			}
			if synth, ok := synthesizeMySQLUpdateExplain(s); ok {
				summary.Candidate.SynthesizedSelectSQL = synth
				summary.Candidate.SkipReason = ""
			} else {
				summary.Candidate.SkipReason = ExplainSkipUnsupported
			}
		}

	case *sqlparser.Delete:
		summary.Kind = StatementKindDML
		summary.Candidate.Kind = "delete"
		summary.Tables = collectMySQLDeleteRefs(s, idx)
		if s.Where == nil {
			summary.Candidate.SkipReason = ExplainSkipUnfilteredDML
			findings = append(findings, Finding{
				RuleCode:       RuleDMLMissingWhere,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "DELETE statement is missing a WHERE clause and will delete every row",
				Suggestion:     "Add an explicit selective WHERE predicate before running this DELETE.",
			})
		} else if isMySQLTautology(s.Where.Expr) {
			summary.Candidate.SkipReason = ExplainSkipUnfilteredDML
			findings = append(findings, Finding{
				RuleCode:       RuleDMLTautologyWhere,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "DELETE WHERE predicate is a tautology (always true) and will delete every row",
				Suggestion:     "Replace the tautological WHERE condition with a selective filter.",
			})
		} else {
			if s.Limit == nil {
				findings = append(findings, Finding{
					RuleCode:       RuleDMLUnboundedBatch,
					Severity:       SeverityMedium,
					Category:       CategoryPerformance,
					StatementIndex: idx,
					Message:        "Filtered MySQL DELETE omits LIMIT; large deletes can cause lock contention and replication lag",
					Suggestion:     "Consider chunked deletes with LIMIT for large tables.",
				})
			}
			if synth, ok := synthesizeMySQLDeleteExplain(s); ok {
				summary.Candidate.SynthesizedSelectSQL = synth
				summary.Candidate.SkipReason = ""
			} else {
				summary.Candidate.SkipReason = ExplainSkipUnsupported
			}
		}

	case *sqlparser.Insert:
		summary.Kind = StatementKindDML
		summary.Tables = collectMySQLInsertRefs(s, idx)
		if sel, ok := s.Rows.(*sqlparser.Select); ok && sel.With == nil {
			summary.Candidate.Kind = "insert_select"
			summary.Candidate.SynthesizedSelectSQL = sqlparser.String(sel)
			summary.Candidate.SkipReason = ""
		} else {
			summary.Candidate.SkipReason = ExplainSkipUnsupported
		}

	case *sqlparser.Select:
		summary.Kind = StatementKindSelect
		summary.Candidate.Kind = "select"
		summary.Tables = collectMySQLTableStatementRefs(s, idx, nil)
		summary.Candidate.SynthesizedSelectSQL = sqlparser.String(s)
		summary.Candidate.SkipReason = ""
		findings = append(findings, inspectMySQLSelectStyle(s, idx)...)

	case *sqlparser.Union:
		summary.Kind = StatementKindSelect
		summary.Candidate.Kind = "select"
		summary.Tables = collectMySQLTableStatementRefs(s, idx, nil)
		summary.Candidate.SkipReason = ExplainSkipUnsupported

	case *sqlparser.Set:
		summary.Kind = StatementKindDCL
		summary.Candidate.SkipReason = ExplainSkipUnsupported
		for _, expr := range s.Exprs {
			if expr.Var != nil {
				switch expr.Var.Scope {
				case sqlparser.GlobalScope, sqlparser.PersistSysScope, sqlparser.PersistOnlySysScope:
					findings = append(findings, Finding{
						RuleCode:       RulePrivilegeEscalation,
						Severity:       SeverityCritical,
						Category:       CategorySecurity,
						StatementIndex: idx,
						Message:        "SET GLOBAL / SET PERSIST mutates server-wide MySQL parameters",
						Suggestion:     "Manage global MySQL parameters via governed configuration rather than ad-hoc SQL.",
					})
				}
			}
		}

	case *sqlparser.CallProc:
		summary.Kind = StatementKindOther
		summary.Candidate.SkipReason = ExplainSkipUnsupported
		findings = append(findings, Finding{
			RuleCode:       RuleDynamicSQLOrDoBlock,
			Severity:       SeverityHigh,
			Category:       CategorySecurity,
			StatementIndex: idx,
			Message:        "CALL stored procedure hides effective statements from static SQL review",
			Suggestion:     "Inline explicit SQL statements in the change request instead of invoking stored procedures.",
		})

	case *sqlparser.Load:
		summary.Kind = StatementKindDML
		summary.Candidate.SkipReason = ExplainSkipUnsupported
		findings = append(findings, Finding{
			RuleCode:       RuleRCEFileExfil,
			Severity:       SeverityCritical,
			Category:       CategorySecurity,
			StatementIndex: idx,
			Message:        "LOAD DATA reads files from the server or client filesystem (exfiltration/RCE risk)",
			Suggestion:     "Remove LOAD DATA from change scripts.",
		})

	default:
		summary.Kind = inferStatementKindFromTokens(stmtSQL, engine)
		summary.Tables = collectMySQLAliasedTablesOnly(stmt, idx, nil, false, true)
		findings = append(findings, scanFallbackTokens(stmtSQL, engine, idx)...)
	}

	return summary, findings
}

func inspectMySQLCommonNodes(stmt sqlparser.Statement, idx int) []Finding {
	var findings []Finding
	_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		switch n := node.(type) {
		case *sqlparser.Select:
			if n.Into != nil {
				findings = append(findings, Finding{
					RuleCode:       RuleRCEFileExfil,
					Severity:       SeverityCritical,
					Category:       CategorySecurity,
					StatementIndex: idx,
					Message:        "SELECT ... INTO OUTFILE/DUMPFILE writes files to the database host filesystem",
					Suggestion:     "Remove INTO OUTFILE/DUMPFILE clauses.",
				})
			}
		case *sqlparser.Union:
			if n.Into != nil {
				findings = append(findings, Finding{
					RuleCode:       RuleRCEFileExfil,
					Severity:       SeverityCritical,
					Category:       CategorySecurity,
					StatementIndex: idx,
					Message:        "UNION ... INTO OUTFILE/DUMPFILE writes files to the database host filesystem",
					Suggestion:     "Remove INTO OUTFILE/DUMPFILE clauses.",
				})
			}
		case *sqlparser.FuncExpr:
			if strings.EqualFold(n.Name.String(), "LOAD_FILE") {
				findings = append(findings, Finding{
					RuleCode:       RuleRCEFileExfil,
					Severity:       SeverityCritical,
					Category:       CategorySecurity,
					StatementIndex: idx,
					Message:        "LOAD_FILE() reads arbitrary files from the database server host",
					Suggestion:     "Remove LOAD_FILE() from the SQL script.",
				})
			}
		}
		return true, nil
	}, stmt)
	return findings
}

func policyHasMySQLSchemaInspection(policy EffectivePolicy) bool {
	return policy.IsEnabled(RuleDDLRequirePrimaryKey) ||
		policy.IsEnabled(RuleDDLRequireTableComment) ||
		policy.IsEnabled(RuleDDLRequireColumnComment) ||
		policy.IsEnabled(RuleDDLRequireUTF8MB4) ||
		policy.IsEnabled(RuleDDLMaxIndexesPerTable) ||
		policy.IsEnabled(RuleDDLDisallowForeignKey)
}

func inspectMySQLCreateTable(ct *sqlparser.CreateTable, idx int, policy EffectivePolicy) []Finding {
	if ct == nil || ct.OptLike != nil {
		return nil
	}
	if ct.TableSpec == nil {
		if ct.Select != nil && policy.IsEnabled(RuleDDLRequirePrimaryKey) {
			return []Finding{{
				RuleCode:       RuleDDLRequirePrimaryKey,
				Severity:       SeverityHigh,
				Category:       CategorySchema,
				StatementIndex: idx,
				Message:        "CREATE TABLE ... AS SELECT does not define a PRIMARY KEY",
				Suggestion:     "Add an explicit PRIMARY KEY column or constraint to ensure InnoDB clustered index and replication safety.",
			}}
		}
		return nil
	}
	ts := ct.TableSpec
	var findings []Finding

	if policy.IsEnabled(RuleDDLRequirePrimaryKey) {
		hasPK := false
		for _, col := range ts.Columns {
			if col != nil && col.Type != nil && col.Type.Options != nil &&
				(col.Type.Options.KeyOpt == sqlparser.ColKeyPrimary || col.Type.Options.KeyOpt == sqlparser.ColKey) {
				hasPK = true
				break
			}
		}
		if !hasPK {
			for _, ix := range ts.Indexes {
				if ix != nil && ix.Info != nil && ix.Info.Type == sqlparser.IndexTypePrimary {
					hasPK = true
					break
				}
			}
		}
		if !hasPK {
			findings = append(findings, Finding{
				RuleCode:       RuleDDLRequirePrimaryKey,
				Severity:       SeverityHigh,
				Category:       CategorySchema,
				StatementIndex: idx,
				Message:        "CREATE TABLE does not define a PRIMARY KEY",
				Suggestion:     "Add an explicit PRIMARY KEY column or constraint to ensure InnoDB clustered index and replication safety.",
			})
		}
	}

	if policy.IsEnabled(RuleDDLRequireTableComment) {
		hasComment := false
		for _, opt := range ts.Options {
			if opt != nil && strings.EqualFold(strings.TrimSpace(opt.Name), "comment") {
				if strings.TrimSpace(mysqlTableOptionValue(opt)) != "" {
					hasComment = true
					break
				}
			}
		}
		if !hasComment {
			findings = append(findings, Finding{
				RuleCode:       RuleDDLRequireTableComment,
				Severity:       SeverityLow,
				Category:       CategorySchema,
				StatementIndex: idx,
				Message:        "CREATE TABLE is missing a table COMMENT",
				Suggestion:     "Add a descriptive table COMMENT='...' explaining the table's business purpose.",
			})
		}
	}

	if policy.IsEnabled(RuleDDLRequireColumnComment) {
		missingCols := collectMySQLColumnsMissingComment(ts.Columns)
		if len(missingCols) > 0 {
			findings = append(findings, Finding{
				RuleCode:       RuleDDLRequireColumnComment,
				Severity:       SeverityLow,
				Category:       CategorySchema,
				StatementIndex: idx,
				Message:        "CREATE TABLE is missing column COMMENT on: " + summarizeColumnNames(missingCols),
				Suggestion:     "Add an explicit COMMENT '...' to each column definition.",
			})
		}
	}

	if policy.IsEnabled(RuleDDLRequireUTF8MB4) {
		if bad := findMySQLNonUTF8MB4InTableOptions(ts.Options); bad != "" {
			findings = append(findings, Finding{
				RuleCode:       RuleDDLRequireUTF8MB4,
				Severity:       SeverityMedium,
				Category:       CategorySchema,
				StatementIndex: idx,
				Message:        fmt.Sprintf("CREATE TABLE specifies non-utf8mb4 charset/collation (%s)", bad),
				Suggestion:     "Use DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci to avoid 4-byte UTF-8 truncation.",
			})
		} else if badCol := findMySQLNonUTF8MB4InColumns(ts.Columns); badCol != "" {
			findings = append(findings, Finding{
				RuleCode:       RuleDDLRequireUTF8MB4,
				Severity:       SeverityMedium,
				Category:       CategorySchema,
				StatementIndex: idx,
				Message:        fmt.Sprintf("CREATE TABLE column specifies non-utf8mb4 charset/collation (%s)", badCol),
				Suggestion:     "Use utf8mb4 charset and utf8mb4_* collation on text columns.",
			})
		}
	}

	if policy.IsEnabled(RuleDDLMaxIndexesPerTable) {
		maxIdx := policy.Threshold(RuleDDLMaxIndexesPerTable)
		if maxIdx <= 0 {
			maxIdx = 5
		}
		secondaryCount := 0
		for _, ix := range ts.Indexes {
			if ix != nil && ix.Info != nil && ix.Info.Type != sqlparser.IndexTypePrimary {
				secondaryCount++
			}
		}
		for _, col := range ts.Columns {
			if col != nil && col.Type != nil && col.Type.Options != nil &&
				(col.Type.Options.KeyOpt == sqlparser.ColKeyUnique || col.Type.Options.KeyOpt == sqlparser.ColKeyUniqueKey) {
				secondaryCount++
			}
		}
		if secondaryCount > maxIdx {
			findings = append(findings, Finding{
				RuleCode:       RuleDDLMaxIndexesPerTable,
				Severity:       SeverityMedium,
				Category:       CategoryPerformance,
				StatementIndex: idx,
				Message:        fmt.Sprintf("CREATE TABLE defines %d secondary/unique indexes, exceeding the maximum of %d", secondaryCount, maxIdx),
				Suggestion:     "Consolidate redundant indexes or keep secondary indexes within the configured environment threshold.",
			})
		}
	}

	if policy.IsEnabled(RuleDDLDisallowForeignKey) {
		hasFK := false
		for _, c := range ts.Constraints {
			if c != nil {
				if _, ok := c.Details.(*sqlparser.ForeignKeyDefinition); ok {
					hasFK = true
					break
				}
			}
		}
		if !hasFK {
			for _, col := range ts.Columns {
				if col != nil && col.Type != nil && col.Type.Options != nil && col.Type.Options.Reference != nil {
					hasFK = true
					break
				}
			}
		}
		if hasFK {
			findings = append(findings, Finding{
				RuleCode:       RuleDDLDisallowForeignKey,
				Severity:       SeverityMedium,
				Category:       CategorySchema,
				StatementIndex: idx,
				Message:        "CREATE TABLE defines a FOREIGN KEY constraint",
				Suggestion:     "Enforce referential integrity at the application layer rather than using database-level FOREIGN KEY constraints.",
			})
		}
	}

	return findings
}

func mysqlTableOptionValue(opt *sqlparser.TableOption) string {
	if opt == nil {
		return ""
	}
	if opt.Value != nil {
		return opt.Value.Val
	}
	return opt.String
}

func collectMySQLColumnsMissingComment(cols []*sqlparser.ColumnDefinition) []string {
	var missing []string
	for _, col := range cols {
		if col == nil {
			continue
		}
		hasComment := col.Type != nil && col.Type.Options != nil &&
			col.Type.Options.Comment != nil && strings.TrimSpace(col.Type.Options.Comment.Val) != ""
		if !hasComment {
			missing = append(missing, col.Name.String())
		}
	}
	return missing
}

func summarizeColumnNames(cols []string) string {
	const maxShown = 5
	if len(cols) <= maxShown {
		return strings.Join(cols, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(cols[:maxShown], ", "), len(cols)-maxShown)
}

func isNonUTF8MB4Charset(cs string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(cs))
	return trimmed != "" && trimmed != "utf8mb4"
}

func isNonUTF8MB4Collation(coll string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(coll))
	return trimmed != "" && !strings.HasPrefix(trimmed, "utf8mb4_")
}

func findMySQLNonUTF8MB4InTableOptions(opts sqlparser.TableOptions) string {
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(opt.Name))
		val := strings.TrimSpace(mysqlTableOptionValue(opt))
		switch name {
		case "charset", "character set", "default charset", "default character set":
			if isNonUTF8MB4Charset(val) {
				return val
			}
		case "collate", "default collate":
			if isNonUTF8MB4Collation(val) {
				return val
			}
		}
	}
	return ""
}

func findMySQLNonUTF8MB4InColumns(cols []*sqlparser.ColumnDefinition) string {
	for _, col := range cols {
		if col == nil || col.Type == nil {
			continue
		}
		if isNonUTF8MB4Charset(col.Type.Charset.Name) {
			return col.Type.Charset.Name
		}
		if col.Type.Options != nil && isNonUTF8MB4Collation(col.Type.Options.Collate) {
			return col.Type.Options.Collate
		}
	}
	return ""
}

func inspectMySQLAlterTable(alt *sqlparser.AlterTable, engine string, idx int, policy EffectivePolicy) []Finding {
	var (
		findings          []Finding
		algOnline         bool
		lockNone          bool
		hasAddIdx         bool
		hasLockDDL        bool
		lockReason        string
		missingColComment []string
		badCharset        string
		hasAddFK          bool
	)

	if alt.PartitionSpec != nil {
		if alt.PartitionSpec.Action == sqlparser.DropAction || alt.PartitionSpec.Action == sqlparser.TruncateAction {
			findings = append(findings, Finding{
				RuleCode:       RuleDestructiveDropOrTruncate,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "ALTER TABLE DROP/TRUNCATE PARTITION permanently removes partition data",
				Suggestion:     "Confirm archival/backup before dropping or truncating partitions.",
			})
		}
	}

	for _, opt := range alt.AlterOptions {
		switch o := opt.(type) {
		case sqlparser.AlgorithmValue:
			upper := strings.ToUpper(strings.TrimSpace(string(o)))
			if upper == "INPLACE" || upper == "INSTANT" {
				algOnline = true
			}
		case *sqlparser.LockOption:
			if o.Type == sqlparser.NoneType {
				lockNone = true
			}
		case *sqlparser.AddColumns:
			missingColComment = append(missingColComment, collectMySQLColumnsMissingComment(o.Columns)...)
			if badCharset == "" {
				badCharset = findMySQLNonUTF8MB4InColumns(o.Columns)
			}
			for _, col := range o.Columns {
				if col != nil && col.Type != nil && col.Type.Options != nil && col.Type.Options.Reference != nil {
					hasAddFK = true
				}
			}
		case *sqlparser.ModifyColumn:
			hasLockDDL = true
			lockReason = "ALTER TABLE MODIFY COLUMN may rebuild the table and block concurrent writes"
			if o.NewColDefinition != nil {
				if badCharset == "" {
					badCharset = findMySQLNonUTF8MB4InColumns([]*sqlparser.ColumnDefinition{o.NewColDefinition})
				}
				if o.NewColDefinition.Type != nil && o.NewColDefinition.Type.Options != nil && o.NewColDefinition.Type.Options.Reference != nil {
					hasAddFK = true
				}
			}
		case *sqlparser.ChangeColumn:
			hasLockDDL = true
			lockReason = "ALTER TABLE CHANGE COLUMN may rebuild the table and block concurrent writes"
			if o.NewColDefinition != nil {
				if badCharset == "" {
					badCharset = findMySQLNonUTF8MB4InColumns([]*sqlparser.ColumnDefinition{o.NewColDefinition})
				}
				if o.NewColDefinition.Type != nil && o.NewColDefinition.Type.Options != nil && o.NewColDefinition.Type.Options.Reference != nil {
					hasAddFK = true
				}
			}
		case *sqlparser.DropColumn:
			hasLockDDL = true
			lockReason = "ALTER TABLE DROP COLUMN alters table layout and may acquire metadata/rebuild locks"
			findings = append(findings, Finding{
				RuleCode:       RuleDDLDropColumnOrIndex,
				Severity:       SeverityMedium,
				Category:       CategoryCompatibility,
				StatementIndex: idx,
				Message:        "ALTER TABLE DROP COLUMN can break running application queries and rollback compatibility",
				Suggestion:     "Deploy application code stopping reads/writes to the column before dropping it.",
			})
		case *sqlparser.DropKey:
			findings = append(findings, Finding{
				RuleCode:       RuleDDLDropColumnOrIndex,
				Severity:       SeverityMedium,
				Category:       CategoryCompatibility,
				StatementIndex: idx,
				Message:        "ALTER TABLE DROP INDEX/KEY/CONSTRAINT can cause query plan regressions or broken invariants",
				Suggestion:     "Verify query plans and slow-query logs before dropping indexes or constraints.",
			})
			if o.Type == sqlparser.PrimaryKeyType {
				hasLockDDL = true
				lockReason = "ALTER TABLE DROP PRIMARY KEY requires a full table rebuild"
			}
		case *sqlparser.AlterCharset:
			hasLockDDL = true
			lockReason = "ALTER TABLE CONVERT TO CHARACTER SET rebuilds the entire table under exclusive copy lock"
			if badCharset == "" {
				if isNonUTF8MB4Charset(o.CharacterSet) {
					badCharset = o.CharacterSet
				} else if isNonUTF8MB4Collation(o.Collate) {
					badCharset = o.Collate
				}
			}
		case *sqlparser.AddConstraintDefinition:
			if o.ConstraintDefinition != nil {
				if _, ok := o.ConstraintDefinition.Details.(*sqlparser.ForeignKeyDefinition); ok {
					hasAddFK = true
				}
			}
		case *sqlparser.AddIndexDefinition:
			if o.IndexDefinition != nil && o.IndexDefinition.Info != nil && o.IndexDefinition.Info.Type == sqlparser.IndexTypePrimary {
				hasLockDDL = true
				lockReason = "ALTER TABLE ADD PRIMARY KEY requires a full table rebuild"
			} else {
				hasAddIdx = true
			}
		case sqlparser.TableOptions:
			for _, to := range o {
				if strings.EqualFold(to.Name, "engine") {
					hasLockDDL = true
					lockReason = "ALTER TABLE ENGINE=... rebuilds the entire table"
				}
			}
			if badCharset == "" {
				badCharset = findMySQLNonUTF8MB4InTableOptions(o)
			}
		}
	}

	// TiDB executes DDL online natively without MySQL's ALGORITHM=INPLACE/INSTANT + LOCK=NONE syntax.
	if engine != EngineTiDB {
		if hasLockDDL {
			findings = append(findings, Finding{
				RuleCode:       RuleDDLLockRisk,
				Severity:       SeverityHigh,
				Category:       CategoryAvailability,
				StatementIndex: idx,
				Message:        lockReason,
				Suggestion:     "Use online DDL (ALGORITHM=INPLACE/INSTANT, LOCK=NONE) or an external online schema migration tool.",
			})
		} else if hasAddIdx && !(algOnline && lockNone) {
			findings = append(findings, Finding{
				RuleCode:       RuleDDLLockRisk,
				Severity:       SeverityHigh,
				Category:       CategoryAvailability,
				StatementIndex: idx,
				Message:        "ALTER TABLE ADD INDEX omits explicit ALGORITHM=INPLACE/INSTANT and LOCK=NONE",
				Suggestion:     "Specify ALGORITHM=INPLACE, LOCK=NONE to fail fast instead of taking a blocking table lock.",
			})
		}
	}

	if len(missingColComment) > 0 && policy.IsEnabled(RuleDDLRequireColumnComment) {
		findings = append(findings, Finding{
			RuleCode:       RuleDDLRequireColumnComment,
			Severity:       SeverityLow,
			Category:       CategorySchema,
			StatementIndex: idx,
			Message:        "ALTER TABLE ADD COLUMN is missing column COMMENT on: " + summarizeColumnNames(missingColComment),
			Suggestion:     "Add an explicit COMMENT '...' to each newly added column.",
		})
	}
	if badCharset != "" && policy.IsEnabled(RuleDDLRequireUTF8MB4) {
		findings = append(findings, Finding{
			RuleCode:       RuleDDLRequireUTF8MB4,
			Severity:       SeverityMedium,
			Category:       CategorySchema,
			StatementIndex: idx,
			Message:        fmt.Sprintf("ALTER TABLE specifies non-utf8mb4 charset/collation (%s)", badCharset),
			Suggestion:     "Use utf8mb4 charset and utf8mb4_* collation to preserve full UTF-8 compatibility.",
		})
	}
	if hasAddFK && policy.IsEnabled(RuleDDLDisallowForeignKey) {
		findings = append(findings, Finding{
			RuleCode:       RuleDDLDisallowForeignKey,
			Severity:       SeverityMedium,
			Category:       CategorySchema,
			StatementIndex: idx,
			Message:        "ALTER TABLE adds a FOREIGN KEY constraint",
			Suggestion:     "Enforce referential integrity at the application layer rather than adding database-level FOREIGN KEY constraints.",
		})
	}

	return findings
}

func inspectMySQLSelectStyle(sel *sqlparser.Select, idx int) []Finding {
	var findings []Finding
	hasStar := false
	if sel.SelectExprs != nil {
		for _, expr := range sel.SelectExprs.Exprs {
			if _, ok := expr.(*sqlparser.StarExpr); ok {
				hasStar = true
				break
			}
		}
	}
	if hasStar {
		findings = append(findings, Finding{
			RuleCode:       RuleSelectStarOrMissingLimit,
			Severity:       SeverityLow,
			Category:       CategoryPerformance,
			StatementIndex: idx,
			Message:        "SELECT * projects all columns unnecessarily",
			Suggestion:     "List explicit columns instead of SELECT *.",
		})
	}
	if sel.Limit == nil {
		findings = append(findings, Finding{
			RuleCode:       RuleSelectStarOrMissingLimit,
			Severity:       SeverityLow,
			Category:       CategoryPerformance,
			StatementIndex: idx,
			Message:        "Bare SELECT statement omits LIMIT",
			Suggestion:     "Add an explicit LIMIT clause to bound returned rows.",
		})
	}
	return findings
}

func synthesizeMySQLUpdateExplain(u *sqlparser.Update) (string, bool) {
	if u == nil || u.With != nil || u.Where == nil || len(u.TableExprs) != 1 {
		return "", false
	}
	ate, ok := u.TableExprs[0].(*sqlparser.AliasedTableExpr)
	if !ok {
		return "", false
	}
	tn, ok := ate.Expr.(sqlparser.TableName)
	if !ok || tn.IsEmpty() {
		return "", false
	}
	synth := &sqlparser.Select{
		SelectExprs: &sqlparser.SelectExprs{
			Exprs: []sqlparser.SelectExpr{
				&sqlparser.AliasedExpr{Expr: sqlparser.NewIntLiteral("1")},
			},
		},
		From: sqlparser.TableExprs{
			&sqlparser.AliasedTableExpr{Expr: tn, As: ate.As},
		},
		Where: u.Where,
	}
	return sqlparser.String(synth), true
}

func synthesizeMySQLDeleteExplain(d *sqlparser.Delete) (string, bool) {
	if d == nil || d.With != nil || d.Where == nil || len(d.Targets) > 0 || len(d.TableExprs) != 1 {
		return "", false
	}
	ate, ok := d.TableExprs[0].(*sqlparser.AliasedTableExpr)
	if !ok {
		return "", false
	}
	tn, ok := ate.Expr.(sqlparser.TableName)
	if !ok || tn.IsEmpty() {
		return "", false
	}
	synth := &sqlparser.Select{
		SelectExprs: &sqlparser.SelectExprs{
			Exprs: []sqlparser.SelectExpr{
				&sqlparser.AliasedExpr{Expr: sqlparser.NewIntLiteral("1")},
			},
		},
		From: sqlparser.TableExprs{
			&sqlparser.AliasedTableExpr{Expr: tn, As: ate.As},
		},
		Where: d.Where,
	}
	return sqlparser.String(synth), true
}

func scanFallbackSecurityOnly(stmtSQL, engine string, idx int) []Finding {
	all := scanFallbackTokens(stmtSQL, engine, idx)
	out := make([]Finding, 0, len(all))
	for _, f := range all {
		if f.RuleCode == RuleRCEFileExfil || f.RuleCode == RulePrivilegeEscalation {
			out = append(out, f)
		}
	}
	return out
}
