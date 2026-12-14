package schemadiff

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// NormalizeEngineFamily maps physical engines to supported schema comparison
// families. Cross-family comparisons are forbidden.
func NormalizeEngineFamily(engine string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "mysql", "percona", "mariadb", "tidb":
		return FamilyMySQL, nil
	case "postgresql", "postgres", "pg":
		return FamilyPostgreSQL, nil
	default:
		return "", fmt.Errorf("unsupported schema diff engine %q", engine)
	}
}

// Compute compares source and target catalog snapshots and synthesizes bounded,
// deterministic DDL statements plus a canonical SHA-256 diff digest.
func Compute(source, target Snapshot, includeDestructive bool) (Result, error) {
	return ComputeWithValidator(source, target, includeDestructive, nil)
}

// ComputeWithValidator runs Compute while grading compileEligible statements
// through a caller-supplied managed compiler validator (such as
// sqlexec.ParseDDLTarget).
func ComputeWithValidator(
	source, target Snapshot,
	includeDestructive bool,
	validator CompileEligibilityValidator,
) (Result, error) {
	return ComputeWithOptions(source, target, ComputeOptions{
		IncludeDestructive: includeDestructive,
		Validator:          validator,
	})
}

// ComputeWithOptions runs Compute with optional deterministic scope metadata
// (TablePrefix / TableNames) bound into the canonical diffSha256 digest.
func ComputeWithOptions(
	source, target Snapshot,
	opts ComputeOptions,
) (Result, error) {
	includeDestructive := opts.IncludeDestructive
	validator := opts.Validator
	srcFam, err := NormalizeEngineFamily(source.Endpoint.Engine)
	if err != nil {
		return Result{}, err
	}
	dstFam, err := NormalizeEngineFamily(target.Endpoint.Engine)
	if err != nil {
		return Result{}, err
	}
	if srcFam != dstFam {
		return Result{}, fmt.Errorf("engine family mismatch: %s vs %s", srcFam, dstFam)
	}

	out := Result{
		ContractVersion:    ContractVersion,
		EngineFamily:       srcFam,
		IncludeDestructive: includeDestructive,
		SourceTruncated:    source.Truncated || hasAnyTruncatedTable(source.Tables),
		TargetTruncated:    target.Truncated || hasAnyTruncatedTable(target.Tables),
		TableDiffs:         []TableDiff{},
		Statements:         []SynthesizedStatement{},
	}
	out.Truncated = out.SourceTruncated || out.TargetTruncated
	if source.TruncationReason != "" {
		out.TruncationReason = "source: " + source.TruncationReason
	} else if target.TruncationReason != "" {
		out.TruncationReason = "target: " + target.TruncationReason
	} else if out.Truncated {
		out.TruncationReason = "catalog metadata snapshot exceeded safety cap"
	}

	srcMap := indexTables(source.Tables)
	dstMap := indexTables(target.Tables)

	allNames := make([]string, 0, len(srcMap)+len(dstMap))
	seen := make(map[string]struct{}, len(srcMap)+len(dstMap))
	for name := range srcMap {
		if _, ok := seen[name]; !ok {
			seen[name] = struct{}{}
			allNames = append(allNames, name)
		}
	}
	for name := range dstMap {
		if _, ok := seen[name]; !ok {
			seen[name] = struct{}{}
			allNames = append(allNames, name)
		}
	}
	slices.Sort(allNames)

	for _, name := range allNames {
		sTbl, hasSrc := srcMap[name]
		tTbl, hasDst := dstMap[name]
		switch {
		case hasSrc && !hasDst:
			out.TablesMissingTarget++
			td := TableDiff{
				TableName:       sTbl.Name,
				Status:          TableStatusMissingInTarget,
				Truncated:       sTbl.TruncatedCols || sTbl.TruncatedIdxs,
				SummaryMessages: []string{fmt.Sprintf("table %s exists in source (%d columns, %d indexes) but is missing in target", sTbl.Name, len(sTbl.Columns), len(sTbl.Indexes))},
				SourceCreateSQL: RenderCreateTable(srcFam, Endpoint{}, sTbl),
			}
			out.TableDiffs = append(out.TableDiffs, td)
			out.Statements = append(out.Statements, synthesizeMissingTable(srcFam, target.Endpoint, sTbl, out.Truncated || td.Truncated)...)

		case !hasSrc && hasDst:
			out.TablesExtraTarget++
			td := TableDiff{
				TableName:       tTbl.Name,
				Status:          TableStatusExtraInTarget,
				Destructive:     true,
				Truncated:       tTbl.TruncatedCols || tTbl.TruncatedIdxs,
				SummaryMessages: []string{fmt.Sprintf("table %s exists in target only (drop requires includeDestructive preview)", tTbl.Name)},
				TargetCreateSQL: RenderCreateTable(srcFam, Endpoint{}, tTbl),
			}
			out.TableDiffs = append(out.TableDiffs, td)
			if includeDestructive {
				out.Statements = append(out.Statements, synthesizeExtraTableDrop(srcFam, target.Endpoint, tTbl, out.Truncated || td.Truncated))
			}

		case hasSrc && hasDst:
			td, stmts := compareMatchedTables(srcFam, target.Endpoint, sTbl, tTbl, includeDestructive, out.Truncated, validator)
			if td != nil {
				out.TablesModified++
				out.TableDiffs = append(out.TableDiffs, *td)
				out.Statements = append(out.Statements, stmts...)
			}
		}
	}

	for i := range out.TableDiffs {
		if ca := out.TableDiffs[i].CombinedAlter; ca != nil {
			if out.Truncated {
				ca.CompileEligible = false
				ca.SuggestedExecutionMode = ""
				if ca.PreviewOnlyReason == "" {
					ca.PreviewOnlyReason = PreviewSnapshotTruncated
				}
			} else if len(ca.SQL) > MaxSQLBytesPerStmt {
				ca.CompileEligible = false
				ca.SuggestedExecutionMode = ""
				ca.PreviewOnlyReason = PreviewExceedsSQLSize
			}
		}
	}

	for i := range out.Statements {
		out.Statements[i].Ordinal = i + 1
		if out.Truncated {
			out.Statements[i].CompileEligible = false
			if out.Statements[i].PreviewOnlyReason == "" {
				out.Statements[i].PreviewOnlyReason = PreviewSnapshotTruncated
			}
		} else if len(out.Statements[i].SQL) > MaxSQLBytesPerStmt {
			out.Statements[i].CompileEligible = false
			out.Statements[i].PreviewOnlyReason = PreviewExceedsSQLSize
		}
	}

	digest, err := computeCanonicalDiffDigest(source.Endpoint, target.Endpoint, opts, out)
	if err != nil {
		return Result{}, err
	}
	out.DiffSHA256 = digest
	return out, nil
}

func hasAnyTruncatedTable(tables []TableMeta) bool {
	for _, t := range tables {
		if t.TruncatedCols || t.TruncatedIdxs {
			return true
		}
	}
	return false
}

func indexTables(tables []TableMeta) map[string]TableMeta {
	out := make(map[string]TableMeta, len(tables))
	for _, t := range tables {
		out[t.Name] = t
	}
	return out
}

func compareMatchedTables(
	family string,
	targetEP Endpoint,
	src, dst TableMeta,
	includeDestructive bool,
	snapshotTruncated bool,
	validator CompileEligibilityValidator,
) (*TableDiff, []SynthesizedStatement) {
	colDiffs := diffColumns(family, src.Columns, dst.Columns)
	idxDiffs := diffIndexes(family, src.Indexes, dst.Indexes)
	tableChanges := compareTableAttrs(family, src, dst)
	tblTrunc := snapshotTruncated || src.TruncatedCols || src.TruncatedIdxs || dst.TruncatedCols || dst.TruncatedIdxs
	if len(colDiffs) == 0 && len(idxDiffs) == 0 && len(tableChanges) == 0 && !tblTrunc {
		return nil, nil
	}
	destructive := false
	for _, cd := range colDiffs {
		if cd.Destructive {
			destructive = true
			break
		}
	}
	for _, id := range idxDiffs {
		if id.Destructive {
			destructive = true
			break
		}
	}
	td := &TableDiff{
		TableName:       dst.Name,
		Status:          TableStatusModified,
		Destructive:     destructive,
		ColumnDiffs:     colDiffs,
		IndexDiffs:      idxDiffs,
		Truncated:       tblTrunc,
		SourceCreateSQL: RenderCreateTable(family, Endpoint{}, src),
		TargetCreateSQL: RenderCreateTable(family, Endpoint{}, dst),
		CombinedAlter:   synthesizeCombinedAlter(family, targetEP, src, dst, colDiffs, idxDiffs, includeDestructive, tblTrunc, validator),
	}
	if len(tableChanges) > 0 {
		td.SummaryMessages = append(td.SummaryMessages, "table options differ ("+strings.Join(tableChanges, "; ")+"); preview-only")
	}
	if tblTrunc {
		td.SummaryMessages = append(td.SummaryMessages, "table metadata truncated; executable DDL synthesis blocked")
	}
	stmts := synthesizeTableAlterations(family, targetEP, src, dst, colDiffs, idxDiffs, includeDestructive, tblTrunc, validator)
	return td, stmts
}

func compareTableAttrs(family string, src, dst TableMeta) []string {
	var changes []string
	if strings.TrimSpace(src.TableComment) != strings.TrimSpace(dst.TableComment) {
		changes = append(changes, "table_comment")
	}
	if family == FamilyMySQL {
		srcEng := strings.TrimSpace(src.StorageEngine)
		dstEng := strings.TrimSpace(dst.StorageEngine)
		if !strings.EqualFold(srcEng, dstEng) && (srcEng != "" || dstEng != "") {
			changes = append(changes, fmt.Sprintf("engine: %s -> %s", dstEng, srcEng))
		}
		srcColl := strings.TrimSpace(src.TableCollate)
		dstColl := strings.TrimSpace(dst.TableCollate)
		if !strings.EqualFold(srcColl, dstColl) && (srcColl != "" || dstColl != "") {
			changes = append(changes, fmt.Sprintf("collation: %s -> %s", dstColl, srcColl))
		}
	}
	return changes
}

func memberIdentKey(family, name string) string {
	if family == FamilyMySQL {
		return strings.ToLower(name)
	}
	return name
}

func diffColumns(family string, srcCols, dstCols []ColumnMeta) []ColumnDiff {
	srcMap := make(map[string]ColumnMeta, len(srcCols))
	for _, c := range srcCols {
		srcMap[memberIdentKey(family, c.Name)] = c
	}
	dstMap := make(map[string]ColumnMeta, len(dstCols))
	for _, c := range dstCols {
		dstMap[memberIdentKey(family, c.Name)] = c
	}

	var diffs []ColumnDiff
	// Preserve deterministic order: source columns in ordinal order, then dropped target columns sorted.
	srcSorted := slices.Clone(srcCols)
	slices.SortFunc(srcSorted, func(a, b ColumnMeta) int {
		if a.OrdinalPosition != b.OrdinalPosition {
			return a.OrdinalPosition - b.OrdinalPosition
		}
		return strings.Compare(a.Name, b.Name)
	})
	for _, sc := range srcSorted {
		dc, ok := dstMap[memberIdentKey(family, sc.Name)]
		if !ok {
			scCopy := sc
			diffs = append(diffs, ColumnDiff{
				ColumnName: sc.Name,
				Status:     DiffStatusAdded,
				Source:     &scCopy,
			})
			continue
		}
		changes, risky := compareColumnAttrs(family, sc, dc)
		if len(changes) > 0 {
			scCopy := sc
			dcCopy := dc
			diffs = append(diffs, ColumnDiff{
				ColumnName: sc.Name,
				Status:     DiffStatusModified,
				Source:     &scCopy,
				Target:     &dcCopy,
				Changes:    changes,
				Risky:      risky,
			})
		}
	}

	var dropped []ColumnMeta
	for _, dc := range dstCols {
		if _, ok := srcMap[memberIdentKey(family, dc.Name)]; !ok {
			dropped = append(dropped, dc)
		}
	}
	slices.SortFunc(dropped, func(a, b ColumnMeta) int {
		return strings.Compare(a.Name, b.Name)
	})
	for _, dc := range dropped {
		dcCopy := dc
		diffs = append(diffs, ColumnDiff{
			ColumnName:  dc.Name,
			Status:      DiffStatusDropped,
			Target:      &dcCopy,
			Destructive: true,
			Risky:       true,
		})
	}
	return diffs
}

func compareColumnAttrs(family string, src, dst ColumnMeta) ([]string, bool) {
	var changes []string
	risky := false

	srcType := canonicalColumnType(family, src)
	dstType := canonicalColumnType(family, dst)
	if srcType != dstType {
		changes = append(changes, fmt.Sprintf("type: %s -> %s", dstType, srcType))
		risky = true
	}
	if src.Nullable != dst.Nullable {
		changes = append(changes, fmt.Sprintf("nullable: %t -> %t", dst.Nullable, src.Nullable))
		if !src.Nullable && dst.Nullable {
			risky = true
		}
	}
	if normalizeDefaultKind(src) != normalizeDefaultKind(dst) || normalizeDefaultValue(src) != normalizeDefaultValue(dst) {
		changes = append(changes, fmt.Sprintf("default: %s(%s) -> %s(%s)", normalizeDefaultKind(dst), normalizeDefaultValue(dst), normalizeDefaultKind(src), normalizeDefaultValue(src)))
	}
	if family == FamilyMySQL {
		if !strings.EqualFold(strings.TrimSpace(src.Collation), strings.TrimSpace(dst.Collation)) && (src.Collation != "" || dst.Collation != "") {
			changes = append(changes, fmt.Sprintf("collation: %s -> %s", dst.Collation, src.Collation))
			risky = true
		}
		if extractMySQLOnUpdate(src.Extra) != extractMySQLOnUpdate(dst.Extra) {
			changes = append(changes, fmt.Sprintf("on_update: %s -> %s", extractMySQLOnUpdate(dst.Extra), extractMySQLOnUpdate(src.Extra)))
		}
		if hasMySQLInvisible(src.Extra) != hasMySQLInvisible(dst.Extra) {
			changes = append(changes, fmt.Sprintf("invisible: %t -> %t", hasMySQLInvisible(dst.Extra), hasMySQLInvisible(src.Extra)))
			risky = true
		}
	}
	if src.Comment != dst.Comment {
		changes = append(changes, "comment")
	}
	if src.AutoIncrement != dst.AutoIncrement || strings.TrimSpace(src.Identity) != strings.TrimSpace(dst.Identity) {
		changes = append(changes, "identity_or_autoincrement")
		risky = true
	}
	if strings.TrimSpace(src.GeneratedExpr) != strings.TrimSpace(dst.GeneratedExpr) {
		changes = append(changes, "generated_expression")
		risky = true
	}
	return changes, risky
}

func canonicalColumnType(family string, c ColumnMeta) string {
	if family == FamilyMySQL && strings.TrimSpace(c.ColumnType) != "" {
		return strings.ToLower(strings.TrimSpace(c.ColumnType))
	}
	if strings.TrimSpace(c.DataType) != "" {
		return strings.ToLower(strings.TrimSpace(c.DataType))
	}
	return strings.ToLower(strings.TrimSpace(c.ColumnType))
}

func normalizeDefaultKind(c ColumnMeta) string {
	k := strings.ToLower(strings.TrimSpace(c.DefaultKind))
	if k == "" {
		return DefaultNone
	}
	return k
}

func normalizeDefaultValue(c ColumnMeta) string {
	if normalizeDefaultKind(c) == DefaultNone || normalizeDefaultKind(c) == DefaultNull {
		return ""
	}
	return c.DefaultValue
}

func diffIndexes(family string, srcIdx, dstIdx []IndexMeta) []IndexDiff {
	srcMap := make(map[string]IndexMeta, len(srcIdx))
	for _, idx := range srcIdx {
		srcMap[memberIdentKey(family, idx.Name)] = idx
	}
	dstMap := make(map[string]IndexMeta, len(dstIdx))
	for _, idx := range dstIdx {
		dstMap[memberIdentKey(family, idx.Name)] = idx
	}

	var keys []string
	seen := make(map[string]struct{}, len(srcMap)+len(dstMap))
	for k := range srcMap {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			keys = append(keys, k)
		}
	}
	for k := range dstMap {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)

	var diffs []IndexDiff
	for _, k := range keys {
		si, hasSrc := srcMap[k]
		di, hasDst := dstMap[k]
		switch {
		case hasSrc && !hasDst:
			siCopy := si
			diffs = append(diffs, IndexDiff{
				IndexName:   si.Name,
				Status:      DiffStatusAdded,
				Source:      &siCopy,
				Destructive: si.Primary,
				Risky:       si.Unique || si.Primary || !si.Valid,
			})
		case !hasSrc && hasDst:
			diCopy := di
			diffs = append(diffs, IndexDiff{
				IndexName:   di.Name,
				Status:      DiffStatusDropped,
				Target:      &diCopy,
				Destructive: true,
				Risky:       true,
			})
		case hasSrc && hasDst:
			changes, risky := compareIndexAttrs(family, si, di)
			if len(changes) > 0 {
				siCopy := si
				diCopy := di
				diffs = append(diffs, IndexDiff{
					IndexName:   si.Name,
					Status:      DiffStatusModified,
					Source:      &siCopy,
					Target:      &diCopy,
					Changes:     changes,
					Destructive: si.Primary || di.Primary || (di.Unique && !si.Unique),
					Risky:       risky || (di.Unique && !si.Unique),
				})
			}
		}
	}
	return diffs
}

func compareIndexAttrs(family string, src, dst IndexMeta) ([]string, bool) {
	var changes []string
	risky := false
	if src.Primary != dst.Primary {
		changes = append(changes, "primary_changed")
		risky = true
	}
	if src.Unique != dst.Unique {
		changes = append(changes, fmt.Sprintf("unique: %t -> %t", dst.Unique, src.Unique))
		if dst.Unique && !src.Unique {
			risky = true
		}
	}
	if !strings.EqualFold(strings.TrimSpace(src.IndexMethod), strings.TrimSpace(dst.IndexMethod)) {
		changes = append(changes, fmt.Sprintf("method: %s -> %s", dst.IndexMethod, src.IndexMethod))
		risky = true
	}
	if canonicalIndexColumns(family, src.Columns) != canonicalIndexColumns(family, dst.Columns) {
		changes = append(changes, "key_columns_changed")
		risky = true
	}
	if family == FamilyPostgreSQL {
		if strings.Join(src.IncludedColumns, ",") != strings.Join(dst.IncludedColumns, ",") {
			changes = append(changes, "included_columns_changed")
		}
		if strings.TrimSpace(src.Predicate) != strings.TrimSpace(dst.Predicate) {
			changes = append(changes, "predicate_changed")
			risky = true
		}
		if src.Valid != dst.Valid {
			changes = append(changes, fmt.Sprintf("valid: %t -> %t", dst.Valid, src.Valid))
			risky = true
		}
	}
	return changes, risky
}

func canonicalIndexColumns(family string, cols []IndexColumnMeta) string {
	if len(cols) == 0 {
		return ""
	}
	ordered := slices.Clone(cols)
	slices.SortFunc(ordered, func(a, b IndexColumnMeta) int {
		return a.OrdinalInKey - b.OrdinalInKey
	})
	parts := make([]string, 0, len(ordered))
	for _, c := range ordered {
		sp := ""
		if c.SubPart != nil {
			sp = fmt.Sprintf("(%d)", *c.SubPart)
		}
		expr := strings.TrimSpace(c.Expression)
		col := c.ColumnName
		if family == FamilyMySQL {
			col = strings.ToLower(col)
		}
		dir := strings.ToUpper(strings.TrimSpace(c.Direction))
		parts = append(parts, fmt.Sprintf("%d:%s|%s%s:%s", c.OrdinalInKey, col, expr, sp, dir))
	}
	return strings.Join(parts, ",")
}

func computeCanonicalDiffDigest(srcEP, dstEP Endpoint, opts ComputeOptions, res Result) (string, error) {
	payload := struct {
		ContractVersion     string                 `json:"contractVersion"`
		SourceTargetID      uint64                 `json:"sourceTargetId"`
		SourceEngine        string                 `json:"sourceEngine"`
		SourceDatabase      string                 `json:"sourceDatabase"`
		SourceSchema        string                 `json:"sourceSchema"`
		TargetTargetID      uint64                 `json:"targetTargetId"`
		TargetEngine        string                 `json:"targetEngine"`
		TargetDatabase      string                 `json:"targetDatabase"`
		TargetSchema        string                 `json:"targetSchema"`
		EngineFamily        string                 `json:"engineFamily"`
		IncludeDestructive  bool                   `json:"includeDestructive"`
		TablePrefix         string                 `json:"tablePrefix,omitempty"`
		TableNames          []string               `json:"tableNames,omitempty"`
		SourceTruncated     bool                   `json:"sourceTruncated"`
		TargetTruncated     bool                   `json:"targetTruncated"`
		Truncated           bool                   `json:"truncated"`
		TablesMissingTarget int                    `json:"tablesMissingTarget"`
		TablesModified      int                    `json:"tablesModified"`
		TablesExtraTarget   int                    `json:"tablesExtraTarget"`
		TableDiffs          []TableDiff            `json:"tableDiffs"`
		Statements          []SynthesizedStatement `json:"statements"`
	}{
		ContractVersion:     res.ContractVersion,
		SourceTargetID:      srcEP.TargetResourceID,
		SourceEngine:        strings.ToLower(strings.TrimSpace(srcEP.Engine)),
		SourceDatabase:      srcEP.Database,
		SourceSchema:        srcEP.Schema,
		TargetTargetID:      dstEP.TargetResourceID,
		TargetEngine:        strings.ToLower(strings.TrimSpace(dstEP.Engine)),
		TargetDatabase:      dstEP.Database,
		TargetSchema:        dstEP.Schema,
		EngineFamily:        res.EngineFamily,
		IncludeDestructive:  res.IncludeDestructive,
		TablePrefix:         strings.TrimSpace(opts.TablePrefix),
		TableNames:          opts.TableNames,
		SourceTruncated:     res.SourceTruncated,
		TargetTruncated:     res.TargetTruncated,
		Truncated:           res.Truncated,
		TablesMissingTarget: res.TablesMissingTarget,
		TablesModified:      res.TablesModified,
		TablesExtraTarget:   res.TablesExtraTarget,
		TableDiffs:          res.TableDiffs,
		Statements:          res.Statements,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal canonical diff digest payload: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
