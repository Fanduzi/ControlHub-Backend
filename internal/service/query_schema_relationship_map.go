package service

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// constraintIdentity holds the key fields that identify one FK constraint
// (without column-level detail).
type constraintIdentity struct {
	constraintName string
	srcSchema      string
	srcTable       string
	refSchema      string
	refTable       string
}

// constraintColumn holds one column mapping fetched for a selected constraint.
type constraintColumn struct {
	constraintName string
	column         string
	refColumn      string
	ordinal        int
	updateRule     string
	deleteRule     string
}

// GetRelationshipMap returns inbound and outbound foreign-key relationships
// for one base table. Nodes and edges are capped at model.RelationshipMapMaxNodes
// and model.RelationshipMapMaxEdges respectively; Truncated=true when any
// candidate is omitted.
//
// The algorithm caps on distinct constraints (not KCU rows) so that composite
// FKs are never split across the limit boundary.
func (s *MySQLSchemaInspector) GetRelationshipMap(ctx context.Context, dsn string, database, name string) (*RelationshipMapResult, error) {
	db, release, err := s.openTarget(dsn)
	if err != nil {
		return nil, fmt.Errorf("open target database: %w", err)
	}
	defer release()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var tableType string
	err = tx.QueryRowContext(ctx,
		"SELECT TABLE_TYPE FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?",
		database, name,
	).Scan(&tableType)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrSchemaObjectNotFound
		}
		return nil, err
	}
	if strings.ToUpper(strings.TrimSpace(tableType)) != "BASE TABLE" {
		return nil, ErrSchemaDefinitionNotSupported
	}

	// maxConstraints caps the number of distinct FK constraints fetched per
	// direction. Using MaxEdges+1 lets us detect overflow without truncating
	// a composite FK mid-constraint.
	maxConstraints := model.RelationshipMapMaxEdges + 1

	// Step 1: Query distinct outbound constraint identities.
	outConstraints, outOverflow, err := queryDistinctConstraints(ctx, tx, database, name, "outbound", maxConstraints)
	if err != nil {
		return nil, err
	}

	// Step 2: Query distinct inbound constraint identities.
	inConstraints, inOverflow, err := queryDistinctConstraints(ctx, tx, database, name, "inbound", maxConstraints)
	if err != nil {
		return nil, err
	}

	// Step 3: Fetch all columns for the selected constraints.
	outCols, err := fetchConstraintColumns(ctx, tx, database, name, "outbound", outConstraints)
	if err != nil {
		return nil, err
	}

	inCols, err := fetchConstraintColumns(ctx, tx, database, name, "inbound", inConstraints)
	if err != nil {
		return nil, err
	}

	// Step 4: Group columns by constraint identity, producing one fkGroup per FK.
	type fkGroup struct {
		direction  string
		conName    string
		srcSchema  string
		srcTable   string
		refSchema  string
		refTable   string
		updateRule string
		deleteRule string
		columns    []string
		refColumns []string
	}

	outByName := make(map[string]*fkGroup, len(outConstraints))
	for _, ci := range outConstraints {
		g := &fkGroup{
			direction: "outbound",
			conName:   ci.constraintName,
			srcSchema: ci.srcSchema,
			srcTable:  ci.srcTable,
			refSchema: ci.refSchema,
			refTable:  ci.refTable,
		}
		outByName[ci.constraintName] = g
	}
	for _, c := range outCols {
		if g, ok := outByName[c.constraintName]; ok {
			g.columns = append(g.columns, c.column)
			g.refColumns = append(g.refColumns, c.refColumn)
			if g.updateRule == "" {
				g.updateRule = c.updateRule
				g.deleteRule = c.deleteRule
			}
		}
	}

	inByName := make(map[string]*fkGroup, len(inConstraints))
	for _, ci := range inConstraints {
		g := &fkGroup{
			direction: "inbound",
			conName:   ci.constraintName,
			srcSchema: ci.srcSchema,
			srcTable:  ci.srcTable,
			refSchema: ci.refSchema,
			refTable:  ci.refTable,
		}
		inByName[ci.constraintName] = g
	}
	for _, c := range inCols {
		if g, ok := inByName[c.constraintName]; ok {
			g.columns = append(g.columns, c.column)
			g.refColumns = append(g.refColumns, c.refColumn)
			if g.updateRule == "" {
				g.updateRule = c.updateRule
				g.deleteRule = c.deleteRule
			}
		}
	}

	type sortedGroup struct {
		direction  string
		relSchema  string
		relTable   string
		conName    string
		srcSchema  string
		srcTable   string
		refSchema  string
		refTable   string
		updateRule string
		deleteRule string
		columns    []string
		refColumns []string
	}

	var allGroups []sortedGroup
	for _, g := range outByName {
		allGroups = append(allGroups, sortedGroup{
			direction:  g.direction,
			relSchema:  g.refSchema,
			relTable:   g.refTable,
			conName:    g.conName,
			srcSchema:  g.srcSchema,
			srcTable:   g.srcTable,
			refSchema:  g.refSchema,
			refTable:   g.refTable,
			updateRule: g.updateRule,
			deleteRule: g.deleteRule,
			columns:    g.columns,
			refColumns: g.refColumns,
		})
	}
	for _, g := range inByName {
		allGroups = append(allGroups, sortedGroup{
			direction:  g.direction,
			relSchema:  g.srcSchema,
			relTable:   g.srcTable,
			conName:    g.conName,
			srcSchema:  g.srcSchema,
			srcTable:   g.srcTable,
			refSchema:  g.refSchema,
			refTable:   g.refTable,
			updateRule: g.updateRule,
			deleteRule: g.deleteRule,
			columns:    g.columns,
			refColumns: g.refColumns,
		})
	}

	sort.Slice(allGroups, func(i, j int) bool {
		if allGroups[i].direction != allGroups[j].direction {
			return allGroups[i].direction < allGroups[j].direction
		}
		if allGroups[i].relSchema != allGroups[j].relSchema {
			return allGroups[i].relSchema < allGroups[j].relSchema
		}
		if allGroups[i].relTable != allGroups[j].relTable {
			return allGroups[i].relTable < allGroups[j].relTable
		}
		return allGroups[i].conName < allGroups[j].conName
	})

	nodeIDMap := map[string]string{
		database + "." + name: "n0",
	}
	nodes := []RelationshipMapNodeResult{{
		ID:       "n0",
		Database: database,
		Name:     name,
		Kind:     "table",
		Role:     "root",
	}}
	nextNodeID := 1
	truncated := outOverflow || inOverflow

	var edges []RelationshipMapEdgeResult
	nextEdgeID := 0

	for _, g := range allGroups {
		var relatedSchema, relatedTable string
		if g.direction == "outbound" {
			relatedSchema = g.refSchema
			relatedTable = g.refTable
		} else {
			relatedSchema = g.srcSchema
			relatedTable = g.srcTable
		}

		relKey := relatedSchema + "." + relatedTable
		relatedNodeID, exists := nodeIDMap[relKey]
		if !exists {
			if len(nodes) >= model.RelationshipMapMaxNodes {
				truncated = true
				continue
			}
			relatedNodeID = fmt.Sprintf("n%d", nextNodeID)
			nextNodeID++
			nodeIDMap[relKey] = relatedNodeID
			nodes = append(nodes, RelationshipMapNodeResult{
				ID:       relatedNodeID,
				Database: relatedSchema,
				Name:     relatedTable,
				Kind:     "table",
				Role:     "related",
			})
		}

		if len(edges) >= model.RelationshipMapMaxEdges {
			truncated = true
			continue
		}

		var sourceID, targetID string
		if g.direction == "outbound" {
			sourceID = "n0"
			targetID = relatedNodeID
		} else {
			sourceID = relatedNodeID
			targetID = "n0"
		}

		edgeID := fmt.Sprintf("e%d", nextEdgeID)
		nextEdgeID++
		edges = append(edges, RelationshipMapEdgeResult{
			ID:                edgeID,
			Direction:         g.direction,
			SourceID:          sourceID,
			TargetID:          targetID,
			Columns:           g.columns,
			ReferencedColumns: g.refColumns,
			OnUpdate:          g.updateRule,
			OnDelete:          g.deleteRule,
		})
	}

	return &RelationshipMapResult{
		Nodes:     nodes,
		Edges:     edges,
		Truncated: truncated,
	}, nil
}

// queryDistinctConstraints fetches distinct FK constraint identities for one
// direction. It returns the constraint list and whether more constraints exist
// beyond the limit (overflow).
func queryDistinctConstraints(ctx context.Context, tx *sql.Tx, database, tableName, direction string, limit int) ([]constraintIdentity, bool, error) {
	var rows *sql.Rows
	var err error

	switch direction {
	case "outbound":
		rows, err = tx.QueryContext(ctx,
			`SELECT DISTINCT kcu.CONSTRAINT_NAME, kcu.TABLE_SCHEMA, kcu.TABLE_NAME,
			        kcu.REFERENCED_TABLE_SCHEMA, kcu.REFERENCED_TABLE_NAME
			 FROM information_schema.KEY_COLUMN_USAGE kcu
			 WHERE kcu.TABLE_SCHEMA = ? AND kcu.TABLE_NAME = ?
			   AND kcu.REFERENCED_TABLE_NAME IS NOT NULL
			 ORDER BY kcu.REFERENCED_TABLE_SCHEMA, kcu.REFERENCED_TABLE_NAME,
			          kcu.CONSTRAINT_NAME
			 LIMIT ?`,
			database, tableName, limit,
		)
	case "inbound":
		rows, err = tx.QueryContext(ctx,
			`SELECT DISTINCT kcu.CONSTRAINT_NAME, kcu.TABLE_SCHEMA, kcu.TABLE_NAME,
			        kcu.REFERENCED_TABLE_SCHEMA, kcu.REFERENCED_TABLE_NAME
			 FROM information_schema.KEY_COLUMN_USAGE kcu
			 WHERE kcu.REFERENCED_TABLE_SCHEMA = ? AND kcu.REFERENCED_TABLE_NAME = ?
			 ORDER BY kcu.TABLE_SCHEMA, kcu.TABLE_NAME,
			          kcu.CONSTRAINT_NAME
			 LIMIT ?`,
			database, tableName, limit,
		)
	default:
		return nil, false, fmt.Errorf("unknown direction: %s", direction)
	}
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var constraints []constraintIdentity
	for rows.Next() {
		var ci constraintIdentity
		if err := rows.Scan(&ci.constraintName, &ci.srcSchema, &ci.srcTable, &ci.refSchema, &ci.refTable); err != nil {
			return nil, false, err
		}
		constraints = append(constraints, ci)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}

	// If we fetched exactly `limit` rows, there may be more — signal overflow.
	overflow := len(constraints) >= limit
	if overflow {
		// Drop the sentinel row; we only needed it for overflow detection.
		constraints = constraints[:len(constraints)-1]
	}

	return constraints, overflow, nil
}

// fetchConstraintColumns fetches all column mappings for the given constraint
// identities, joined with REFERENTIAL_CONSTRAINTS for update/delete rules.
func fetchConstraintColumns(ctx context.Context, tx *sql.Tx, database, tableName, direction string, constraints []constraintIdentity) ([]constraintColumn, error) {
	if len(constraints) == 0 {
		return nil, nil
	}

	names := make([]any, 0, len(constraints))
	placeholders := make([]string, 0, len(constraints))
	for _, ci := range constraints {
		names = append(names, ci.constraintName)
		placeholders = append(placeholders, "?")
	}
	inClause := strings.Join(placeholders, ",")

	var query string
	var args []any

	switch direction {
	case "outbound":
		query = fmt.Sprintf(
			`SELECT kcu.CONSTRAINT_NAME, kcu.COLUMN_NAME, kcu.REFERENCED_COLUMN_NAME,
			        kcu.ORDINAL_POSITION, rc.UPDATE_RULE, rc.DELETE_RULE
			 FROM information_schema.KEY_COLUMN_USAGE kcu
			 JOIN information_schema.REFERENTIAL_CONSTRAINTS rc
			   ON kcu.CONSTRAINT_NAME = rc.CONSTRAINT_NAME
			  AND kcu.TABLE_SCHEMA = rc.CONSTRAINT_SCHEMA
			 WHERE kcu.TABLE_SCHEMA = ? AND kcu.TABLE_NAME = ?
			   AND kcu.CONSTRAINT_NAME IN (%s)
			 ORDER BY kcu.CONSTRAINT_NAME, kcu.ORDINAL_POSITION`, inClause,
		)
		args = append([]any{database, tableName}, names...)

	case "inbound":
		query = fmt.Sprintf(
			`SELECT kcu.CONSTRAINT_NAME, kcu.COLUMN_NAME, kcu.REFERENCED_COLUMN_NAME,
			        kcu.ORDINAL_POSITION, rc.UPDATE_RULE, rc.DELETE_RULE
			 FROM information_schema.KEY_COLUMN_USAGE kcu
			 JOIN information_schema.REFERENTIAL_CONSTRAINTS rc
			   ON kcu.CONSTRAINT_NAME = rc.CONSTRAINT_NAME
			  AND kcu.TABLE_SCHEMA = rc.CONSTRAINT_SCHEMA
			 WHERE kcu.REFERENCED_TABLE_SCHEMA = ? AND kcu.REFERENCED_TABLE_NAME = ?
			   AND kcu.CONSTRAINT_NAME IN (%s)
			 ORDER BY kcu.CONSTRAINT_NAME, kcu.ORDINAL_POSITION`, inClause,
		)
		args = append([]any{database, tableName}, names...)
	}

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var cols []constraintColumn
	for rows.Next() {
		var c constraintColumn
		if err := rows.Scan(&c.constraintName, &c.column, &c.refColumn, &c.ordinal, &c.updateRule, &c.deleteRule); err != nil {
			return nil, err
		}
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return cols, nil
}
