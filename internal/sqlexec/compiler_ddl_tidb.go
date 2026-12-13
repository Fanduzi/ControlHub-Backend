package sqlexec

import (
	"fmt"
	"strings"

	"vitess.io/vitess/go/vt/sqlparser"

	"github.com/fan/controlhub/internal/model"
)

const (
	TiDBDDLSubNative   = "tidb_native_ddl"
	TiDBDDLSubAddIndex = "tidb_native_add_index"
)

func parseTiDBDDLTarget(databaseName, cleanSQL string) (ParsedDDLTarget, error) {
	alter, isAddIndex, err := parseAndValidateTiDBDDL(databaseName, cleanSQL)
	if err != nil {
		return ParsedDDLTarget{}, err
	}
	sub := TiDBDDLSubNative
	if isAddIndex {
		sub = TiDBDDLSubAddIndex
	}
	return ParsedDDLTarget{
		DatabaseName: databaseName,
		TableName:    alter.Table.Name.String(),
		DDLSubKind:   sub,
	}, nil
}

// CompileTiDBDDL validates and compiles a single TiDB native online DDL
// statement (ALTER TABLE, CREATE INDEX, DROP INDEX) into an immutable
// tidb_native_ddl step while rejecting destructive statements (DROP TABLE,
// TRUNCATE, DROP DATABASE, cross-DB refs, multi-statements).
func CompileTiDBDDL(in CompileInput) ([]model.SQLExecPlanStep, error) {
	cleanSQL, err := preValidateSQLText(model.DBExecEngineTiDB, in.SQL)
	if err != nil {
		return nil, err
	}
	alter, isAddIndex, err := parseAndValidateTiDBDDL(in.DatabaseName, cleanSQL)
	if err != nil {
		return nil, err
	}
	if !in.TableMeta.Exists {
		return nil, fmt.Errorf("%w: target table %q does not exist in %q", ErrPlanRejected, in.TableMeta.TableName, in.DatabaseName)
	}
	if !in.TableMeta.IsBaseTable {
		return nil, fmt.Errorf("%w: target %q must be an ordinary base table", ErrPlanRejected, in.TableMeta.TableName)
	}
	if !strings.EqualFold(alter.Table.Name.String(), in.TableMeta.TableName) {
		return nil, fmt.Errorf("%w: target table mismatch", ErrPlanRejected)
	}

	cloned := sqlparser.CloneRefOfAlterTable(alter)
	cloned.Table = sqlparser.TableName{
		Qualifier: sqlparser.NewIdentifierCS(in.DatabaseName),
		Name:      sqlparser.NewIdentifierCS(in.TableMeta.TableName),
	}
	renderedSQL := strings.TrimSpace(sqlparser.String(cloned))

	sub := TiDBDDLSubNative
	if isAddIndex {
		sub = TiDBDDLSubAddIndex
	}
	return []model.SQLExecPlanStep{{
		Ordinal:       1,
		Kind:          model.SQLExecModeTiDBNative,
		DDLSubKind:    sub,
		DatabaseName:  in.DatabaseName,
		TableName:     in.TableMeta.TableName,
		StorageEngine: in.TableMeta.StorageEngine,
		RenderedSQL:   renderedSQL,
	}}, nil
}

func parseAndValidateTiDBDDL(approvedDB, cleanSQL string) (*sqlparser.AlterTable, bool, error) {
	parser, err := getMySQLParser()
	if err != nil {
		return nil, false, fmt.Errorf("%w: tidb sql parser initialization failed", ErrPlanRejected)
	}
	stmt, err := parser.Parse(cleanSQL)
	if err != nil {
		return nil, false, fmt.Errorf("%w: invalid or unsupported TiDB DDL syntax", ErrPlanRejected)
	}
	// Note: Vitess sqlparser parses ALTER TABLE, CREATE [UNIQUE] INDEX, and
	// DROP INDEX into *sqlparser.AlterTable while rejecting DROP TABLE,
	// DROP DATABASE, TRUNCATE, etc.
	alter, ok := stmt.(*sqlparser.AlterTable)
	if !ok || alter == nil {
		return nil, false, fmt.Errorf("%w: only single-table ALTER TABLE, CREATE INDEX, or DROP INDEX is permitted in tidb_native_ddl", ErrPlanRejected)
	}
	if alter.Table.Name.IsEmpty() {
		return nil, false, fmt.Errorf("%w: TiDB DDL requires a target table name", ErrPlanRejected)
	}
	if !alter.Table.Qualifier.IsEmpty() && !strings.EqualFold(alter.Table.Qualifier.String(), approvedDB) {
		return nil, false, fmt.Errorf("%w: cross-database reference %q does not match approved database %q", ErrPlanRejected, alter.Table.Qualifier.String(), approvedDB)
	}
	if len(alter.AlterOptions) == 0 && alter.PartitionSpec == nil && alter.PartitionOption == nil {
		return nil, false, fmt.Errorf("%w: TiDB DDL must specify at least one alteration", ErrPlanRejected)
	}

	isAddIndex := false
	for _, opt := range alter.AlterOptions {
		switch o := opt.(type) {
		case *sqlparser.AddIndexDefinition:
			isAddIndex = true
		case *sqlparser.RenameTableName:
			if o != nil && !o.Table.Qualifier.IsEmpty() && !strings.EqualFold(o.Table.Qualifier.String(), approvedDB) {
				return nil, false, fmt.Errorf("%w: cross-database table rename is forbidden", ErrPlanRejected)
			}
		}
	}
	return alter, isAddIndex, nil
}
