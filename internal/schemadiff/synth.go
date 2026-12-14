package schemadiff

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	execModeMySQLInplace = "mysql_inplace"
	execModeTiDBNative   = "tidb_native_ddl"
	execModePGSafeDDL    = "pg_safe_ddl"
)

// CompileEligibilityValidator verifies whether a synthesized DDL statement is
// accepted by the managed SQL execution compiler for (target, mode).
type CompileEligibilityValidator func(target Endpoint, mode, sqlText string) error

// QuoteMySQLIdent quotes a SQL identifier safely for MySQL/TiDB.
func QuoteMySQLIdent(ident string) (string, error) {
	if ident == "" || strings.ContainsRune(ident, 0) {
		return "", fmt.Errorf("invalid MySQL identifier %q", ident)
	}
	return "`" + strings.ReplaceAll(ident, "`", "``") + "`", nil
}

// QuotePGIdent quotes a SQL identifier safely for PostgreSQL.
func QuotePGIdent(ident string) (string, error) {
	if ident == "" || strings.ContainsRune(ident, 0) {
		return "", fmt.Errorf("invalid PostgreSQL identifier %q", ident)
	}
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`, nil
}

func quoteIdentForFamily(family, ident string) (string, error) {
	if family == FamilyPostgreSQL {
		return QuotePGIdent(ident)
	}
	return QuoteMySQLIdent(ident)
}

func quoteTableRef(family string, targetEP Endpoint, table string) (string, error) {
	qTbl, err := quoteIdentForFamily(family, table)
	if err != nil {
		return "", err
	}
	if family == FamilyPostgreSQL && strings.TrimSpace(targetEP.Schema) != "" {
		qSchema, sErr := QuotePGIdent(targetEP.Schema)
		if sErr != nil {
			return "", sErr
		}
		return qSchema + "." + qTbl, nil
	}
	return qTbl, nil
}

func defaultDDLMode(targetEngine string) string {
	switch strings.ToLower(strings.TrimSpace(targetEngine)) {
	case "tidb":
		return execModeTiDBNative
	case "postgresql", "postgres", "pg":
		return execModePGSafeDDL
	default:
		return execModeMySQLInplace
	}
}

func synthesizeMissingTable(family string, targetEP Endpoint, src TableMeta, truncated bool) []SynthesizedStatement {
	if _, err := quoteIdentForFamily(family, src.Name); err != nil {
		return []SynthesizedStatement{{
			TableName:         src.Name,
			OperationKind:     "create_table",
			SQL:               "-- unrepresentable table identifier",
			CompileEligible:   false,
			PreviewOnlyReason: PreviewUnrepresentableDef,
		}}
	}
	reason := PreviewCreateTable
	if truncated {
		reason = PreviewSnapshotTruncated
	}
	if family == FamilyMySQL {
		return []SynthesizedStatement{{
			TableName:         src.Name,
			OperationKind:     "create_table",
			SQL:               RenderCreateTable(FamilyMySQL, Endpoint{}, src),
			Destructive:       false,
			Risky:             false,
			CompileEligible:   false,
			PreviewOnlyReason: reason,
		}}
	}

	tableRef, err := quoteTableRef(family, targetEP, src.Name)
	if err != nil {
		return []SynthesizedStatement{{
			TableName:         src.Name,
			OperationKind:     "create_table",
			SQL:               "-- unrepresentable table identifier",
			CompileEligible:   false,
			PreviewOnlyReason: PreviewUnrepresentableDef,
		}}
	}
	colLines := make([]string, 0, len(src.Columns)+1)
	var pkCols []string
	for _, c := range src.Columns {
		def, cErr := formatColumnDefinition(family, c)
		if cErr != nil {
			return []SynthesizedStatement{{
				TableName:         src.Name,
				OperationKind:     "create_table",
				SQL:               "-- unrepresentable column definition in CREATE TABLE preview",
				CompileEligible:   false,
				PreviewOnlyReason: PreviewUnrepresentableDef,
			}}
		}
		colLines = append(colLines, "  "+def)
	}
	for _, idx := range src.Indexes {
		if idx.Primary {
			for _, ic := range idx.Columns {
				if ic.ColumnName != "" {
					qc, _ := quoteIdentForFamily(family, ic.ColumnName)
					pkCols = append(pkCols, qc)
				}
			}
			break
		}
	}
	if len(pkCols) > 0 {
		colLines = append(colLines, "  PRIMARY KEY ("+strings.Join(pkCols, ", ")+")")
	}

	sqlText := fmt.Sprintf("CREATE TABLE %s (\n%s\n)", tableRef, strings.Join(colLines, ",\n"))
	stmts := []SynthesizedStatement{{
		TableName:         src.Name,
		OperationKind:     "create_table",
		SQL:               sqlText,
		Destructive:       false,
		Risky:             false,
		CompileEligible:   false,
		PreviewOnlyReason: reason,
	}}
	for _, idx := range src.Indexes {
		if idx.Primary {
			continue
		}
		stmt := synthesizeIndexPreview(family, targetEP, src.Name, idx, truncated)
		stmt.CompileEligible = false
		if stmt.PreviewOnlyReason == "" {
			stmt.PreviewOnlyReason = PreviewCreateTable
		}
		stmts = append(stmts, stmt)
	}
	return stmts
}

func synthesizeExtraTableDrop(family string, targetEP Endpoint, dst TableMeta, truncated bool) SynthesizedStatement {
	tableRef, err := quoteTableRef(family, targetEP, dst.Name)
	if err != nil {
		return SynthesizedStatement{
			TableName:         dst.Name,
			OperationKind:     "drop_table",
			SQL:               "-- unrepresentable table identifier",
			Destructive:       true,
			Risky:             true,
			CompileEligible:   false,
			PreviewOnlyReason: PreviewUnrepresentableDef,
		}
	}
	reason := PreviewDropTable
	if truncated {
		reason = PreviewSnapshotTruncated
	}
	return SynthesizedStatement{
		TableName:         dst.Name,
		OperationKind:     "drop_table",
		SQL:               "DROP TABLE " + tableRef,
		Destructive:       true,
		Risky:             true,
		CompileEligible:   false,
		PreviewOnlyReason: reason,
	}
}

func synthesizeTableAlterations(
	family string,
	targetEP Endpoint,
	src, dst TableMeta,
	colDiffs []ColumnDiff,
	idxDiffs []IndexDiff,
	includeDestructive bool,
	truncated bool,
	validator CompileEligibilityValidator,
) []SynthesizedStatement {
	var stmts []SynthesizedStatement
	mode := defaultDDLMode(targetEP.Engine)
	tableRef, tblErr := quoteTableRef(family, targetEP, dst.Name)
	if tblErr != nil {
		return []SynthesizedStatement{{
			TableName:         dst.Name,
			OperationKind:     "alter_table",
			SQL:               "-- unrepresentable table identifier",
			CompileEligible:   false,
			PreviewOnlyReason: PreviewUnrepresentableDef,
		}}
	}

	// Column changes
	dstColSet := make(map[string]bool, len(dst.Columns))
	for _, dc := range dst.Columns {
		dstColSet[memberIdentKey(family, dc.Name)] = true
	}
	for _, cd := range colDiffs {
		switch cd.Status {
		case DiffStatusAdded:
			if cd.Source == nil {
				continue
			}
			colDef, cErr := formatColumnDefinition(family, *cd.Source)
			if cErr != nil {
				stmts = append(stmts, previewOnlyStmt(dst.Name, "add_column", "-- "+cErr.Error(), false, true, PreviewUnrepresentableDef))
				continue
			}
			sqlText := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s", tableRef, colDef)
			if family == FamilyMySQL {
				if pos, _ := computeMySQLAddColumnPosition(src.Columns, cd.Source.Name, dstColSet, dstColSet); pos != "" {
					sqlText += " " + pos
				}
			}
			stmt := gradeSingleStatement(targetEP, dst.Name, "add_column", sqlText, mode, false, false, truncated, validator)
			stmts = append(stmts, stmt)
			if family == FamilyPostgreSQL && cd.Source.Comment != "" {
				stmts = append(stmts, synthesizePGColumnCommentStmt(targetEP, dst.Name, *cd.Source))
			}

		case DiffStatusModified:
			if cd.Source == nil {
				continue
			}
			if family == FamilyMySQL {
				colDef, cErr := formatColumnDefinition(family, *cd.Source)
				if cErr != nil {
					stmts = append(stmts, previewOnlyStmt(dst.Name, "modify_column", "-- "+cErr.Error(), false, true, PreviewUnrepresentableDef))
					continue
				}
				sqlText := fmt.Sprintf("ALTER TABLE %s MODIFY COLUMN %s", tableRef, colDef)
				stmts = append(stmts, gradeSingleStatement(targetEP, dst.Name, "modify_column", sqlText, mode, false, cd.Risky, truncated, validator))
			} else {
				if cd.Target != nil {
					pgClauses, pgRisky, _, aErr := synthesizePGColumnAlterClauses(*cd.Source, *cd.Target)
					if aErr != nil {
						stmts = append(stmts, previewOnlyStmt(dst.Name, "alter_column", "-- "+aErr.Error(), false, true, PreviewUnrepresentableDef))
					} else {
						for _, cl := range pgClauses {
							sqlText := fmt.Sprintf("ALTER TABLE %s %s", tableRef, cl)
							stmts = append(stmts, gradeSingleStatement(targetEP, dst.Name, "alter_column", sqlText, mode, false, pgRisky || cd.Risky, truncated, validator))
						}
					}
					if cd.Source.Comment != cd.Target.Comment {
						stmts = append(stmts, synthesizePGColumnCommentStmt(targetEP, dst.Name, *cd.Source))
					}
				} else {
					qCol, qErr := QuotePGIdent(cd.ColumnName)
					if qErr != nil {
						stmts = append(stmts, previewOnlyStmt(dst.Name, "alter_column", "-- "+qErr.Error(), false, true, PreviewUnrepresentableDef))
						continue
					}
					sqlText := fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s TYPE %s", tableRef, qCol, cd.Source.DataType)
					stmts = append(stmts, gradeSingleStatement(targetEP, dst.Name, "alter_column", sqlText, mode, false, cd.Risky, truncated, validator))
				}
			}

		case DiffStatusDropped:
			if !includeDestructive {
				continue
			}
			qCol, qErr := quoteIdentForFamily(family, cd.ColumnName)
			if qErr != nil {
				stmts = append(stmts, previewOnlyStmt(dst.Name, "drop_column", "-- "+qErr.Error(), true, true, PreviewUnrepresentableDef))
				continue
			}
			sqlText := fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s", tableRef, qCol)
			if family == FamilyPostgreSQL {
				// pg_safe_ddl intentionally blocks destructive DROP COLUMN.
				stmts = append(stmts, previewOnlyStmt(dst.Name, "drop_column", sqlText, true, true, PreviewUnsupportedAlter))
			} else {
				stmts = append(stmts, gradeSingleStatement(targetEP, dst.Name, "drop_column", sqlText, mode, true, true, truncated, validator))
			}
		}
	}

	// Index changes
	for _, id := range idxDiffs {
		switch id.Status {
		case DiffStatusAdded:
			if id.Source == nil {
				continue
			}
			if id.Source.Primary {
				stmts = append(stmts, previewOnlyStmt(dst.Name, "add_primary_key", formatAddPKPreview(family, tableRef, *id.Source), true, true, PreviewUnsupportedAlter))
				continue
			}
			stmts = append(stmts, synthesizeAddIndex(family, targetEP, dst.Name, *id.Source, mode, truncated, validator))

		case DiffStatusDropped:
			if !includeDestructive || id.Target == nil {
				continue
			}
			if id.Target.Primary {
				sqlText := fmt.Sprintf("ALTER TABLE %s DROP PRIMARY KEY", tableRef)
				stmts = append(stmts, previewOnlyStmt(dst.Name, "drop_primary_key", sqlText, true, true, PreviewUnsupportedAlter))
				continue
			}
			stmts = append(stmts, synthesizeDropIndex(family, targetEP, dst.Name, *id.Target, mode, truncated, validator))

		case DiffStatusModified:
			if id.Target != nil && id.Source != nil {
				if id.PrimaryChangedPreviewOnly() {
					stmts = append(stmts, previewOnlyStmt(dst.Name, "alter_primary_key", fmt.Sprintf("-- Primary key change on %s requires manual staged migration", dst.Name), true, true, PreviewUnsupportedAlter))
					continue
				}
				if includeDestructive {
					stmts = append(stmts, synthesizeDropIndex(family, targetEP, dst.Name, *id.Target, mode, truncated, validator))
					// Replacing an existing same-named index cannot run as a standalone single-statement
					// ADD INDEX while the old index still exists on target; keep the ADD preview-only
					// until the old index is dropped and Schema Diff is refreshed.
					addStmt := synthesizeAddIndex(family, targetEP, dst.Name, *id.Source, mode, truncated, validator)
					addStmt.CompileEligible = false
					addStmt.SuggestedExecutionMode = ""
					if addStmt.PreviewOnlyReason == "" {
						addStmt.PreviewOnlyReason = PreviewUnsupportedAlter
					}
					stmts = append(stmts, addStmt)
				} else {
					stmts = append(stmts, previewOnlyStmt(
						dst.Name,
						"add_index",
						fmt.Sprintf("-- Index %s already exists on target with a different definition; enable includeDestructive or drop %s and refresh Schema Diff before adding replacement index", id.Source.Name, id.Target.Name),
						false,
						id.Source.Unique || id.Target.Unique,
						PreviewUnsupportedAlter,
					))
				}
			}
		}
	}

	return stmts
}

func (id IndexDiff) PrimaryChangedPreviewOnly() bool {
	return (id.Source != nil && id.Source.Primary) || (id.Target != nil && id.Target.Primary)
}

func synthesizeAddIndex(family string, targetEP Endpoint, tableName string, idx IndexMeta, mode string, truncated bool, validator CompileEligibilityValidator) SynthesizedStatement {
	if !idx.Valid {
		return previewOnlyStmt(tableName, "add_index", fmt.Sprintf("-- Index %s is marked invalid on source", idx.Name), false, true, PreviewUnsupportedAlter)
	}
	if family == FamilyPostgreSQL {
		if idx.Primary {
			return previewOnlyStmt(tableName, "add_primary_key", fmt.Sprintf("-- Primary key %s requires manual staged migration", idx.Name), true, true, PreviewUnsupportedAlter)
		}
		tableRef, err := quoteTableRef(family, targetEP, tableName)
		if err != nil {
			return previewOnlyStmt(tableName, "add_index", "-- "+err.Error(), false, true, PreviewUnrepresentableDef)
		}
		qIdx, err := QuotePGIdent(idx.Name)
		if err != nil {
			return previewOnlyStmt(tableName, "add_index", "-- "+err.Error(), false, true, PreviewUnrepresentableDef)
		}
		keyParts, ok := formatIndexKeyParts(family, idx.Columns)
		if !ok || len(idx.IncludedColumns) > 0 || idx.Predicate != "" || (idx.IndexMethod != "" && !strings.EqualFold(idx.IndexMethod, "btree")) {
			return previewOnlyStmt(tableName, "add_index", fmt.Sprintf("-- Partial/expression/INCLUDE/non-btree index %s preview only", idx.Name), false, true, PreviewUnsupportedAlter)
		}
		uniq := ""
		if idx.Unique {
			uniq = "UNIQUE "
		}
		sqlText := fmt.Sprintf("CREATE %sINDEX CONCURRENTLY %s ON %s (%s)", uniq, qIdx, tableRef, keyParts)
		return gradeSingleStatement(targetEP, tableName, "add_index", sqlText, mode, false, idx.Unique, truncated, validator)
	}

	if idx.Primary {
		return previewOnlyStmt(tableName, "add_primary_key", fmt.Sprintf("-- Primary key %s requires manual staged migration", idx.Name), true, true, PreviewUnsupportedAlter)
	}
	if idx.IndexMethod != "" && !strings.EqualFold(idx.IndexMethod, "btree") {
		return previewOnlyStmt(tableName, "add_index", fmt.Sprintf("-- %s index %s requires manual DDL (only BTREE indexes are managed)", strings.ToUpper(idx.IndexMethod), idx.Name), false, true, PreviewUnsupportedAlter)
	}
	tableRef, err := quoteTableRef(family, targetEP, tableName)
	if err != nil {
		return previewOnlyStmt(tableName, "add_index", "-- "+err.Error(), false, true, PreviewUnrepresentableDef)
	}
	qIdx, err := QuoteMySQLIdent(idx.Name)
	if err != nil {
		return previewOnlyStmt(tableName, "add_index", "-- "+err.Error(), false, true, PreviewUnrepresentableDef)
	}
	keyParts, ok := formatIndexKeyParts(family, idx.Columns)
	if !ok {
		return previewOnlyStmt(tableName, "add_index", fmt.Sprintf("-- Functional index %s preview only", idx.Name), false, true, PreviewUnsupportedAlter)
	}
	kw := "INDEX"
	if idx.Unique {
		kw = "UNIQUE INDEX"
	}
	sqlText := fmt.Sprintf("ALTER TABLE %s ADD %s %s (%s)", tableRef, kw, qIdx, keyParts)
	return gradeSingleStatement(targetEP, tableName, "add_index", sqlText, mode, false, idx.Unique, truncated, validator)
}

func synthesizeDropIndex(family string, targetEP Endpoint, tableName string, idx IndexMeta, mode string, truncated bool, validator CompileEligibilityValidator) SynthesizedStatement {
	if family == FamilyPostgreSQL {
		qIdx, err := quoteTableRef(family, targetEP, idx.Name)
		if err != nil {
			return previewOnlyStmt(tableName, "drop_index", "-- "+err.Error(), true, true, PreviewUnrepresentableDef)
		}
		sqlText := fmt.Sprintf("DROP INDEX CONCURRENTLY %s", qIdx)
		return gradeSingleStatement(targetEP, tableName, "drop_index", sqlText, mode, true, true, truncated, validator)
	}
	tableRef, err := quoteTableRef(family, targetEP, tableName)
	if err != nil {
		return previewOnlyStmt(tableName, "drop_index", "-- "+err.Error(), true, true, PreviewUnrepresentableDef)
	}
	qIdx, err := QuoteMySQLIdent(idx.Name)
	if err != nil {
		return previewOnlyStmt(tableName, "drop_index", "-- "+err.Error(), true, true, PreviewUnrepresentableDef)
	}
	sqlText := fmt.Sprintf("ALTER TABLE %s DROP INDEX %s", tableRef, qIdx)
	return gradeSingleStatement(targetEP, tableName, "drop_index", sqlText, mode, true, true, truncated, validator)
}

func synthesizeIndexPreview(family string, targetEP Endpoint, tableName string, idx IndexMeta, truncated bool) SynthesizedStatement {
	keyParts, ok := formatIndexKeyParts(family, idx.Columns)
	if !ok {
		return previewOnlyStmt(tableName, "create_index", fmt.Sprintf("-- Expression index %s preview only", idx.Name), false, false, PreviewCreateTable)
	}
	tableRef, tErr := quoteTableRef(family, targetEP, tableName)
	qIdx, iErr := quoteIdentForFamily(family, idx.Name)
	if tErr != nil || iErr != nil {
		return previewOnlyStmt(tableName, "create_index", "-- unrepresentable table or index identifier", false, idx.Unique, PreviewUnrepresentableDef)
	}
	uniq := ""
	if idx.Unique {
		uniq = "UNIQUE "
	}
	sqlText := fmt.Sprintf("CREATE %sINDEX %s ON %s (%s)", uniq, qIdx, tableRef, keyParts)
	reason := PreviewCreateTable
	if truncated {
		reason = PreviewSnapshotTruncated
	}
	return previewOnlyStmt(tableName, "create_index", sqlText, false, idx.Unique, reason)
}

func gradeSingleStatement(
	targetEP Endpoint,
	tableName, opKind, sqlText, mode string,
	destructive, risky, truncated bool,
	validator CompileEligibilityValidator,
) SynthesizedStatement {
	stmt := SynthesizedStatement{
		TableName:     tableName,
		OperationKind: opKind,
		SQL:           sqlText,
		Destructive:   destructive,
		Risky:         risky,
	}
	if truncated {
		stmt.CompileEligible = false
		stmt.PreviewOnlyReason = PreviewSnapshotTruncated
		return stmt
	}
	if len(sqlText) > MaxSQLBytesPerStmt {
		stmt.CompileEligible = false
		stmt.PreviewOnlyReason = PreviewExceedsSQLSize
		return stmt
	}
	if validator != nil {
		if err := validator(targetEP, mode, sqlText); err != nil {
			stmt.CompileEligible = false
			stmt.PreviewOnlyReason = PreviewUnsupportedAlter
			return stmt
		}
		stmt.CompileEligible = true
		stmt.SuggestedExecutionMode = mode
		return stmt
	}
	// Structural fallback when no compiler validator is injected: keep ALTER/PG index
	// candidates preview-only unless explicitly verified.
	stmt.CompileEligible = false
	stmt.PreviewOnlyReason = PreviewUnsupportedAlter
	return stmt
}

func previewOnlyStmt(tableName, opKind, sqlText string, destructive, risky bool, reason string) SynthesizedStatement {
	return SynthesizedStatement{
		TableName:         tableName,
		OperationKind:     opKind,
		SQL:               sqlText,
		Destructive:       destructive,
		Risky:             risky,
		CompileEligible:   false,
		PreviewOnlyReason: reason,
	}
}

func formatColumnDefinition(family string, c ColumnMeta) (string, error) {
	if c.GeneratedExpr != "" {
		return "", fmt.Errorf("generated column %q requires manual DDL rewrite", c.Name)
	}
	qCol, err := quoteIdentForFamily(family, c.Name)
	if err != nil {
		return "", err
	}
	typeSQL := strings.TrimSpace(c.ColumnType)
	if family == FamilyPostgreSQL || typeSQL == "" {
		typeSQL = strings.TrimSpace(c.DataType)
	}
	if typeSQL == "" || strings.ContainsRune(typeSQL, 0) || strings.Contains(typeSQL, ";") {
		return "", fmt.Errorf("unrepresentable column type %q", typeSQL)
	}

	parts := []string{qCol, typeSQL}
	if family == FamilyMySQL && c.Collation != "" && isCharacterDataType(c.DataType) {
		if strings.ContainsAny(c.Collation, ";`'\" ") {
			return "", fmt.Errorf("unrepresentable collation %q", c.Collation)
		}
		if c.Charset != "" && !strings.ContainsAny(c.Charset, ";`'\" ") {
			parts = append(parts, "CHARACTER SET "+c.Charset)
		}
		parts = append(parts, "COLLATE "+c.Collation)
	}
	if c.Nullable {
		parts = append(parts, "NULL")
	} else {
		parts = append(parts, "NOT NULL")
	}
	if c.AutoIncrement && family == FamilyMySQL {
		parts = append(parts, "AUTO_INCREMENT")
	}

	defClause, defErr := formatDefaultClause(family, c)
	if defErr != nil {
		return "", defErr
	}
	if defClause != "" {
		parts = append(parts, defClause)
	}
	if family == FamilyMySQL {
		if onUpd := extractMySQLOnUpdate(c.Extra); onUpd != "" {
			parts = append(parts, onUpd)
		}
		if hasMySQLInvisible(c.Extra) {
			parts = append(parts, "INVISIBLE")
		}
		if c.Comment != "" {
			if utf8.RuneCountInString(c.Comment) > MaxColumnCommentRunes {
				return "", fmt.Errorf("column %q comment exceeds %d characters and requires manual DDL", c.Name, MaxColumnCommentRunes)
			}
			qComment, cErr := quoteSQLLiteralForFamily(FamilyMySQL, c.Comment)
			if cErr != nil {
				return "", cErr
			}
			parts = append(parts, "COMMENT "+qComment)
		}
	}
	return strings.Join(parts, " "), nil
}

func formatDefaultClause(family string, c ColumnMeta) (string, error) {
	switch normalizeDefaultKind(c) {
	case DefaultNone:
		return "", nil
	case DefaultNull:
		return "DEFAULT NULL", nil
	case DefaultLiteral:
		// Numeric column types with clean numeric literals avoid string-cast quirks in strict SQL modes.
		if isNumericDataType(c.DataType) && isCleanNumericLiteral(c.DefaultValue) {
			return "DEFAULT " + strings.TrimSpace(c.DefaultValue), nil
		}
		quoted, err := quoteSQLLiteralForFamily(family, c.DefaultValue)
		if err != nil {
			return "", err
		}
		return "DEFAULT " + quoted, nil
	case DefaultExpression:
		expr := strings.TrimSpace(c.DefaultValue)
		if isSafeKnownDefaultExpr(expr) {
			return "DEFAULT " + expr, nil
		}
		return "", fmt.Errorf("unrecognized default expression on column %q", c.Name)
	default:
		return "", fmt.Errorf("unknown default kind %q on column %q", c.DefaultKind, c.Name)
	}
}

func quoteSQLLiteralForFamily(family, s string) (string, error) {
	if strings.ContainsRune(s, '\x00') {
		return "", fmt.Errorf("NUL byte not supported in SQL string literal")
	}
	if family == FamilyPostgreSQL {
		if strings.ContainsAny(s, "\r\n") {
			return "", fmt.Errorf("control newline not supported in single-line PostgreSQL default literal")
		}
		// Standard PostgreSQL string literals treat backslashes literally; only single quotes double.
		return "'" + strings.ReplaceAll(s, "'", "''") + "'", nil
	}
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`''`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte('\'')
	return b.String(), nil
}

func isNumericDataType(dt string) bool {
	lower := strings.ToLower(strings.TrimSpace(dt))
	for _, k := range []string{"int", "decimal", "numeric", "float", "double", "real", "bit"} {
		if strings.Contains(lower, k) {
			return true
		}
	}
	return false
}

func isCleanNumericLiteral(v string) bool {
	s := strings.TrimSpace(v)
	if s == "" || len(s) > 64 {
		return false
	}
	dotSeen := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '-' && i == 0 && len(s) > 1 {
			continue
		}
		if ch == '.' && !dotSeen && i > 0 && i < len(s)-1 {
			dotSeen = true
			continue
		}
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

func isSafeKnownDefaultExpr(expr string) bool {
	upper := strings.ToUpper(strings.TrimSpace(expr))
	switch upper {
	case "CURRENT_TIMESTAMP", "CURRENT_TIMESTAMP()", "NOW()", "CURRENT_DATE", "UUID()", "(UUID())", "GEN_RANDOM_UUID()", "TRUE", "FALSE":
		return true
	}
	if strings.HasPrefix(upper, "CURRENT_TIMESTAMP(") && strings.HasSuffix(upper, ")") {
		inner := strings.TrimSpace(upper[len("CURRENT_TIMESTAMP(") : len(upper)-1])
		if inner == "" || (len(inner) == 1 && inner[0] >= '0' && inner[0] <= '6') {
			return true
		}
	}
	return false
}

func isCharacterDataType(dt string) bool {
	lower := strings.ToLower(strings.TrimSpace(dt))
	for _, s := range []string{"char", "text", "enum", "set"} {
		if strings.Contains(lower, s) {
			return true
		}
	}
	return false
}

func formatIndexKeyParts(family string, cols []IndexColumnMeta) (string, bool) {
	if len(cols) == 0 {
		return "", false
	}
	parts := make([]string, 0, len(cols))
	for _, ic := range cols {
		if ic.ColumnName == "" || ic.Expression != "" {
			return "", false
		}
		qCol, err := quoteIdentForFamily(family, ic.ColumnName)
		if err != nil {
			return "", false
		}
		if ic.SubPart != nil && *ic.SubPart > 0 && family == FamilyMySQL {
			qCol = fmt.Sprintf("%s(%d)", qCol, *ic.SubPart)
		}
		if strings.EqualFold(ic.Direction, "DESC") {
			qCol += " DESC"
		}
		parts = append(parts, qCol)
	}
	return strings.Join(parts, ", "), true
}

func formatAddPKPreview(family, tableRef string, idx IndexMeta) string {
	parts, ok := formatIndexKeyParts(family, idx.Columns)
	if !ok {
		return fmt.Sprintf("-- Primary key change on %s", tableRef)
	}
	return fmt.Sprintf("ALTER TABLE %s ADD PRIMARY KEY (%s)", tableRef, parts)
}
