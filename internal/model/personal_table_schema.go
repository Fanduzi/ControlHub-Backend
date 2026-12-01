package model

import (
	"errors"
	"strings"
	"unicode/utf8"
)

const (
	PersonalSchemaTablesPerPage = 50
	PersonalSchemaColumnLimit   = 100
	PersonalSchemaMaxPage       = 1000
)

// PersonalTableSchemaQuery selects one object or one page of approved tables.
// PostgreSQL uses the selected connection's configured default schema.
type PersonalTableSchemaQuery struct {
	Database string `json:"database,omitempty" jsonschema:"PostgreSQL database from list_targets; omit for MySQL or TiDB"`
	Table    string `json:"table,omitempty" jsonschema:"Exact table name; omit to list candidate tables"`
	Page     int    `json:"page,omitempty" jsonschema:"Table directory page, starting at 1; omit when describing one table"`
}

func (q PersonalTableSchemaQuery) Validate() error {
	if q.Page < 0 || q.Page > PersonalSchemaMaxPage || (q.Table != "" && q.Page > 0) {
		return errors.New("invalid table directory page")
	}
	for _, value := range []string{q.Database, q.Table} {
		if !utf8.ValidString(value) || utf8.RuneCountInString(value) > MaxConnectionNameLength || strings.ContainsRune(value, 0) {
			return errors.New("invalid schema identifier")
		}
	}
	return nil
}

type PersonalTableSchemaResponse struct {
	TargetID  uint64                `json:"targetId"`
	Engine    string                `json:"engine"`
	Database  string                `json:"database"`
	Schema    string                `json:"schema,omitempty"`
	Tables    []PersonalSchemaTable `json:"tables"`
	NextPage  *int                  `json:"nextPage,omitempty"`
	Truncated bool                  `json:"truncated"`
}

type PersonalSchemaTable struct {
	Name    string                 `json:"name"`
	Comment string                 `json:"comment,omitempty"`
	Columns []PersonalSchemaColumn `json:"columns,omitempty"`
}

type PersonalSchemaColumn struct {
	Name     string `json:"name"`
	DataType string `json:"dataType"`
	Nullable bool   `json:"nullable"`
	Comment  string `json:"comment,omitempty"`
}

// PersonalSchemaField identifies a live catalog column within the selected connection.
type PersonalSchemaField struct {
	Table  string
	Column string
}
