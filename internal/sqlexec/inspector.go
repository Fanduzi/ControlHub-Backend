package sqlexec

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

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
		return CredentialProbeResult{
			Engine:        strings.ToLower(strings.TrimSpace(engine)),
			ServerFlavor:  detectMySQLFlavor(ver, engine),
			EngineVersion: sanitizeBoundedText(ver, 128),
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

	meta := TableSafetyMetadata{
		Engine:       strings.ToLower(strings.TrimSpace(engine)),
		DatabaseName: databaseName,
		TableName:    tableName,
		Columns:      make(map[string]ColumnMeta),
	}

	var ver string
	if err := db.QueryRowContext(ctx, `SELECT VERSION()`).Scan(&ver); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	meta.ServerFlavor = detectMySQLFlavor(ver, engine)
	meta.EngineVersion = sanitizeBoundedText(ver, 128)

	// 1. Table existence, type, and storage engine.
	var tblType sql.NullString
	var storageEng sql.NullString
	var exactName string
	err = db.QueryRowContext(ctx, `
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

	// 2. Columns & generated-column flags.
	colRows, err := db.QueryContext(ctx, `
		SELECT COLUMN_NAME, DATA_TYPE, COLUMN_TYPE, EXTRA, COALESCE(GENERATION_EXPRESSION, '')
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
		var name, dataType, colType, extra, genExpr string
		if sErr := colRows.Scan(&name, &dataType, &colType, &extra, &genExpr); sErr != nil {
			return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(sErr))
		}
		isGen := strings.Contains(strings.ToUpper(extra), "GENERATED") || strings.TrimSpace(genExpr) != ""
		meta.Columns[name] = ColumnMeta{
			Name:      name,
			DataType:  strings.ToLower(dataType),
			Generated: isGen,
		}
		colTypes[strings.ToLower(name)] = strings.ToLower(colType)
	}
	if err := colRows.Err(); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}

	// 3. Primary key columns.
	pkRows, err := db.QueryContext(ctx, `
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
		if cm, ok := meta.Columns[pkName]; ok && isMySQLIntegerType(cm.DataType) {
			if strings.Contains(colTypes[strings.ToLower(pkName)], "unsigned") {
				meta.PrimaryKeyDataType = "uint64"
			} else {
				meta.PrimaryKeyDataType = "int64"
			}
		}
	}

	// 4. Triggers on table.
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM information_schema.TRIGGERS
		WHERE EVENT_OBJECT_SCHEMA = ? AND EVENT_OBJECT_TABLE = ?
	`, databaseName, meta.TableName).Scan(&meta.TriggerCount); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}

	// 5. Inbound FK ON DELETE / ON UPDATE CASCADE children.
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM information_schema.REFERENTIAL_CONSTRAINTS
		WHERE UNIQUE_CONSTRAINT_SCHEMA = ? AND REFERENCED_TABLE_NAME = ?
		  AND (UPPER(DELETE_RULE) = 'CASCADE' OR UPPER(UPDATE_RULE) = 'CASCADE')
	`, databaseName, meta.TableName).Scan(&meta.CascadeChildFKCount); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}

	return meta, nil
}

func inspectPGTableSafety(
	ctx context.Context,
	rawDSN, databaseName, schemaName, tableName string,
	policy DSNPolicy,
	pin TargetPin,
) (TableSafetyMetadata, error) {
	if strings.TrimSpace(schemaName) == "" {
		schemaName = "public"
	}
	conn, err := openDedicatedPGConn(ctx, rawDSN, databaseName, policy, &pin, defaultDriverTimeout)
	if err != nil {
		return TableSafetyMetadata{}, err
	}
	defer conn.Close(context.Background())

	meta := TableSafetyMetadata{
		Engine:       model.DBExecEnginePostgreSQL,
		ServerFlavor: "postgresql",
		DatabaseName: databaseName,
		SchemaName:   schemaName,
		TableName:    tableName,
		Columns:      make(map[string]ColumnMeta),
	}

	var ver string
	if err := conn.QueryRow(ctx, `SHOW server_version`).Scan(&ver); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	meta.EngineVersion = sanitizeBoundedText(ver, 128)

	// 1. Relation OID, relkind, relpersistence.
	var (
		relOID     uint32
		relKind    string
		relPersist string
		exactRel   string
	)
	err = conn.QueryRow(ctx, `
		SELECT c.oid, c.relname, c.relkind::text, c.relpersistence::text
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2
	`, schemaName, tableName).Scan(&relOID, &exactRel, &relKind, &relPersist)
	if err != nil {
		if strings.Contains(err.Error(), "no rows in result set") {
			return meta, nil
		}
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	meta.Exists = true
	meta.TableName = exactRel
	meta.IsBaseTable = relKind == "r"
	if relPersist == "p" {
		meta.StorageEngine = "permanent"
	} else {
		meta.StorageEngine = relPersist
	}

	// 2. Columns & generated flags.
	colRows, err := conn.Query(ctx, `
		SELECT a.attname, t.typname, a.attgenerated::text, a.atttypid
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
		var name, typName, attGen string
		var typOID uint32
		if sErr := colRows.Scan(&name, &typName, &attGen, &typOID); sErr != nil {
			return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(sErr))
		}
		meta.Columns[name] = ColumnMeta{
			Name:      name,
			DataType:  typName,
			Generated: strings.TrimSpace(attGen) != "",
		}
		colOIDs[name] = typOID
	}
	if err := colRows.Err(); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}

	// 3. Primary key columns.
	pkRows, err := conn.Query(ctx, `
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
		// PG integer OIDs: int2=21, int4=23, int8=20.
		switch colOIDs[meta.PrimaryKeyColumns[0]] {
		case 20, 21, 23:
			meta.PrimaryKeyDataType = "int64"
		}
	}

	// 4. User-defined triggers (exclude internal FK constraint triggers).
	if err := conn.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM pg_catalog.pg_trigger
		WHERE tgrelid = $1 AND NOT tgisinternal
	`, relOID).Scan(&meta.TriggerCount); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}

	// 5. Inbound FK ON DELETE / ON UPDATE CASCADE children.
	if err := conn.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM pg_catalog.pg_constraint
		WHERE confrelid = $1 AND contype = 'f' AND (confdeltype = 'c' OR confupdtype = 'c')
	`, relOID).Scan(&meta.CascadeChildFKCount); err != nil {
		return TableSafetyMetadata{}, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}

	return meta, nil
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
	lower := strings.ToLower(version)
	switch {
	case strings.Contains(lower, "tidb") || strings.EqualFold(engine, model.DBExecEngineTiDB):
		return "tidb"
	case strings.Contains(lower, "mariadb"):
		return "mariadb"
	case strings.Contains(lower, "percona"):
		return "percona"
	case strings.HasPrefix(lower, "8.4"):
		return "mysql_84"
	case strings.HasPrefix(lower, "8.0"):
		return "mysql_80"
	default:
		return "mysql"
	}
}

func nowUTCISO() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}
