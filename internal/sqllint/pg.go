package sqllint

import (
	"fmt"
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"

	"github.com/fan/controlhub/internal/pgsql"
)

// pgTableLikeIndexesBit mirrors PostgreSQL's CREATE_TABLE_LIKE_INDEXES = 1 << 6
// bitmask from parsenodes.h (also set by CREATE_TABLE_LIKE_ALL and cleared by
// EXCLUDING INDEXES).
const pgTableLikeIndexesBit uint32 = 1 << 6

var pgRCEFuncs = map[string]bool{
	"lo_import":           true,
	"lo_export":           true,
	"pg_read_file":        true,
	"pg_read_binary_file": true,
	"pg_ls_dir":           true,
	"pg_stat_file":        true,
	"dblink":              true,
	"dblink_exec":         true,
}

func analyzePGStatement(stmtSQL string, idx int, policy EffectivePolicy) (StatementSummary, []Finding) {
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
	if err := pgsql.EnsureInitialized(); err != nil {
		return summary, []Finding{{
			RuleCode:       RuleSQLParseError,
			Severity:       SeverityHigh,
			Category:       CategorySyntax,
			StatementIndex: idx,
			Message:        "PostgreSQL parser initialization failed",
		}}
	}

	tree, err := pgquery.Parse(stmtSQL)
	if err != nil || tree == nil || len(tree.Stmts) == 0 || tree.Stmts[0].GetStmt() == nil {
		summary.Kind = inferStatementKindFromTokens(stmtSQL, EnginePostgreSQL)
		findings := scanFallbackTokens(stmtSQL, EnginePostgreSQL, idx)
		findings = append(findings, Finding{
			RuleCode:       RuleSQLParseError,
			Severity:       SeverityHigh,
			Category:       CategorySyntax,
			StatementIndex: idx,
			Message:        "PostgreSQL parser could not parse statement (fail-closed inspection applied)",
			Suggestion:     "Verify PostgreSQL SQL syntax and re-run precheck.",
		})
		return summary, findings
	}

	if len(tree.Stmts) > 1 {
		findings := scanFallbackTokens(stmtSQL, EnginePostgreSQL, idx)
		findings = append(findings, Finding{
			RuleCode:       RuleSQLParseError,
			Severity:       SeverityHigh,
			Category:       CategorySyntax,
			StatementIndex: idx,
			Message:        "Statement unexpectedly parsed into multiple PostgreSQL sub-statements",
			Suggestion:     "Separate statements cleanly with semicolons.",
		})
		return summary, findings
	}

	root := tree.Stmts[0].GetStmt()
	var findings []Finding
	findings = append(findings, inspectPGCommonFuncs(tree, idx)...)
	summary.Tables = collectPGTables(root, idx)

	findings = append(findings, inspectPGNode(root, stmtSQL, idx, true, &summary, policy)...)
	return summary, findings
}

func inspectPGWithClause(wc *pg.WithClause, idx int, summary *StatementSummary, policy EffectivePolicy) (findings []Finding, hasWritableCTE bool) {
	if wc == nil {
		return nil, false
	}
	for _, cteNode := range wc.GetCtes() {
		cte := cteNode.GetCommonTableExpr()
		if cte == nil || cte.GetCtequery() == nil {
			continue
		}
		q := cte.GetCtequery()
		switch q.Node.(type) {
		case *pg.Node_UpdateStmt, *pg.Node_DeleteStmt, *pg.Node_InsertStmt, *pg.Node_MergeStmt:
			hasWritableCTE = true
		}
		subSummary := StatementSummary{Index: idx}
		subFindings := inspectPGNode(q, "", idx, false, &subSummary, policy)
		findings = append(findings, subFindings...)
		if subSummary.Kind == StatementKindDML || subSummary.Kind == StatementKindDDL {
			hasWritableCTE = true
		}
	}
	if hasWritableCTE && summary != nil {
		if summary.Kind == StatementKindSelect || summary.Kind == StatementKindOther {
			summary.Kind = StatementKindDML
		}
		summary.Candidate.SynthesizedSelectSQL = ""
		summary.Candidate.SkipReason = ExplainSkipUnsupported
	}
	return findings, hasWritableCTE
}

func inspectPGNode(node *pg.Node, stmtSQL string, idx int, isRoot bool, summary *StatementSummary, policy EffectivePolicy) []Finding {
	if node == nil {
		return nil
	}
	var findings []Finding

	switch n := node.Node.(type) {
	case *pg.Node_CopyStmt:
		if isRoot {
			summary.Kind = StatementKindDML
			summary.Candidate.SkipReason = ExplainSkipUnsupported
		}
		if n.CopyStmt.GetIsProgram() || strings.TrimSpace(n.CopyStmt.GetFilename()) != "" {
			findings = append(findings, Finding{
				RuleCode:       RuleRCEFileExfil,
				Severity:       SeverityCritical,
				Category:       CategorySecurity,
				StatementIndex: idx,
				Message:        "PostgreSQL COPY with PROGRAM or server-side file path poses RCE/file-exfiltration risk",
				Suggestion:     "Remove PROGRAM and server-side filesystem paths from COPY.",
			})
		}
		if n.CopyStmt.GetQuery() != nil {
			sub := StatementSummary{Index: idx}
			findings = append(findings, inspectPGNode(n.CopyStmt.GetQuery(), "", idx, false, &sub, policy)...)
		}

	case *pg.Node_ExplainStmt:
		isAnalyze := false
		for _, opt := range n.ExplainStmt.GetOptions() {
			if de := opt.GetDefElem(); de != nil && strings.EqualFold(de.GetDefname(), "analyze") && pgDefElemBoolDefaultTrue(de) {
				isAnalyze = true
				break
			}
		}
		sub := StatementSummary{Index: idx}
		innerFindings := inspectPGNode(n.ExplainStmt.GetQuery(), "", idx, true, &sub, policy)
		findings = append(findings, innerFindings...)
		if isRoot {
			summary.Kind = sub.Kind
			summary.Candidate.SkipReason = ExplainSkipUnsupported
		}
		if isAnalyze && (sub.Kind == StatementKindDML || sub.Kind == StatementKindDDL || sub.Kind == StatementKindDCL) {
			findings = append(findings, Finding{
				RuleCode:       RuleDynamicSQLOrDoBlock,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "PostgreSQL EXPLAIN ANALYZE actually executes the wrapped mutating statement",
				Suggestion:     "Remove EXPLAIN ANALYZE on mutating statements; use read-only EXPLAIN without ANALYZE.",
			})
		}

	case *pg.Node_RuleStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		for _, act := range n.RuleStmt.GetActions() {
			sub := StatementSummary{Index: idx}
			findings = append(findings, inspectPGNode(act, "", idx, false, &sub, policy)...)
		}

	case *pg.Node_LoadStmt:
		if isRoot {
			summary.Kind = StatementKindOther
			summary.Candidate.SkipReason = ExplainSkipUnsupported
		}
		findings = append(findings, Finding{
			RuleCode:       RuleRCEFileExfil,
			Severity:       SeverityCritical,
			Category:       CategorySecurity,
			StatementIndex: idx,
			Message:        "PostgreSQL LOAD loads arbitrary native shared libraries into the server process",
			Suggestion:     "Remove LOAD statements from governed change scripts.",
		})

	case *pg.Node_CreatePlangStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		findings = append(findings, Finding{
			RuleCode:       RuleRCEFileExfil,
			Severity:       SeverityCritical,
			Category:       CategorySecurity,
			StatementIndex: idx,
			Message:        "CREATE LANGUAGE installs a server-side procedural language handler",
			Suggestion:     "Provision procedural languages via controlled infrastructure rather than change scripts.",
		})

	case *pg.Node_CreateFunctionStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		for _, opt := range n.CreateFunctionStmt.GetOptions() {
			de := opt.GetDefElem()
			if de == nil {
				continue
			}
			switch strings.ToLower(de.GetDefname()) {
			case "language":
				lang := strings.ToUpper(pgDefElemString(de))
				if pgUntrustedLanguages[lang] {
					findings = append(findings, Finding{
						RuleCode:       RuleRCEFileExfil,
						Severity:       SeverityCritical,
						Category:       CategorySecurity,
						StatementIndex: idx,
						Message:        "CREATE FUNCTION uses untrusted language " + lang + " (host RCE risk)",
						Suggestion:     "Use trusted SQL or PL/pgSQL languages instead.",
					})
				}
			case "security":
				if pgDefElemBool(de) {
					findings = append(findings, Finding{
						RuleCode:       RulePrivilegeEscalation,
						Severity:       SeverityCritical,
						Category:       CategorySecurity,
						StatementIndex: idx,
						Message:        "CREATE FUNCTION ... SECURITY DEFINER executes with definer privileges",
						Suggestion:     "Prefer SECURITY INVOKER or review privilege boundaries explicitly.",
					})
				}
			}
		}

	case *pg.Node_AlterFunctionStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		for _, act := range n.AlterFunctionStmt.GetActions() {
			if de := act.GetDefElem(); de != nil && strings.EqualFold(de.GetDefname(), "security") && pgDefElemBool(de) {
				findings = append(findings, Finding{
					RuleCode:       RulePrivilegeEscalation,
					Severity:       SeverityCritical,
					Category:       CategorySecurity,
					StatementIndex: idx,
					Message:        "ALTER FUNCTION ... SECURITY DEFINER escalates execution privileges to the function owner",
					Suggestion:     "Keep functions SECURITY INVOKER unless explicitly approved by an administrator.",
				})
			}
		}

	case *pg.Node_CreateExtensionStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		findings = append(findings, Finding{
			RuleCode:       RuleRCEFileExfil,
			Severity:       SeverityCritical,
			Category:       CategorySecurity,
			StatementIndex: idx,
			Message:        "CREATE EXTENSION loads native database extensions and requires privileged review",
			Suggestion:     "Manage extensions via infrastructure provisioning rather than application change scripts.",
		})

	case *pg.Node_GrantStmt, *pg.Node_GrantRoleStmt, *pg.Node_CreateRoleStmt,
		*pg.Node_AlterRoleStmt, *pg.Node_DropRoleStmt, *pg.Node_AlterRoleSetStmt,
		*pg.Node_AlterSystemStmt, *pg.Node_AlterDefaultPrivilegesStmt, *pg.Node_AlterOwnerStmt:
		if isRoot {
			summary.Kind = StatementKindDCL
			summary.Candidate.SkipReason = ExplainSkipUnsupported
		}
		findings = append(findings, Finding{
			RuleCode:       RulePrivilegeEscalation,
			Severity:       SeverityCritical,
			Category:       CategorySecurity,
			StatementIndex: idx,
			Message:        "Statement modifies PostgreSQL roles, privileges, ownership, or system configuration",
			Suggestion:     "Manage database roles, ownership, and ALTER SYSTEM parameters through dedicated IAM/config governance.",
		})

	case *pg.Node_DropOwnedStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		findings = append(findings,
			Finding{
				RuleCode:       RuleDestructiveDropOrTruncate,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "DROP OWNED BY permanently drops all database objects owned by the target role(s)",
				Suggestion:     "Reassign ownership explicitly and audit owned objects before dropping.",
			},
			Finding{
				RuleCode:       RulePrivilegeEscalation,
				Severity:       SeverityCritical,
				Category:       CategorySecurity,
				StatementIndex: idx,
				Message:        "DROP OWNED BY revokes privileges and alters role-owned objects across the database",
				Suggestion:     "Manage role lifecycle through dedicated IAM governance.",
			},
		)

	case *pg.Node_ReassignOwnedStmt:
		if isRoot {
			summary.Kind = StatementKindDCL
			summary.Candidate.SkipReason = ExplainSkipUnsupported
		}
		findings = append(findings, Finding{
			RuleCode:       RulePrivilegeEscalation,
			Severity:       SeverityCritical,
			Category:       CategorySecurity,
			StatementIndex: idx,
			Message:        "REASSIGN OWNED BY transfers object ownership across database roles",
			Suggestion:     "Manage database role ownership transfers through dedicated IAM governance.",
		})

	case *pg.Node_VariableSetStmt:
		if isRoot {
			summary.Kind = StatementKindDCL
			summary.Candidate.SkipReason = ExplainSkipUnsupported
		}
		vname := strings.ToLower(n.VariableSetStmt.GetName())
		if vname == "role" || vname == "session_authorization" {
			findings = append(findings, Finding{
				RuleCode:       RulePrivilegeEscalation,
				Severity:       SeverityCritical,
				Category:       CategorySecurity,
				StatementIndex: idx,
				Message:        "SET/RESET ROLE or SESSION AUTHORIZATION changes effective database privileges",
				Suggestion:     "Remove role-switching statements from governed change scripts.",
			})
		}

	case *pg.Node_DropdbStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		findings = append(findings, Finding{
			RuleCode:       RuleDestructiveDropDatabase,
			Severity:       SeverityCritical,
			Category:       CategoryDestructive,
			StatementIndex: idx,
			Message:        "DROP DATABASE permanently deletes the entire PostgreSQL database",
			Suggestion:     "Confirm backup snapshot and environment tier; requires explicit admin acknowledgement.",
		})

	case *pg.Node_DropStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		switch n.DropStmt.GetRemoveType() {
		case pg.ObjectType_OBJECT_SCHEMA:
			findings = append(findings, Finding{
				RuleCode:       RuleDestructiveDropDatabase,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "DROP SCHEMA permanently deletes the schema and its objects",
				Suggestion:     "Confirm backup snapshot before dropping schemas.",
			})
		case pg.ObjectType_OBJECT_TABLE:
			findings = append(findings, Finding{
				RuleCode:       RuleDestructiveDropOrTruncate,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "DROP TABLE permanently destroys table schema and data",
				Suggestion:     "Confirm backup and application readiness before dropping tables.",
			})
		case pg.ObjectType_OBJECT_INDEX:
			if !n.DropStmt.GetConcurrent() {
				findings = append(findings, Finding{
					RuleCode:       RuleDDLLockRisk,
					Severity:       SeverityHigh,
					Category:       CategoryAvailability,
					StatementIndex: idx,
					Message:        "DROP INDEX without CONCURRENTLY takes an ACCESS EXCLUSIVE lock",
					Suggestion:     "Use DROP INDEX CONCURRENTLY to avoid blocking reads and writes.",
				})
			}
		}

	case *pg.Node_TruncateStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		findings = append(findings, Finding{
			RuleCode:       RuleDestructiveDropOrTruncate,
			Severity:       SeverityCritical,
			Category:       CategoryDestructive,
			StatementIndex: idx,
			Message:        "TRUNCATE permanently deletes all rows under an ACCESS EXCLUSIVE lock",
			Suggestion:     "Confirm backup and lock impact before truncating tables.",
		})

	case *pg.Node_IndexStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		if !n.IndexStmt.GetConcurrent() {
			findings = append(findings, Finding{
				RuleCode:       RuleDDLLockRisk,
				Severity:       SeverityHigh,
				Category:       CategoryAvailability,
				StatementIndex: idx,
				Message:        "CREATE INDEX without CONCURRENTLY blocks concurrent writes on the table",
				Suggestion:     "Use CREATE INDEX CONCURRENTLY to build indexes without blocking writes.",
			})
		}

	case *pg.Node_AlterTableStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		for _, cmdNode := range n.AlterTableStmt.GetCmds() {
			cmd := cmdNode.GetAlterTableCmd()
			if cmd == nil {
				continue
			}
			switch cmd.GetSubtype() {
			case pg.AlterTableType_AT_ChangeOwner:
				findings = append(findings, Finding{
					RuleCode:       RulePrivilegeEscalation,
					Severity:       SeverityCritical,
					Category:       CategorySecurity,
					StatementIndex: idx,
					Message:        "ALTER TABLE ... OWNER TO transfers table ownership and privileges to another role",
					Suggestion:     "Manage database object ownership through dedicated IAM governance.",
				})
			case pg.AlterTableType_AT_DropColumn, pg.AlterTableType_AT_DropConstraint:
				findings = append(findings, Finding{
					RuleCode:       RuleDDLDropColumnOrIndex,
					Severity:       SeverityMedium,
					Category:       CategoryCompatibility,
					StatementIndex: idx,
					Message:        "ALTER TABLE DROP COLUMN/CONSTRAINT may break active queries or integrity invariants",
					Suggestion:     "Verify application compatibility before dropping columns or constraints.",
				})
			case pg.AlterTableType_AT_AlterColumnType:
				findings = append(findings, Finding{
					RuleCode:       RuleDDLLockRisk,
					Severity:       SeverityHigh,
					Category:       CategoryAvailability,
					StatementIndex: idx,
					Message:        "ALTER TABLE ALTER COLUMN ... TYPE rewrites the table under ACCESS EXCLUSIVE lock",
					Suggestion:     "Use expand-and-contract column migration for large tables.",
				})
			case pg.AlterTableType_AT_AddColumn:
				if col := cmd.GetDef().GetColumnDef(); col != nil && policy.IsEnabled(RuleDDLDisallowForeignKey) {
					for _, cn := range col.GetConstraints() {
						if c := cn.GetConstraint(); c != nil && c.GetContype() == pg.ConstrType_CONSTR_FOREIGN {
							findings = append(findings, Finding{
								RuleCode:       RuleDDLDisallowForeignKey,
								Severity:       SeverityMedium,
								Category:       CategorySchema,
								StatementIndex: idx,
								Message:        "ALTER TABLE ADD COLUMN defines a FOREIGN KEY constraint",
								Suggestion:     "Enforce referential integrity at the application layer rather than adding database-level FOREIGN KEY constraints.",
							})
							break
						}
					}
				}
			case pg.AlterTableType_AT_AddConstraint:
				if c := cmd.GetDef().GetConstraint(); c != nil {
					ct := c.GetContype()
					if (ct == pg.ConstrType_CONSTR_FOREIGN || ct == pg.ConstrType_CONSTR_CHECK) && !c.GetSkipValidation() {
						findings = append(findings, Finding{
							RuleCode:       RuleDDLLockRisk,
							Severity:       SeverityHigh,
							Category:       CategoryAvailability,
							StatementIndex: idx,
							Message:        "ALTER TABLE ADD FOREIGN KEY/CHECK without NOT VALID scans the full table under lock",
							Suggestion:     "Add the constraint with NOT VALID first, then run ALTER TABLE VALIDATE CONSTRAINT.",
						})
					}
					if ct == pg.ConstrType_CONSTR_FOREIGN && policy.IsEnabled(RuleDDLDisallowForeignKey) {
						findings = append(findings, Finding{
							RuleCode:       RuleDDLDisallowForeignKey,
							Severity:       SeverityMedium,
							Category:       CategorySchema,
							StatementIndex: idx,
							Message:        "ALTER TABLE adds a FOREIGN KEY constraint",
							Suggestion:     "Enforce referential integrity at the application layer rather than adding database-level FOREIGN KEY constraints.",
						})
					}
				}
			}
		}

	case *pg.Node_VacuumStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		for _, opt := range n.VacuumStmt.GetOptions() {
			if de := opt.GetDefElem(); de != nil && strings.EqualFold(de.GetDefname(), "full") && pgDefElemBoolDefaultTrue(de) {
				findings = append(findings, Finding{
					RuleCode:       RuleDDLLockRisk,
					Severity:       SeverityHigh,
					Category:       CategoryAvailability,
					StatementIndex: idx,
					Message:        "VACUUM FULL rewrites the table under an ACCESS EXCLUSIVE lock",
					Suggestion:     "Use standard VACUUM or pg_repack instead of VACUUM FULL on live tables.",
				})
				break
			}
		}

	case *pg.Node_ClusterStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		findings = append(findings, Finding{
			RuleCode:       RuleDDLLockRisk,
			Severity:       SeverityHigh,
			Category:       CategoryAvailability,
			StatementIndex: idx,
			Message:        "CLUSTER rewrites the table under an ACCESS EXCLUSIVE lock",
			Suggestion:     "Avoid CLUSTER during live traffic windows.",
		})

	case *pg.Node_ReindexStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		concurrent := false
		for _, opt := range n.ReindexStmt.GetParams() {
			if de := opt.GetDefElem(); de != nil && strings.EqualFold(de.GetDefname(), "concurrently") && pgDefElemBoolDefaultTrue(de) {
				concurrent = true
				break
			}
		}
		if !concurrent {
			findings = append(findings, Finding{
				RuleCode:       RuleDDLLockRisk,
				Severity:       SeverityHigh,
				Category:       CategoryAvailability,
				StatementIndex: idx,
				Message:        "REINDEX without CONCURRENTLY locks the table against concurrent access",
				Suggestion:     "Use REINDEX ... CONCURRENTLY on PostgreSQL 12+.",
			})
		}

	case *pg.Node_CreateStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		findings = append(findings, inspectPGCreateTable(n.CreateStmt, idx, policy)...)

	case *pg.Node_CreateTableAsStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}
		if n.CreateTableAsStmt.GetObjtype() == pg.ObjectType_OBJECT_TABLE && policy.IsEnabled(RuleDDLRequirePrimaryKey) {
			findings = append(findings, Finding{
				RuleCode:       RuleDDLRequirePrimaryKey,
				Severity:       SeverityHigh,
				Category:       CategorySchema,
				StatementIndex: idx,
				Message:        "CREATE TABLE ... AS SELECT does not define a PRIMARY KEY",
				Suggestion:     "Define the table explicitly with a PRIMARY KEY before inserting rows to guarantee unique row identity and logical replication support.",
			})
		}
		if q := n.CreateTableAsStmt.GetQuery(); q != nil {
			sub := StatementSummary{Index: idx}
			findings = append(findings, inspectPGNode(q, "", idx, false, &sub, policy)...)
		}

	case *pg.Node_ViewStmt, *pg.Node_RenameStmt:
		if isRoot {
			summary.Kind = StatementKindDDL
			summary.Candidate.SkipReason = ExplainSkipDDL
		}

	case *pg.Node_DoStmt, *pg.Node_ExecuteStmt, *pg.Node_PrepareStmt, *pg.Node_CallStmt:
		if isRoot {
			summary.Kind = StatementKindOther
			summary.Candidate.SkipReason = ExplainSkipUnsupported
		}
		findings = append(findings, Finding{
			RuleCode:       RuleDynamicSQLOrDoBlock,
			Severity:       SeverityHigh,
			Category:       CategorySecurity,
			StatementIndex: idx,
			Message:        "PostgreSQL DO block, PREPARE/EXECUTE, or CALL hides effective statements from static review",
			Suggestion:     "Expand anonymous DO blocks or dynamic SQL into explicit statements.",
		})

	case *pg.Node_UpdateStmt:
		u := n.UpdateStmt
		if isRoot {
			summary.Kind = StatementKindDML
			summary.Candidate.Kind = "update"
		}
		cteFindings, _ := inspectPGWithClause(u.GetWithClause(), idx, summary, policy)
		findings = append(findings, cteFindings...)
		if u.GetWhereClause() == nil {
			if isRoot {
				summary.Candidate.SkipReason = ExplainSkipUnfilteredDML
			}
			findings = append(findings, Finding{
				RuleCode:       RuleDMLMissingWhere,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "UPDATE statement is missing a WHERE clause and will modify every row",
				Suggestion:     "Add an explicit selective WHERE predicate before running this UPDATE.",
			})
		} else if isPGTautology(u.GetWhereClause()) {
			if isRoot {
				summary.Candidate.SkipReason = ExplainSkipUnfilteredDML
			}
			findings = append(findings, Finding{
				RuleCode:       RuleDMLTautologyWhere,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "UPDATE WHERE predicate is a tautology (always true) and will match every row",
				Suggestion:     "Replace the tautological WHERE condition with a selective filter.",
			})
		} else if isRoot && u.GetWithClause() == nil && len(u.GetFromClause()) == 0 && u.GetRelation() != nil {
			if synth, ok := synthesizePGFilteredSelect(u.GetRelation(), u.GetWhereClause()); ok {
				summary.Candidate.SynthesizedSelectSQL = synth
				summary.Candidate.SkipReason = ""
			} else {
				summary.Candidate.SkipReason = ExplainSkipUnsupported
			}
		}

	case *pg.Node_DeleteStmt:
		d := n.DeleteStmt
		if isRoot {
			summary.Kind = StatementKindDML
			summary.Candidate.Kind = "delete"
		}
		cteFindings, _ := inspectPGWithClause(d.GetWithClause(), idx, summary, policy)
		findings = append(findings, cteFindings...)
		if d.GetWhereClause() == nil {
			if isRoot {
				summary.Candidate.SkipReason = ExplainSkipUnfilteredDML
			}
			findings = append(findings, Finding{
				RuleCode:       RuleDMLMissingWhere,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "DELETE statement is missing a WHERE clause and will delete every row",
				Suggestion:     "Add an explicit selective WHERE predicate before running this DELETE.",
			})
		} else if isPGTautology(d.GetWhereClause()) {
			if isRoot {
				summary.Candidate.SkipReason = ExplainSkipUnfilteredDML
			}
			findings = append(findings, Finding{
				RuleCode:       RuleDMLTautologyWhere,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "DELETE WHERE predicate is a tautology (always true) and will delete every row",
				Suggestion:     "Replace the tautological WHERE condition with a selective filter.",
			})
		} else if isRoot && d.GetWithClause() == nil && len(d.GetUsingClause()) == 0 && d.GetRelation() != nil {
			if synth, ok := synthesizePGFilteredSelect(d.GetRelation(), d.GetWhereClause()); ok {
				summary.Candidate.SynthesizedSelectSQL = synth
				summary.Candidate.SkipReason = ""
			} else {
				summary.Candidate.SkipReason = ExplainSkipUnsupported
			}
		}

	case *pg.Node_InsertStmt:
		ins := n.InsertStmt
		if isRoot {
			summary.Kind = StatementKindDML
		}
		cteFindings, _ := inspectPGWithClause(ins.GetWithClause(), idx, summary, policy)
		findings = append(findings, cteFindings...)
		if ins.GetSelectStmt() != nil {
			sub := StatementSummary{Index: idx}
			findings = append(findings, inspectPGNode(ins.GetSelectStmt(), "", idx, false, &sub, policy)...)
		}
		if isRoot && ins.GetWithClause() == nil && ins.GetSelectStmt() != nil {
			if innerSel := ins.GetSelectStmt().GetSelectStmt(); innerSel != nil && len(innerSel.GetValuesLists()) == 0 && innerSel.GetWithClause() == nil {
				if deparsed, dErr := pgquery.Deparse(&pg.ParseResult{
					Stmts: []*pg.RawStmt{{Stmt: ins.GetSelectStmt()}},
				}); dErr == nil && strings.TrimSpace(deparsed) != "" {
					summary.Candidate.Kind = "insert_select"
					summary.Candidate.SynthesizedSelectSQL = deparsed
					summary.Candidate.SkipReason = ""
				}
			}
		}

	case *pg.Node_MergeStmt:
		m := n.MergeStmt
		if isRoot {
			summary.Kind = StatementKindDML
			summary.Candidate.SkipReason = ExplainSkipUnsupported
		}
		cteFindings, _ := inspectPGWithClause(m.GetWithClause(), idx, summary, policy)
		findings = append(findings, cteFindings...)
		if m.GetJoinCondition() == nil || isPGTautology(m.GetJoinCondition()) {
			for _, wcNode := range m.GetMergeWhenClauses() {
				wc := wcNode.GetMergeWhenClause()
				if wc == nil {
					continue
				}
				if (wc.GetCommandType() == pg.CmdType_CMD_DELETE || wc.GetCommandType() == pg.CmdType_CMD_UPDATE) &&
					(wc.GetCondition() == nil || isPGTautology(wc.GetCondition())) {
					findings = append(findings, Finding{
						RuleCode:       RuleDMLTautologyWhere,
						Severity:       SeverityCritical,
						Category:       CategoryDestructive,
						StatementIndex: idx,
						Message:        "MERGE statement applies an unconditional or tautological UPDATE/DELETE across the target table",
						Suggestion:     "Restrict MERGE join and WHEN conditions with selective predicates.",
					})
					break
				}
			}
		}

	case *pg.Node_SelectStmt:
		s := n.SelectStmt
		if isRoot {
			summary.Kind = StatementKindSelect
			summary.Candidate.Kind = "select"
			summary.Candidate.SynthesizedSelectSQL = stmtSQL
			summary.Candidate.SkipReason = ""
		}
		cteFindings, hasWritableCTE := inspectPGWithClause(s.GetWithClause(), idx, summary, policy)
		findings = append(findings, cteFindings...)
		if s.GetIntoClause() != nil {
			if isRoot {
				summary.Kind = StatementKindDDL
				summary.Candidate.SynthesizedSelectSQL = ""
				summary.Candidate.SkipReason = ExplainSkipDDL
			}
			findings = append(findings, Finding{
				RuleCode:       RuleDDLLockRisk,
				Severity:       SeverityMedium,
				Category:       CategorySchema,
				StatementIndex: idx,
				Message:        "SELECT ... INTO creates a new table directly from query output",
				Suggestion:     "Use explicit CREATE TABLE + bounded INSERT statements for clear schema governance.",
			})
		}
		if s.GetLarg() != nil {
			sub := StatementSummary{Index: idx}
			findings = append(findings, inspectPGNode(&pg.Node{Node: &pg.Node_SelectStmt{SelectStmt: s.GetLarg()}}, "", idx, false, &sub, policy)...)
		}
		if s.GetRarg() != nil {
			sub := StatementSummary{Index: idx}
			findings = append(findings, inspectPGNode(&pg.Node{Node: &pg.Node_SelectStmt{SelectStmt: s.GetRarg()}}, "", idx, false, &sub, policy)...)
		}
		if isRoot && !hasWritableCTE && s.GetIntoClause() == nil {
			findings = append(findings, inspectPGSelectStyle(s, idx)...)
		}

	default:
		if isRoot {
			summary.Kind = inferStatementKindFromTokens(stmtSQL, EnginePostgreSQL)
		}
		if stmtSQL != "" {
			findings = append(findings, scanFallbackTokens(stmtSQL, EnginePostgreSQL, idx)...)
		}
	}

	return findings
}

func inspectPGCreateTable(cs *pg.CreateStmt, idx int, policy EffectivePolicy) []Finding {
	if cs == nil {
		return nil
	}
	var (
		hasPK             bool
		copiesLikeIndexes bool
		hasFK             bool
		secondaryIdxCount int
		findings          []Finding
	)
	inspectConstraint := func(c *pg.Constraint) {
		if c == nil {
			return
		}
		switch c.GetContype() {
		case pg.ConstrType_CONSTR_PRIMARY:
			hasPK = true
		case pg.ConstrType_CONSTR_UNIQUE, pg.ConstrType_CONSTR_EXCLUSION:
			secondaryIdxCount++
		case pg.ConstrType_CONSTR_FOREIGN:
			hasFK = true
		}
	}

	for _, elt := range cs.GetTableElts() {
		if elt == nil {
			continue
		}
		if like := elt.GetTableLikeClause(); like != nil {
			if (like.GetOptions() & pgTableLikeIndexesBit) != 0 {
				copiesLikeIndexes = true
			}
			continue
		}
		if c := elt.GetConstraint(); c != nil {
			inspectConstraint(c)
			continue
		}
		if col := elt.GetColumnDef(); col != nil {
			for _, cn := range col.GetConstraints() {
				inspectConstraint(cn.GetConstraint())
			}
		}
	}
	for _, cn := range cs.GetConstraints() {
		inspectConstraint(cn.GetConstraint())
	}

	// Only partition children (PARTITION OF) and LIKE clauses that copy indexes
	// (INCLUDING INDEXES / INCLUDING ALL without EXCLUDING INDEXES) can inherit a PK.
	// Plain LIKE, INHERITS, and CREATE TABLE ... OF type do NOT inherit a primary key.
	pkExempt := copiesLikeIndexes || cs.GetPartbound() != nil
	if !hasPK && !pkExempt && policy.IsEnabled(RuleDDLRequirePrimaryKey) {
		findings = append(findings, Finding{
			RuleCode:       RuleDDLRequirePrimaryKey,
			Severity:       SeverityHigh,
			Category:       CategorySchema,
			StatementIndex: idx,
			Message:        "CREATE TABLE does not define a PRIMARY KEY",
			Suggestion:     "Add an explicit PRIMARY KEY column or constraint to guarantee unique row identity and logical replication support.",
		})
	}
	if policy.IsEnabled(RuleDDLMaxIndexesPerTable) {
		maxIdx := policy.Threshold(RuleDDLMaxIndexesPerTable)
		if maxIdx <= 0 {
			maxIdx = 5
		}
		if secondaryIdxCount > maxIdx {
			findings = append(findings, Finding{
				RuleCode:       RuleDDLMaxIndexesPerTable,
				Severity:       SeverityMedium,
				Category:       CategoryPerformance,
				StatementIndex: idx,
				Message:        fmt.Sprintf("CREATE TABLE defines %d secondary/unique constraints, exceeding the maximum of %d", secondaryIdxCount, maxIdx),
				Suggestion:     "Consolidate redundant unique/exclusion constraints within the configured environment threshold.",
			})
		}
	}
	if hasFK && policy.IsEnabled(RuleDDLDisallowForeignKey) {
		findings = append(findings, Finding{
			RuleCode:       RuleDDLDisallowForeignKey,
			Severity:       SeverityMedium,
			Category:       CategorySchema,
			StatementIndex: idx,
			Message:        "CREATE TABLE defines a FOREIGN KEY constraint",
			Suggestion:     "Enforce referential integrity at the application layer rather than using database-level FOREIGN KEY constraints.",
		})
	}
	return findings
}

func inspectPGSelectStyle(sel *pg.SelectStmt, idx int) []Finding {
	var findings []Finding
	hasStar := false
	for _, tl := range sel.GetTargetList() {
		rt := tl.GetResTarget()
		if rt == nil {
			continue
		}
		if cr := rt.GetVal().GetColumnRef(); cr != nil {
			for _, f := range cr.GetFields() {
				if f.GetAStar() != nil {
					hasStar = true
					break
				}
			}
		}
		if hasStar {
			break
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
	if sel.GetLimitCount() == nil {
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
