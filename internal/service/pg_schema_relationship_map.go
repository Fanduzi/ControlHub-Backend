package service

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

func pgForeignKeys(ctx context.Context, tx pgx.Tx, database string, oid uint32) ([]model.ForeignKeyDetail, bool, error) {
	rows, err := tx.Query(ctx, `
		SELECT con.conname,
		       rn.nspname,
		       rc.relname,
		       con.conkey,
		       con.confkey,
		       con.confupdtype::text,
		       con.confdeltype::text,
		       con.conrelid,
		       con.confrelid
		FROM pg_catalog.pg_constraint con
		JOIN pg_catalog.pg_class rc ON rc.oid = con.confrelid
		JOIN pg_catalog.pg_namespace rn ON rn.oid = rc.relnamespace
		WHERE con.contype = 'f' AND con.conrelid = $1
		ORDER BY con.conname`, oid)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	type pendingFK struct {
		fk pgConstraint
		n  int
	}
	pending := []pendingFK{}
	truncated := false
	pairs := 0
	for rows.Next() {
		fk, n, err := scanPGConstraint(rows)
		if err != nil {
			return nil, false, err
		}
		if pairs >= schemaMaxFKColumnPairs || n > schemaMaxFKColumnPairs-pairs {
			truncated = true
			continue
		}
		pending = append(pending, pendingFK{fk: fk, n: n})
		pairs += n
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	// Column lookup uses the same connection. pgx rejects it while rows are open.
	rows.Close()
	fks := []model.ForeignKeyDetail{}
	for _, item := range pending {
		detail, err := pgConstraintDetail(ctx, tx, database, item.fk)
		if err != nil {
			return nil, false, err
		}
		fks = append(fks, detail)
	}
	return fks, truncated, nil
}

type pgConstraint struct {
	name      string
	refSchema string
	refTable  string
	conKey    []int16
	confKey   []int16
	onUpdate  string
	onDelete  string
	conRel    uint32
	confRel   uint32
	localSch  string
	localName string
}

type pgConstraintScanner interface {
	Scan(dest ...any) error
}

func scanPGConstraint(row pgConstraintScanner) (pgConstraint, int, error) {
	var fk pgConstraint
	if err := row.Scan(&fk.name, &fk.refSchema, &fk.refTable, &fk.conKey, &fk.confKey, &fk.onUpdate, &fk.onDelete, &fk.conRel, &fk.confRel); err != nil {
		return pgConstraint{}, 0, err
	}
	return fk, len(fk.conKey), nil
}

func pgConstraintDetail(ctx context.Context, tx pgx.Tx, database string, fk pgConstraint) (model.ForeignKeyDetail, error) {
	cols, err := pgColumnsInOrder(ctx, tx, fk.conRel, fk.conKey)
	if err != nil {
		return model.ForeignKeyDetail{}, err
	}
	refCols, err := pgColumnsInOrder(ctx, tx, fk.confRel, fk.confKey)
	if err != nil {
		return model.ForeignKeyDetail{}, err
	}
	if len(cols) != len(refCols) || len(cols) == 0 {
		return model.ForeignKeyDetail{}, ErrSchemaBackendError
	}
	return model.ForeignKeyDetail{
		Name:               fk.name,
		Columns:            cols,
		ReferencedDatabase: database,
		ReferencedSchema:   fk.refSchema,
		ReferencedObject:   fk.refTable,
		ReferencedColumns:  refCols,
		OnUpdate:           pgFKAction(fk.onUpdate),
		OnDelete:           pgFKAction(fk.onDelete),
	}, nil
}

func pgRelationshipMap(ctx context.Context, tx pgx.Tx, database, schema, name string, rootOID uint32) (model.RelationshipMapResponse, error) {
	rows, err := tx.Query(ctx, `
		SELECT con.conname,
		       ln.nspname,
		       lc.relname,
		       rn.nspname,
		       rc.relname,
		       con.conkey,
		       con.confkey,
		       con.confupdtype::text,
		       con.confdeltype::text,
		       con.conrelid,
		       con.confrelid
		FROM pg_catalog.pg_constraint con
		JOIN pg_catalog.pg_class lc ON lc.oid = con.conrelid
		JOIN pg_catalog.pg_namespace ln ON ln.oid = lc.relnamespace
		JOIN pg_catalog.pg_class rc ON rc.oid = con.confrelid
		JOIN pg_catalog.pg_namespace rn ON rn.oid = rc.relnamespace
		WHERE con.contype = 'f'
		  AND (con.conrelid = $1 OR con.confrelid = $1)
		ORDER BY con.conname`, rootOID)
	if err != nil {
		return model.RelationshipMapResponse{}, err
	}
	defer rows.Close()

	pending := []pgConstraint{}
	for rows.Next() {
		var fk pgConstraint
		if err := rows.Scan(&fk.name, &fk.localSch, &fk.localName, &fk.refSchema, &fk.refTable, &fk.conKey, &fk.confKey, &fk.onUpdate, &fk.onDelete, &fk.conRel, &fk.confRel); err != nil {
			return model.RelationshipMapResponse{}, err
		}
		pending = append(pending, fk)
	}
	if err := rows.Err(); err != nil {
		return model.RelationshipMapResponse{}, err
	}
	// Column lookup uses the same connection. pgx rejects it while rows are open.
	rows.Close()
	b := pgMapBuilder{
		database: database,
		index:    map[string]string{},
	}
	rootID, ok := b.add(schema, name, model.RelationshipMapRoleRoot)
	if !ok {
		return model.RelationshipMapResponse{}, ErrSchemaBackendError
	}
	for _, fk := range pending {
		if err := b.addEdge(ctx, tx, rootOID, rootID, fk); err != nil {
			return model.RelationshipMapResponse{}, err
		}
	}
	if len(b.nodes) == 0 {
		return model.RelationshipMapResponse{}, ErrSchemaBackendError
	}
	resp := model.RelationshipMapResponse{
		Root:      b.nodes[0],
		Nodes:     b.nodes,
		Edges:     b.edges,
		Truncated: b.truncated,
	}
	if resp.Edges == nil {
		resp.Edges = []model.RelationshipMapEdge{}
	}
	return resp, nil
}

type pgMapBuilder struct {
	database  string
	nodes     []model.RelationshipMapNode
	edges     []model.RelationshipMapEdge
	index     map[string]string
	truncated bool
}

func (b *pgMapBuilder) add(schema, name string, role model.RelationshipMapRole) (string, bool) {
	key := schema + "\x00" + name
	if id, ok := b.index[key]; ok {
		return id, true
	}
	if len(b.nodes) >= model.RelationshipMapMaxNodes {
		b.truncated = true
		return "", false
	}
	id := "n" + pgItoa(len(b.nodes))
	b.nodes = append(b.nodes, model.RelationshipMapNode{
		ID:       id,
		Database: b.database,
		Schema:   schema,
		Name:     name,
		Kind:     model.ObjectKindTable,
		Role:     role,
	})
	b.index[key] = id
	return id, true
}

func (b *pgMapBuilder) addEdge(ctx context.Context, tx pgx.Tx, rootOID uint32, rootID string, fk pgConstraint) error {
	if len(b.edges) >= model.RelationshipMapMaxEdges {
		b.truncated = true
		return nil
	}
	cols, err := pgColumnsInOrder(ctx, tx, fk.conRel, fk.conKey)
	if err != nil {
		return err
	}
	refCols, err := pgColumnsInOrder(ctx, tx, fk.confRel, fk.confKey)
	if err != nil {
		return err
	}
	if len(cols) == 0 || len(cols) != len(refCols) {
		return ErrSchemaBackendError
	}
	var (
		sourceID, targetID string
		direction          model.RelationshipMapDirection
		ok                 bool
	)
	if fk.conRel == rootOID {
		sourceID = rootID
		targetID, ok = b.add(fk.refSchema, fk.refTable, model.RelationshipMapRoleRelated)
		direction = model.RelationshipMapDirectionOutbound
	} else {
		sourceID, ok = b.add(fk.localSch, fk.localName, model.RelationshipMapRoleRelated)
		targetID = rootID
		direction = model.RelationshipMapDirectionInbound
	}
	if !ok {
		b.truncated = true
		return nil
	}
	b.edges = append(b.edges, model.RelationshipMapEdge{
		ID:                "e" + pgItoa(len(b.edges)),
		Direction:         direction,
		SourceID:          sourceID,
		TargetID:          targetID,
		Columns:           cols,
		ReferencedColumns: refCols,
		OnUpdate:          pgFKAction(fk.onUpdate),
		OnDelete:          pgFKAction(fk.onDelete),
	})
	return nil
}

func pgColumnsInOrder(ctx context.Context, tx pgx.Tx, rel uint32, nums []int16) ([]string, error) {
	if len(nums) == 0 {
		return nil, ErrSchemaBackendError
	}
	rows, err := tx.Query(ctx, `
		SELECT a.attnum, a.attname
		FROM pg_catalog.pg_attribute a
		WHERE a.attrelid = $1 AND a.attnum = ANY($2::smallint[])`, rel, nums)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := map[int16]string{}
	for rows.Next() {
		var n int16
		var name string
		if err := rows.Scan(&n, &name); err != nil {
			return nil, err
		}
		names[n] = name
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(nums))
	for _, n := range nums {
		name, ok := names[n]
		if !ok || n <= 0 {
			return nil, ErrSchemaBackendError
		}
		out = append(out, name)
	}
	return out, nil
}
