package sqlexec

import (
	"fmt"
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/pgsql"
)

const (
	PGDDLSubCreateIndexConcurrent = "pg_create_index_concurrent"
	PGDDLSubDropIndexConcurrent   = "pg_drop_index_concurrent"
	PGDDLSubAddConstraintNotValid = "pg_add_constraint_not_valid"
	PGDDLSubValidateConstraint    = "pg_validate_constraint"
	PGDDLSubFastAlter             = "pg_fast_alter"
)

func parsePGDDLTarget(databaseName, defaultSchema, cleanSQL string) (ParsedDDLTarget, error) {
	if err := pgsql.EnsureInitialized(); err != nil {
		return ParsedDDLTarget{}, fmt.Errorf("%w: postgresql parser initialization failed", ErrPlanRejected)
	}
	tree, err := pgquery.Parse(cleanSQL)
	if err != nil || tree == nil || len(tree.Stmts) == 0 || tree.Stmts[0].GetStmt() == nil {
		return ParsedDDLTarget{}, fmt.Errorf("%w: invalid or incomplete PostgreSQL DDL syntax", ErrPlanRejected)
	}
	if len(tree.Stmts) > 1 {
		return ParsedDDLTarget{}, fmt.Errorf("%w: multi-statement PostgreSQL DDL scripts are forbidden", ErrPlanRejected)
	}
	if strings.TrimSpace(defaultSchema) == "" {
		defaultSchema = "public"
	}

	root := tree.Stmts[0].GetStmt()
	switch n := root.Node.(type) {
	case *pg.Node_IndexStmt:
		idx := n.IndexStmt
		if !idx.GetConcurrent() {
			return ParsedDDLTarget{}, fmt.Errorf("%w: pg_safe_ddl requires CREATE INDEX CONCURRENTLY", ErrPlanRejected)
		}
		if idx.GetIfNotExists() {
			return ParsedDDLTarget{}, fmt.Errorf("%w: CREATE INDEX CONCURRENTLY IF NOT EXISTS is forbidden in pg_safe_ddl (an INVALID remnant could mask failures)", ErrPlanRejected)
		}
		if strings.TrimSpace(idx.GetIdxname()) == "" {
			return ParsedDDLTarget{}, fmt.Errorf("%w: CREATE INDEX CONCURRENTLY must specify an explicit index name for safe invalid-index tracking", ErrPlanRejected)
		}
		sc, tbl, err := extractPGDDLRangeVar(idx.GetRelation(), databaseName, defaultSchema)
		if err != nil {
			return ParsedDDLTarget{}, err
		}
		return ParsedDDLTarget{
			DatabaseName: databaseName,
			SchemaName:   sc,
			TableName:    tbl,
			ObjectName:   idx.GetIdxname(),
			DDLSubKind:   PGDDLSubCreateIndexConcurrent,
		}, nil

	case *pg.Node_DropStmt:
		ds := n.DropStmt
		if ds.GetRemoveType() != pg.ObjectType_OBJECT_INDEX {
			return ParsedDDLTarget{}, fmt.Errorf("%w: DROP %v is forbidden in pg_safe_ddl (only DROP INDEX CONCURRENTLY is permitted)", ErrPlanRejected, ds.GetRemoveType())
		}
		if !ds.GetConcurrent() {
			return ParsedDDLTarget{}, fmt.Errorf("%w: pg_safe_ddl requires DROP INDEX CONCURRENTLY", ErrPlanRejected)
		}
		if ds.GetBehavior() == pg.DropBehavior_DROP_CASCADE {
			return ParsedDDLTarget{}, fmt.Errorf("%w: DROP INDEX CONCURRENTLY CASCADE is forbidden in pg_safe_ddl", ErrPlanRejected)
		}
		if len(ds.GetObjects()) != 1 {
			return ParsedDDLTarget{}, fmt.Errorf("%w: DROP INDEX CONCURRENTLY must target exactly one index", ErrPlanRejected)
		}
		sc, idxName, err := extractPGDropIndexName(ds.GetObjects()[0], databaseName, defaultSchema)
		if err != nil {
			return ParsedDDLTarget{}, err
		}
		return ParsedDDLTarget{
			DatabaseName: databaseName,
			SchemaName:   sc,
			TableName:    "",
			ObjectName:   idxName,
			DDLSubKind:   PGDDLSubDropIndexConcurrent,
		}, nil

	case *pg.Node_AlterTableStmt:
		at := n.AlterTableStmt
		if at.GetObjtype() != pg.ObjectType_OBJECT_TABLE {
			return ParsedDDLTarget{}, fmt.Errorf("%w: only ALTER TABLE is permitted in pg_safe_ddl", ErrPlanRejected)
		}
		sc, tbl, err := extractPGDDLRangeVar(at.GetRelation(), databaseName, defaultSchema)
		if err != nil {
			return ParsedDDLTarget{}, err
		}
		subKind, objName, err := classifyPGAlterCommands(at.GetCmds())
		if err != nil {
			return ParsedDDLTarget{}, err
		}
		return ParsedDDLTarget{
			DatabaseName: databaseName,
			SchemaName:   sc,
			TableName:    tbl,
			ObjectName:   objName,
			DDLSubKind:   subKind,
		}, nil

	case *pg.Node_RenameStmt:
		rs := n.RenameStmt
		if rs.GetRenameType() != pg.ObjectType_OBJECT_COLUMN || rs.GetRelationType() != pg.ObjectType_OBJECT_TABLE {
			return ParsedDDLTarget{}, fmt.Errorf("%w: only ALTER TABLE ... RENAME COLUMN is permitted in pg_safe_ddl", ErrPlanRejected)
		}
		sc, tbl, err := extractPGDDLRangeVar(rs.GetRelation(), databaseName, defaultSchema)
		if err != nil {
			return ParsedDDLTarget{}, err
		}
		return ParsedDDLTarget{
			DatabaseName: databaseName,
			SchemaName:   sc,
			TableName:    tbl,
			ObjectName:   rs.GetSubname(),
			DDLSubKind:   PGDDLSubFastAlter,
		}, nil

	default:
		return ParsedDDLTarget{}, fmt.Errorf("%w: unsupported or unsafe PostgreSQL DDL statement %T in pg_safe_ddl", ErrPlanRejected, root.Node)
	}
}

// CompilePGDDL validates and compiles a safe PostgreSQL 14–17 DDL statement:
//  1. CREATE [UNIQUE] INDEX CONCURRENTLY / DROP INDEX CONCURRENTLY -> 1 step
//     executed outside any transaction block with separate autocommit messages
//     and INVALID index OID cleanup.
//  2. ALTER TABLE ... ADD CONSTRAINT <name> CHECK/FOREIGN KEY -> 2 durable steps:
//     Step 1: ADD CONSTRAINT ... NOT VALID (short lock_timeout + 55P03 retry)
//     Step 2: VALIDATE CONSTRAINT <name> (SHARE UPDATE EXCLUSIVE, non-blocking).
//  3. Fast metadata-only ALTER TABLE (ADD COLUMN nullable or non-volatile
//     constant DEFAULT, DROP NOT NULL, SET/DROP constant DEFAULT, RENAME COLUMN,
//     VALIDATE CONSTRAINT) -> 1 step with short lock_timeout + 55P03 retry.
func CompilePGDDL(in CompileInput) ([]model.SQLExecPlanStep, error) {
	cleanSQL, err := preValidateSQLText(model.DBExecEnginePostgreSQL, in.SQL)
	if err != nil {
		return nil, err
	}
	schemaName := strings.TrimSpace(in.SchemaName)
	if schemaName == "" {
		schemaName = strings.TrimSpace(in.TableMeta.SchemaName)
	}
	if schemaName == "" {
		schemaName = "public"
	}

	if err := pgsql.EnsureInitialized(); err != nil {
		return nil, fmt.Errorf("%w: postgresql parser initialization failed", ErrPlanRejected)
	}
	tree, err := pgquery.Parse(cleanSQL)
	if err != nil || tree == nil || len(tree.Stmts) != 1 || tree.Stmts[0].GetStmt() == nil {
		return nil, fmt.Errorf("%w: invalid PostgreSQL DDL syntax", ErrPlanRejected)
	}

	target, err := parsePGDDLTarget(in.DatabaseName, schemaName, cleanSQL)
	if err != nil {
		return nil, err
	}
	schemaName = target.SchemaName

	if target.TableName != "" {
		if !in.TableMeta.Exists {
			return nil, fmt.Errorf("%w: target table %q.%q does not exist", ErrPlanRejected, schemaName, target.TableName)
		}
		if !in.TableMeta.IsBaseTable {
			return nil, fmt.Errorf("%w: target %q must be an ordinary base table", ErrPlanRejected, target.TableName)
		}
		if in.TableMeta.StorageEngine != "permanent" {
			return nil, fmt.Errorf("%w: target table %q must be a permanent table", ErrPlanRejected, target.TableName)
		}
		if target.TableName != in.TableMeta.TableName {
			return nil, fmt.Errorf("%w: target table mismatch", ErrPlanRejected)
		}
	}

	root := tree.Stmts[0].GetStmt()
	switch n := root.Node.(type) {
	case *pg.Node_IndexStmt:
		idx := n.IndexStmt
		idx.Relation.Catalogname = ""
		idx.Relation.Schemaname = schemaName
		idx.Relation.Relname = in.TableMeta.TableName
		rendered, dErr := pgquery.Deparse(tree)
		if dErr != nil {
			return nil, fmt.Errorf("%w: failed to render PostgreSQL CREATE INDEX CONCURRENTLY: %v", ErrPlanRejected, dErr)
		}
		return []model.SQLExecPlanStep{{
			Ordinal:       1,
			Kind:          model.SQLExecModePGSafeDDL,
			DDLSubKind:    PGDDLSubCreateIndexConcurrent,
			DatabaseName:  in.DatabaseName,
			SchemaName:    schemaName,
			TableName:     in.TableMeta.TableName,
			ObjectName:    idx.GetIdxname(),
			StorageEngine: in.TableMeta.StorageEngine,
			RenderedSQL:   strings.TrimSpace(rendered),
		}}, nil

	case *pg.Node_DropStmt:
		rendered := fmt.Sprintf("DROP INDEX CONCURRENTLY %s.%s", quotePGIdent(schemaName), quotePGIdent(target.ObjectName))
		if n.DropStmt.GetMissingOk() {
			rendered = fmt.Sprintf("DROP INDEX CONCURRENTLY IF EXISTS %s.%s", quotePGIdent(schemaName), quotePGIdent(target.ObjectName))
		}
		return []model.SQLExecPlanStep{{
			Ordinal:      1,
			Kind:         model.SQLExecModePGSafeDDL,
			DDLSubKind:   PGDDLSubDropIndexConcurrent,
			DatabaseName: in.DatabaseName,
			SchemaName:   schemaName,
			TableName:    target.ObjectName,
			ObjectName:   target.ObjectName,
			RenderedSQL:  rendered,
		}}, nil

	case *pg.Node_AlterTableStmt:
		at := n.AlterTableStmt
		at.Relation.Catalogname = ""
		at.Relation.Schemaname = schemaName
		at.Relation.Relname = in.TableMeta.TableName

		if target.DDLSubKind == PGDDLSubAddConstraintNotValid {
			cmd := at.GetCmds()[0].GetAlterTableCmd()
			con := cmd.GetDef().GetConstraint()
			conName := con.GetConname()
			con.SkipValidation = true
			con.InitiallyValid = false

			step1SQL, dErr := pgquery.Deparse(tree)
			if dErr != nil {
				return nil, fmt.Errorf("%w: failed to render NOT VALID constraint step: %v", ErrPlanRejected, dErr)
			}
			step2SQL := fmt.Sprintf(
				"ALTER TABLE %s.%s VALIDATE CONSTRAINT %s",
				quotePGIdent(schemaName), quotePGIdent(in.TableMeta.TableName), quotePGIdent(conName),
			)
			return []model.SQLExecPlanStep{
				{
					Ordinal:       1,
					Kind:          model.SQLExecModePGSafeDDL,
					DDLSubKind:    PGDDLSubAddConstraintNotValid,
					DatabaseName:  in.DatabaseName,
					SchemaName:    schemaName,
					TableName:     in.TableMeta.TableName,
					ObjectName:    conName,
					StorageEngine: in.TableMeta.StorageEngine,
					RenderedSQL:   strings.TrimSpace(step1SQL),
				},
				{
					Ordinal:       2,
					Kind:          model.SQLExecModePGSafeDDL,
					DDLSubKind:    PGDDLSubValidateConstraint,
					DatabaseName:  in.DatabaseName,
					SchemaName:    schemaName,
					TableName:     in.TableMeta.TableName,
					ObjectName:    conName,
					StorageEngine: in.TableMeta.StorageEngine,
					RenderedSQL:   step2SQL,
				},
			}, nil
		}

		rendered, dErr := pgquery.Deparse(tree)
		if dErr != nil {
			return nil, fmt.Errorf("%w: failed to render PostgreSQL ALTER TABLE: %v", ErrPlanRejected, dErr)
		}
		return []model.SQLExecPlanStep{{
			Ordinal:       1,
			Kind:          model.SQLExecModePGSafeDDL,
			DDLSubKind:    target.DDLSubKind,
			DatabaseName:  in.DatabaseName,
			SchemaName:    schemaName,
			TableName:     in.TableMeta.TableName,
			ObjectName:    target.ObjectName,
			StorageEngine: in.TableMeta.StorageEngine,
			RenderedSQL:   strings.TrimSpace(rendered),
		}}, nil

	case *pg.Node_RenameStmt:
		rs := n.RenameStmt
		rs.Relation.Catalogname = ""
		rs.Relation.Schemaname = schemaName
		rs.Relation.Relname = in.TableMeta.TableName
		rendered, dErr := pgquery.Deparse(tree)
		if dErr != nil {
			return nil, fmt.Errorf("%w: failed to render PostgreSQL RENAME COLUMN: %v", ErrPlanRejected, dErr)
		}
		return []model.SQLExecPlanStep{{
			Ordinal:       1,
			Kind:          model.SQLExecModePGSafeDDL,
			DDLSubKind:    PGDDLSubFastAlter,
			DatabaseName:  in.DatabaseName,
			SchemaName:    schemaName,
			TableName:     in.TableMeta.TableName,
			ObjectName:    rs.GetSubname(),
			StorageEngine: in.TableMeta.StorageEngine,
			RenderedSQL:   strings.TrimSpace(rendered),
		}}, nil

	default:
		return nil, fmt.Errorf("%w: unsupported PostgreSQL DDL statement", ErrPlanRejected)
	}
}

func extractPGDDLRangeVar(rv *pg.RangeVar, approvedDB, defaultSchema string) (string, string, error) {
	if rv == nil || strings.TrimSpace(rv.GetRelname()) == "" {
		return "", "", fmt.Errorf("%w: missing target table", ErrPlanRejected)
	}
	if cat := strings.TrimSpace(rv.GetCatalogname()); cat != "" && cat != approvedDB {
		return "", "", fmt.Errorf("%w: cross-database reference %q does not match approved database %q", ErrPlanRejected, cat, approvedDB)
	}
	sc := strings.TrimSpace(rv.GetSchemaname())
	if sc == "" {
		sc = defaultSchema
	} else if defaultSchema != "" && sc != defaultSchema {
		return "", "", fmt.Errorf("%w: target schema %q does not match requested schema %q", ErrPlanRejected, sc, defaultSchema)
	}
	return sc, rv.GetRelname(), nil
}

func extractPGDropIndexName(objNode *pg.Node, approvedDB, defaultSchema string) (string, string, error) {
	list := objNode.GetList()
	if list == nil || len(list.GetItems()) == 0 {
		return "", "", fmt.Errorf("%w: invalid DROP INDEX target name", ErrPlanRejected)
	}
	items := list.GetItems()
	parts := make([]string, 0, len(items))
	for _, it := range items {
		s := it.GetString_()
		if s == nil || strings.TrimSpace(s.GetSval()) == "" {
			return "", "", fmt.Errorf("%w: invalid DROP INDEX identifier", ErrPlanRejected)
		}
		parts = append(parts, s.GetSval())
	}
	switch len(parts) {
	case 1:
		return defaultSchema, parts[0], nil
	case 2:
		if defaultSchema != "" && parts[0] != defaultSchema {
			return "", "", fmt.Errorf("%w: target schema %q does not match requested schema %q", ErrPlanRejected, parts[0], defaultSchema)
		}
		return parts[0], parts[1], nil
	case 3:
		if parts[0] != approvedDB {
			return "", "", fmt.Errorf("%w: cross-database reference %q does not match approved database %q", ErrPlanRejected, parts[0], approvedDB)
		}
		if defaultSchema != "" && parts[1] != defaultSchema {
			return "", "", fmt.Errorf("%w: target schema %q does not match requested schema %q", ErrPlanRejected, parts[1], defaultSchema)
		}
		return parts[1], parts[2], nil
	default:
		return "", "", fmt.Errorf("%w: malformed DROP INDEX target name", ErrPlanRejected)
	}
}

func classifyPGAlterCommands(cmdNodes []*pg.Node) (string, string, error) {
	if len(cmdNodes) == 0 {
		return "", "", fmt.Errorf("%w: ALTER TABLE requires at least one subcommand", ErrPlanRejected)
	}
	hasAddConstraint := false
	for _, cn := range cmdNodes {
		cmd := cn.GetAlterTableCmd()
		if cmd == nil {
			return "", "", fmt.Errorf("%w: malformed ALTER TABLE command", ErrPlanRejected)
		}
		if cmd.GetSubtype() == pg.AlterTableType_AT_AddConstraint {
			hasAddConstraint = true
		}
	}
	if hasAddConstraint {
		if len(cmdNodes) != 1 {
			return "", "", fmt.Errorf("%w: two-phase ADD CONSTRAINT must be the sole ALTER TABLE subcommand", ErrPlanRejected)
		}
		cmd := cmdNodes[0].GetAlterTableCmd()
		con := cmd.GetDef().GetConstraint()
		if con == nil {
			return "", "", fmt.Errorf("%w: malformed ADD CONSTRAINT definition", ErrPlanRejected)
		}
		if strings.TrimSpace(con.GetConname()) == "" {
			return "", "", fmt.Errorf("%w: ADD CONSTRAINT in pg_safe_ddl requires an explicit constraint name", ErrPlanRejected)
		}
		switch con.GetContype() {
		case pg.ConstrType_CONSTR_CHECK, pg.ConstrType_CONSTR_FOREIGN:
			return PGDDLSubAddConstraintNotValid, con.GetConname(), nil
		default:
			return "", "", fmt.Errorf("%w: ADD CONSTRAINT type %v requires table scan/index build; use CHECK/FOREIGN KEY or CREATE UNIQUE INDEX CONCURRENTLY", ErrPlanRejected, con.GetContype())
		}
	}

	var objName string
	for _, cn := range cmdNodes {
		cmd := cn.GetAlterTableCmd()
		switch cmd.GetSubtype() {
		case pg.AlterTableType_AT_AddColumn:
			colDef := cmd.GetDef().GetColumnDef()
			if err := validatePGFastAddColumn(colDef); err != nil {
				return "", "", err
			}
			if objName == "" && colDef != nil {
				objName = colDef.GetColname()
			}
		case pg.AlterTableType_AT_DropNotNull:
			if objName == "" {
				objName = cmd.GetName()
			}
		case pg.AlterTableType_AT_ColumnDefault:
			// SET DEFAULT <const> or DROP DEFAULT (Def == nil).
			if cmd.GetDef() != nil {
				if err := validatePGNonVolatileDefault(cmd.GetDef()); err != nil {
					return "", "", err
				}
			}
			if objName == "" {
				objName = cmd.GetName()
			}
		case pg.AlterTableType_AT_ValidateConstraint:
			if objName == "" {
				objName = cmd.GetName()
			}
		default:
			return "", "", fmt.Errorf("%w: ALTER TABLE subcommand %v is forbidden in pg_safe_ddl (may rewrite table or hold ACCESS EXCLUSIVE lock)", ErrPlanRejected, cmd.GetSubtype())
		}
	}
	return PGDDLSubFastAlter, objName, nil
}

func validatePGFastAddColumn(colDef *pg.ColumnDef) error {
	if colDef == nil || strings.TrimSpace(colDef.GetColname()) == "" {
		return fmt.Errorf("%w: ADD COLUMN requires a column definition", ErrPlanRejected)
	}
	// Reject SERIAL / BIGSERIAL / SMALLSERIAL which create sequences and rewrite defaults.
	if tn := colDef.GetTypeName(); tn != nil {
		for _, n := range tn.GetNames() {
			if s := n.GetString_(); s != nil {
				switch strings.ToLower(s.GetSval()) {
				case "serial", "smallserial", "bigserial", "serial2", "serial4", "serial8":
					return fmt.Errorf("%w: SERIAL column types rewrite the table in PostgreSQL; use explicit integer/bigint instead", ErrPlanRejected)
				}
			}
		}
	}
	hasNotNull := false
	hasDefault := false
	for _, cNode := range colDef.GetConstraints() {
		con := cNode.GetConstraint()
		if con == nil {
			continue
		}
		switch con.GetContype() {
		case pg.ConstrType_CONSTR_NULL:
			// Explicitly nullable: safe metadata-only.
		case pg.ConstrType_CONSTR_NOTNULL:
			hasNotNull = true
		case pg.ConstrType_CONSTR_DEFAULT:
			hasDefault = true
			if err := validatePGNonVolatileDefault(con.GetRawExpr()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%w: inline constraint %v on ADD COLUMN is forbidden in pg_safe_ddl; add constraints via separate two-phase ADD CONSTRAINT", ErrPlanRejected, con.GetContype())
		}
	}
	if hasNotNull && !hasDefault {
		return fmt.Errorf("%w: ADD COLUMN NOT NULL without a constant DEFAULT is forbidden in pg_safe_ddl", ErrPlanRejected)
	}
	return nil
}

func validatePGNonVolatileDefault(expr *pg.Node) error {
	if expr == nil {
		return fmt.Errorf("%w: empty DEFAULT expression", ErrPlanRejected)
	}
	if _, err := renderPGConstNode(expr); err == nil {
		return nil
	}
	// Allow explicit type-cast constant literals (e.g. ''::text, '{}'::jsonb, '2026-01-01'::timestamptz).
	if tc := expr.GetTypeCast(); tc != nil {
		if _, err := renderPGConstNode(tc.GetArg()); err == nil {
			return nil
		}
	}
	return fmt.Errorf("%w: DEFAULT expression must be a non-volatile constant literal (volatile expressions trigger full table rewrite)", ErrPlanRejected)
}

// VerifyPGConstraintResumeMatch verifies that an existing NOT VALID constraint
// observed in pg_constraint matches both the compiled constraint type ('c'/'f')
// and the AST-normalized constraint definition from the compiled Step 1 SQL.
func VerifyPGConstraintResumeMatch(plannedStep1SQL, constraintName, liveContype, liveConstraintDef string) error {
	if err := pgsql.EnsureInitialized(); err != nil {
		return fmt.Errorf("postgresql parser initialization failed")
	}
	plannedTree, err := pgquery.Parse(plannedStep1SQL)
	if err != nil || plannedTree == nil || len(plannedTree.Stmts) != 1 {
		return fmt.Errorf("failed to parse compiled constraint step SQL")
	}
	plannedAT := plannedTree.Stmts[0].GetStmt().GetAlterTableStmt()
	if plannedAT == nil || len(plannedAT.GetCmds()) != 1 {
		return fmt.Errorf("compiled constraint step SQL is not a single ADD CONSTRAINT")
	}
	plannedCon := plannedAT.GetCmds()[0].GetAlterTableCmd().GetDef().GetConstraint()
	if plannedCon == nil {
		return fmt.Errorf("compiled constraint step SQL missing constraint definition")
	}

	wantContype := ""
	switch plannedCon.GetContype() {
	case pg.ConstrType_CONSTR_CHECK:
		wantContype = "c"
	case pg.ConstrType_CONSTR_FOREIGN:
		wantContype = "f"
	default:
		return fmt.Errorf("unsupported compiled constraint type %v", plannedCon.GetContype())
	}
	if strings.ToLower(strings.TrimSpace(liveContype)) != wantContype {
		return fmt.Errorf("existing constraint %q has contype %q, expected %q", constraintName, liveContype, wantContype)
	}

	liveDefTrim := strings.TrimSpace(liveConstraintDef)
	if liveDefTrim == "" {
		return fmt.Errorf("existing constraint %q definition is empty", constraintName)
	}
	liveWrapSQL := fmt.Sprintf("ALTER TABLE _ch_rel ADD CONSTRAINT %s %s", quotePGIdent(constraintName), liveDefTrim)
	liveTree, err := pgquery.Parse(liveWrapSQL)
	if err != nil || liveTree == nil || len(liveTree.Stmts) != 1 {
		return fmt.Errorf("failed to parse live pg_get_constraintdef for %q", constraintName)
	}
	liveAT := liveTree.Stmts[0].GetStmt().GetAlterTableStmt()
	if liveAT == nil || len(liveAT.GetCmds()) != 1 {
		return fmt.Errorf("unexpected live constraint AST for %q", constraintName)
	}
	liveCon := liveAT.GetCmds()[0].GetAlterTableCmd().GetDef().GetConstraint()
	if liveCon == nil || liveCon.GetContype() != plannedCon.GetContype() {
		return fmt.Errorf("existing constraint %q type drifted from compiled plan", constraintName)
	}

	plannedNorm, err := normalizePGConstraintDefForMatch(plannedCon)
	if err != nil {
		return fmt.Errorf("normalize compiled constraint %q: %w", constraintName, err)
	}
	liveNorm, err := normalizePGConstraintDefForMatch(liveCon)
	if err != nil {
		return fmt.Errorf("normalize live constraint %q: %w", constraintName, err)
	}
	if plannedNorm != liveNorm {
		return fmt.Errorf("existing constraint %q definition drifted from compiled plan", constraintName)
	}
	return nil
}

func normalizePGConstraintDefForMatch(con *pg.Constraint) (string, error) {
	cloneTree := &pg.ParseResult{
		Stmts: []*pg.RawStmt{{
			Stmt: &pg.Node{
				Node: &pg.Node_AlterTableStmt{
					AlterTableStmt: &pg.AlterTableStmt{
						Relation: &pg.RangeVar{Relname: "_ch_rel", Inh: true},
						Objtype:  pg.ObjectType_OBJECT_TABLE,
						Cmds: []*pg.Node{{
							Node: &pg.Node_AlterTableCmd{
								AlterTableCmd: &pg.AlterTableCmd{
									Subtype: pg.AlterTableType_AT_AddConstraint,
									Def:     &pg.Node{Node: &pg.Node_Constraint{Constraint: con}},
								},
							},
						}},
					},
				},
			},
		}},
	}
	con.Conname = "_ch_con"
	con.SkipValidation = false
	con.InitiallyValid = true
	con.Location = 0
	if con.GetContype() == pg.ConstrType_CONSTR_FOREIGN {
		if con.Pktable != nil && con.Pktable.Schemaname == "public" {
			con.Pktable.Schemaname = ""
		}
		if con.FkMatchtype == "" {
			con.FkMatchtype = "s"
		}
		if con.FkUpdAction == "" {
			con.FkUpdAction = "a"
		}
		if con.FkDelAction == "" {
			con.FkDelAction = "a"
		}
	}
	deparsed, err := pgquery.Deparse(cloneTree)
	if err != nil {
		return "", err
	}
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(deparsed))), " "), nil
}
