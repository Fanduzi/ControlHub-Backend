package schemadiff

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// computeMySQLAddColumnPosition returns MySQL's "FIRST" or "AFTER `prev`" suffix
// for ADD COLUMN, using only lowercase column keys present in availableCols so
// emitted SQL never references a nonexistent column. usesNewSibling reports
// whether the chosen predecessor was added in the same ALTER TABLE (not in
// originalDstCols), which TiDB 7.5/8.5 rejects in a single multi-clause ALTER.
func computeMySQLAddColumnPosition(
	srcCols []ColumnMeta,
	colName string,
	availableCols map[string]bool,
	originalDstCols map[string]bool,
) (string, bool) {
	ordered := slices.Clone(srcCols)
	slices.SortFunc(ordered, func(a, b ColumnMeta) int {
		if a.OrdinalPosition != b.OrdinalPosition {
			return a.OrdinalPosition - b.OrdinalPosition
		}
		return strings.Compare(a.Name, b.Name)
	})
	needle := strings.ToLower(colName)
	idx := -1
	for i, c := range ordered {
		if strings.ToLower(c.Name) == needle {
			idx = i
			break
		}
	}
	if idx < 0 {
		return "", false
	}
	if idx == 0 {
		return "FIRST", false
	}
	for prev := idx - 1; prev >= 0; prev-- {
		prevKey := strings.ToLower(ordered[prev].Name)
		if availableCols[prevKey] {
			qPrev, err := QuoteMySQLIdent(ordered[prev].Name)
			if err == nil {
				return "AFTER " + qPrev, !originalDstCols[prevKey]
			}
			return "", false
		}
	}
	return "FIRST", false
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
	if utf8.RuneCountInString(src.Comment) > MaxColumnCommentRunes {
		return previewOnlyStmt(tableName, "comment_column", fmt.Sprintf("-- column %q comment exceeds %d characters and requires manual DDL", src.Name, MaxColumnCommentRunes), false, false, PreviewUnrepresentableDef)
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
		isTiDB := strings.EqualFold(strings.TrimSpace(targetEP.Engine), "tidb")

		dstColSet := make(map[string]bool, len(dst.Columns))
		availableCols := make(map[string]bool, len(dst.Columns)+len(colDiffs))
		for _, dc := range dst.Columns {
			k := strings.ToLower(dc.Name)
			dstColSet[k] = true
			availableCols[k] = true
		}

		var (
			dropIdxClauses []string
			modifyClauses  []string
			addColClauses  []string
			dropColClauses []string
			addIdxClauses  []string
			addedColKeys   = make(map[string]bool)
			skippedAddCols = make(map[string]bool)
		)

		// Column phase 1: MODIFY COLUMN for modified columns.
		for _, cd := range colDiffs {
			if cd.Status != DiffStatusModified || cd.Source == nil {
				continue
			}
			colDef, cErr := formatColumnDefinition(FamilyMySQL, *cd.Source)
			if cErr != nil {
				forcePreview = true
				continue
			}
			modifyClauses = append(modifyClauses, "MODIFY COLUMN "+colDef)
			if cd.Risky {
				risky = true
			}
		}

		// Column phase 2: ADD COLUMN in source ordinal order with accurate FIRST / AFTER positioning.
		for _, cd := range colDiffs {
			if cd.Status != DiffStatusAdded || cd.Source == nil {
				continue
			}
			colKey := strings.ToLower(cd.Source.Name)
			colDef, cErr := formatColumnDefinition(FamilyMySQL, *cd.Source)
			if cErr != nil {
				skippedAddCols[colKey] = true
				forcePreview = true
				continue
			}
			pos, usesNewSibling := computeMySQLAddColumnPosition(src.Columns, cd.Source.Name, availableCols, dstColSet)
			if isTiDB && usesNewSibling {
				// TiDB 7.5/8.5 evaluates AFTER references against the pre-ALTER schema and rejects chained siblings.
				forcePreview = true
			}
			clause := "ADD COLUMN " + colDef
			if pos != "" {
				clause += " " + pos
			}
			addColClauses = append(addColClauses, clause)
			availableCols[colKey] = true
			addedColKeys[colKey] = true
		}

		// Column phase 3: DROP COLUMN (when destructive enabled).
		if includeDestructive {
			for _, cd := range colDiffs {
				if cd.Status != DiffStatusDropped {
					continue
				}
				if qCol, qErr := QuoteMySQLIdent(cd.ColumnName); qErr == nil {
					dropColClauses = append(dropColClauses, "DROP COLUMN "+qCol)
					delete(availableCols, strings.ToLower(cd.ColumnName))
					destructive = true
					risky = true
				}
			}
		}

		// Index phase: pre-validate modified replacements as (DROP, ADD) pairs BEFORE
		// emitting either clause so an unrenderable replacement (e.g. functional key
		// part or skipped generated column) never leaves a lone DROP INDEX.
		for _, id := range idxDiffs {
			switch id.Status {
			case DiffStatusDropped:
				if !includeDestructive || id.Target == nil || id.Target.Primary {
					continue
				}
				if qIdx, qErr := QuoteMySQLIdent(id.Target.Name); qErr == nil {
					dropIdxClauses = append(dropIdxClauses, "DROP INDEX "+qIdx)
					destructive = true
					risky = true
				}

			case DiffStatusModified:
				if !includeDestructive || id.Target == nil || id.Source == nil || id.PrimaryChangedPreviewOnly() {
					continue
				}
				qDrop, dropErr := QuoteMySQLIdent(id.Target.Name)
				addClause, addRisky, addPreview, refsNewCol, _, addOk := buildMySQLAddIndexClause(*id.Source, availableCols, addedColKeys, skippedAddCols)
				if dropErr != nil || !addOk {
					// Omit BOTH DROP and ADD rather than dropping an index we cannot rebuild.
					forcePreview = true
					continue
				}
				dropIdxClauses = append(dropIdxClauses, "DROP INDEX "+qDrop)
				addIdxClauses = append(addIdxClauses, addClause)
				destructive = true
				risky = true
				if addRisky {
					risky = true
				}
				if addPreview || (isTiDB && (refsNewCol || strings.EqualFold(id.Target.Name, id.Source.Name))) {
					// TiDB rejects dropping and re-adding the same index or indexing a newly added column in one ALTER.
					forcePreview = true
				}

			case DiffStatusAdded:
				if id.Source == nil || id.Source.Primary {
					continue
				}
				addClause, addRisky, addPreview, refsNewCol, refsSkippedCol, addOk := buildMySQLAddIndexClause(*id.Source, availableCols, addedColKeys, skippedAddCols)
				if !addOk {
					if refsSkippedCol {
						forcePreview = true
					}
					continue
				}
				addIdxClauses = append(addIdxClauses, addClause)
				if addRisky {
					risky = true
				}
				if addPreview || (isTiDB && refsNewCol) {
					forcePreview = true
				}
			}
		}

		// Assemble in safe MySQL execution order: DROP INDEX -> MODIFY -> ADD COL -> DROP COL -> ADD INDEX.
		clauses = make([]string, 0, len(dropIdxClauses)+len(modifyClauses)+len(addColClauses)+len(dropColClauses)+len(addIdxClauses))
		clauses = append(clauses, dropIdxClauses...)
		clauses = append(clauses, modifyClauses...)
		clauses = append(clauses, addColClauses...)
		clauses = append(clauses, dropColClauses...)
		clauses = append(clauses, addIdxClauses...)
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

func buildMySQLAddIndexClause(
	idx IndexMeta,
	availableCols map[string]bool,
	addedColKeys map[string]bool,
	skippedAddCols map[string]bool,
) (clause string, risky bool, forcePreview bool, refsNewCol bool, refsSkippedCol bool, ok bool) {
	if idx.Primary || !idx.Valid {
		return "", false, false, false, false, false
	}
	qIdx, qErr := QuoteMySQLIdent(idx.Name)
	if qErr != nil {
		return "", false, false, false, false, false
	}
	parts, partsOk := formatIndexKeyParts(FamilyMySQL, idx.Columns)
	if !partsOk {
		return "", false, false, false, false, false
	}
	for _, ic := range idx.Columns {
		k := strings.ToLower(ic.ColumnName)
		if skippedAddCols[k] {
			refsSkippedCol = true
		}
		if !availableCols[k] {
			return "", false, false, false, refsSkippedCol, false
		}
		if addedColKeys[k] {
			refsNewCol = true
		}
	}
	method := strings.ToUpper(strings.TrimSpace(idx.IndexMethod))
	switch {
	case method == "FULLTEXT":
		return fmt.Sprintf("ADD FULLTEXT INDEX %s (%s)", qIdx, parts), true, true, refsNewCol, false, true
	case method == "SPATIAL":
		return fmt.Sprintf("ADD SPATIAL INDEX %s (%s)", qIdx, parts), true, true, refsNewCol, false, true
	case method != "" && method != "BTREE":
		return "", true, true, refsNewCol, false, false
	case idx.Unique:
		return fmt.Sprintf("ADD UNIQUE INDEX %s (%s)", qIdx, parts), true, false, refsNewCol, false, true
	default:
		return fmt.Sprintf("ADD INDEX %s (%s)", qIdx, parts), false, false, refsNewCol, false, true
	}
}
