package service

import "github.com/fan/controlhub/internal/model"

// toModelDatabases converts inspector DatabaseSummary to model.DatabaseSummary.
func (s *QuerySchemaService) toModelDatabases(items []DatabaseSummary) []model.DatabaseSummary {
	result := make([]model.DatabaseSummary, len(items))
	for i, d := range items {
		result[i] = model.DatabaseSummary{Name: d.Name}
	}
	return result
}

// toModelObjects converts inspector ObjectSummary to model.ObjectSummary.
func (s *QuerySchemaService) toModelObjects(database, schema string, items []ObjectSummary) []model.ObjectSummary {
	result := make([]model.ObjectSummary, len(items))
	for i, o := range items {
		result[i] = model.ObjectSummary{
			Database: database,
			Schema:   schema,
			Name:     o.Name,
			Kind:     model.ObjectKind(o.Kind),
		}
	}
	return result
}

// toModelObjectDetail converts inspector ObjectDetail to model.ObjectDetailResponse.
// All declared collections (including nested index/FK column lists) are non-nil
// empty slices when empty so JSON never emits null for OpenAPI required arrays.
func (s *QuerySchemaService) toModelObjectDetail(targetID uint64, database string, detail *ObjectDetail) model.ObjectDetailResponse {
	resp := model.ObjectDetailResponse{
		TargetResourceID: int64(targetID),
		Database:         database,
		Schema:           detail.Schema,
		Name:             detail.Name,
		Kind:             model.ObjectKind(detail.Kind),
		Columns:          make([]model.ColumnDetail, 0, len(detail.Columns)),
		Indexes:          make([]model.IndexDetail, 0, len(detail.Indexes)),
		ForeignKeys:      make([]model.ForeignKeyDetail, 0, len(detail.ForeignKeys)),
	}
	for _, c := range detail.Columns {
		resp.Columns = append(resp.Columns, model.ColumnDetail{
			Name:            c.Name,
			DatabaseType:    c.Type,
			OrdinalPosition: c.Position,
			Nullable:        c.Nullable == "YES",
			PrimaryKey:      c.Key == "PRI",
			AutoIncrement:   c.Extra == "auto_increment",
		})
	}
	for _, idx := range detail.Indexes {
		md := model.IndexDetail{
			Name:    idx.Name,
			Unique:  !idx.NonUnique,
			Primary: idx.Primary || idx.Name == "PRIMARY",
			Columns: make([]string, 0, len(idx.Columns)),
		}
		for _, ic := range idx.Columns {
			md.Columns = append(md.Columns, ic.Name)
		}
		resp.Indexes = append(resp.Indexes, md)
	}
	for _, fk := range detail.ForeignKeys {
		fd := model.ForeignKeyDetail{
			Name:              fk.Name,
			OnUpdate:          fk.UpdateRule,
			OnDelete:          fk.DeleteRule,
			Columns:           make([]string, 0, len(fk.Columns)),
			ReferencedColumns: make([]string, 0, len(fk.Columns)),
		}
		for _, fc := range fk.Columns {
			fd.Columns = append(fd.Columns, fc.Column)
			fd.ReferencedDatabase = fc.ReferencedSchema
			fd.ReferencedSchema = fc.ReferencedNamespace
			fd.ReferencedObject = fc.ReferencedTable
			fd.ReferencedColumns = append(fd.ReferencedColumns, fc.ReferencedColumn)
		}
		resp.ForeignKeys = append(resp.ForeignKeys, fd)
	}
	if detail.Truncated {
		resp.Truncated = model.TruncationFlags{
			Columns:     len(detail.Columns) >= schemaMaxColumns,
			Indexes:     len(detail.Indexes) >= schemaMaxIndexColumns,
			ForeignKeys: len(detail.ForeignKeys) >= schemaMaxFKColumnPairs,
		}
	}
	resp.EnsureNonNilCollections()
	return resp
}

func (s *QuerySchemaService) toModelRelationshipMap(targetID int64, result *RelationshipMapResult) model.RelationshipMapResponse {
	nodes := make([]model.RelationshipMapNode, len(result.Nodes))
	for i, n := range result.Nodes {
		nodes[i] = model.RelationshipMapNode{
			ID:       n.ID,
			Database: n.Database,
			Schema:   n.Schema,
			Name:     n.Name,
			Kind:     model.ObjectKind(n.Kind),
			Role:     model.RelationshipMapRole(n.Role),
		}
	}
	edges := make([]model.RelationshipMapEdge, len(result.Edges))
	for i, e := range result.Edges {
		cols := make([]string, len(e.Columns))
		copy(cols, e.Columns)
		refCols := make([]string, len(e.ReferencedColumns))
		copy(refCols, e.ReferencedColumns)
		edges[i] = model.RelationshipMapEdge{
			ID:                e.ID,
			Direction:         model.RelationshipMapDirection(e.Direction),
			SourceID:          e.SourceID,
			TargetID:          e.TargetID,
			Columns:           cols,
			ReferencedColumns: refCols,
			OnUpdate:          e.OnUpdate,
			OnDelete:          e.OnDelete,
		}
	}
	resp := model.RelationshipMapResponse{
		TargetResourceID: targetID,
		Root:             nodes[0],
		Nodes:            nodes,
		Edges:            edges,
		Truncated:        result.Truncated,
	}
	resp.EnsureNonNilCollections()
	return resp
}
