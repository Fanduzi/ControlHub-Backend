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

// PhysicalEREdge represents a physical foreign key constraint discovered in the
// target database's catalog.
type PhysicalEREdge struct {
	SourceTable  string
	SourceColumn string
	TargetTable  string
	TargetColumn string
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

// InferEREdges merges physical foreign-key edges with deterministic naming-convention
// inferred edges (<prefix>_id -> <prefix>|<prefix>s|<prefix>es|<prefix-y>ies.(id|<prefix>_id)),
// marks physical FK columns on nodes, skips self-table links and table pairs already
// connected by a physical FK, and synthesizes dialect-safe read-only JOIN snippets.
func InferEREdges(engine, schema string, nodes []model.ERGraphNode, physicalEdges []PhysicalEREdge) []model.ERGraphEdge {
	nodeIdxByLower := make(map[string]int, len(nodes))
	for i := range nodes {
		if nodes[i].Tags == nil {
			nodes[i].Tags = []string{}
		}
		if nodes[i].Columns == nil {
			nodes[i].Columns = []model.ERGraphColumn{}
		}
		key := strings.ToLower(nodes[i].Table)
		if _, exists := nodeIdxByLower[key]; !exists {
			nodeIdxByLower[key] = i
		}
	}

	// Track canonical edge IDs to deduplicate, and unordered table pairs connected
	// by physical FKs so inferred edges never duplicate a physical FK pair.
	seenEdges := make(map[string]struct{}, len(physicalEdges))
	physicalPairs := make(map[string]struct{}, len(physicalEdges))
	edges := make([]model.ERGraphEdge, 0, len(physicalEdges))

	for _, fk := range physicalEdges {
		srcIdx, hasSrc := nodeIdxByLower[strings.ToLower(fk.SourceTable)]
		dstIdx, hasDst := nodeIdxByLower[strings.ToLower(fk.TargetTable)]
		if !hasSrc || !hasDst {
			continue
		}
		srcNode := &nodes[srcIdx]
		dstNode := &nodes[dstIdx]

		srcCol := fk.SourceColumn
		for ci := range srcNode.Columns {
			if strings.EqualFold(srcNode.Columns[ci].Name, fk.SourceColumn) {
				srcNode.Columns[ci].IsForeignKey = true
				srcCol = srcNode.Columns[ci].Name
				break
			}
		}
		dstCol := fk.TargetColumn
		for ci := range dstNode.Columns {
			if strings.EqualFold(dstNode.Columns[ci].Name, fk.TargetColumn) {
				dstCol = dstNode.Columns[ci].Name
				break
			}
		}

		edgeID := formatEREdgeID(srcNode.Table, srcCol, dstNode.Table, dstCol)
		if _, dup := seenEdges[edgeID]; dup {
			continue
		}
		seenEdges[edgeID] = struct{}{}
		physicalPairs[erTablePairKey(srcNode.Table, dstNode.Table)] = struct{}{}
		edges = append(edges, model.ERGraphEdge{
			ID:             edgeID,
			SourceTable:    srcNode.Table,
			SourceColumn:   srcCol,
			TargetTable:    dstNode.Table,
			TargetColumn:   dstCol,
			RelationType:   model.ERRelationForeignKey,
			JoinSQLSnippet: BuildERJoinSQLSnippet(engine, schema, srcNode.Table, srcCol, dstNode.Table, dstCol),
		})
	}

	// Sort node iteration order deterministically by table name.
	orderedIndices := make([]int, len(nodes))
	for i := range nodes {
		orderedIndices[i] = i
	}
	sort.Slice(orderedIndices, func(i, j int) bool {
		return nodes[orderedIndices[i]].Table < nodes[orderedIndices[j]].Table
	})

	for _, srcIdx := range orderedIndices {
		srcNode := nodes[srcIdx]
		srcLower := strings.ToLower(srcNode.Table)
		for _, col := range srcNode.Columns {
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
				dstIdx, ok := nodeIdxByLower[cand]
				if !ok {
					continue
				}
				dstNode := nodes[dstIdx]
				if strings.ToLower(dstNode.Table) == srcLower {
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
					JoinSQLSnippet: BuildERJoinSQLSnippet(engine, schema, srcNode.Table, col.Name, dstNode.Table, dstPKCol),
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
		return edges[i].TargetColumn < edges[j].TargetColumn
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
	prefixID := prefix + "_id"
	var fallback string
	for _, col := range columns {
		if !col.IsPrimaryKey {
			continue
		}
		lower := strings.ToLower(col.Name)
		if lower == "id" {
			return col.Name, true
		}
		if lower == prefixID && fallback == "" {
			fallback = col.Name
		}
	}
	if fallback != "" {
		return fallback, true
	}
	return "", false
}

func erTablePairKey(a, b string) string {
	la := strings.ToLower(a)
	lb := strings.ToLower(b)
	if la <= lb {
		return la + "\x00" + lb
	}
	return lb + "\x00" + la
}

func formatEREdgeID(srcTable, srcCol, dstTable, dstCol string) string {
	return fmt.Sprintf("%s.%s->%s.%s", srcTable, srcCol, dstTable, dstCol)
}

// BuildERJoinSQLSnippet synthesizes a dialect-safe read-only SELECT ... INNER JOIN ... LIMIT 50;
// query for two related tables in an ER diagram.
func BuildERJoinSQLSnippet(engine, schema, srcTable, srcCol, dstTable, dstCol string) string {
	srcRef := quoteERTableRef(engine, schema, srcTable)
	dstRef := quoteERTableRef(engine, schema, dstTable)
	qSrcCol := quoteERIdentifier(engine, srcCol)
	qDstCol := quoteERIdentifier(engine, dstCol)
	return fmt.Sprintf(
		"SELECT a.*, b.*\nFROM %s AS a\nINNER JOIN %s AS b ON a.%s = b.%s\nLIMIT 50;",
		srcRef, dstRef, qSrcCol, qDstCol,
	)
}

func quoteERTableRef(engine, schema, table string) string {
	if isPGEngine(engine) && schema != "" && schema != "public" {
		return quoteERIdentifier(engine, schema) + "." + quoteERIdentifier(engine, table)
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
		`SELECT TABLE_NAME, COLUMN_NAME, REFERENCED_TABLE_NAME, REFERENCED_COLUMN_NAME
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
		if scanErr := fkRows.Scan(&fk.SourceTable, &fk.SourceColumn, &fk.TargetTable, &fk.TargetColumn); scanErr != nil {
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
			SELECT con.conrelid, src_att.attname, con.confrelid, dst_att.attname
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
				srcOID, dstOID uint32
				srcCol, dstCol string
			)
			if scanErr := fkRows.Scan(&srcOID, &srcCol, &dstOID, &dstCol); scanErr != nil {
				return scanErr
			}
			srcIdx, hasSrc := oidToIdx[srcOID]
			dstIdx, hasDst := oidToIdx[dstOID]
			if !hasSrc || !hasDst {
				continue
			}
			snap.PhysicalEdges = append(snap.PhysicalEdges, PhysicalEREdge{
				SourceTable:  snap.Nodes[srcIdx].Table,
				SourceColumn: srcCol,
				TargetTable:  snap.Nodes[dstIdx].Table,
				TargetColumn: dstCol,
			})
		}
		return fkRows.Err()
	})
	if err != nil {
		return RawERGraphSnapshot{}, err
	}
	return snap, nil
}
