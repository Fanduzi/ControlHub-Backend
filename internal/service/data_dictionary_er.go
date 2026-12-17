package service

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

const erGraphMaxColumnsPerTable = 256

// PhysicalEREdge represents one column mapping of a physical foreign key
// constraint discovered in the target database's catalog. Composite foreign
// keys share (SourceTable, ConstraintName, TargetTable) ordered by OrdinalPosition.
type PhysicalEREdge struct {
	ConstraintName  string
	OrdinalPosition int
	SourceTable     string
	SourceColumn    string
	TargetTable     string
	TargetColumn    string
}

// RawERGraphSnapshot is the live schema metadata returned by the target engine
// inspector before business notes, favorites, and inferred edges are merged.
type RawERGraphSnapshot struct {
	Database      string
	Schema        string
	TotalTables   int
	Truncated     bool
	Nodes         []model.ERGraphNode
	PhysicalEdges []PhysicalEREdge
}

type erGraphInspector interface {
	InspectMySQL(ctx context.Context, dsn, database string, maxTables int) (RawERGraphSnapshot, error)
	InspectPG(ctx context.Context, cfg *pgx.ConnConfig, database, schema, defaultSchema string, maxTables int) (RawERGraphSnapshot, error)
}

type liveERGraphInspector struct {
	poolCache *TargetPoolCache
}

type erJoinColumnPair struct {
	sourceColumn string
	targetColumn string
}

// InferEREdges merges physical foreign-key edges (preserving exact case-sensitive
// catalog identities and grouping composite foreign keys by constraint into one
// multi-column AND join edge) with deterministic naming-convention inferred edges
// (<prefix>_id -> <prefix>|<prefix>s|<prefix>es|<prefix-y>ies.(id|<prefix>_id)
// against single-column primary keys), marks physical FK columns on nodes, skips
// self-table links, source columns already bound by a physical FK, and table pairs
// already connected by a physical FK, and synthesizes dialect-safe qualified
// read-only JOIN snippets.
func InferEREdges(engine, database, schema string, nodes []model.ERGraphNode, physicalEdges []PhysicalEREdge) []model.ERGraphEdge {
	nodeIdxByExact := make(map[string]int, len(nodes))
	nodeIdxsByLower := make(map[string][]int, len(nodes))
	for i := range nodes {
		if nodes[i].Tags == nil {
			nodes[i].Tags = []string{}
		}
		if nodes[i].Columns == nil {
			nodes[i].Columns = []model.ERGraphColumn{}
		}
		if _, exists := nodeIdxByExact[nodes[i].Table]; !exists {
			nodeIdxByExact[nodes[i].Table] = i
		}
		lower := strings.ToLower(nodes[i].Table)
		nodeIdxsByLower[lower] = append(nodeIdxsByLower[lower], i)
	}

	resolveNode := func(name string) (int, bool) {
		if idx, ok := nodeIdxByExact[name]; ok {
			return idx, true
		}
		if idxs := nodeIdxsByLower[strings.ToLower(name)]; len(idxs) == 1 {
			return idxs[0], true
		}
		return 0, false
	}

	resolveCol := func(cols []model.ERGraphColumn, name string) (int, bool) {
		for i := range cols {
			if cols[i].Name == name {
				return i, true
			}
		}
		matchIdx := -1
		for i := range cols {
			if strings.EqualFold(cols[i].Name, name) {
				if matchIdx != -1 {
					return -1, false
				}
				matchIdx = i
			}
		}
		return matchIdx, matchIdx != -1
	}

	type physicalFKGroupKey struct {
		srcTable       string
		constraintName string
		dstTable       string
	}
	type physicalFKColEntry struct {
		ordinal      int
		sourceColumn string
		targetColumn string
	}
	type physicalFKGroup struct {
		constraintName string
		srcTable       string
		dstTable       string
		entries        []physicalFKColEntry
	}

	groupByKey := make(map[physicalFKGroupKey]*physicalFKGroup, len(physicalEdges))
	groups := make([]*physicalFKGroup, 0, len(physicalEdges))
	physicalSourceCols := make(map[string]struct{}, len(physicalEdges))

	for _, fk := range physicalEdges {
		srcIdx, hasSrc := resolveNode(fk.SourceTable)
		dstIdx, hasDst := resolveNode(fk.TargetTable)
		if !hasSrc || !hasDst {
			continue
		}
		srcNode := &nodes[srcIdx]
		dstNode := &nodes[dstIdx]

		srcCol := fk.SourceColumn
		if ci, ok := resolveCol(srcNode.Columns, fk.SourceColumn); ok {
			srcNode.Columns[ci].IsForeignKey = true
			srcCol = srcNode.Columns[ci].Name
		}
		dstCol := fk.TargetColumn
		if ci, ok := resolveCol(dstNode.Columns, fk.TargetColumn); ok {
			dstCol = dstNode.Columns[ci].Name
		}

		physicalSourceCols[srcNode.Table+"\x00"+srcCol] = struct{}{}

		groupConstraint := fk.ConstraintName
		if groupConstraint == "" {
			// Unnamed synthetic physical edge: keep distinct per column pair so
			// independent unnamed FKs never collapse into one composite edge.
			groupConstraint = "\x00" + srcCol + "\x00" + dstCol
		}
		gKey := physicalFKGroupKey{
			srcTable:       srcNode.Table,
			constraintName: groupConstraint,
			dstTable:       dstNode.Table,
		}
		g, exists := groupByKey[gKey]
		if !exists {
			g = &physicalFKGroup{
				constraintName: fk.ConstraintName,
				srcTable:       srcNode.Table,
				dstTable:       dstNode.Table,
			}
			groupByKey[gKey] = g
			groups = append(groups, g)
		}
		g.entries = append(g.entries, physicalFKColEntry{
			ordinal:      fk.OrdinalPosition,
			sourceColumn: srcCol,
			targetColumn: dstCol,
		})
	}

	sort.Slice(groups, func(i, j int) bool {
		if groups[i].srcTable != groups[j].srcTable {
			return groups[i].srcTable < groups[j].srcTable
		}
		if groups[i].dstTable != groups[j].dstTable {
			return groups[i].dstTable < groups[j].dstTable
		}
		return groups[i].constraintName < groups[j].constraintName
	})

	type resolvedPhysicalGroup struct {
		constraintName string
		srcTable       string
		dstTable       string
		srcCols        []string
		dstCols        []string
		pairs          []erJoinColumnPair
		baseID         string
	}

	resolvedGroups := make([]resolvedPhysicalGroup, 0, len(groups))
	baseIDCounts := make(map[string]int, len(groups))
	for _, g := range groups {
		sort.SliceStable(g.entries, func(i, j int) bool {
			return g.entries[i].ordinal < g.entries[j].ordinal
		})
		seenPair := make(map[string]struct{}, len(g.entries))
		srcCols := make([]string, 0, len(g.entries))
		dstCols := make([]string, 0, len(g.entries))
		pairs := make([]erJoinColumnPair, 0, len(g.entries))
		for _, e := range g.entries {
			pk := e.sourceColumn + "\x00" + e.targetColumn
			if _, dup := seenPair[pk]; dup {
				continue
			}
			seenPair[pk] = struct{}{}
			srcCols = append(srcCols, e.sourceColumn)
			dstCols = append(dstCols, e.targetColumn)
			pairs = append(pairs, erJoinColumnPair{
				sourceColumn: e.sourceColumn,
				targetColumn: e.targetColumn,
			})
		}
		if len(pairs) == 0 {
			continue
		}
		baseID := formatERCompositeEdgeID(g.srcTable, srcCols, g.dstTable, dstCols)
		baseIDCounts[baseID]++
		resolvedGroups = append(resolvedGroups, resolvedPhysicalGroup{
			constraintName: g.constraintName,
			srcTable:       g.srcTable,
			dstTable:       g.dstTable,
			srcCols:        srcCols,
			dstCols:        dstCols,
			pairs:          pairs,
			baseID:         baseID,
		})
	}

	// Track canonical edge IDs to deduplicate, and unordered exact table pairs
	// connected by physical FKs so inferred edges never duplicate a physical FK pair.
	seenEdges := make(map[string]struct{}, len(resolvedGroups))
	physicalPairs := make(map[string]struct{}, len(resolvedGroups))
	edges := make([]model.ERGraphEdge, 0, len(resolvedGroups))

	for _, rg := range resolvedGroups {
		edgeID := rg.baseID
		if baseIDCounts[rg.baseID] > 1 && rg.constraintName != "" {
			edgeID = rg.baseID + "#" + rg.constraintName
		}
		if _, dup := seenEdges[edgeID]; dup {
			continue
		}
		seenEdges[edgeID] = struct{}{}
		physicalPairs[erTablePairKey(rg.srcTable, rg.dstTable)] = struct{}{}
		edges = append(edges, model.ERGraphEdge{
			ID:             edgeID,
			SourceTable:    rg.srcTable,
			SourceColumn:   strings.Join(rg.srcCols, ", "),
			TargetTable:    rg.dstTable,
			TargetColumn:   strings.Join(rg.dstCols, ", "),
			RelationType:   model.ERRelationForeignKey,
			JoinSQLSnippet: buildERCompositeJoinSQLSnippet(engine, database, schema, rg.srcTable, rg.dstTable, rg.pairs),
		})
	}

	// Sort node iteration order deterministically by exact table name.
	orderedIndices := make([]int, len(nodes))
	for i := range nodes {
		orderedIndices[i] = i
	}
	sort.Slice(orderedIndices, func(i, j int) bool {
		return nodes[orderedIndices[i]].Table < nodes[orderedIndices[j]].Table
	})

	for _, srcIdx := range orderedIndices {
		srcNode := nodes[srcIdx]
		for _, col := range srcNode.Columns {
			// Never synthesize a contradictory inferred edge from a source column
			// already bound by a physical foreign key constraint.
			if _, boundByFK := physicalSourceCols[srcNode.Table+"\x00"+col.Name]; boundByFK {
				continue
			}
			colLower := strings.ToLower(col.Name)
			if !strings.HasSuffix(colLower, "_id") || len(colLower) <= len("_id") {
				continue
			}
			prefix := strings.TrimSuffix(colLower, "_id")
			if prefix == "" {
				continue
			}
			candidates := erTableNameCandidates(prefix)
			for _, cand := range candidates {
				idxs := nodeIdxsByLower[cand]
				// Only infer when the naming-convention target resolves unambiguously.
				if len(idxs) != 1 {
					continue
				}
				dstNode := nodes[idxs[0]]
				if dstNode.Table == srcNode.Table {
					continue
				}
				if _, hasPhys := physicalPairs[erTablePairKey(srcNode.Table, dstNode.Table)]; hasPhys {
					break
				}
				dstPKCol, foundPK := findERPrimaryKeyMatch(dstNode.Columns, prefix)
				if !foundPK {
					continue
				}
				edgeID := formatEREdgeID(srcNode.Table, col.Name, dstNode.Table, dstPKCol)
				if _, dup := seenEdges[edgeID]; dup {
					break
				}
				seenEdges[edgeID] = struct{}{}
				edges = append(edges, model.ERGraphEdge{
					ID:             edgeID,
					SourceTable:    srcNode.Table,
					SourceColumn:   col.Name,
					TargetTable:    dstNode.Table,
					TargetColumn:   dstPKCol,
					RelationType:   model.ERRelationInferred,
					JoinSQLSnippet: BuildERJoinSQLSnippet(engine, database, schema, srcNode.Table, col.Name, dstNode.Table, dstPKCol),
				})
				break
			}
		}
	}

	sort.Slice(edges, func(i, j int) bool {
		iInferred := edges[i].RelationType != model.ERRelationForeignKey
		jInferred := edges[j].RelationType != model.ERRelationForeignKey
		if iInferred != jInferred {
			return !iInferred
		}
		if edges[i].SourceTable != edges[j].SourceTable {
			return edges[i].SourceTable < edges[j].SourceTable
		}
		if edges[i].SourceColumn != edges[j].SourceColumn {
			return edges[i].SourceColumn < edges[j].SourceColumn
		}
		if edges[i].TargetTable != edges[j].TargetTable {
			return edges[i].TargetTable < edges[j].TargetTable
		}
		if edges[i].TargetColumn != edges[j].TargetColumn {
			return edges[i].TargetColumn < edges[j].TargetColumn
		}
		return edges[i].ID < edges[j].ID
	})

	return edges
}

func erTableNameCandidates(prefix string) []string {
	candidates := make([]string, 0, 4)
	candidates = append(candidates, prefix, prefix+"s", prefix+"es")
	if strings.HasSuffix(prefix, "y") && len(prefix) > 1 {
		candidates = append(candidates, prefix[:len(prefix)-1]+"ies")
	}
	return candidates
}

func findERPrimaryKeyMatch(columns []model.ERGraphColumn, prefix string) (string, bool) {
	var pkCols []string
	for _, col := range columns {
		if col.IsPrimaryKey {
			pkCols = append(pkCols, col.Name)
		}
	}
	// Single-column *_id inference requires a single-column primary key so we
	// never propose a cross-tenant fan-out join onto one half of a composite PK.
	if len(pkCols) != 1 {
		return "", false
	}
	pkName := pkCols[0]
	lower := strings.ToLower(pkName)
	if lower == "id" || lower == prefix+"_id" {
		return pkName, true
	}
	return "", false
}

func erTablePairKey(a, b string) string {
	if a <= b {
		return a + "\x00" + b
	}
	return b + "\x00" + a
}

func formatEREdgeID(srcTable, srcCol, dstTable, dstCol string) string {
	return fmt.Sprintf("%s.%s->%s.%s", srcTable, srcCol, dstTable, dstCol)
}

func formatERCompositeEdgeID(srcTable string, srcCols []string, dstTable string, dstCols []string) string {
	if len(srcCols) == 1 && len(dstCols) == 1 {
		return formatEREdgeID(srcTable, srcCols[0], dstTable, dstCols[0])
	}
	return fmt.Sprintf("%s.(%s)->%s.(%s)", srcTable, strings.Join(srcCols, ","), dstTable, strings.Join(dstCols, ","))
}

// BuildERJoinSQLSnippet synthesizes a dialect-safe read-only SELECT ... INNER JOIN ... LIMIT 50;
// query for two related tables in an ER diagram, qualifying MySQL/TiDB tables by
// database when non-empty and PostgreSQL tables by schema when non-empty.
func BuildERJoinSQLSnippet(engine, database, schema, srcTable, srcCol, dstTable, dstCol string) string {
	return buildERCompositeJoinSQLSnippet(engine, database, schema, srcTable, dstTable, []erJoinColumnPair{
		{sourceColumn: srcCol, targetColumn: dstCol},
	})
}

func buildERCompositeJoinSQLSnippet(engine, database, schema, srcTable, dstTable string, pairs []erJoinColumnPair) string {
	srcRef := quoteERTableRef(engine, database, schema, srcTable)
	dstRef := quoteERTableRef(engine, database, schema, dstTable)
	preds := make([]string, 0, len(pairs))
	for _, p := range pairs {
		preds = append(preds, fmt.Sprintf("a.%s = b.%s", quoteERIdentifier(engine, p.sourceColumn), quoteERIdentifier(engine, p.targetColumn)))
	}
	return fmt.Sprintf(
		"SELECT a.*, b.*\nFROM %s AS a\nINNER JOIN %s AS b ON %s\nLIMIT 50;",
		srcRef, dstRef, strings.Join(preds, " AND "),
	)
}

func quoteERTableRef(engine, database, schema, table string) string {
	if isPGEngine(engine) {
		if schema != "" {
			return quoteERIdentifier(engine, schema) + "." + quoteERIdentifier(engine, table)
		}
		return quoteERIdentifier(engine, table)
	}
	if database != "" {
		return quoteERIdentifier(engine, database) + "." + quoteERIdentifier(engine, table)
	}
	return quoteERIdentifier(engine, table)
}

func quoteERIdentifier(engine, ident string) string {
	if isPGEngine(engine) {
		return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
	}
	return "`" + strings.ReplaceAll(ident, "`", "``") + "`"
}

func (i liveERGraphInspector) InspectMySQL(ctx context.Context, dsn, database string, maxTables int) (RawERGraphSnapshot, error) {
	var (
		db      *sql.DB
		release func()
		err     error
	)
	if i.poolCache != nil {
		db, release, err = i.poolCache.AcquireMySQL(dsn)
	} else {
		db, err = sql.Open("mysql", dsn)
		if err == nil {
			db.SetMaxOpenConns(1)
			release = func() { _ = db.Close() }
		}
	}
	if err != nil {
		return RawERGraphSnapshot{}, err
	}
	defer release()

	tx, err := beginMySQLReadOnlyTx(ctx, db)
	if err != nil {
		return RawERGraphSnapshot{}, err
	}
	defer tx.Rollback()

	var totalTables int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE'`,
		database,
	).Scan(&totalTables); err != nil {
		return RawERGraphSnapshot{}, err
	}

	snap := RawERGraphSnapshot{
		Database:      database,
		Schema:        "",
		TotalTables:   totalTables,
		Nodes:         []model.ERGraphNode{},
		PhysicalEdges: []PhysicalEREdge{},
	}
	if totalTables == 0 {
		return snap, nil
	}

	tableRows, err := tx.QueryContext(
		ctx,
		`SELECT TABLE_NAME, COALESCE(TABLE_COMMENT, '')
		 FROM information_schema.TABLES
		 WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE'
		 ORDER BY TABLE_NAME ASC
		 LIMIT ?`,
		database, maxTables,
	)
	if err != nil {
		return RawERGraphSnapshot{}, err
	}
	defer tableRows.Close()

	nodeIdx := make(map[string]int, maxTables)
	tableNames := make([]string, 0, maxTables)
	for tableRows.Next() {
		var name, comment string
		if scanErr := tableRows.Scan(&name, &comment); scanErr != nil {
			return RawERGraphSnapshot{}, scanErr
		}
		nodeIdx[name] = len(snap.Nodes)
		tableNames = append(tableNames, name)
		snap.Nodes = append(snap.Nodes, model.ERGraphNode{
			Table:   name,
			Comment: comment,
			Tags:    []string{},
			Columns: []model.ERGraphColumn{},
		})
	}
	if err := tableRows.Err(); err != nil {
		return RawERGraphSnapshot{}, err
	}
	snap.Truncated = totalTables > len(snap.Nodes)
	if len(tableNames) == 0 {
		return snap, nil
	}

	placeholders := strings.Repeat("?,", len(tableNames))
	placeholders = placeholders[:len(placeholders)-1]

	colArgs := make([]any, 0, len(tableNames)+1)
	colArgs = append(colArgs, database)
	for _, tn := range tableNames {
		colArgs = append(colArgs, tn)
	}
	colRows, err := tx.QueryContext(
		ctx,
		`SELECT TABLE_NAME, COLUMN_NAME, COLUMN_TYPE, COLUMN_KEY, COALESCE(COLUMN_COMMENT, '')
		 FROM information_schema.COLUMNS
		 WHERE TABLE_SCHEMA = ? AND TABLE_NAME IN (`+placeholders+`)
		 ORDER BY TABLE_NAME ASC, ORDINAL_POSITION ASC`,
		colArgs...,
	)
	if err != nil {
		return RawERGraphSnapshot{}, err
	}
	defer colRows.Close()

	for colRows.Next() {
		var tbl, colName, colType, colKey, colComment string
		if scanErr := colRows.Scan(&tbl, &colName, &colType, &colKey, &colComment); scanErr != nil {
			return RawERGraphSnapshot{}, scanErr
		}
		idx, ok := nodeIdx[tbl]
		if !ok || len(snap.Nodes[idx].Columns) >= erGraphMaxColumnsPerTable {
			continue
		}
		snap.Nodes[idx].Columns = append(snap.Nodes[idx].Columns, model.ERGraphColumn{
			Name:         colName,
			DataType:     colType,
			IsPrimaryKey: strings.EqualFold(colKey, "PRI"),
			Comment:      colComment,
		})
	}
	if err := colRows.Err(); err != nil {
		return RawERGraphSnapshot{}, err
	}

	fkArgs := make([]any, 0, len(tableNames)*2+2)
	fkArgs = append(fkArgs, database, database)
	for _, tn := range tableNames {
		fkArgs = append(fkArgs, tn)
	}
	for _, tn := range tableNames {
		fkArgs = append(fkArgs, tn)
	}
	fkRows, err := tx.QueryContext(
		ctx,
		`SELECT CONSTRAINT_NAME, ORDINAL_POSITION, TABLE_NAME, COLUMN_NAME, REFERENCED_TABLE_NAME, REFERENCED_COLUMN_NAME
		 FROM information_schema.KEY_COLUMN_USAGE
		 WHERE TABLE_SCHEMA = ?
		   AND REFERENCED_TABLE_SCHEMA = ?
		   AND TABLE_NAME IN (`+placeholders+`)
		   AND REFERENCED_TABLE_NAME IN (`+placeholders+`)
		   AND REFERENCED_TABLE_NAME IS NOT NULL
		   AND REFERENCED_COLUMN_NAME IS NOT NULL
		 ORDER BY TABLE_NAME ASC, CONSTRAINT_NAME ASC, ORDINAL_POSITION ASC`,
		fkArgs...,
	)
	if err != nil {
		return RawERGraphSnapshot{}, err
	}
	defer fkRows.Close()

	for fkRows.Next() {
		var fk PhysicalEREdge
		if scanErr := fkRows.Scan(
			&fk.ConstraintName,
			&fk.OrdinalPosition,
			&fk.SourceTable,
			&fk.SourceColumn,
			&fk.TargetTable,
			&fk.TargetColumn,
		); scanErr != nil {
			return RawERGraphSnapshot{}, scanErr
		}
		snap.PhysicalEdges = append(snap.PhysicalEdges, fk)
	}
	if err := fkRows.Err(); err != nil {
		return RawERGraphSnapshot{}, err
	}

	return snap, nil
}

func (i liveERGraphInspector) InspectPG(ctx context.Context, cfg *pgx.ConnConfig, database, schema, defaultSchema string, maxTables int) (RawERGraphSnapshot, error) {
	if defaultSchema == "" {
		defaultSchema = "public"
	}
	var snap RawERGraphSnapshot
	err := withPGSchemaPooled(ctx, i.poolCache, cfg, database, func(ctx context.Context, tx pgx.Tx) error {
		resolvedSchema, err := pgResolveSchema(ctx, tx, schema, defaultSchema)
		if err != nil {
			return err
		}

		var totalTables int
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relkind IN ('r', 'p')
		`, resolvedSchema).Scan(&totalTables); err != nil {
			return err
		}

		snap = RawERGraphSnapshot{
			Database:      database,
			Schema:        resolvedSchema,
			TotalTables:   totalTables,
			Nodes:         []model.ERGraphNode{},
			PhysicalEdges: []PhysicalEREdge{},
		}
		if totalTables == 0 {
			return nil
		}

		tableRows, err := tx.Query(ctx, `
			SELECT c.oid, c.relname, COALESCE(pg_catalog.obj_description(c.oid, 'pg_class'), '')
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relkind IN ('r', 'p')
			ORDER BY c.relname ASC
			LIMIT $2
		`, resolvedSchema, maxTables)
		if err != nil {
			return err
		}
		defer tableRows.Close()

		oids := make([]uint32, 0, maxTables)
		oidToIdx := make(map[uint32]int, maxTables)
		for tableRows.Next() {
			var (
				oid     uint32
				name    string
				comment string
			)
			if scanErr := tableRows.Scan(&oid, &name, &comment); scanErr != nil {
				return scanErr
			}
			oidToIdx[oid] = len(snap.Nodes)
			oids = append(oids, oid)
			snap.Nodes = append(snap.Nodes, model.ERGraphNode{
				Table:   name,
				Comment: comment,
				Tags:    []string{},
				Columns: []model.ERGraphColumn{},
			})
		}
		if err := tableRows.Err(); err != nil {
			return err
		}
		snap.Truncated = totalTables > len(snap.Nodes)
		if len(oids) == 0 {
			return nil
		}

		pkMap := make(map[uint32]map[int16]bool, len(oids))
		pkRows, err := tx.Query(ctx, `
			SELECT i.indrelid, k.attnum
			FROM pg_catalog.pg_index i
			JOIN LATERAL unnest(i.indkey::smallint[]) WITH ORDINALITY AS k(attnum, ord) ON true
			WHERE i.indrelid = ANY($1::oid[])
			  AND i.indisprimary
			  AND k.attnum > 0
			  AND k.ord <= i.indnkeyatts
		`, oids)
		if err != nil {
			return err
		}
		defer pkRows.Close()
		for pkRows.Next() {
			var relOID uint32
			var attnum int16
			if scanErr := pkRows.Scan(&relOID, &attnum); scanErr != nil {
				return scanErr
			}
			if pkMap[relOID] == nil {
				pkMap[relOID] = map[int16]bool{}
			}
			pkMap[relOID][attnum] = true
		}
		if err := pkRows.Err(); err != nil {
			return err
		}

		colRows, err := tx.Query(ctx, `
			SELECT a.attrelid, a.attnum, a.attname,
			       pg_catalog.format_type(a.atttypid, a.atttypmod),
			       COALESCE(pg_catalog.col_description(a.attrelid, a.attnum), '')
			FROM pg_catalog.pg_attribute a
			WHERE a.attrelid = ANY($1::oid[])
			  AND a.attnum > 0
			  AND NOT a.attisdropped
			ORDER BY a.attrelid, a.attnum
		`, oids)
		if err != nil {
			return err
		}
		defer colRows.Close()
		for colRows.Next() {
			var (
				relOID     uint32
				attnum     int16
				colName    string
				dataType   string
				colComment string
			)
			if scanErr := colRows.Scan(&relOID, &attnum, &colName, &dataType, &colComment); scanErr != nil {
				return scanErr
			}
			idx, ok := oidToIdx[relOID]
			if !ok || len(snap.Nodes[idx].Columns) >= erGraphMaxColumnsPerTable {
				continue
			}
			snap.Nodes[idx].Columns = append(snap.Nodes[idx].Columns, model.ERGraphColumn{
				Name:         colName,
				DataType:     dataType,
				IsPrimaryKey: pkMap[relOID][attnum],
				Comment:      colComment,
			})
		}
		if err := colRows.Err(); err != nil {
			return err
		}

		fkRows, err := tx.Query(ctx, `
			SELECT con.conname, cols.ord, con.conrelid, src_att.attname, con.confrelid, dst_att.attname
			FROM pg_catalog.pg_constraint con
			JOIN LATERAL unnest(con.conkey, con.confkey) WITH ORDINALITY AS cols(src_attnum, dst_attnum, ord) ON true
			JOIN pg_catalog.pg_attribute src_att ON src_att.attrelid = con.conrelid AND src_att.attnum = cols.src_attnum
			JOIN pg_catalog.pg_attribute dst_att ON dst_att.attrelid = con.confrelid AND dst_att.attnum = cols.dst_attnum
			WHERE con.contype = 'f'
			  AND con.conrelid = ANY($1::oid[])
			  AND con.confrelid = ANY($1::oid[])
			ORDER BY con.conrelid, con.conname, cols.ord
		`, oids)
		if err != nil {
			return err
		}
		defer fkRows.Close()
		for fkRows.Next() {
			var (
				conName        string
				ordinal        int
				srcOID, dstOID uint32
				srcCol, dstCol string
			)
			if scanErr := fkRows.Scan(&conName, &ordinal, &srcOID, &srcCol, &dstOID, &dstCol); scanErr != nil {
				return scanErr
			}
			srcIdx, hasSrc := oidToIdx[srcOID]
			dstIdx, hasDst := oidToIdx[dstOID]
			if !hasSrc || !hasDst {
				continue
			}
			snap.PhysicalEdges = append(snap.PhysicalEdges, PhysicalEREdge{
				ConstraintName:  conName,
				OrdinalPosition: ordinal,
				SourceTable:     snap.Nodes[srcIdx].Table,
				SourceColumn:    srcCol,
				TargetTable:     snap.Nodes[dstIdx].Table,
				TargetColumn:    dstCol,
			})
		}
		return fkRows.Err()
	})
	if err != nil {
		return RawERGraphSnapshot{}, err
	}
	return snap, nil
}
