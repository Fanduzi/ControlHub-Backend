package schemadiff

import (
	"fmt"
	"slices"
	"strings"
)

// computeColumnPositionClause returns MySQL's "FIRST" or "AFTER `prev`" suffix
// for ADD COLUMN, using only columns present in availableCols so the emitted
// SQL never references a nonexistent column.
func computeMySQLAddColumnPosition(
	srcCols []ColumnMeta,
	colName string,
	availableCols map[string]bool,
) string {
	ordered := slices.Clone(srcCols)
	slices.SortFunc(ordered, func(a, b ColumnMeta) int {
		if a.OrdinalPosition != b.OrdinalPosition {
			return a.OrdinalPosition - b.OrdinalPosition
		}
		return strings.Compare(a.Name, b.Name)
	})
	idx := -1
	for i, c := range ordered {
		if c.Name == colName {
			idx = i
			break
		}
	}
	if idx < 0 {
		return ""
	}
	if idx == 0 {
		return "FIRST"
	}
	for prev := idx - 1; prev >= 0; prev-- {
		if availableCols[ordered[prev].Name] {
			qPrev, err := QuoteMySQLIdent(ordered[prev].Name)
			if err == nil {
				return "AFTER " + qPrev
			}
			return ""
		}
	}
	return "FIRST"
}

func synthesizePGColumnAlterClauses(
	src, dst ColumnMeta,
) ([]string, bool, bool, error) {
	qCol, err := QuotePGIdent(src.Name)
	if err != nil {
		return nil, false, false, err
	}
	var clauses []string
	risky := false
	hasTypeOrTighten := false

	srcType := canonicalColumnType(FamilyPostgreSQL, src)
	dstType := canonicalColumnType(FamilyPostgreSQL, dst)
	if srcType != dstType {
		clauses = append(clauses, fmt.Sprintf("ALTER COLUMN %s TYPE %s", qCol, strings.TrimSpace(src.DataType)))
		risky = true
		hasTypeOrTighten = true
	}

	if src.Nullable != dst.Nullable {
		if src.Nullable {
			clauses = append(clauses, fmt.Sprintf("ALTER COLUMN %s DROP NOT NULL", qCol))
		} else {
			clauses = append(clauses, fmt.Sprintf("ALTER COLUMN %s SET NOT NULL", qCol))
			risky = true
			hasTypeOrTighten = true
		}
	}

	if normalizeDefaultKind(src) != normalizeDefaultKind(dst) || normalizeDefaultValue(src) != normalizeDefaultValue(dst) {
		switch normalizeDefaultKind(src) {
		case DefaultNone:
			clauses = append(clauses, fmt.Sprintf("ALTER COLUMN %s DROP DEFAULT", qCol))
		default:
			defClause, dErr := formatDefaultClause(FamilyPostgreSQL, src)
			if dErr != nil {
				return nil, risky, true, dErr
			}
			if defClause != "" {
				clauses = append(clauses, fmt.Sprintf("ALTER COLUMN %s SET %s", qCol, defClause))
			}
		}
	}

	return clauses, risky, hasTypeOrTighten, nil
}

func synthesizePGColumnCommentStmt(
	targetEP Endpoint,
	tableName string,
	src ColumnMeta,
) SynthesizedStatement {
	tableRef, err := quoteTableRef(FamilyPostgreSQL, targetEP, tableName)
	if err != nil {
		return previewOnlyStmt(tableName, "comment_column", "-- "+err.Error(), false, false, PreviewUnrepresentableDef)
	}
	qCol, err := QuotePGIdent(src.Name)
	if err != nil {
		return previewOnlyStmt(tableName, "comment_column", "-- "+err.Error(), false, false, PreviewUnrepresentableDef)
	}
	if src.Comment == "" {
		sqlText := fmt.Sprintf("COMMENT ON COLUMN %s.%s IS NULL", tableRef, qCol)
		return previewOnlyStmt(tableName, "comment_column", sqlText, false, false, PreviewUnsupportedAlter)
	}
	qComment, err := quoteSQLLiteralForFamily(FamilyPostgreSQL, src.Comment)
	if err != nil {
		return previewOnlyStmt(tableName, "comment_column", "-- "+err.Error(), false, false, PreviewUnrepresentableDef)
	}
	sqlText := fmt.Sprintf("COMMENT ON COLUMN %s.%s IS %s", tableRef, qCol, qComment)
	return previewOnlyStmt(tableName, "comment_column", sqlText, false, false, PreviewUnsupportedAlter)
}

// synthesizeCombinedAlter builds a single per-table multi-clause ALTER TABLE
// statement in safe execution order and grades it through the managed compiler
// validator. For PostgreSQL, concurrent index operations stay in Statements[]
// because PostgreSQL forbids CONCURRENTLY inside ALTER TABLE.
func synthesizeCombinedAlter(
	family string,
	targetEP Endpoint,
	src, dst TableMeta,
	colDiffs []ColumnDiff,
	idxDiffs []IndexDiff,
	includeDestructive bool,
	truncated bool,
	validator CompileEligibilityValidator,
) *CombinedAlterStatement {
	tableRef, err := quoteTableRef(family, targetEP, dst.Name)
	if err != nil {
		return nil
	}
	mode := defaultDDLMode(targetEP.Engine)

	var (
		clauses      []string
		destructive  bool
		risky        bool
		forcePreview bool
	)

	if family == FamilyMySQL {
		// 1. DROP INDEX for dropped or replaced secondary indexes (when destructive enabled).
		if includeDestructive {
			for _, id := range idxDiffs {
				if id.Target == nil || id.Target.Primary {
					continue
				}
				if id.Status == DiffStatusDropped || (id.Status == DiffStatusModified && !id.PrimaryChangedPreviewOnly()) {
					if qIdx, qErr := QuoteMySQLIdent(id.Target.Name); qErr == nil {
						clauses = append(clauses, "DROP INDEX "+qIdx)
						destructive = true
						risky = true
					}
				}
			}
		}

		// 2. MODIFY COLUMN for modified columns.
		for _, cd := range colDiffs {
			if cd.Status != DiffStatusModified || cd.Source == nil {
				continue
			}
			colDef, cErr := formatColumnDefinition(FamilyMySQL, *cd.Source)
			if cErr != nil {
				continue
			}
			clauses = append(clauses, "MODIFY COLUMN "+colDef)
			if cd.Risky {
				risky = true
			}
		}

		// 3. ADD COLUMN in source ordinal order with accurate FIRST / AFTER positioning.
		availableCols := make(map[string]bool, len(dst.Columns)+len(colDiffs))
		for _, dc := range dst.Columns {
			availableCols[dc.Name] = true
		}
		for _, cd := range colDiffs {
			if cd.Status != DiffStatusAdded || cd.Source == nil {
				continue
			}
			colDef, cErr := formatColumnDefinition(FamilyMySQL, *cd.Source)
			if cErr != nil {
				continue
			}
			pos := computeMySQLAddColumnPosition(src.Columns, cd.Source.Name, availableCols)
			clause := "ADD COLUMN " + colDef
			if pos != "" {
				clause += " " + pos
			}
			clauses = append(clauses, clause)
			availableCols[cd.Source.Name] = true
		}

		// 4. DROP COLUMN (when destructive enabled).
		if includeDestructive {
			for _, cd := range colDiffs {
				if cd.Status != DiffStatusDropped {
					continue
				}
				if qCol, qErr := QuoteMySQLIdent(cd.ColumnName); qErr == nil {
					clauses = append(clauses, "DROP COLUMN "+qCol)
					destructive = true
					risky = true
				}
			}
		}

		// 5. ADD INDEX for added secondary indexes, and replaced secondary indexes
		//    ONLY when DROP INDEX was emitted above (includeDestructive=true).
		for _, id := range idxDiffs {
			if id.Source == nil || id.Source.Primary || !id.Source.Valid {
				continue
			}
			if id.Status == DiffStatusModified && (!includeDestructive || id.PrimaryChangedPreviewOnly()) {
				continue
			}
			if id.Status != DiffStatusAdded && id.Status != DiffStatusModified {
				continue
			}
			qIdx, qErr := QuoteMySQLIdent(id.Source.Name)
			if qErr != nil {
				continue
			}
			parts, ok := formatIndexKeyParts(FamilyMySQL, id.Source.Columns)
			if !ok {
				continue
			}
			method := strings.ToUpper(strings.TrimSpace(id.Source.IndexMethod))
			switch {
			case method == "FULLTEXT":
				clauses = append(clauses, fmt.Sprintf("ADD FULLTEXT INDEX %s (%s)", qIdx, parts))
				forcePreview = true
				risky = true
			case method == "SPATIAL":
				clauses = append(clauses, fmt.Sprintf("ADD SPATIAL INDEX %s (%s)", qIdx, parts))
				forcePreview = true
				risky = true
			case method != "" && method != "BTREE":
				forcePreview = true
				risky = true
			case id.Source.Unique:
				clauses = append(clauses, fmt.Sprintf("ADD UNIQUE INDEX %s (%s)", qIdx, parts))
				risky = true
			default:
				clauses = append(clauses, fmt.Sprintf("ADD INDEX %s (%s)", qIdx, parts))
			}
		}
	} else {
		// PostgreSQL: merge table-level ADD / ALTER / DROP COLUMN clauses.
		for _, cd := range colDiffs {
			switch cd.Status {
			case DiffStatusAdded:
				if cd.Source == nil {
					continue
				}
				colDef, cErr := formatColumnDefinition(FamilyPostgreSQL, *cd.Source)
				if cErr != nil {
					continue
				}
				clauses = append(clauses, "ADD COLUMN "+colDef)
			case DiffStatusModified:
				if cd.Source == nil || cd.Target == nil {
					continue
				}
				altClauses, cRisky, _, aErr := synthesizePGColumnAlterClauses(*cd.Source, *cd.Target)
				if aErr != nil {
					continue
				}
				clauses = append(clauses, altClauses...)
				if cRisky || cd.Risky {
					risky = true
				}
			case DiffStatusDropped:
				if !includeDestructive {
					continue
				}
				if qCol, qErr := QuotePGIdent(cd.ColumnName); qErr == nil {
					clauses = append(clauses, "DROP COLUMN "+qCol)
					destructive = true
					risky = true
					forcePreview = true
				}
			}
		}
	}

	if len(clauses) == 0 {
		return nil
	}

	var sqlText string
	if len(clauses) == 1 {
		sqlText = fmt.Sprintf("ALTER TABLE %s %s", tableRef, clauses[0])
	} else {
		sqlText = fmt.Sprintf("ALTER TABLE %s\n  %s", tableRef, strings.Join(clauses, ",\n  "))
	}

	out := &CombinedAlterStatement{
		SQL:         sqlText,
		ClauseCount: len(clauses),
		Destructive: destructive,
		Risky:       risky,
	}

	if truncated {
		out.CompileEligible = false
		out.PreviewOnlyReason = PreviewSnapshotTruncated
		return out
	}
	if len(sqlText) > MaxSQLBytesPerStmt {
		out.CompileEligible = false
		out.PreviewOnlyReason = PreviewExceedsSQLSize
		return out
	}
	if forcePreview || validator == nil {
		out.CompileEligible = false
		out.PreviewOnlyReason = PreviewUnsupportedAlter
		return out
	}
	if vErr := validator(targetEP, mode, sqlText); vErr != nil {
		out.CompileEligible = false
		out.PreviewOnlyReason = PreviewUnsupportedAlter
		return out
	}
	out.CompileEligible = true
	out.SuggestedExecutionMode = mode
	return out
}
