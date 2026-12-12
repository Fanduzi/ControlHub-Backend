package sqllint

import (
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/fan/controlhub/internal/pgsql"
)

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

func analyzePGStatement(stmtSQL string, idx int) (StatementSummary, []Finding) {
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
	summary.Tables = collectPGRangeVars(tree)

	switch n := root.Node.(type) {
	case *pg.Node_CopyStmt:
		summary.Kind = StatementKindDML
		summary.Candidate.SkipReason = ExplainSkipUnsupported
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

	case *pg.Node_CreateFunctionStmt:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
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

	case *pg.Node_CreateExtensionStmt:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
		findings = append(findings, Finding{
			RuleCode:       RuleRCEFileExfil,
			Severity:       SeverityCritical,
			Category:       CategorySecurity,
			StatementIndex: idx,
			Message:        "CREATE EXTENSION loads native database extensions and requires privileged review",
			Suggestion:     "Manage extensions via infrastructure provisioning rather than application change scripts.",
		})

	case *pg.Node_GrantStmt, *pg.Node_GrantRoleStmt, *pg.Node_CreateRoleStmt,
		*pg.Node_AlterRoleStmt, *pg.Node_DropRoleStmt, *pg.Node_AlterRoleSetStmt, *pg.Node_AlterSystemStmt:
		summary.Kind = StatementKindDCL
		summary.Candidate.SkipReason = ExplainSkipUnsupported
		findings = append(findings, Finding{
			RuleCode:       RulePrivilegeEscalation,
			Severity:       SeverityCritical,
			Category:       CategorySecurity,
			StatementIndex: idx,
			Message:        "Statement modifies PostgreSQL roles, privileges, or system configuration",
			Suggestion:     "Manage database roles and ALTER SYSTEM parameters through dedicated IAM/config governance.",
		})

	case *pg.Node_VariableSetStmt:
		summary.Kind = StatementKindDCL
		summary.Candidate.SkipReason = ExplainSkipUnsupported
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
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
		findings = append(findings, Finding{
			RuleCode:       RuleDestructiveDropDatabase,
			Severity:       SeverityCritical,
			Category:       CategoryDestructive,
			StatementIndex: idx,
			Message:        "DROP DATABASE permanently deletes the entire PostgreSQL database",
			Suggestion:     "Confirm backup snapshot and environment tier; requires explicit admin acknowledgement.",
		})

	case *pg.Node_DropStmt:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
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
			summary.Tables = appendPGDropTables(summary.Tables, n.DropStmt)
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
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
		findings = append(findings, Finding{
			RuleCode:       RuleDestructiveDropOrTruncate,
			Severity:       SeverityCritical,
			Category:       CategoryDestructive,
			StatementIndex: idx,
			Message:        "TRUNCATE permanently deletes all rows under an ACCESS EXCLUSIVE lock",
			Suggestion:     "Confirm backup and lock impact before truncating tables.",
		})

	case *pg.Node_IndexStmt:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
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
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
		for _, cmdNode := range n.AlterTableStmt.GetCmds() {
			cmd := cmdNode.GetAlterTableCmd()
			if cmd == nil {
				continue
			}
			switch cmd.GetSubtype() {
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
				}
			}
		}

	case *pg.Node_VacuumStmt:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
		for _, opt := range n.VacuumStmt.GetOptions() {
			if de := opt.GetDefElem(); de != nil && strings.EqualFold(de.GetDefname(), "full") {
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
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
		findings = append(findings, Finding{
			RuleCode:       RuleDDLLockRisk,
			Severity:       SeverityHigh,
			Category:       CategoryAvailability,
			StatementIndex: idx,
			Message:        "CLUSTER rewrites the table under an ACCESS EXCLUSIVE lock",
			Suggestion:     "Avoid CLUSTER during live traffic windows.",
		})

	case *pg.Node_ReindexStmt:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL
		concurrent := false
		for _, opt := range n.ReindexStmt.GetParams() {
			if de := opt.GetDefElem(); de != nil && strings.EqualFold(de.GetDefname(), "concurrently") {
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

	case *pg.Node_CreateStmt, *pg.Node_ViewStmt, *pg.Node_RenameStmt:
		summary.Kind = StatementKindDDL
		summary.Candidate.SkipReason = ExplainSkipDDL

	case *pg.Node_DoStmt, *pg.Node_ExecuteStmt, *pg.Node_PrepareStmt, *pg.Node_CallStmt:
		summary.Kind = StatementKindOther
		summary.Candidate.SkipReason = ExplainSkipUnsupported
		findings = append(findings, Finding{
			RuleCode:       RuleDynamicSQLOrDoBlock,
			Severity:       SeverityHigh,
			Category:       CategorySecurity,
			StatementIndex: idx,
			Message:        "PostgreSQL DO block, PREPARE/EXECUTE, or CALL hides effective statements from static review",
			Suggestion:     "Expand anonymous DO blocks or dynamic SQL into explicit statements.",
		})

	case *pg.Node_UpdateStmt:
		summary.Kind = StatementKindDML
		summary.Candidate.Kind = "update"
		u := n.UpdateStmt
		if u.GetWhereClause() == nil {
			summary.Candidate.SkipReason = ExplainSkipUnfilteredDML
			findings = append(findings, Finding{
				RuleCode:       RuleDMLMissingWhere,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "UPDATE statement is missing a WHERE clause and will modify every row",
				Suggestion:     "Add an explicit selective WHERE predicate before running this UPDATE.",
			})
		} else if isPGTautology(u.GetWhereClause()) {
			summary.Candidate.SkipReason = ExplainSkipUnfilteredDML
			findings = append(findings, Finding{
				RuleCode:       RuleDMLTautologyWhere,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "UPDATE WHERE predicate is a tautology (always true) and will match every row",
				Suggestion:     "Replace the tautological WHERE condition with a selective filter.",
			})
		} else if u.GetWithClause() == nil && len(u.GetFromClause()) == 0 && u.GetRelation() != nil {
			if synth, ok := synthesizePGFilteredSelect(u.GetRelation(), u.GetWhereClause()); ok {
				summary.Candidate.SynthesizedSelectSQL = synth
				summary.Candidate.SkipReason = ""
			} else {
				summary.Candidate.SkipReason = ExplainSkipUnsupported
			}
		}

	case *pg.Node_DeleteStmt:
		summary.Kind = StatementKindDML
		summary.Candidate.Kind = "delete"
		d := n.DeleteStmt
		if d.GetWhereClause() == nil {
			summary.Candidate.SkipReason = ExplainSkipUnfilteredDML
			findings = append(findings, Finding{
				RuleCode:       RuleDMLMissingWhere,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "DELETE statement is missing a WHERE clause and will delete every row",
				Suggestion:     "Add an explicit selective WHERE predicate before running this DELETE.",
			})
		} else if isPGTautology(d.GetWhereClause()) {
			summary.Candidate.SkipReason = ExplainSkipUnfilteredDML
			findings = append(findings, Finding{
				RuleCode:       RuleDMLTautologyWhere,
				Severity:       SeverityCritical,
				Category:       CategoryDestructive,
				StatementIndex: idx,
				Message:        "DELETE WHERE predicate is a tautology (always true) and will delete every row",
				Suggestion:     "Replace the tautological WHERE condition with a selective filter.",
			})
		} else if d.GetWithClause() == nil && len(d.GetUsingClause()) == 0 && d.GetRelation() != nil {
			if synth, ok := synthesizePGFilteredSelect(d.GetRelation(), d.GetWhereClause()); ok {
				summary.Candidate.SynthesizedSelectSQL = synth
				summary.Candidate.SkipReason = ""
			} else {
				summary.Candidate.SkipReason = ExplainSkipUnsupported
			}
		}

	case *pg.Node_InsertStmt:
		summary.Kind = StatementKindDML
		ins := n.InsertStmt
		if ins.GetWithClause() == nil && ins.GetSelectStmt() != nil {
			if innerSel := ins.GetSelectStmt().GetSelectStmt(); innerSel != nil && len(innerSel.GetValuesLists()) == 0 {
				if deparsed, dErr := pgquery.Deparse(&pg.ParseResult{
					Stmts: []*pg.RawStmt{{Stmt: ins.GetSelectStmt()}},
				}); dErr == nil && strings.TrimSpace(deparsed) != "" {
					summary.Candidate.Kind = "insert_select"
					summary.Candidate.SynthesizedSelectSQL = deparsed
					summary.Candidate.SkipReason = ""
				}
			}
		}

	case *pg.Node_SelectStmt:
		summary.Kind = StatementKindSelect
		summary.Candidate.Kind = "select"
		summary.Candidate.SynthesizedSelectSQL = stmtSQL
		summary.Candidate.SkipReason = ""
		findings = append(findings, inspectPGSelectStyle(n.SelectStmt, idx)...)

	default:
		summary.Kind = inferStatementKindFromTokens(stmtSQL, EnginePostgreSQL)
	}

	return summary, findings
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

func synthesizePGFilteredSelect(rel *pg.RangeVar, where *pg.Node) (string, bool) {
	if rel == nil || where == nil || strings.TrimSpace(rel.GetRelname()) == "" {
		return "", false
	}
	pr := &pg.ParseResult{
		Stmts: []*pg.RawStmt{{
			Stmt: &pg.Node{
				Node: &pg.Node_SelectStmt{
					SelectStmt: &pg.SelectStmt{
						TargetList: []*pg.Node{{
							Node: &pg.Node_ResTarget{
								ResTarget: &pg.ResTarget{
									Val: &pg.Node{
										Node: &pg.Node_AConst{
											AConst: &pg.A_Const{
												Val: &pg.A_Const_Ival{Ival: &pg.Integer{Ival: 1}},
											},
										},
									},
								},
							},
						}},
						FromClause: []*pg.Node{{
							Node: &pg.Node_RangeVar{RangeVar: rel},
						}},
						WhereClause: where,
					},
				},
			},
		}},
	}
	deparsed, err := pgquery.Deparse(pr)
	if err != nil || strings.TrimSpace(deparsed) == "" {
		return "", false
	}
	return deparsed, true
}

func inspectPGCommonFuncs(tree *pg.ParseResult, idx int) []Finding {
	var findings []Finding
	walkProtoMessages(tree.ProtoReflect(), func(m protoreflect.Message) {
		if fc, ok := m.Interface().(*pg.FuncCall); ok {
			parts := fc.GetFuncname()
			if len(parts) == 0 {
				return
			}
			if s := parts[len(parts)-1].GetString_(); s != nil {
				name := strings.ToLower(s.GetSval())
				if pgRCEFuncs[name] {
					findings = append(findings, Finding{
						RuleCode:       RuleRCEFileExfil,
						Severity:       SeverityCritical,
						Category:       CategorySecurity,
						StatementIndex: idx,
						Message:        "PostgreSQL function " + name + "() accesses server files or remote hosts",
						Suggestion:     "Remove server-side file I/O and dblink function calls.",
					})
				}
			}
		}
	})
	return findings
}

func collectPGRangeVars(tree *pg.ParseResult) []TableRef {
	var refs []TableRef
	walkProtoMessages(tree.ProtoReflect(), func(m protoreflect.Message) {
		if rv, ok := m.Interface().(*pg.RangeVar); ok {
			name := strings.TrimSpace(rv.GetRelname())
			if name != "" {
				refs = append(refs, TableRef{
					Schema: strings.TrimSpace(rv.GetSchemaname()),
					Table:  name,
				})
			}
		}
	})
	return refs
}

func appendPGDropTables(refs []TableRef, drop *pg.DropStmt) []TableRef {
	for _, obj := range drop.GetObjects() {
		list := obj.GetList()
		if list == nil || len(list.GetItems()) == 0 {
			continue
		}
		items := list.GetItems()
		var parts []string
		for _, it := range items {
			if s := it.GetString_(); s != nil {
				parts = append(parts, strings.TrimSpace(s.GetSval()))
			}
		}
		switch len(parts) {
		case 1:
			if parts[0] != "" {
				refs = append(refs, TableRef{Table: parts[0]})
			}
		case 2:
			if parts[1] != "" {
				refs = append(refs, TableRef{Schema: parts[0], Table: parts[1]})
			}
		case 3:
			if parts[2] != "" {
				refs = append(refs, TableRef{Schema: parts[1], Table: parts[2]})
			}
		}
	}
	return refs
}

func pgDefElemString(de *pg.DefElem) string {
	if de == nil || de.GetArg() == nil {
		return ""
	}
	if s := de.GetArg().GetString_(); s != nil {
		return s.GetSval()
	}
	return ""
}

func pgDefElemBool(de *pg.DefElem) bool {
	if de == nil || de.GetArg() == nil {
		return false
	}
	if b := de.GetArg().GetBoolean(); b != nil {
		return b.GetBoolval()
	}
	if iv := de.GetArg().GetInteger(); iv != nil {
		return iv.GetIval() != 0
	}
	return false
}

func walkProtoMessages(m protoreflect.Message, fn func(protoreflect.Message)) {
	if !m.IsValid() {
		return
	}
	fn(m)
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.IsList() {
			if fd.Kind() == protoreflect.MessageKind {
				list := v.List()
				for i := 0; i < list.Len(); i++ {
					walkProtoMessages(list.Get(i).Message(), fn)
				}
			}
			return true
		}
		if fd.Kind() == protoreflect.MessageKind {
			walkProtoMessages(v.Message(), fn)
		}
		return true
	})
}
