package sqlexec

import (
	"fmt"
	"strings"

	"vitess.io/vitess/go/vt/sqlparser"

	"github.com/fan/controlhub/internal/model"
)

func parseMySQLGhostDDLTarget(databaseName, cleanSQL string) (ParsedDDLTarget, error) {
	alter, err := parseAndValidateMySQLGhostAlter(databaseName, cleanSQL)
	if err != nil {
		return ParsedDDLTarget{}, err
	}
	return ParsedDDLTarget{
		DatabaseName: databaseName,
		TableName:    alter.Table.Name.String(),
		DDLSubKind:   model.SQLExecModeMySQLGhost,
	}, nil
}

// CompileMySQLGhostDDL validates and compiles a single MySQL/Percona/MariaDB
// ALTER TABLE into an immutable mysql_ghost execution plan step.
//
// Hard precheck gates enforced at compile time (and re-verified live inside
// ddl-runner before launching gh-ost):
//  1. MySQL / Percona (5.7 / 8.0 / 8.4) or MariaDB (10.6–11.8) ONLY (reject TiDB & PG).
//  2. Single ALTER TABLE without DROP/TRUNCATE/RENAME TABLE, cross-DB refs,
//     multi-statements, partitions, foreign-key additions, or explicit ALGORITHM=/LOCK=.
//  3. Zero foreign keys in EITHER direction (neither inbound nor outbound).
//  4. Zero triggers on the target table.
//  5. Verified shared non-null primary key or unique key present before AND
//     surviving the ALTER TABLE statement.
//  6. log_bin=ON, binlog_format=ROW, AND binlog_row_image=FULL.
//  7. wsrep_on != ON (strictly reject Percona XtraDB Cluster / MariaDB Galera).
//  8. Replica topology detected OR explicit bounds.AllowOnMaster=true.
//  9. Mandatory bounds.CutoverRequired=true on production tier.
func CompileMySQLGhostDDL(in CompileInput) ([]model.SQLExecPlanStep, error) {
	if !strings.EqualFold(strings.TrimSpace(in.Engine), model.DBExecEngineMySQL) {
		return nil, fmt.Errorf("%w: mysql_ghost is only supported on MySQL, Percona Server, and MariaDB", ErrPlanRejected)
	}
	cleanSQL, err := preValidateSQLText(model.DBExecEngineMySQL, in.SQL)
	if err != nil {
		return nil, err
	}
	alter, err := parseAndValidateMySQLGhostAlter(in.DatabaseName, cleanSQL)
	if err != nil {
		return nil, err
	}
	if err := VerifyMySQLGhostLiveSafety(in.DatabaseName, alter, in.TableMeta, in.Bounds, in.IsProduction); err != nil {
		return nil, err
	}

	clauseParts := make([]string, 0, len(alter.AlterOptions))
	for _, opt := range alter.AlterOptions {
		part := strings.TrimSpace(sqlparser.String(opt))
		if part != "" {
			clauseParts = append(clauseParts, part)
		}
	}
	if len(clauseParts) == 0 {
		return nil, fmt.Errorf("%w: ALTER TABLE must contain at least one alteration clause", ErrPlanRejected)
	}
	alterClause := strings.Join(clauseParts, ", ")

	cloned := sqlparser.CloneRefOfAlterTable(alter)
	cloned.Table = sqlparser.TableName{
		Qualifier: sqlparser.NewIdentifierCS(in.DatabaseName),
		Name:      sqlparser.NewIdentifierCS(in.TableMeta.TableName),
	}
	renderedSQL := strings.TrimSpace(sqlparser.String(cloned))

	step := model.SQLExecPlanStep{
		Ordinal:          1,
		Kind:             model.SQLExecModeMySQLGhost,
		DDLSubKind:       model.SQLExecModeMySQLGhost,
		DatabaseName:     in.DatabaseName,
		TableName:        in.TableMeta.TableName,
		StorageEngine:    in.TableMeta.StorageEngine,
		GhostAlterClause: alterClause,
		RenderedSQL:      renderedSQL,
	}
	return []model.SQLExecPlanStep{step}, nil
}

// VerifyMySQLGhostLiveSafety enforces every live database and table safety gate
// required by gh-ost v1.1.11. It is called both at plan compile time in ControlHub
// and immediately pre-execution inside the pull-mode ddl-runner.
func VerifyMySQLGhostLiveSafety(
	databaseName string,
	alter *sqlparser.AlterTable,
	meta TableSafetyMetadata,
	bounds model.SQLExecPlanBounds,
	isProduction bool,
) error {
	ident := ParseServerIdentity(meta.Engine, meta.EngineVersion, meta.VersionComment)
	if ident.IsTiDB || strings.EqualFold(meta.Engine, model.DBExecEnginePostgreSQL) || strings.EqualFold(meta.Engine, model.DBExecEngineTiDB) {
		return fmt.Errorf("%w: mysql_ghost is not supported on %s", ErrPlanRejected, ident.Flavor)
	}
	if ident.IsMariaDB {
		if !ident.AtLeast(10, 6, 0) {
			return fmt.Errorf("%w: mysql_ghost requires MariaDB 10.6–11.8 (got %s)", ErrPlanRejected, ident.RawVersion)
		}
	} else if ident.Major > 0 && !ident.AtLeast(5, 7, 0) {
		return fmt.Errorf("%w: mysql_ghost requires MySQL/Percona 5.7+ (got %s)", ErrPlanRejected, ident.RawVersion)
	}

	if isProduction && !bounds.CutoverRequired {
		return fmt.Errorf("%w: cutoverRequired must be true for mysql_ghost on production targets", ErrPlanRejected)
	}
	if _, err := model.ValidateGhostCriticalLoad(bounds.CriticalLoad); err != nil {
		return fmt.Errorf("%w: %v", ErrPlanRejected, err)
	}

	if !meta.Exists {
		return fmt.Errorf("%w: target table %q does not exist in %q", ErrPlanRejected, meta.TableName, databaseName)
	}
	if !meta.IsBaseTable {
		return fmt.Errorf("%w: target %q must be an ordinary base table", ErrPlanRejected, meta.TableName)
	}
	if !strings.EqualFold(meta.StorageEngine, "InnoDB") {
		return fmt.Errorf("%w: target table %q must use InnoDB storage engine (got %q)", ErrPlanRejected, meta.TableName, meta.StorageEngine)
	}
	if alter != nil && !strings.EqualFold(alter.Table.Name.String(), meta.TableName) {
		return fmt.Errorf("%w: target table mismatch", ErrPlanRejected)
	}

	// Gate 1: Zero FKs in EITHER direction (inbound referencing children OR outbound parent FKs).
	if meta.InboundFKCount > 0 || meta.OutboundFKCount > 0 || meta.CascadeChildFKCount > 0 {
		return fmt.Errorf("%w: mysql_ghost forbids foreign keys in either direction (inbound=%d, outbound=%d)", ErrPlanRejected, meta.InboundFKCount, meta.OutboundFKCount)
	}

	// Gate 2: Zero triggers on the target table.
	if meta.TriggerCount > 0 {
		return fmt.Errorf("%w: mysql_ghost forbids triggers on target table %q (found %d)", ErrPlanRejected, meta.TableName, meta.TriggerCount)
	}

	// Gate 3: Verified shared non-null primary key or unique key present before AND surviving ALTER.
	keys := effectiveNonNullUniqueKeys(meta)
	if len(keys) == 0 {
		return fmt.Errorf("%w: mysql_ghost requires a non-null primary key or unique key on table %q", ErrPlanRejected, meta.TableName)
	}
	if alter != nil && !hasSurvivingSharedUniqueKey(keys, alter) {
		return fmt.Errorf("%w: ALTER TABLE drops or makes nullable every shared non-null primary/unique key on table %q", ErrPlanRejected, meta.TableName)
	}

	// Gate 4: binlog_format = ROW AND binlog_row_image = FULL (with log_bin enabled).
	if !meta.LogBin {
		return fmt.Errorf("%w: mysql_ghost requires binary logging enabled (log_bin=ON)", ErrPlanRejected)
	}
	if !strings.EqualFold(strings.TrimSpace(meta.BinlogFormat), "ROW") {
		return fmt.Errorf("%w: mysql_ghost requires binlog_format=ROW (got %q)", ErrPlanRejected, meta.BinlogFormat)
	}
	if !strings.EqualFold(strings.TrimSpace(meta.BinlogRowImage), "FULL") {
		return fmt.Errorf("%w: mysql_ghost requires binlog_row_image=FULL (got %q)", ErrPlanRejected, meta.BinlogRowImage)
	}

	// Gate 5: Strictly reject Percona XtraDB Cluster / MariaDB Galera (wsrep_on=ON or unverified).
	if strings.TrimSpace(meta.WsrepProbeError) != "" {
		return fmt.Errorf("%w: %s", ErrPlanRejected, meta.WsrepProbeError)
	}
	if strings.EqualFold(strings.TrimSpace(meta.WsrepOn), "ON") || strings.TrimSpace(meta.WsrepOn) == "1" {
		return fmt.Errorf("%w: mysql_ghost is forbidden on Percona XtraDB Cluster / MariaDB Galera (wsrep_on=ON)", ErrPlanRejected)
	}

	// Gate 6: Target CI must be a writable primary (never a replica, never read_only/super_read_only).
	if strings.TrimSpace(meta.ReadOnlyProbeError) != "" {
		return fmt.Errorf("%w: %s", ErrPlanRejected, meta.ReadOnlyProbeError)
	}
	if meta.ReadOnly || meta.SuperReadOnly {
		return fmt.Errorf("%w: mysql_ghost target CI must be writable (read_only=OFF, super_read_only=OFF)", ErrPlanRejected)
	}
	if strings.TrimSpace(meta.ReplicaStatusProbeError) != "" {
		return fmt.Errorf("%w: %s", ErrPlanRejected, meta.ReplicaStatusProbeError)
	}
	if meta.IsReplica {
		return fmt.Errorf("%w: mysql_ghost target CI must be the writable primary, not a downstream replica", ErrPlanRejected)
	}

	// Gate 7: Require connected downstream replica topology OR explicit allowOnMaster=true.
	if !meta.HasReplica && !bounds.AllowOnMaster {
		return fmt.Errorf("%w: mysql_ghost requires a downstream replica topology or explicit allowOnMaster=true in plan bounds", ErrPlanRejected)
	}

	return nil
}

// ParseMySQLGhostAlter parses and validates a single mysql_ghost ALTER TABLE statement.
func ParseMySQLGhostAlter(approvedDB, rawSQL string) (*sqlparser.AlterTable, error) {
	cleanSQL, err := preValidateSQLText(model.DBExecEngineMySQL, rawSQL)
	if err != nil {
		return nil, err
	}
	return parseAndValidateMySQLGhostAlter(approvedDB, cleanSQL)
}

func parseAndValidateMySQLGhostAlter(approvedDB, cleanSQL string) (*sqlparser.AlterTable, error) {
	parser, err := getMySQLParser()
	if err != nil {
		return nil, fmt.Errorf("%w: mysql parser initialization failed", ErrPlanRejected)
	}
	stmt, err := parser.Parse(cleanSQL)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid or unsupported MySQL DDL syntax", ErrPlanRejected)
	}
	alter, ok := stmt.(*sqlparser.AlterTable)
	if !ok || alter == nil {
		return nil, fmt.Errorf("%w: only single-table ALTER TABLE is permitted for mysql_ghost (DROP, TRUNCATE, and RENAME TABLE are forbidden)", ErrPlanRejected)
	}
	if alter.Table.Name.IsEmpty() {
		return nil, fmt.Errorf("%w: ALTER TABLE requires a target table name", ErrPlanRejected)
	}
	if !alter.Table.Qualifier.IsEmpty() && !strings.EqualFold(alter.Table.Qualifier.String(), approvedDB) {
		return nil, fmt.Errorf("%w: cross-database reference %q does not match approved database %q", ErrPlanRejected, alter.Table.Qualifier.String(), approvedDB)
	}
	if alter.PartitionSpec != nil || alter.PartitionOption != nil {
		return nil, fmt.Errorf("%w: partition alterations are unsupported in mysql_ghost mode", ErrPlanRejected)
	}

	nonMetaOps := 0
	for _, opt := range alter.AlterOptions {
		switch o := opt.(type) {
		case sqlparser.AlgorithmValue:
			return nil, fmt.Errorf("%w: explicit ALGORITHM= clauses are forbidden in mysql_ghost mode", ErrPlanRejected)
		case *sqlparser.LockOption:
			return nil, fmt.Errorf("%w: explicit LOCK= clauses are forbidden in mysql_ghost mode", ErrPlanRejected)
		case *sqlparser.RenameTableName:
			return nil, fmt.Errorf("%w: table rename is forbidden in mysql_ghost mode", ErrPlanRejected)
		case *sqlparser.AddConstraintDefinition:
			if o != nil && o.ConstraintDefinition != nil {
				if _, isFK := o.ConstraintDefinition.Details.(*sqlparser.ForeignKeyDefinition); isFK {
					return nil, fmt.Errorf("%w: adding foreign key constraints is forbidden in mysql_ghost mode", ErrPlanRejected)
				}
			}
			nonMetaOps++
		case *sqlparser.AddColumns:
			if o != nil {
				for _, col := range o.Columns {
					if col != nil && col.Type != nil && col.Type.Options != nil && col.Type.Options.Reference != nil {
						return nil, fmt.Errorf("%w: adding foreign key column references is forbidden in mysql_ghost mode", ErrPlanRejected)
					}
				}
			}
			nonMetaOps++
		case *sqlparser.ModifyColumn:
			if o != nil && o.NewColDefinition != nil && o.NewColDefinition.Type != nil && o.NewColDefinition.Type.Options != nil && o.NewColDefinition.Type.Options.Reference != nil {
				return nil, fmt.Errorf("%w: foreign key column references are forbidden in mysql_ghost mode", ErrPlanRejected)
			}
			nonMetaOps++
		case *sqlparser.ChangeColumn:
			if o != nil && o.NewColDefinition != nil && o.NewColDefinition.Type != nil && o.NewColDefinition.Type.Options != nil && o.NewColDefinition.Type.Options.Reference != nil {
				return nil, fmt.Errorf("%w: foreign key column references are forbidden in mysql_ghost mode", ErrPlanRejected)
			}
			nonMetaOps++
		case sqlparser.TableOptions:
			for _, to := range o {
				if to != nil && strings.EqualFold(to.Name, "engine") && !strings.EqualFold(to.String, "InnoDB") {
					return nil, fmt.Errorf("%w: changing storage engine away from InnoDB is forbidden", ErrPlanRejected)
				}
			}
			nonMetaOps++
		default:
			nonMetaOps++
		}
	}
	if nonMetaOps == 0 {
		return nil, fmt.Errorf("%w: ALTER TABLE must contain at least one schema alteration operation", ErrPlanRejected)
	}
	return alter, nil
}

func effectiveNonNullUniqueKeys(meta TableSafetyMetadata) []UniqueKeyMeta {
	if len(meta.NonNullUniqueKeys) > 0 {
		return meta.NonNullUniqueKeys
	}
	// Backwards-compatible fallback for synthetic metadata fixtures that only populate PrimaryKeyColumns.
	if len(meta.PrimaryKeyColumns) > 0 {
		return []UniqueKeyMeta{{
			Name:    "PRIMARY",
			Columns: append([]string(nil), meta.PrimaryKeyColumns...),
		}}
	}
	return nil
}

func hasSurvivingSharedUniqueKey(keys []UniqueKeyMeta, alter *sqlparser.AlterTable) bool {
	droppedPK := false
	droppedKeys := make(map[string]struct{})
	brokenCols := make(map[string]struct{})

	for _, opt := range alter.AlterOptions {
		switch o := opt.(type) {
		case *sqlparser.DropKey:
			if o == nil {
				continue
			}
			if o.Type == sqlparser.PrimaryKeyType {
				droppedPK = true
			} else if !o.Name.IsEmpty() {
				droppedKeys[strings.ToLower(o.Name.String())] = struct{}{}
			}
		case *sqlparser.RenameIndex:
			if o != nil && !o.OldName.IsEmpty() {
				droppedKeys[strings.ToLower(o.OldName.String())] = struct{}{}
			}
		case *sqlparser.DropColumn:
			if o != nil && o.Name != nil {
				brokenCols[strings.ToLower(o.Name.Name.String())] = struct{}{}
			}
		case *sqlparser.RenameColumn:
			if o != nil && o.OldName != nil {
				brokenCols[strings.ToLower(o.OldName.Name.String())] = struct{}{}
			}
		case *sqlparser.ModifyColumn:
			if o == nil || o.NewColDefinition == nil {
				continue
			}
			// Modifying a column without explicit NOT NULL may render a shared unique key nullable.
			if isColumnPotentiallyNullable(o.NewColDefinition) {
				brokenCols[strings.ToLower(o.NewColDefinition.Name.String())] = struct{}{}
			}
		case *sqlparser.ChangeColumn:
			if o == nil || o.OldColumn == nil || o.NewColDefinition == nil {
				continue
			}
			oldName := strings.ToLower(o.OldColumn.Name.String())
			newName := strings.ToLower(o.NewColDefinition.Name.String())
			if oldName != newName || isColumnPotentiallyNullable(o.NewColDefinition) {
				brokenCols[oldName] = struct{}{}
			}
		}
	}

	for _, key := range keys {
		if strings.EqualFold(key.Name, "PRIMARY") && droppedPK {
			continue
		}
		if _, dropped := droppedKeys[strings.ToLower(key.Name)]; dropped {
			continue
		}
		intact := len(key.Columns) > 0
		for _, col := range key.Columns {
			if _, broken := brokenCols[strings.ToLower(col)]; broken {
				intact = false
				break
			}
		}
		if intact {
			return true
		}
	}
	return false
}

func isColumnPotentiallyNullable(def *sqlparser.ColumnDefinition) bool {
	if def == nil || def.Type == nil || def.Type.Options == nil {
		return true
	}
	if def.Type.Options.KeyOpt == sqlparser.ColKeyPrimary {
		return false
	}
	if def.Type.Options.Null == nil {
		return true
	}
	return *def.Type.Options.Null
}
