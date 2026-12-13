package sqlexec

import (
	"fmt"
	"strings"

	"vitess.io/vitess/go/vt/sqlparser"

	"github.com/fan/controlhub/internal/model"
)

func parseMySQLDDLTarget(databaseName, cleanSQL string) (ParsedDDLTarget, error) {
	alter, err := parseAndValidateMySQLAlter(databaseName, cleanSQL)
	if err != nil {
		return ParsedDDLTarget{}, err
	}
	return ParsedDDLTarget{
		DatabaseName: databaseName,
		TableName:    alter.Table.Name.String(),
		DDLSubKind:   "mysql_alter_table",
	}, nil
}

// CompileMySQLDDL validates and compiles a single MySQL/Percona/MariaDB online
// ALTER TABLE into an immutable mysql_instant or mysql_inplace execution step.
//   - mysql_instant: REJECTS MySQL/Percona 5.7, REJECTS TOTAL_ROW_VERSIONS >= 64
//     on MySQL/Percona 8.0/8.4, renders explicit ALGORITHM=INSTANT while STRICTLY
//     OMITTING any LOCK=... clause (MySQL 8 rejects ALGORITHM=INSTANT, LOCK=NONE
//     with Error 1846). On MariaDB 10.6–11.8 renders ALGORITHM=INSTANT without
//     touching MySQL-8-only TOTAL_ROW_VERSIONS.
//   - mysql_inplace: renders explicit ALGORITHM=INPLACE, LOCK=NONE on
//     MySQL/Percona 5.7/8.0/8.4, and explicit ALGORITHM=NOCOPY, LOCK=NONE on
//     MariaDB 10.6–11.8 (ZERO silent fallback to COPY).
func CompileMySQLDDL(mode string, in CompileInput) ([]model.SQLExecPlanStep, error) {
	if mode != model.SQLExecModeMySQLInstant && mode != model.SQLExecModeMySQLInplace {
		return nil, fmt.Errorf("%w: unsupported MySQL DDL mode %q", ErrPlanRejected, mode)
	}
	cleanSQL, err := preValidateSQLText(model.DBExecEngineMySQL, in.SQL)
	if err != nil {
		return nil, err
	}
	alter, err := parseAndValidateMySQLAlter(in.DatabaseName, cleanSQL)
	if err != nil {
		return nil, err
	}
	if !in.TableMeta.Exists {
		return nil, fmt.Errorf("%w: target table %q does not exist in %q", ErrPlanRejected, in.TableMeta.TableName, in.DatabaseName)
	}
	if !in.TableMeta.IsBaseTable {
		return nil, fmt.Errorf("%w: target %q must be an ordinary base table", ErrPlanRejected, in.TableMeta.TableName)
	}
	if !strings.EqualFold(in.TableMeta.StorageEngine, "InnoDB") {
		return nil, fmt.Errorf("%w: target table %q must use InnoDB storage engine (got %q)", ErrPlanRejected, in.TableMeta.TableName, in.TableMeta.StorageEngine)
	}
	if !strings.EqualFold(alter.Table.Name.String(), in.TableMeta.TableName) {
		return nil, fmt.Errorf("%w: target table mismatch", ErrPlanRejected)
	}

	ident := ParseServerIdentity(in.Engine, in.TableMeta.EngineVersion, in.TableMeta.VersionComment)
	if ident.IsTiDB {
		return nil, fmt.Errorf("%w: use tidb_native_ddl for TiDB targets instead of %s", ErrPlanRejected, mode)
	}

	var algoClause, lockClause string
	switch mode {
	case model.SQLExecModeMySQLInstant:
		if !ident.SupportsMySQLInstantDDL() {
			return nil, fmt.Errorf("%w: mysql_instant is not supported on %s (%s); MySQL/Percona 5.7 does not support ALGORITHM=INSTANT", ErrPlanRejected, ident.Flavor, ident.RawVersion)
		}
		if ident.SupportsInnoDBRowVersionCounter() {
			if in.TableMeta.InnoDBTotalRowVers == nil {
				detail := ""
				if in.TableMeta.InnoDBTotalRowVersErr != "" {
					detail = " (" + in.TableMeta.InnoDBTotalRowVersErr + ")"
				}
				return nil, fmt.Errorf("%w: unable to read InnoDB TOTAL_ROW_VERSIONS for table %q on %s (%s)%s; failing closed for mysql_instant", ErrPlanRejected, in.TableMeta.TableName, ident.Flavor, ident.RawVersion, detail)
			}
			if *in.TableMeta.InnoDBTotalRowVers >= maxInnoDBInstantRowVers {
				return nil, fmt.Errorf("%w: table %q InnoDB TOTAL_ROW_VERSIONS (%d) reached the 64-version INSTANT ceiling; rebuild or use mysql_inplace/gh-ost", ErrPlanRejected, in.TableMeta.TableName, *in.TableMeta.InnoDBTotalRowVers)
			}
		}
		algoClause = "INSTANT"
		// STRICTLY omit LOCK=... on mysql_instant (MySQL 8 raises Error 1846 if LOCK=NONE is combined with ALGORITHM=INSTANT).
		lockClause = ""

	case model.SQLExecModeMySQLInplace:
		if ident.IsMariaDB {
			algoClause = "NOCOPY"
			lockClause = "NONE"
		} else {
			algoClause = "INPLACE"
			lockClause = "NONE"
		}
	}

	// Rebuild AlterTable AST with canonical DB-qualified table and enforced ALGORITHM / LOCK clauses.
	cloned := sqlparser.CloneRefOfAlterTable(alter)
	cloned.Table = sqlparser.TableName{
		Qualifier: sqlparser.NewIdentifierCS(in.DatabaseName),
		Name:      sqlparser.NewIdentifierCS(in.TableMeta.TableName),
	}
	filteredOpts := make([]sqlparser.AlterOption, 0, len(cloned.AlterOptions)+2)
	for _, opt := range cloned.AlterOptions {
		switch opt.(type) {
		case sqlparser.AlgorithmValue, *sqlparser.LockOption:
			// Already checked for forbidden values in parseAndValidateMySQLAlter; strip and re-emit canonical clauses.
			continue
		default:
			filteredOpts = append(filteredOpts, opt)
		}
	}
	if len(filteredOpts) == 0 {
		return nil, fmt.Errorf("%w: ALTER TABLE must specify at least one schema alteration operation", ErrPlanRejected)
	}
	cloned.AlterOptions = filteredOpts
	baseSQL := strings.TrimSpace(sqlparser.String(cloned))

	var renderedSQL string
	if lockClause != "" {
		renderedSQL = fmt.Sprintf("%s, ALGORITHM=%s, LOCK=%s", baseSQL, algoClause, lockClause)
	} else {
		renderedSQL = fmt.Sprintf("%s, ALGORITHM=%s", baseSQL, algoClause)
	}

	step := model.SQLExecPlanStep{
		Ordinal:         1,
		Kind:            mode,
		DDLSubKind:      mode,
		DatabaseName:    in.DatabaseName,
		TableName:       in.TableMeta.TableName,
		StorageEngine:   in.TableMeta.StorageEngine,
		AlgorithmClause: algoClause,
		LockClause:      lockClause,
		RenderedSQL:     renderedSQL,
	}
	return []model.SQLExecPlanStep{step}, nil
}

func parseAndValidateMySQLAlter(approvedDB, cleanSQL string) (*sqlparser.AlterTable, error) {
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
		return nil, fmt.Errorf("%w: only single-table ALTER TABLE is permitted for MySQL native online DDL", ErrPlanRejected)
	}
	if alter.Table.Name.IsEmpty() {
		return nil, fmt.Errorf("%w: ALTER TABLE requires a target table name", ErrPlanRejected)
	}
	if !alter.Table.Qualifier.IsEmpty() && !strings.EqualFold(alter.Table.Qualifier.String(), approvedDB) {
		return nil, fmt.Errorf("%w: cross-database reference %q does not match approved database %q", ErrPlanRejected, alter.Table.Qualifier.String(), approvedDB)
	}
	if alter.PartitionSpec != nil || alter.PartitionOption != nil {
		return nil, fmt.Errorf("%w: partition alterations are unsupported in native online DDL mode", ErrPlanRejected)
	}

	nonMetaOps := 0
	for _, opt := range alter.AlterOptions {
		switch o := opt.(type) {
		case sqlparser.AlgorithmValue:
			if strings.EqualFold(string(o), "copy") {
				return nil, fmt.Errorf("%w: explicit ALGORITHM=COPY is forbidden in online DDL modes", ErrPlanRejected)
			}
		case *sqlparser.LockOption:
			if o == nil {
				continue
			}
			switch o.Type {
			case sqlparser.ExclusiveType, sqlparser.SharedType:
				return nil, fmt.Errorf("%w: explicit LOCK=%s is forbidden in online DDL modes", ErrPlanRejected, strings.ToUpper(o.Type.ToString()))
			}
		case *sqlparser.RenameTableName:
			if o != nil && !o.Table.Qualifier.IsEmpty() && !strings.EqualFold(o.Table.Qualifier.String(), approvedDB) {
				return nil, fmt.Errorf("%w: cross-database table rename is forbidden", ErrPlanRejected)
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
