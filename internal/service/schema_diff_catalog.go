package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/schemadiff"
)

const (
	maxCatalogColumnScanRows = schemadiff.MaxTablesPerSide*schemadiff.MaxColumnsPerTable + 1
	maxCatalogIndexScanRows  = schemadiff.MaxTablesPerSide*schemadiff.MaxIndexesPerTable*4 + 1
)

func (s *SchemaDiffService) readEndpointSnapshot(
	ctx context.Context,
	bound BoundTargetAccess,
	databaseName, schemaName string,
) (schemadiff.Snapshot, error) {
	return s.readEndpointSnapshotWithTables(ctx, bound, databaseName, schemaName, nil)
}

func (s *SchemaDiffService) readEndpointSnapshotWithTables(
	ctx context.Context,
	bound BoundTargetAccess,
	databaseName, schemaName string,
	tableNames []string,
) (schemadiff.Snapshot, error) {
	ep := schemadiff.Endpoint{
		TargetResourceID: bound.Target.ResourceID,
		Engine:           normalizeEngineName(bound.Target.ConnectionContext.Engine),
		Database:         databaseName,
		Schema:           schemaName,
	}
	if bound.pgConfig != nil {
		return s.readPGSnapshot(ctx, bound, ep, tableNames)
	}
	return s.readMySQLSnapshot(ctx, bound, ep, tableNames)
}

func mysqlTableNameClause(colExpr string, tableNames []string) (string, []any) {
	if len(tableNames) == 0 {
		return "", nil
	}
	holders := make([]string, len(tableNames))
	args := make([]any, len(tableNames))
	for i, name := range tableNames {
		holders[i] = "?"
		args[i] = name
	}
	return " AND BINARY " + colExpr + " IN (" + strings.Join(holders, ", ") + ")", args
}

func (s *SchemaDiffService) openMySQLReadDB(dsn string) (*sql.DB, func(), error) {
	if s.mysqlDBOpener != nil {
		return s.mysqlDBOpener(dsn)
	}
	if s.poolCache != nil {
		return s.poolCache.AcquireMySQL(dsn)
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, nil, err
	}
	return db, func() { _ = db.Close() }, nil
}

func (s *SchemaDiffService) readMySQLSnapshot(
	ctx context.Context,
	bound BoundTargetAccess,
	ep schemadiff.Endpoint,
	tableNames []string,
) (schemadiff.Snapshot, error) {
	snap := schemadiff.Snapshot{
		Endpoint:    ep,
		CollectedAt: s.clock.Now().UTC(),
	}
	db, release, err := s.openMySQLReadDB(bound.dsn)
	if err != nil {
		return snap, fmt.Errorf("%w: %v", ErrSchemaBackendError, err)
	}
	defer release()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return snap, mapDiffTargetError(ctx, err)
	}
	defer func() { _ = tx.Rollback() }()

	// Verify target database exists when non-empty.
	var schemaExists int
	var serverVersion string
	if err := tx.QueryRowContext(ctx, `SELECT VERSION()`).Scan(&serverVersion); err != nil {
		return snap, mapDiffTargetError(ctx, err)
	}
	isMariaDB := strings.Contains(strings.ToLower(serverVersion), "mariadb")

	err = tx.QueryRowContext(ctx, `
		SELECT 1
		FROM information_schema.SCHEMATA
		WHERE SCHEMA_NAME = BINARY ?
		LIMIT 1
	`, ep.Database).Scan(&schemaExists)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return snap, fmt.Errorf("%w: database %q not found on target %d", ErrSchemaNotFound, ep.Database, ep.TargetResourceID)
		}
		return snap, mapDiffTargetError(ctx, err)
	}

	tblFilter, tblFilterArgs := mysqlTableNameClause("TABLE_NAME", tableNames)
	tblArgs := make([]any, 0, 2+len(tblFilterArgs))
	tblArgs = append(tblArgs, ep.Database)
	tblArgs = append(tblArgs, tblFilterArgs...)
	tblArgs = append(tblArgs, schemadiff.MaxTablesPerSide+1)
	tblRows, err := tx.QueryContext(ctx, `
		SELECT BINARY TABLE_NAME,
		       COALESCE(ENGINE, ''),
		       COALESCE(TABLE_COLLATION, ''),
		       LEFT(COALESCE(TABLE_COMMENT, ''), 2049)
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = BINARY ?
		  AND TABLE_TYPE = 'BASE TABLE'`+tblFilter+`
		ORDER BY BINARY TABLE_NAME
		LIMIT ?
	`, tblArgs...)
	if err != nil {
		return snap, mapDiffTargetError(ctx, err)
	}
	tableMap := make(map[string]*schemadiff.TableMeta)
	var tableOrder []string
	for tblRows.Next() {
		var name, eng, coll, comment string
		if sErr := tblRows.Scan(&name, &eng, &coll, &comment); sErr != nil {
			_ = tblRows.Close()
			return snap, mapDiffTargetError(ctx, sErr)
		}
		if len(tableOrder) >= schemadiff.MaxTablesPerSide {
			snap.Truncated = true
			snap.TruncationReason = fmt.Sprintf("table count exceeded %d", schemadiff.MaxTablesPerSide)
			continue
		}
		tm := &schemadiff.TableMeta{
			Name:          name,
			StorageEngine: eng,
			TableCollate:  coll,
			TableComment:  comment,
			Columns:       []schemadiff.ColumnMeta{},
			Indexes:       []schemadiff.IndexMeta{},
		}
		tableMap[name] = tm
		tableOrder = append(tableOrder, name)
	}
	if rErr := tblRows.Err(); rErr != nil {
		_ = tblRows.Close()
		return snap, mapDiffTargetError(ctx, rErr)
	}
	_ = tblRows.Close()

	if len(tableOrder) == 0 {
		return snap, nil
	}

	// Read columns across the schema bounded by safety cap.
	colFilter, colFilterArgs := mysqlTableNameClause("c.TABLE_NAME", tableNames)
	colArgs := make([]any, 0, 2+len(colFilterArgs))
	colArgs = append(colArgs, ep.Database)
	colArgs = append(colArgs, colFilterArgs...)
	colArgs = append(colArgs, maxCatalogColumnScanRows)
	colRows, err := tx.QueryContext(ctx, `
		SELECT BINARY c.TABLE_NAME,
		       BINARY c.COLUMN_NAME,
		       c.ORDINAL_POSITION,
		       COALESCE(c.DATA_TYPE, ''),
		       COALESCE(c.COLUMN_TYPE, ''),
		       COALESCE(c.IS_NULLABLE, 'YES'),
		       COALESCE(c.CHARACTER_SET_NAME, ''),
		       COALESCE(c.COLLATION_NAME, ''),
		       c.COLUMN_DEFAULT,
		       COALESCE(c.EXTRA, ''),
		       LEFT(COALESCE(c.COLUMN_COMMENT, ''), 1025)
		FROM information_schema.COLUMNS c
		JOIN information_schema.TABLES t
		  ON t.TABLE_SCHEMA = c.TABLE_SCHEMA
		 AND BINARY t.TABLE_NAME = BINARY c.TABLE_NAME
		 AND t.TABLE_TYPE = 'BASE TABLE'
		WHERE c.TABLE_SCHEMA = BINARY ?`+colFilter+`
		ORDER BY BINARY c.TABLE_NAME, c.ORDINAL_POSITION
		LIMIT ?
	`, colArgs...)
	if err != nil {
		return snap, mapDiffTargetError(ctx, err)
	}
	colScanned := 0
	for colRows.Next() {
		colScanned++
		var (
			tblName, colName, dataType, colType, isNullable, charset, collate, extra, comment string
			ord                                                                               int
			colDefault                                                                        sql.NullString
		)
		if sErr := colRows.Scan(&tblName, &colName, &ord, &dataType, &colType, &isNullable, &charset, &collate, &colDefault, &extra, &comment); sErr != nil {
			_ = colRows.Close()
			return snap, mapDiffTargetError(ctx, sErr)
		}
		if colScanned >= maxCatalogColumnScanRows {
			snap.Truncated = true
			snap.TruncationReason = fmt.Sprintf("column catalog exceeded %d rows", maxCatalogColumnScanRows-1)
			continue
		}
		tm, ok := tableMap[tblName]
		if !ok {
			continue
		}
		if len(tm.Columns) >= schemadiff.MaxColumnsPerTable {
			tm.TruncatedCols = true
			continue
		}
		nullable := strings.EqualFold(strings.TrimSpace(isNullable), "YES")
		lowerExtra := strings.ToLower(extra)
		defKind, defVal := classifyMySQLDefault(colDefault, dataType, lowerExtra, nullable, isMariaDB)
		genExpr := ""
		if isMySQLGeneratedExtra(lowerExtra) {
			genExpr = "generated"
		}
		tm.Columns = append(tm.Columns, schemadiff.ColumnMeta{
			Name:            colName,
			OrdinalPosition: ord,
			DataType:        dataType,
			ColumnType:      colType,
			Nullable:        nullable,
			Charset:         charset,
			Collation:       collate,
			DefaultKind:     defKind,
			DefaultValue:    defVal,
			AutoIncrement:   strings.Contains(lowerExtra, "auto_increment"),
			GeneratedExpr:   genExpr,
			Extra:           extra,
			Comment:         comment,
		})
	}
	if rErr := colRows.Err(); rErr != nil {
		_ = colRows.Close()
		return snap, mapDiffTargetError(ctx, rErr)
	}
	_ = colRows.Close()

	// Read indexes across the schema bounded by safety cap.
	idxFilter, idxFilterArgs := mysqlTableNameClause("s.TABLE_NAME", tableNames)
	idxArgs := make([]any, 0, 2+len(idxFilterArgs))
	idxArgs = append(idxArgs, ep.Database)
	idxArgs = append(idxArgs, idxFilterArgs...)
	idxArgs = append(idxArgs, maxCatalogIndexScanRows)
	idxRows, err := tx.QueryContext(ctx, `
		SELECT BINARY s.TABLE_NAME,
		       BINARY s.INDEX_NAME,
		       s.NON_UNIQUE,
		       s.SEQ_IN_INDEX,
		       BINARY COALESCE(s.COLUMN_NAME, ''),
		       s.SUB_PART,
		       COALESCE(s.COLLATION, ''),
		       COALESCE(s.INDEX_TYPE, '')
		FROM information_schema.STATISTICS s
		JOIN information_schema.TABLES t
		  ON t.TABLE_SCHEMA = s.TABLE_SCHEMA
		 AND BINARY t.TABLE_NAME = BINARY s.TABLE_NAME
		 AND t.TABLE_TYPE = 'BASE TABLE'
		WHERE s.TABLE_SCHEMA = BINARY ?`+idxFilter+`
		ORDER BY BINARY s.TABLE_NAME, BINARY s.INDEX_NAME, s.SEQ_IN_INDEX
		LIMIT ?
	`, idxArgs...)
	if err != nil {
		return snap, mapDiffTargetError(ctx, err)
	}
	type idxKey struct {
		table string
		index string
	}
	idxBuilders := make(map[idxKey]*schemadiff.IndexMeta)
	idxScanned := 0
	for idxRows.Next() {
		idxScanned++
		var (
			tblName, idxName, colName, dirCode, idxMethod string
			nonUnique, seqInIdx                           int
			subPart                                       sql.NullInt64
		)
		if sErr := idxRows.Scan(&tblName, &idxName, &nonUnique, &seqInIdx, &colName, &subPart, &dirCode, &idxMethod); sErr != nil {
			_ = idxRows.Close()
			return snap, mapDiffTargetError(ctx, sErr)
		}
		if idxScanned >= maxCatalogIndexScanRows {
			snap.Truncated = true
			snap.TruncationReason = fmt.Sprintf("index catalog exceeded %d rows", maxCatalogIndexScanRows-1)
			continue
		}
		tm, ok := tableMap[tblName]
		if !ok {
			continue
		}
		k := idxKey{table: tblName, index: idxName}
		im, exists := idxBuilders[k]
		if !exists {
			if len(tm.Indexes) >= schemadiff.MaxIndexesPerTable {
				tm.TruncatedIdxs = true
				continue
			}
			isPK := strings.EqualFold(idxName, "PRIMARY")
			tm.Indexes = append(tm.Indexes, schemadiff.IndexMeta{
				Name:        idxName,
				Primary:     isPK,
				Unique:      nonUnique == 0,
				IndexMethod: strings.ToLower(strings.TrimSpace(idxMethod)),
				Valid:       true,
			})
			im = &tm.Indexes[len(tm.Indexes)-1]
			idxBuilders[k] = im
		}
		var spPtr *int
		if subPart.Valid && subPart.Int64 > 0 {
			v := int(subPart.Int64)
			spPtr = &v
		}
		dir := ""
		if strings.EqualFold(strings.TrimSpace(dirCode), "D") {
			dir = "DESC"
		}
		expr := ""
		if colName == "" {
			expr = "expression"
		}
		im.Columns = append(im.Columns, schemadiff.IndexColumnMeta{
			ColumnName:   colName,
			Expression:   expr,
			SubPart:      spPtr,
			Direction:    dir,
			OrdinalInKey: seqInIdx,
		})
	}
	if rErr := idxRows.Err(); rErr != nil {
		_ = idxRows.Close()
		return snap, mapDiffTargetError(ctx, rErr)
	}
	_ = idxRows.Close()

	snap.Tables = make([]schemadiff.TableMeta, 0, len(tableOrder))
	for _, name := range tableOrder {
		snap.Tables = append(snap.Tables, *tableMap[name])
	}
	return snap, nil
}

func isMySQLGeneratedExtra(lowerExtra string) bool {
	return strings.Contains(lowerExtra, "virtual generated") ||
		strings.Contains(lowerExtra, "stored generated") ||
		strings.Contains(lowerExtra, "persistent generated")
}

func isMySQLTemporalDataType(dataType string) bool {
	switch strings.ToLower(strings.TrimSpace(dataType)) {
	case "timestamp", "datetime":
		return true
	default:
		return false
	}
}

func normalizeMySQLDefaultExpr(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if strings.EqualFold(trimmed, "current_timestamp()") || strings.EqualFold(trimmed, "current_timestamp") {
		return "CURRENT_TIMESTAMP"
	}
	return trimmed
}

func decodeMariaDBQuotedDefault(raw string) (string, bool) {
	if len(raw) < 2 || raw[0] != '\'' || raw[len(raw)-1] != '\'' {
		return "", false
	}
	inner := raw[1 : len(raw)-1]
	var b strings.Builder
	b.Grow(len(inner))
	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		if ch == '\'' {
			if i+1 < len(inner) && inner[i+1] == '\'' {
				b.WriteByte('\'')
				i++
				continue
			}
			return "", false
		}
		if ch == '\\' {
			if i+1 >= len(inner) {
				return "", false
			}
			i++
			switch inner[i] {
			case '\\':
				b.WriteByte('\\')
			case '\'':
				b.WriteByte('\'')
			case '"':
				b.WriteByte('"')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '0':
				b.WriteByte(0)
			case 'b':
				b.WriteByte('\b')
			default:
				// MariaDB preserves literal unknown escape char in string contexts.
				b.WriteByte(inner[i])
			}
			continue
		}
		b.WriteByte(ch)
	}
	return b.String(), true
}

func isCleanMySQLNumericDefault(raw string) bool {
	s := strings.TrimSpace(raw)
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	dotSeen := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '-' && i == 0 && len(s) > 1 {
			continue
		}
		if c == '.' && !dotSeen && i > 0 && i < len(s)-1 {
			dotSeen = true
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func classifyMySQLDefault(def sql.NullString, dataType, lowerExtra string, nullable, isMariaDB bool) (string, string) {
	if !def.Valid {
		if nullable {
			return schemadiff.DefaultNull, ""
		}
		return schemadiff.DefaultNone, ""
	}
	if isMariaDB {
		raw := def.String
		trimmed := strings.TrimSpace(raw)
		// MariaDB 10.2+ returns unquoted textual "NULL" in COLUMN_DEFAULT for SQL NULL
		// defaults while quoting real string literals as "'NULL'" or "'open'".
		if strings.EqualFold(trimmed, "NULL") {
			return schemadiff.DefaultNull, ""
		}
		if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
			if decoded, ok := decodeMariaDBQuotedDefault(raw); ok {
				return schemadiff.DefaultLiteral, decoded
			}
			// Ambiguous or malformed quoting stays preview-only via DefaultExpression.
			return schemadiff.DefaultExpression, trimmed
		}
		if isCleanMySQLNumericDefault(trimmed) {
			return schemadiff.DefaultLiteral, trimmed
		}
		return schemadiff.DefaultExpression, normalizeMySQLDefaultExpr(trimmed)
	}
	if strings.Contains(lowerExtra, "default_generated") {
		return schemadiff.DefaultExpression, normalizeMySQLDefaultExpr(def.String)
	}
	if isMySQLTemporalDataType(dataType) {
		upper := strings.ToUpper(strings.TrimSpace(def.String))
		if strings.HasPrefix(upper, "CURRENT_TIMESTAMP") {
			return schemadiff.DefaultExpression, normalizeMySQLDefaultExpr(def.String)
		}
	}
	return schemadiff.DefaultLiteral, def.String
}

func (s *SchemaDiffService) readPGSnapshot(
	ctx context.Context,
	bound BoundTargetAccess,
	ep schemadiff.Endpoint,
	tableNames []string,
) (schemadiff.Snapshot, error) {
	snap := schemadiff.Snapshot{
		Endpoint:    ep,
		CollectedAt: s.clock.Now().UTC(),
	}
	err := withPGSchemaPooled(ctx, s.poolCache, bound.pgConfig, ep.Database, func(txCtx context.Context, tx pgx.Tx) error {
		var nsOID uint32
		if err := tx.QueryRow(txCtx, `SELECT oid FROM pg_catalog.pg_namespace WHERE nspname = $1 LIMIT 1`, ep.Schema).Scan(&nsOID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("%w: schema %q not found in PostgreSQL database %q", ErrSchemaNotFound, ep.Schema, ep.Database)
			}
			return err
		}

		var (
			tblRows pgx.Rows
			err     error
		)
		if len(tableNames) > 0 {
			tblRows, err = tx.Query(txCtx, `
				SELECT c.oid,
				       c.relname::text COLLATE "C",
				       LEFT(COALESCE(pg_catalog.obj_description(c.oid, 'pg_class'), ''), 2049)
				FROM pg_catalog.pg_class c
				WHERE c.relnamespace = $1
				  AND c.relkind IN ('r', 'p')
				  AND c.relispartition = false
				  AND c.relname::text = ANY($2::text[])
				ORDER BY c.relname::text COLLATE "C"
				LIMIT $3
			`, nsOID, tableNames, schemadiff.MaxTablesPerSide+1)
		} else {
			tblRows, err = tx.Query(txCtx, `
				SELECT c.oid,
				       c.relname::text COLLATE "C",
				       LEFT(COALESCE(pg_catalog.obj_description(c.oid, 'pg_class'), ''), 2049)
				FROM pg_catalog.pg_class c
				WHERE c.relnamespace = $1
				  AND c.relkind IN ('r', 'p')
				  AND c.relispartition = false
				ORDER BY c.relname::text COLLATE "C"
				LIMIT $2
			`, nsOID, schemadiff.MaxTablesPerSide+1)
		}
		if err != nil {
			return err
		}
		tableByOID := make(map[uint32]*schemadiff.TableMeta)
		var oidOrder []uint32
		for tblRows.Next() {
			var oid uint32
			var name, comment string
			if sErr := tblRows.Scan(&oid, &name, &comment); sErr != nil {
				tblRows.Close()
				return sErr
			}
			if len(oidOrder) >= schemadiff.MaxTablesPerSide {
				snap.Truncated = true
				snap.TruncationReason = fmt.Sprintf("table count exceeded %d", schemadiff.MaxTablesPerSide)
				continue
			}
			tableByOID[oid] = &schemadiff.TableMeta{
				Name:          name,
				StorageEngine: "permanent",
				TableComment:  comment,
				Columns:       []schemadiff.ColumnMeta{},
				Indexes:       []schemadiff.IndexMeta{},
			}
			oidOrder = append(oidOrder, oid)
		}
		if rErr := tblRows.Err(); rErr != nil {
			tblRows.Close()
			return rErr
		}
		tblRows.Close()

		if len(oidOrder) == 0 {
			return nil
		}

		var colRows pgx.Rows
		if len(tableNames) > 0 {
			colRows, err = tx.Query(txCtx, `
				SELECT a.attrelid,
				       a.attname::text,
				       a.attnum::int,
				       pg_catalog.format_type(a.atttypid, a.atttypmod),
				       NOT (a.attnotnull OR (t.typtype = 'd'::"char" AND t.typnotnull)),
				       a.attidentity::text,
				       a.attgenerated::text,
				       pg_catalog.pg_get_expr(d.adbin, d.adrelid),
				       LEFT(COALESCE(pg_catalog.col_description(a.attrelid, a.attnum), ''), 1025)
				FROM pg_catalog.pg_attribute a
				JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
				JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
				LEFT JOIN pg_catalog.pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
				WHERE c.relnamespace = $1
				  AND c.relkind IN ('r', 'p')
				  AND c.relispartition = false
				  AND c.relname::text = ANY($2::text[])
				  AND a.attnum > 0
				  AND NOT a.attisdropped
				ORDER BY a.attrelid, a.attnum
				LIMIT $3
			`, nsOID, tableNames, maxCatalogColumnScanRows)
		} else {
			colRows, err = tx.Query(txCtx, `
				SELECT a.attrelid,
				       a.attname::text,
				       a.attnum::int,
				       pg_catalog.format_type(a.atttypid, a.atttypmod),
				       NOT (a.attnotnull OR (t.typtype = 'd'::"char" AND t.typnotnull)),
				       a.attidentity::text,
				       a.attgenerated::text,
				       pg_catalog.pg_get_expr(d.adbin, d.adrelid),
				       LEFT(COALESCE(pg_catalog.col_description(a.attrelid, a.attnum), ''), 1025)
				FROM pg_catalog.pg_attribute a
				JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
				JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
				LEFT JOIN pg_catalog.pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
				WHERE c.relnamespace = $1
				  AND c.relkind IN ('r', 'p')
				  AND c.relispartition = false
				  AND a.attnum > 0
				  AND NOT a.attisdropped
				ORDER BY a.attrelid, a.attnum
				LIMIT $2
			`, nsOID, maxCatalogColumnScanRows)
		}
		if err != nil {
			return err
		}
		scannedCols := 0
		for colRows.Next() {
			scannedCols++
			var (
				relOID                         uint32
				colName, fmtType, ident, genCh string
				comment                        string
				ord                            int
				nullable                       bool
				defExpr                        *string
			)
			if sErr := colRows.Scan(&relOID, &colName, &ord, &fmtType, &nullable, &ident, &genCh, &defExpr, &comment); sErr != nil {
				colRows.Close()
				return sErr
			}
			if scannedCols >= maxCatalogColumnScanRows {
				snap.Truncated = true
				snap.TruncationReason = fmt.Sprintf("column catalog exceeded %d rows", maxCatalogColumnScanRows-1)
				continue
			}
			tm, ok := tableByOID[relOID]
			if !ok {
				continue
			}
			if len(tm.Columns) >= schemadiff.MaxColumnsPerTable {
				tm.TruncatedCols = true
				continue
			}
			defKind, defVal := classifyPGDefault(defExpr, genCh)
			var genExpr string
			if strings.TrimSpace(genCh) != "" && defExpr != nil {
				genExpr = *defExpr
			}
			tm.Columns = append(tm.Columns, schemadiff.ColumnMeta{
				Name:            colName,
				OrdinalPosition: len(tm.Columns) + 1,
				DataType:        fmtType,
				ColumnType:      fmtType,
				Nullable:        nullable,
				DefaultKind:     defKind,
				DefaultValue:    defVal,
				AutoIncrement:   pgAutoIncrement(ident, valueOrEmpty(defExpr)),
				GeneratedExpr:   genExpr,
				Identity:        ident,
				Comment:         comment,
			})
		}
		if rErr := colRows.Err(); rErr != nil {
			colRows.Close()
			return rErr
		}
		colRows.Close()

		var idxRows pgx.Rows
		if len(tableNames) > 0 {
			idxRows, err = tx.Query(txCtx, `
				SELECT ix.indrelid,
				       ic.relname::text,
				       ix.indisprimary,
				       ix.indisunique,
				       ix.indisvalid,
				       am.amname::text,
				       ix.indnkeyatts::int,
				       cols.ord,
				       cols.attname,
				       cols.keydef,
				       COALESCE(pg_catalog.pg_get_expr(ix.indpred, ix.indrelid), '')
				FROM pg_catalog.pg_index ix
				JOIN pg_catalog.pg_class tbl ON tbl.oid = ix.indrelid
				JOIN pg_catalog.pg_class ic ON ic.oid = ix.indexrelid
				JOIN pg_catalog.pg_am am ON am.oid = ic.relam
				JOIN LATERAL (
					SELECT k.ord::int AS ord,
					       COALESCE(a.attname::text, '') AS attname,
					       pg_catalog.pg_get_indexdef(ix.indexrelid, k.ord::int, true) AS keydef
					FROM unnest(ix.indkey::smallint[]) WITH ORDINALITY AS k(attnum, ord)
					LEFT JOIN pg_catalog.pg_attribute a
					  ON a.attrelid = ix.indrelid AND a.attnum = k.attnum AND k.attnum > 0
				) cols ON true
				WHERE tbl.relnamespace = $1
				  AND tbl.relkind IN ('r', 'p')
				  AND tbl.relispartition = false
				  AND tbl.relname::text = ANY($2::text[])
				ORDER BY ix.indrelid, ic.relname::text, cols.ord
				LIMIT $3
			`, nsOID, tableNames, maxCatalogIndexScanRows)
		} else {
			idxRows, err = tx.Query(txCtx, `
				SELECT ix.indrelid,
				       ic.relname::text,
				       ix.indisprimary,
				       ix.indisunique,
				       ix.indisvalid,
				       am.amname::text,
				       ix.indnkeyatts::int,
				       cols.ord,
				       cols.attname,
				       cols.keydef,
				       COALESCE(pg_catalog.pg_get_expr(ix.indpred, ix.indrelid), '')
				FROM pg_catalog.pg_index ix
				JOIN pg_catalog.pg_class tbl ON tbl.oid = ix.indrelid
				JOIN pg_catalog.pg_class ic ON ic.oid = ix.indexrelid
				JOIN pg_catalog.pg_am am ON am.oid = ic.relam
				JOIN LATERAL (
					SELECT k.ord::int AS ord,
					       COALESCE(a.attname::text, '') AS attname,
					       pg_catalog.pg_get_indexdef(ix.indexrelid, k.ord::int, true) AS keydef
					FROM unnest(ix.indkey::smallint[]) WITH ORDINALITY AS k(attnum, ord)
					LEFT JOIN pg_catalog.pg_attribute a
					  ON a.attrelid = ix.indrelid AND a.attnum = k.attnum AND k.attnum > 0
				) cols ON true
				WHERE tbl.relnamespace = $1
				  AND tbl.relkind IN ('r', 'p')
				  AND tbl.relispartition = false
				ORDER BY ix.indrelid, ic.relname::text, cols.ord
				LIMIT $2
			`, nsOID, maxCatalogIndexScanRows)
		}
		if err != nil {
			return err
		}
		type pgIdxKey struct {
			relOID uint32
			name   string
		}
		pgIdxBuilders := make(map[pgIdxKey]*schemadiff.IndexMeta)
		scannedIdx := 0
		for idxRows.Next() {
			scannedIdx++
			var (
				relOID                             uint32
				idxName, amName, attName, kd, pred string
				isPK, isUnique, isValid            bool
				nKeyAtts, ord                      int
			)
			if sErr := idxRows.Scan(&relOID, &idxName, &isPK, &isUnique, &isValid, &amName, &nKeyAtts, &ord, &attName, &kd, &pred); sErr != nil {
				idxRows.Close()
				return sErr
			}
			if scannedIdx >= maxCatalogIndexScanRows {
				snap.Truncated = true
				snap.TruncationReason = fmt.Sprintf("index catalog exceeded %d rows", maxCatalogIndexScanRows-1)
				continue
			}
			tm, ok := tableByOID[relOID]
			if !ok {
				continue
			}
			k := pgIdxKey{relOID: relOID, name: idxName}
			im, exists := pgIdxBuilders[k]
			if !exists {
				if len(tm.Indexes) >= schemadiff.MaxIndexesPerTable {
					tm.TruncatedIdxs = true
					continue
				}
				tm.Indexes = append(tm.Indexes, schemadiff.IndexMeta{
					Name:        idxName,
					Primary:     isPK,
					Unique:      isUnique,
					IndexMethod: amName,
					Predicate:   pred,
					Valid:       isValid,
				})
				im = &tm.Indexes[len(tm.Indexes)-1]
				pgIdxBuilders[k] = im
			}
			if ord > nKeyAtts {
				if attName != "" {
					im.IncludedColumns = append(im.IncludedColumns, attName)
				}
				continue
			}
			expr := ""
			if attName == "" {
				expr = strings.TrimSpace(kd)
			}
			dir := ""
			if strings.HasSuffix(strings.ToUpper(strings.TrimSpace(kd)), " DESC") {
				dir = "DESC"
			}
			im.Columns = append(im.Columns, schemadiff.IndexColumnMeta{
				ColumnName:   attName,
				Expression:   expr,
				Direction:    dir,
				OrdinalInKey: ord,
			})
		}
		if rErr := idxRows.Err(); rErr != nil {
			idxRows.Close()
			return rErr
		}
		idxRows.Close()

		snap.Tables = make([]schemadiff.TableMeta, 0, len(oidOrder))
		for _, oid := range oidOrder {
			snap.Tables = append(snap.Tables, *tableByOID[oid])
		}
		slices.SortFunc(snap.Tables, func(a, b schemadiff.TableMeta) int {
			return strings.Compare(a.Name, b.Name)
		})
		return nil
	})
	if err != nil {
		return snap, err
	}
	return snap, nil
}

func classifyPGDefault(defExpr *string, genCh string) (string, string) {
	if strings.TrimSpace(genCh) != "" || defExpr == nil {
		return schemadiff.DefaultNone, ""
	}
	raw := strings.TrimSpace(*defExpr)
	if raw == "" {
		return schemadiff.DefaultNone, ""
	}
	if strings.HasPrefix(strings.ToUpper(raw), "NULL::") || strings.EqualFold(raw, "NULL") {
		return schemadiff.DefaultNull, ""
	}
	// Strip PostgreSQL explicit constant type casts such as 'pending'::character varying or 0::bigint.
	if stripped, ok := stripPGStringLiteralDefault(raw); ok {
		return schemadiff.DefaultLiteral, stripped
	}
	if isCleanPGNumericDefault(raw) {
		return schemadiff.DefaultLiteral, raw
	}
	return schemadiff.DefaultExpression, raw
}

func stripPGStringLiteralDefault(raw string) (string, bool) {
	if !strings.HasPrefix(raw, "'") {
		return "", false
	}
	var b strings.Builder
	for i := 1; i < len(raw); i++ {
		if raw[i] == '\'' {
			if i+1 < len(raw) && raw[i+1] == '\'' {
				b.WriteByte('\'')
				i++
				continue
			}
			rest := strings.TrimSpace(raw[i+1:])
			if rest == "" || strings.HasPrefix(rest, "::") {
				return b.String(), true
			}
			return "", false
		}
		b.WriteByte(raw[i])
	}
	return "", false
}

func isCleanPGNumericDefault(raw string) bool {
	if len(raw) == 0 || len(raw) > 64 {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c < '0' || c > '9') && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func valueOrEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func mapDiffTargetError(ctx context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
		return ErrSchemaTimeout
	}
	return fmt.Errorf("%w: %v", ErrSchemaBackendError, err)
}
