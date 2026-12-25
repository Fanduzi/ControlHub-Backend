package sqlexec

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

type mysqlSafetyQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

type pgSafetyQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// TestCredential verifies live connectivity to the CMDB-pinned target database
// using a dedicated single-use connection and returns sanitized server identity.
func TestCredential(ctx context.Context, engine, rawDSN, sampleDB string, policy DSNPolicy, pin TargetPin) (CredentialProbeResult, error) {
	probeCtx, cancel := context.WithTimeout(ctx, clampDuration(policy.ConnectTimeout, defaultDriverTimeout))
	defer cancel()

	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBExecEngineMySQL, model.DBExecEngineTiDB:
		db, err := openDedicatedMySQLDB(probeCtx, rawDSN, sampleDB, policy, &pin, defaultDriverTimeout)
		if err != nil {
			return CredentialProbeResult{}, err
		}
		defer db.Close()

		var ver string
		if err := db.QueryRowContext(probeCtx, `SELECT VERSION()`).Scan(&ver); err != nil {
			return CredentialProbeResult{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
		}
		var verComment sql.NullString
		_ = db.QueryRowContext(probeCtx, `SELECT @@version_comment`).Scan(&verComment)
		ident := ParseServerIdentity(engine, ver, verComment.String)
		return CredentialProbeResult{
			Engine:        strings.ToLower(strings.TrimSpace(engine)),
			ServerFlavor:  ident.Flavor,
			EngineVersion: ident.RawVersion,
		}, nil

	case model.DBExecEnginePostgreSQL:
		conn, err := openDedicatedPGConn(probeCtx, rawDSN, sampleDB, policy, &pin, defaultDriverTimeout)
		if err != nil {
			return CredentialProbeResult{}, err
		}
		defer conn.Close(context.Background())

		var ver string
		if err := conn.QueryRow(probeCtx, `SHOW server_version`).Scan(&ver); err != nil {
			return CredentialProbeResult{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
		}
		return CredentialProbeResult{
			Engine:        model.DBExecEnginePostgreSQL,
			ServerFlavor:  "postgresql",
			EngineVersion: sanitizeBoundedText(ver, 128),
		}, nil

	default:
		return CredentialProbeResult{}, ErrUnsupportedEngine
	}
}

// InspectTableSafety performs a short read-only metadata probe against the live
// target database to verify table existence, transactional storage engine,
// single integer PK, column existence & generated-column flags, zero triggers,
// and zero inbound FK ON DELETE/UPDATE CASCADE children.
func InspectTableSafety(
	ctx context.Context,
	engine, rawDSN, databaseName, schemaName, tableName string,
	policy DSNPolicy,
	pin TargetPin,
) (TableSafetyMetadata, error) {
	probeCtx, cancel := context.WithTimeout(ctx, clampDuration(policy.ConnectTimeout, defaultDriverTimeout))
	defer cancel()

	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBExecEngineMySQL, model.DBExecEngineTiDB:
		return inspectMySQLTableSafety(probeCtx, engine, rawDSN, databaseName, tableName, policy, pin)
	case model.DBExecEnginePostgreSQL:
		return inspectPGTableSafety(probeCtx, rawDSN, databaseName, schemaName, tableName, policy, pin)
	default:
		return TableSafetyMetadata{}, ErrUnsupportedEngine
	}
}

// InspectMySQLGhostSafety performs a dedicated read-only target inspection for
// gh-ost pre-execution verification (identical checks to compile-time gating).
func InspectMySQLGhostSafety(
	ctx context.Context,
	rawDSN, databaseName, tableName string,
	policy DSNPolicy,
	pin TargetPin,
) (TableSafetyMetadata, error) {
	probeCtx, cancel := context.WithTimeout(ctx, clampDuration(policy.ConnectTimeout, defaultDriverTimeout))
	defer cancel()
	meta, err := inspectMySQLTableSafety(probeCtx, model.DBExecEngineMySQL, rawDSN, databaseName, tableName, policy, pin)
	if err != nil {
		return TableSafetyMetadata{}, err
	}
	if meta.WsrepProbeError != "" {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrPlanRejected, meta.WsrepProbeError)
	}
	if meta.ReadOnlyProbeError != "" {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrPlanRejected, meta.ReadOnlyProbeError)
	}
	if meta.ReplicaStatusProbeError != "" {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrPlanRejected, meta.ReplicaStatusProbeError)
	}
	return meta, nil
}

// InspectPGRepackSafety performs a dedicated read-only PostgreSQL target
// inspection for pg_repack pre-execution verification (identical checks to
// compile-time gating: primary check, pg_repack extension, table PK/NOT NULL UNIQUE).
func InspectPGRepackSafety(
	ctx context.Context,
	rawDSN, databaseName, schemaName, tableName string,
	policy DSNPolicy,
	pin TargetPin,
) (TableSafetyMetadata, error) {
	probeCtx, cancel := context.WithTimeout(ctx, clampDuration(policy.ConnectTimeout, defaultDriverTimeout))
	defer cancel()
	meta, err := inspectPGTableSafety(probeCtx, rawDSN, databaseName, schemaName, tableName, policy, pin)
	if err != nil {
		return TableSafetyMetadata{}, err
	}
	if meta.PGRecoveryProbeError != "" {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrPlanRejected, meta.PGRecoveryProbeError)
	}
	return meta, nil
}

func inspectMySQLTableSafety(
	ctx context.Context,
	engine, rawDSN, databaseName, tableName string,
	policy DSNPolicy,
	pin TargetPin,
) (TableSafetyMetadata, error) {
	db, err := openDedicatedMySQLDB(ctx, rawDSN, databaseName, policy, &pin, defaultDriverTimeout)
	if err != nil {
		return TableSafetyMetadata{}, err
	}
	defer db.Close()

	return inspectMySQLTableSafetyOn(ctx, db, engine, databaseName, tableName)
}

func inspectMySQLTableSafetyOn(
	ctx context.Context,
	q mysqlSafetyQuerier,
	engine, databaseName, tableName string,
) (TableSafetyMetadata, error) {
	meta := TableSafetyMetadata{
		Engine:       strings.ToLower(strings.TrimSpace(engine)),
		DatabaseName: databaseName,
		TableName:    tableName,
		Columns:      make(map[string]ColumnMeta),
	}

	var ver string
	if err := q.QueryRowContext(ctx, `SELECT VERSION()`).Scan(&ver); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	var verComment sql.NullString
	_ = q.QueryRowContext(ctx, `SELECT @@version_comment`).Scan(&verComment)
	ident := ParseServerIdentity(engine, ver, verComment.String)
	meta.ServerFlavor = ident.Flavor
	meta.EngineVersion = ident.RawVersion
	meta.VersionComment = ident.RawComment

	// 1. Table existence, type, and storage engine.
	var tblType sql.NullString
	var storageEng sql.NullString
	var exactName string
	err := q.QueryRowContext(ctx, `
		SELECT TABLE_NAME, TABLE_TYPE, ENGINE
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
	`, databaseName, tableName).Scan(&exactName, &tblType, &storageEng)
	if err != nil {
		if err == sql.ErrNoRows {
			return meta, nil
		}
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	meta.Exists = true
	meta.TableName = exactName
	meta.IsBaseTable = strings.EqualFold(tblType.String, "BASE TABLE")
	meta.StorageEngine = storageEng.String

	// 2. Columns, nullability, defaults, full type dimensions & true generated-column flags.
	colRows, err := q.QueryContext(ctx, `
		SELECT COLUMN_NAME, DATA_TYPE, COLUMN_TYPE, EXTRA, COALESCE(GENERATION_EXPRESSION, ''),
		       IS_NULLABLE, COLUMN_DEFAULT,
		       CHARACTER_MAXIMUM_LENGTH, CHARACTER_OCTET_LENGTH,
		       NUMERIC_PRECISION, NUMERIC_SCALE, DATETIME_PRECISION,
		       COALESCE(CHARACTER_SET_NAME, '')
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
		ORDER BY ORDINAL_POSITION ASC
	`, databaseName, meta.TableName)
	if err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	defer colRows.Close()

	colTypes := make(map[string]string)
	for colRows.Next() {
		var (
			name, dataType, colType, extra, genExpr, isNullable, charset string
			colDefault                                                   sql.NullString
			charMaxLen, octetMaxLen, numPrec, numScale, dtPrec           sql.NullInt64
		)
		if sErr := colRows.Scan(
			&name, &dataType, &colType, &extra, &genExpr,
			&isNullable, &colDefault,
			&charMaxLen, &octetMaxLen,
			&numPrec, &numScale, &dtPrec,
			&charset,
		); sErr != nil {
			return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(sErr))
		}
		isGen := isMySQLTrueGeneratedColumn(extra, genExpr)
		hasDef := colDefault.Valid || strings.Contains(strings.ToUpper(extra), "AUTO_INCREMENT") || strings.Contains(strings.ToUpper(extra), "DEFAULT_GENERATED")
		lowerColType := strings.ToLower(strings.TrimSpace(colType))
		meta.Columns[name] = ColumnMeta{
			Name:              name,
			DataType:          strings.ToLower(strings.TrimSpace(dataType)),
			ColumnType:        lowerColType,
			GenerationExpr:    strings.TrimSpace(genExpr),
			Generated:         isGen,
			Nullable:          strings.EqualFold(strings.TrimSpace(isNullable), "YES"),
			HasDefault:        hasDef,
			CharMaxLength:     nullInt64ToPtr(charMaxLen),
			OctetMaxLength:    nullInt64ToPtr(octetMaxLen),
			NumericPrecision:  nullInt64ToPtr(numPrec),
			NumericScale:      nullInt64ToPtr(numScale),
			DatetimePrecision: nullInt64ToPtr(dtPrec),
			Unsigned:          strings.Contains(lowerColType, "unsigned"),
			CharacterSetName:  strings.ToLower(strings.TrimSpace(charset)),
		}
		meta.ColumnOrder = append(meta.ColumnOrder, name)
		colTypes[strings.ToLower(name)] = lowerColType
	}
	if err := colRows.Err(); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}

	// 3. Primary key columns.
	pkRows, err := q.QueryContext(ctx, `
		SELECT COLUMN_NAME
		FROM information_schema.KEY_COLUMN_USAGE
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND CONSTRAINT_NAME = 'PRIMARY'
		ORDER BY ORDINAL_POSITION ASC
	`, databaseName, meta.TableName)
	if err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	defer pkRows.Close()

	for pkRows.Next() {
		var pkCol string
		if sErr := pkRows.Scan(&pkCol); sErr != nil {
			return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(sErr))
		}
		meta.PrimaryKeyColumns = append(meta.PrimaryKeyColumns, pkCol)
	}
	if err := pkRows.Err(); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	if len(meta.PrimaryKeyColumns) == 1 {
		pkName := meta.PrimaryKeyColumns[0]
		if cm, ok := meta.Columns[pkName]; ok {
			meta.PrimaryKeySQLType = cm.DataType
			if isMySQLIntegerType(cm.DataType) {
				if strings.Contains(colTypes[strings.ToLower(pkName)], "unsigned") {
					meta.PrimaryKeyDataType = "uint64"
				} else {
					meta.PrimaryKeyDataType = "int64"
				}
			}
		}
	}

	// 4. Triggers on table.
	if err := q.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM information_schema.TRIGGERS
		WHERE EVENT_OBJECT_SCHEMA = ? AND EVENT_OBJECT_TABLE = ?
	`, databaseName, meta.TableName).Scan(&meta.TriggerCount); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}

	// 5. Inbound FK children with mutating referential actions (CASCADE, SET NULL, SET DEFAULT).
	if err := q.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM information_schema.REFERENTIAL_CONSTRAINTS
		WHERE UNIQUE_CONSTRAINT_SCHEMA = ? AND REFERENCED_TABLE_NAME = ?
		  AND (
		      UPPER(DELETE_RULE) IN ('CASCADE', 'SET NULL', 'SET DEFAULT')
		      OR UPPER(UPDATE_RULE) IN ('CASCADE', 'SET NULL', 'SET DEFAULT')
		  )
	`, databaseName, meta.TableName).Scan(&meta.CascadeChildFKCount); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}

	// 5b. Total inbound and outbound foreign keys (both directions required to be 0 for mysql_ghost).
	if err := q.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM information_schema.REFERENTIAL_CONSTRAINTS
		WHERE UNIQUE_CONSTRAINT_SCHEMA = ? AND REFERENCED_TABLE_NAME = ?
	`, databaseName, meta.TableName).Scan(&meta.InboundFKCount); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	if err := q.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM information_schema.REFERENTIAL_CONSTRAINTS
		WHERE CONSTRAINT_SCHEMA = ? AND TABLE_NAME = ?
	`, databaseName, meta.TableName).Scan(&meta.OutboundFKCount); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}

	// 5c. Verified non-null, non-prefix PRIMARY and UNIQUE indexes (shared key requirement for mysql_ghost).
	meta.NonNullUniqueKeys = inspectMySQLNonNullUniqueKeys(ctx, q, databaseName, meta.TableName)

	// 5d. Best-effort binlog settings, Galera/PXC wsrep_on, and replica topology probes.
	if !ident.IsTiDB {
		inspectMySQLGhostServerFlags(ctx, q, ident, &meta)
	}

	// 6. MySQL/Percona 8.0.29+ / 8.4+ InnoDB INSTANT row version counter.
	// Strictly gated off MariaDB, TiDB, and MySQL 5.7 where this column does not exist.
	// If unreadable or NULL on >= 8.0.29, leave InnoDBTotalRowVers nil and record
	// InnoDBTotalRowVersErr so mysql_instant fails closed while non-INSTANT modes remain unaffected.
	if ident.SupportsInnoDBRowVersionCounter() && strings.EqualFold(meta.StorageEngine, "InnoDB") {
		var totalRowVers sql.NullInt64
		innodbName := databaseName + "/" + meta.TableName
		rvErr := q.QueryRowContext(ctx, `
			SELECT TOTAL_ROW_VERSIONS
			FROM information_schema.INNODB_TABLES
			WHERE NAME = ?
		`, innodbName).Scan(&totalRowVers)
		if rvErr != nil {
			meta.InnoDBTotalRowVersErr = sanitizeDriverError(rvErr)
		} else if !totalRowVers.Valid {
			meta.InnoDBTotalRowVersErr = "TOTAL_ROW_VERSIONS returned NULL"
		} else {
			v := totalRowVers.Int64
			meta.InnoDBTotalRowVers = &v
		}
	}

	return meta, nil
}

func inspectMySQLNonNullUniqueKeys(ctx context.Context, q mysqlSafetyQuerier, databaseName, tableName string) []UniqueKeyMeta {
	rows, err := q.QueryContext(ctx, `
		SELECT s.INDEX_NAME, s.COLUMN_NAME, c.IS_NULLABLE, COALESCE(s.SUB_PART, 0)
		FROM information_schema.STATISTICS s
		JOIN information_schema.COLUMNS c
		  ON c.TABLE_SCHEMA = s.TABLE_SCHEMA
		 AND c.TABLE_NAME = s.TABLE_NAME
		 AND c.COLUMN_NAME = s.COLUMN_NAME
		WHERE s.TABLE_SCHEMA = ? AND s.TABLE_NAME = ? AND s.NON_UNIQUE = 0
		ORDER BY s.INDEX_NAME ASC, s.SEQ_IN_INDEX ASC
	`, databaseName, tableName)
	if err != nil {
		return nil
	}
	defer rows.Close()

	type acc struct {
		name  string
		cols  []string
		valid bool
	}
	var order []string
	byName := make(map[string]*acc)
	for rows.Next() {
		var idxName, colName, isNullable string
		var subPart int
		if sErr := rows.Scan(&idxName, &colName, &isNullable, &subPart); sErr != nil {
			return nil
		}
		entry, ok := byName[idxName]
		if !ok {
			entry = &acc{name: idxName, valid: true}
			byName[idxName] = entry
			order = append(order, idxName)
		}
		if strings.EqualFold(strings.TrimSpace(isNullable), "YES") || subPart > 0 {
			entry.valid = false
		}
		entry.cols = append(entry.cols, colName)
	}
	if rows.Err() != nil {
		return nil
	}
	out := make([]UniqueKeyMeta, 0, len(order))
	for _, idxName := range order {
		entry := byName[idxName]
		if entry != nil && entry.valid && len(entry.cols) > 0 {
			out = append(out, UniqueKeyMeta{
				Name:    entry.name,
				Columns: entry.cols,
			})
		}
	}
	return out
}

func inspectMySQLGhostServerFlags(ctx context.Context, q mysqlSafetyQuerier, ident ServerIdentity, meta *TableSafetyMetadata) {
	var logBin, bf, bri sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT @@global.log_bin, @@global.binlog_format, @@global.binlog_row_image`).Scan(&logBin, &bf, &bri); err == nil {
		lb := strings.ToUpper(strings.TrimSpace(logBin.String))
		meta.LogBin = lb == "1" || lb == "ON" || lb == "TRUE"
		meta.BinlogFormat = strings.ToUpper(strings.TrimSpace(bf.String))
		meta.BinlogRowImage = strings.ToUpper(strings.TrimSpace(bri.String))
	}

	// P1 #13: Fail closed on wsrep_on probe errors; treat ONLY empty result (no wsrep_on variable) as non-Galera.
	wsrepRows, wsrepErr := q.QueryContext(ctx, `SHOW VARIABLES LIKE 'wsrep_on'`)
	if wsrepErr != nil {
		meta.WsrepProbeError = "failed to query wsrep_on variable"
	} else {
		var varName, varVal sql.NullString
		if wsrepRows.Next() {
			if scanErr := wsrepRows.Scan(&varName, &varVal); scanErr != nil {
				meta.WsrepProbeError = "failed to scan wsrep_on variable"
			} else {
				v := strings.ToUpper(strings.TrimSpace(varVal.String))
				if v == "1" {
					v = "ON"
				}
				meta.WsrepOn = v
			}
		}
		if rErr := wsrepRows.Err(); rErr != nil && meta.WsrepProbeError == "" {
			meta.WsrepProbeError = "failed to read wsrep_on variable"
		}
		_ = wsrepRows.Close()
	}

	// P0 #2: Verify writable primary posture (read_only=0, super_read_only=0).
	var roVal sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT @@global.read_only`).Scan(&roVal); err != nil {
		meta.ReadOnlyProbeError = "failed to verify global read_only posture"
	} else {
		v := strings.ToUpper(strings.TrimSpace(roVal.String))
		meta.ReadOnly = v == "1" || v == "ON" || v == "TRUE"
	}
	if !ident.IsMariaDB && !ident.IsTiDB && meta.ReadOnlyProbeError == "" {
		var sroVal sql.NullString
		if err := q.QueryRowContext(ctx, `SELECT @@global.super_read_only`).Scan(&sroVal); err == nil {
			v := strings.ToUpper(strings.TrimSpace(sroVal.String))
			meta.SuperReadOnly = v == "1" || v == "ON" || v == "TRUE"
		} else if ident.AtLeast(5, 7, 8) {
			meta.ReadOnlyProbeError = "failed to verify global super_read_only posture"
		}
	}

	// P0 #2: Check whether THIS approved target CI is itself a replica (fail closed if uncheckable).
	replicaStatusStmts := []string{`SHOW SLAVE STATUS`, `SHOW REPLICA STATUS`}
	if ident.UsesShowBinaryLogStatus() {
		replicaStatusStmts = []string{`SHOW REPLICA STATUS`, `SHOW SLAVE STATUS`}
	}
	replicaStatusChecked := false
	for _, stmt := range replicaStatusStmts {
		rows, qErr := q.QueryContext(ctx, stmt)
		if qErr != nil {
			continue
		}
		hasRow := rows.Next()
		rErr := rows.Err()
		_ = rows.Close()
		if rErr != nil {
			continue
		}
		replicaStatusChecked = true
		if hasRow {
			meta.IsReplica = true
		}
		break
	}
	if !replicaStatusChecked {
		if ident.IsMariaDB {
			meta.ReplicaStatusProbeError = "failed to verify replica status (MariaDB REPLICA MONITOR privilege required)"
		} else {
			meta.ReplicaStatusProbeError = "failed to verify replica status (REPLICATION CLIENT privilege required)"
		}
	}

	// P0 #2: Check connected DOWNSTREAM replicas on this primary (NEVER via SHOW REPLICA/SLAVE STATUS!).
	if !ident.IsMariaDB && !ident.IsTiDB {
		var memberCount int
		if qErr := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM performance_schema.replication_group_member_stats`).Scan(&memberCount); qErr == nil && memberCount > 1 {
			meta.HasReplica = true
			return
		}
	}
	downstreamStmts := []string{`SHOW SLAVE HOSTS`, `SHOW REPLICAS`}
	if ident.UsesShowBinaryLogStatus() {
		downstreamStmts = []string{`SHOW REPLICAS`, `SHOW SLAVE HOSTS`}
	}
	for _, stmt := range downstreamStmts {
		rows, qErr := q.QueryContext(ctx, stmt)
		if qErr != nil {
			continue
		}
		hasRow := rows.Next()
		rErr := rows.Err()
		_ = rows.Close()
		if rErr != nil {
			continue
		}
		if hasRow {
			meta.HasReplica = true
		}
		return
	}
}

func inspectPGTableSafety(
	ctx context.Context,
	rawDSN, databaseName, schemaName, tableName string,
	policy DSNPolicy,
	pin TargetPin,
) (TableSafetyMetadata, error) {
	if schemaName == "" {
		schemaName = "public"
	}
	conn, err := openDedicatedPGConn(ctx, rawDSN, databaseName, policy, &pin, defaultDriverTimeout)
	if err != nil {
		return TableSafetyMetadata{}, err
	}
	defer conn.Close(context.Background())

	return inspectPGTableSafetyOn(ctx, conn, databaseName, schemaName, tableName)
}

func inspectPGTableSafetyOn(
	ctx context.Context,
	q pgSafetyQuerier,
	databaseName, schemaName, tableName string,
) (TableSafetyMetadata, error) {
	if schemaName == "" {
		schemaName = "public"
	}
	meta := TableSafetyMetadata{
		Engine:       model.DBExecEnginePostgreSQL,
		ServerFlavor: "postgresql",
		DatabaseName: databaseName,
		SchemaName:   schemaName,
		TableName:    tableName,
		Columns:      make(map[string]ColumnMeta),
	}

	var ver string
	if err := q.QueryRow(ctx, `SHOW server_version`).Scan(&ver); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	meta.EngineVersion = sanitizeBoundedText(ver, 128)

	var inRecovery bool
	if err := q.QueryRow(ctx, `SELECT pg_catalog.pg_is_in_recovery()`).Scan(&inRecovery); err != nil {
		meta.PGRecoveryProbeError = "failed to verify PostgreSQL primary posture (pg_is_in_recovery)"
	} else {
		meta.IsReplica = inRecovery
	}

	var extVer string
	if err := q.QueryRow(ctx, `SELECT COALESCE(extversion, '') FROM pg_catalog.pg_extension WHERE extname = 'pg_repack'`).Scan(&extVer); err == nil {
		meta.PGRepackExtVersion = sanitizeBoundedText(extVer, 64)
	}

	// When tableName is empty (e.g. DROP INDEX CONCURRENTLY without explicit table),
	// return server version metadata cleanly without querying pg_class.
	if tableName == "" {
		return meta, nil
	}

	// 1. Relation OID, relkind, relpersistence.
	var (
		relOID      uint32
		exactSchema string
		relKind     string
		relPersist  string
		exactRel    string
	)
	err := q.QueryRow(ctx, `
		SELECT c.oid, n.nspname, c.relname, c.relkind::text, c.relpersistence::text
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2
	`, schemaName, tableName).Scan(&relOID, &exactSchema, &exactRel, &relKind, &relPersist)
	if err != nil {
		if strings.Contains(err.Error(), "no rows in result set") {
			return meta, nil
		}
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	meta.Exists = true
	meta.SchemaName = exactSchema
	meta.TableName = exactRel
	meta.IsBaseTable = relKind == "r"
	if relPersist == "p" {
		meta.StorageEngine = "permanent"
	} else {
		meta.StorageEngine = relPersist
	}

	// 2. Columns, nullability, defaults, full type dimensions & generated flags.
	colRows, err := q.Query(ctx, `
		SELECT a.attname, t.typname, pg_catalog.format_type(a.atttypid, a.atttypmod),
		       a.attgenerated::text, a.atttypid, a.atttypmod,
		       NOT a.attnotnull, a.atthasdef OR a.attidentity <> ''
		FROM pg_catalog.pg_attribute a
		JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
		WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum ASC
	`, relOID)
	if err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	defer colRows.Close()

	colOIDs := make(map[string]uint32)
	for colRows.Next() {
		var name, typName, formattedType, attGen string
		var typOID uint32
		var typMod int32
		var isNullable, hasDefault bool
		if sErr := colRows.Scan(&name, &typName, &formattedType, &attGen, &typOID, &typMod, &isNullable, &hasDefault); sErr != nil {
			return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(sErr))
		}
		cm := ColumnMeta{
			Name:       name,
			DataType:   strings.ToLower(strings.TrimSpace(typName)),
			ColumnType: strings.ToLower(strings.TrimSpace(formattedType)),
			Generated:  strings.TrimSpace(attGen) != "",
			Nullable:   isNullable,
			HasDefault: hasDefault,
		}
		populatePGColumnDimensions(&cm, typMod)
		meta.Columns[name] = cm
		meta.ColumnOrder = append(meta.ColumnOrder, name)
		colOIDs[name] = typOID
	}
	if err := colRows.Err(); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}

	// 3. Primary key columns.
	pkRows, err := q.Query(ctx, `
		SELECT a.attname
		FROM pg_catalog.pg_index i
		JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord) ON true
		JOIN pg_catalog.pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
		WHERE i.indrelid = $1 AND i.indisprimary
		ORDER BY k.ord ASC
	`, relOID)
	if err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	defer pkRows.Close()

	for pkRows.Next() {
		var pkCol string
		if sErr := pkRows.Scan(&pkCol); sErr != nil {
			return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(sErr))
		}
		meta.PrimaryKeyColumns = append(meta.PrimaryKeyColumns, pkCol)
	}
	if err := pkRows.Err(); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	if len(meta.PrimaryKeyColumns) == 1 {
		if cm, ok := meta.Columns[meta.PrimaryKeyColumns[0]]; ok {
			meta.PrimaryKeySQLType = cm.DataType
		}
		// PG integer OIDs: int2=21, int4=23, int8=20.
		switch colOIDs[meta.PrimaryKeyColumns[0]] {
		case 20, 21, 23:
			meta.PrimaryKeyDataType = "int64"
		}
	}

	// 4. User-defined triggers (exclude internal FK constraint triggers).
	if err := q.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM pg_catalog.pg_trigger
		WHERE tgrelid = $1 AND NOT tgisinternal
	`, relOID).Scan(&meta.TriggerCount); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}

	// 5. Inbound FK children (total + mutating referential actions CASCADE='c', SET NULL='n', SET DEFAULT='d').
	if err := q.QueryRow(ctx, `
		SELECT COUNT(*),
		       COUNT(*) FILTER (WHERE confdeltype IN ('c', 'n', 'd') OR confupdtype IN ('c', 'n', 'd'))
		FROM pg_catalog.pg_constraint
		WHERE confrelid = $1 AND contype = 'f'
	`, relOID).Scan(&meta.InboundFKCount, &meta.CascadeChildFKCount); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}

	// Best-effort replication presence probe on PostgreSQL primary.
	var pgRepCount int
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM pg_catalog.pg_stat_replication`).Scan(&pgRepCount); err == nil && pgRepCount > 0 {
		meta.HasReplica = true
	}

	// 6. Table inheritance / partitioning participation (parent or child).
	if err := q.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM pg_catalog.pg_inherits
		WHERE inhparent = $1 OR inhrelid = $1
	`, relOID).Scan(&meta.InheritanceCount); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}

	// 7. Verified PRIMARY KEY or non-partial NOT NULL UNIQUE indexes (required by pg_repack).
	meta.NonNullUniqueKeys = inspectPGNonNullUniqueKeys(ctx, q, relOID)

	return meta, nil
}

func inspectPGNonNullUniqueKeys(ctx context.Context, q pgSafetyQuerier, relOID uint32) []UniqueKeyMeta {
	rows, err := q.Query(ctx, `
		SELECT c.relname, a.attname
		FROM pg_catalog.pg_index i
		JOIN pg_catalog.pg_class c ON c.oid = i.indexrelid
		JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord) ON k.ord <= i.indnkeyatts
		JOIN pg_catalog.pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
		WHERE i.indrelid = $1
		  AND i.indisvalid
		  AND i.indisready
		  AND i.indpred IS NULL
		  AND (
		      i.indisprimary
		      OR (
		          i.indisunique
		          AND i.indnatts > 0
		          AND NOT EXISTS (
		              SELECT 1
		              FROM unnest(i.indkey) WITH ORDINALITY AS k2(attnum, ord)
		              LEFT JOIN pg_catalog.pg_attribute a2
		                ON a2.attrelid = i.indrelid AND a2.attnum = k2.attnum
		              WHERE k2.ord <= i.indnkeyatts
		                AND (k2.attnum <= 0 OR a2.attnum IS NULL OR NOT a2.attnotnull OR a2.attisdropped)
		          )
		      )
		  )
		ORDER BY i.indisprimary DESC, c.relname ASC, k.ord ASC
	`, relOID)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var order []string
	byName := make(map[string][]string)
	for rows.Next() {
		var idxName, colName string
		if sErr := rows.Scan(&idxName, &colName); sErr != nil {
			return nil
		}
		if _, exists := byName[idxName]; !exists {
			order = append(order, idxName)
		}
		byName[idxName] = append(byName[idxName], colName)
	}
	if rows.Err() != nil {
		return nil
	}
	out := make([]UniqueKeyMeta, 0, len(order))
	for _, idxName := range order {
		if cols := byName[idxName]; len(cols) > 0 {
			out = append(out, UniqueKeyMeta{
				Name:    idxName,
				Columns: cols,
			})
		}
	}
	return out
}

// verifyPreMutationTableDrift re-validates live physical table safety metadata
// inside the execution transaction right before locking/mutating any row.
func verifyPreMutationTableDrift(engine string, step model.SQLExecPlanStep, meta TableSafetyMetadata) error {
	if err := verifyTableSafety(engine, meta); err != nil {
		return err
	}
	if step.StorageEngine != "" && !strings.EqualFold(step.StorageEngine, meta.StorageEngine) {
		return fmt.Errorf("target table storage engine drifted from %q to %q", step.StorageEngine, meta.StorageEngine)
	}
	foldCols := !strings.EqualFold(engine, model.DBExecEnginePostgreSQL)
	if len(meta.PrimaryKeyColumns) != 1 ||
		(foldCols && !strings.EqualFold(meta.PrimaryKeyColumns[0], step.PKColumn)) ||
		(!foldCols && meta.PrimaryKeyColumns[0] != step.PKColumn) ||
		meta.PrimaryKeyDataType != step.PKType {
		return fmt.Errorf("target table primary key drifted from %s(%s)", step.PKColumn, step.PKType)
	}
	for _, col := range step.ModifiedColumns {
		cm, ok := lookupColumnMeta(meta.Columns, col, foldCols)
		if !ok {
			return fmt.Errorf("modified column %q no longer exists", col)
		}
		if cm.Generated {
			return fmt.Errorf("modified column %q is now a generated column", col)
		}
		if expectedType, hasType := step.ModifiedColumnTypes[col]; hasType && expectedType != "" && !strings.EqualFold(cm.DataType, expectedType) {
			return fmt.Errorf("modified column %q type drifted from %q to %q", col, expectedType, cm.DataType)
		}
	}
	return nil
}

func isMySQLTrueGeneratedColumn(extra, genExpr string) bool {
	if strings.TrimSpace(genExpr) != "" {
		return true
	}
	cleaned := strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(extra)), "DEFAULT_GENERATED", " ")
	for _, tok := range strings.Fields(cleaned) {
		switch tok {
		case "GENERATED", "VIRTUAL", "PERSISTENT":
			return true
		}
	}
	return false
}

func nullInt64ToPtr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

func populatePGColumnDimensions(cm *ColumnMeta, typMod int32) {
	if cm == nil {
		return
	}
	switch cm.DataType {
	case "varchar", "bpchar", "character", "character varying":
		if typMod >= 4 {
			v := int64(typMod - 4)
			cm.CharMaxLength = &v
		}
	case "bit", "varbit":
		if typMod >= 0 {
			v := int64(typMod)
			cm.CharMaxLength = &v
		}
	case "numeric":
		if typMod >= 4 {
			tmp := typMod - 4
			prec := int64((tmp >> 16) & 0xFFFF)
			scale := int64(int16(tmp & 0xFFFF))
			cm.NumericPrecision = &prec
			cm.NumericScale = &scale
		}
	case "timestamp", "timestamptz", "time", "timetz":
		prec := int64(6)
		if typMod >= 0 {
			prec = int64(typMod)
		}
		cm.DatetimePrecision = &prec
	}
}

func lookupColumnMeta(cols map[string]ColumnMeta, name string, fold bool) (ColumnMeta, bool) {
	if cm, ok := cols[name]; ok {
		return cm, true
	}
	if !fold {
		return ColumnMeta{}, false
	}
	for k, cm := range cols {
		if strings.EqualFold(k, name) {
			return cm, true
		}
	}
	return ColumnMeta{}, false
}

func isMySQLIntegerType(dataType string) bool {
	switch strings.ToLower(strings.TrimSpace(dataType)) {
	case "tinyint", "smallint", "mediumint", "int", "integer", "bigint":
		return true
	default:
		return false
	}
}

func detectMySQLFlavor(version, engine string) string {
	return ParseServerIdentity(engine, version, "").Flavor
}

func nowUTCISO() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}
