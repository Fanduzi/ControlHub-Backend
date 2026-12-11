package service

import (
	"context"

	"github.com/fan/controlhub/internal/model"
)

func (s *QuerySchemaService) postgresCatalog() pgSchemaCatalog {
	if s.pgCatalog != nil {
		return s.pgCatalog
	}
	return livePGSchemaCatalog{poolCache: s.poolCache}
}

func (s *QuerySchemaService) listPGDatabases(
	ctx context.Context,
	actorID, targetID uint64,
	bound BoundTargetAccess,
	q string,
	page, pageSize int,
	includeSystem, refresh bool,
) (model.DatabaseListResponse, error) {
	if bound.pgConfig == nil {
		return model.DatabaseListResponse{}, ErrSchemaBackendError
	}
	// includeSystem stays in the key. The result is still the one fixed database.
	key := cacheKey("databases", targetID, bound.Credential.CredentialRef, bound.Credential.DatabaseName, "", "", q, page, pageSize, includeSystem)
	if !refresh {
		if cached, ok := s.cache.Get(key); ok {
			if err := s.auditSchema(ctx, actorID, targetID, auditSchemaDatabasesListed, nil); err != nil {
				return model.DatabaseListResponse{}, err
			}
			return cached.(model.DatabaseListResponse), nil
		}
	}
	val, sfErr, _ := s.cache.DoContext(ctx, key, func(sfCtx context.Context) (any, error) {
		items, pageInfo, err := s.postgresCatalog().ListFixedDatabase(sfCtx, bound.pgConfig, bound.Credential.DatabaseName, q, page, pageSize)
		if err != nil {
			return nil, err
		}
		if items == nil {
			items = []model.DatabaseSummary{}
		}
		def := bound.Credential.DatabaseName
		return model.DatabaseListResponse{
			TargetResourceID: int64(targetID),
			DefaultDatabase:  &def,
			Items:            items,
			PageInfo:         pageInfo,
		}, nil
	})
	if sfErr != nil {
		return model.DatabaseListResponse{}, s.auditSchema(ctx, actorID, targetID, auditSchemaDatabasesListed, sfErr)
	}
	resp := val.(model.DatabaseListResponse)
	s.cache.Set(key, resp)
	if err := s.auditSchema(ctx, actorID, targetID, auditSchemaDatabasesListed, nil); err != nil {
		return model.DatabaseListResponse{}, err
	}
	return resp, nil
}

func (s *QuerySchemaService) listPGSchemas(
	ctx context.Context,
	actorID, targetID uint64,
	bound BoundTargetAccess,
	q string,
	page, pageSize int,
	refresh bool,
) (model.SchemaListResponse, error) {
	if bound.pgConfig == nil {
		return model.SchemaListResponse{}, ErrSchemaBackendError
	}
	key := cacheKey("schemas", targetID, bound.Credential.CredentialRef, bound.Credential.DatabaseName, "", "", q, page, pageSize, false)
	if !refresh {
		if cached, ok := s.cache.Get(key); ok {
			if err := s.auditSchema(ctx, actorID, targetID, auditSchemaSchemasListed, nil); err != nil {
				return model.SchemaListResponse{}, err
			}
			return cached.(model.SchemaListResponse), nil
		}
	}
	val, sfErr, _ := s.cache.DoContext(ctx, key, func(sfCtx context.Context) (any, error) {
		items, pageInfo, err := s.postgresCatalog().ListSchemas(sfCtx, bound.pgConfig, bound.Credential.DatabaseName, q, page, pageSize)
		if err != nil {
			return nil, err
		}
		if items == nil {
			items = []model.SchemaSummary{}
		}
		return model.SchemaListResponse{
			TargetResourceID: int64(targetID),
			Database:         bound.Credential.DatabaseName,
			Items:            items,
			PageInfo:         pageInfo,
		}, nil
	})
	if sfErr != nil {
		return model.SchemaListResponse{}, s.auditSchema(ctx, actorID, targetID, auditSchemaSchemasListed, sfErr)
	}
	resp := val.(model.SchemaListResponse)
	s.cache.Set(key, resp)
	if err := s.auditSchema(ctx, actorID, targetID, auditSchemaSchemasListed, nil); err != nil {
		return model.SchemaListResponse{}, err
	}
	return resp, nil
}

func (s *QuerySchemaService) listPGObjects(
	ctx context.Context,
	actorID, targetID uint64,
	bound BoundTargetAccess,
	schema, kind, q string,
	page, pageSize int,
	refresh bool,
) (model.ObjectListResponse, error) {
	if bound.pgConfig == nil {
		return model.ObjectListResponse{}, ErrSchemaBackendError
	}
	if bound.Credential.DatabaseName == "" {
		return model.ObjectListResponse{}, ErrSchemaValidationFailed
	}
	schemaName, schemaErr := pgEffectiveSchema(schema, bound.Credential.DefaultSchema)
	if schemaErr != nil {
		return model.ObjectListResponse{}, s.auditSchema(ctx, actorID, targetID, auditSchemaObjectsListed, schemaErr)
	}
	key := cacheKey("objects", targetID, bound.Credential.CredentialRef, bound.Credential.DatabaseName, schemaName, kind, q, page, pageSize, false)
	if !refresh {
		if cached, ok := s.cache.Get(key); ok {
			if err := s.auditSchema(ctx, actorID, targetID, auditSchemaObjectsListed, nil); err != nil {
				return model.ObjectListResponse{}, err
			}
			return cached.(model.ObjectListResponse), nil
		}
	}
	val, sfErr, _ := s.cache.DoContext(ctx, key, func(sfCtx context.Context) (any, error) {
		pinned, items, pageInfo, err := s.postgresCatalog().ListObjects(sfCtx, bound.pgConfig, bound.Credential.DatabaseName, schemaName, bound.Credential.DefaultSchema, kind, q, page, pageSize)
		if err != nil {
			return nil, err
		}
		return model.ObjectListResponse{
			TargetResourceID: int64(targetID),
			Database:         bound.Credential.DatabaseName,
			Schema:           pinned,
			Items:            s.toModelObjects(bound.Credential.DatabaseName, pinned, items),
			PageInfo:         pageInfo,
		}, nil
	})
	if sfErr != nil {
		return model.ObjectListResponse{}, s.auditSchema(ctx, actorID, targetID, auditSchemaObjectsListed, sfErr)
	}
	resp := val.(model.ObjectListResponse)
	s.cache.Set(key, resp)
	if err := s.auditSchema(ctx, actorID, targetID, auditSchemaObjectsListed, nil); err != nil {
		return model.ObjectListResponse{}, err
	}
	return resp, nil
}

func (s *QuerySchemaService) getPGObjectDetails(
	ctx context.Context,
	actorID, targetID uint64,
	bound BoundTargetAccess,
	schema, name, kind string,
	refresh bool,
) (model.ObjectDetailResponse, error) {
	if bound.pgConfig == nil {
		return model.ObjectDetailResponse{}, ErrSchemaBackendError
	}
	if name == "" {
		return model.ObjectDetailResponse{}, ErrSchemaValidationFailed
	}
	schemaName, schemaErr := pgEffectiveSchema(schema, bound.Credential.DefaultSchema)
	if schemaErr != nil {
		return model.ObjectDetailResponse{}, s.auditSchema(ctx, actorID, targetID, auditSchemaObjectRead, schemaErr)
	}
	if refresh {
		s.cache.InvalidateTarget(targetID)
	}
	key := cacheKey("object_details", targetID, bound.Credential.CredentialRef, bound.Credential.DatabaseName, schemaName, kind, name, 0, 0, false)
	if !refresh {
		if cached, ok := s.cache.Get(key); ok {
			if err := s.auditSchema(ctx, actorID, targetID, auditSchemaObjectRead, nil); err != nil {
				return model.ObjectDetailResponse{}, err
			}
			return cached.(model.ObjectDetailResponse), nil
		}
	}
	val, sfErr, _ := s.cache.DoContext(ctx, key, func(sfCtx context.Context) (any, error) {
		resp, err := s.postgresCatalog().GetObjectDetails(sfCtx, bound.pgConfig, bound.Credential.DatabaseName, schemaName, bound.Credential.DefaultSchema, name, kind)
		if err != nil {
			return nil, err
		}
		resp.TargetResourceID = int64(targetID)
		resp.EnsureNonNilCollections()
		return resp, nil
	})
	if sfErr != nil {
		return model.ObjectDetailResponse{}, s.auditSchema(ctx, actorID, targetID, auditSchemaObjectRead, sfErr)
	}
	resp := val.(model.ObjectDetailResponse)
	s.cache.Set(key, resp)
	if err := s.auditSchema(ctx, actorID, targetID, auditSchemaObjectRead, nil); err != nil {
		return model.ObjectDetailResponse{}, err
	}
	return resp, nil
}

func (s *QuerySchemaService) getPGRelationshipMap(
	ctx context.Context,
	actorID, targetID uint64,
	bound BoundTargetAccess,
	schema, name string,
	refresh bool,
) (model.RelationshipMapResponse, error) {
	if bound.pgConfig == nil {
		return model.RelationshipMapResponse{}, ErrSchemaBackendError
	}
	schemaName, schemaErr := pgEffectiveSchema(schema, bound.Credential.DefaultSchema)
	if schemaErr != nil {
		return model.RelationshipMapResponse{}, s.auditSchema(ctx, actorID, targetID, auditSchemaRelationshipMapRead, schemaErr)
	}
	key := cacheKey("relationship_map", targetID, bound.Credential.CredentialRef, bound.Credential.DatabaseName, schemaName, name, "", 0, 0, false)
	if !refresh {
		if cached, ok := s.cache.Get(key); ok {
			if err := s.auditSchema(ctx, actorID, targetID, auditSchemaRelationshipMapRead, nil); err != nil {
				return model.RelationshipMapResponse{}, err
			}
			return cached.(model.RelationshipMapResponse), nil
		}
	}
	val, sfErr, _ := s.cache.DoContext(ctx, key, func(sfCtx context.Context) (any, error) {
		resp, err := s.postgresCatalog().GetRelationshipMap(sfCtx, bound.pgConfig, bound.Credential.DatabaseName, schemaName, bound.Credential.DefaultSchema, name)
		if err != nil {
			return nil, err
		}
		resp.TargetResourceID = int64(targetID)
		resp.EnsureNonNilCollections()
		return resp, nil
	})
	if sfErr != nil {
		return model.RelationshipMapResponse{}, s.auditSchema(ctx, actorID, targetID, auditSchemaRelationshipMapRead, sfErr)
	}
	resp := val.(model.RelationshipMapResponse)
	s.cache.Set(key, resp)
	if err := s.auditSchema(ctx, actorID, targetID, auditSchemaRelationshipMapRead, nil); err != nil {
		return model.RelationshipMapResponse{}, err
	}
	return resp, nil
}

// pgEffectiveSchema is the namespace used for the cache key, the catalog call,
// and the response. An omitted schema is the connection default. It is not a
// stable empty identity, and it does not fall back to public.
func pgEffectiveSchema(explicit, fallback string) (string, error) {
	name := explicit
	if name == "" {
		name = fallback
	}
	if name == "" {
		return "", ErrSchemaValidationFailed
	}
	return name, nil
}

// pgTableDefinition connects and pins the schema, then refuses definition SQL.
// A down server, missing schema, or unusable schema is not reported as unsupported.
func (s *QuerySchemaService) pgTableDefinition(
	ctx context.Context,
	actorID, targetID uint64,
	bound BoundTargetAccess,
	schema string,
) (model.TableDefinitionResponse, error) {
	if bound.pgConfig == nil {
		_ = s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaTableDefinitionRead, "failed")
		return model.TableDefinitionResponse{}, ErrSchemaBackendError
	}
	if err := s.postgresCatalog().ProbeDefinition(ctx, bound.pgConfig, bound.Credential.DatabaseName, schema, bound.Credential.DefaultSchema); err != nil {
		_ = s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaTableDefinitionRead, "failed")
		return model.TableDefinitionResponse{}, mapPGSchemaError(err)
	}
	_ = s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaTableDefinitionRead, "failed")
	return model.TableDefinitionResponse{}, ErrSchemaObjectDefinitionUnsupported
}

func (s *QuerySchemaService) auditSchema(ctx context.Context, actorID, targetID uint64, event string, failed error) error {
	if failed != nil {
		_ = s.audit.InsertAuditEvent(ctx, actorID, targetID, event, "failed")
		return mapPGSchemaError(failed)
	}
	if err := s.audit.InsertAuditEvent(ctx, actorID, targetID, event, "success"); err != nil {
		return ErrSchemaBackendError
	}
	return nil
}
