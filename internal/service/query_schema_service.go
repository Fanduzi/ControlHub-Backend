// Package service provides the QuerySchemaService which orchestrates schema
// metadata introspection: it gates on target access, caches results, calls the
// inspector when needed, and writes audit events for every attempt.
package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	drivermysql "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

// Sentinel errors for the schema metadata service. They map to controlled HTTP
// responses and never carry a DSN, host, port, or secret.
var (
	ErrSchemaValidationFailed            = errors.New("schema validation failed")
	ErrSchemaNotAllowed                  = errors.New("schema access not allowed")
	ErrSchemaTargetNotFound              = errors.New("schema target not found")
	ErrSchemaObjectNotFound              = errors.New("schema object not found")
	ErrSchemaDefinitionNotSupported      = errors.New("schema definition not supported")
	ErrSchemaRelationshipNotSupported    = errors.New("relationship map not supported for this object type")
	ErrSchemaTimeout                     = errors.New("schema query timed out")
	ErrSchemaBackendError                = errors.New("schema backend error")
	ErrSchemaConnectionNotFound          = errors.New("query connection not found")
	ErrSchemaConnectionDisabled          = errors.New("query connection disabled")
	ErrSchemaBindingMismatch             = errors.New("dsn binding mismatch")
	ErrSchemaNotFound                    = errors.New("schema not found")
	ErrSchemaNotUsable                   = errors.New("query schema not usable")
	ErrQueryObjectNotFound               = errors.New("query object not found")
	ErrSchemaObjectDefinitionUnsupported = errors.New("query object definition unsupported")
)

// Fixed audit event type strings for schema operations.
const (
	auditSchemaDatabasesListed     = "query.schema.databases.listed"
	auditSchemaSchemasListed       = "query.schema.schemas.listed"
	auditSchemaObjectsListed       = "query.schema.objects.listed"
	auditSchemaObjectRead          = "query.schema.object.read"
	auditSchemaTableDefinitionRead = "query.schema.table_definition.read"
	auditSchemaRelationshipMapRead = "query.schema.relationship_map.read"
)

// QuerySchemaService orchestrates schema metadata introspection. It resolves
// target access via the shared TargetAccessResolver, caches results in a
// bounded in-memory cache, calls the inspector when needed, and writes one
// audit event per request attempt.
type QuerySchemaService struct {
	access    *TargetAccessResolver
	inspector QuerySchemaInspector
	cache     *QuerySchemaCache
	audit     QueryExecutionRepository
	clock     Clock
	poolCache *TargetPoolCache
	// pgCatalog is nil in production. Tests set it to avoid a live pool.
	pgCatalog pgSchemaCatalog
	dataDict  DataDictionaryCatalogReader
}

// WithTargetPoolCache enables bounded target connection pool reuse for
// PostgreSQL schema browsing and cross-target catalog search.
func (s *QuerySchemaService) WithTargetPoolCache(cache *TargetPoolCache) *QuerySchemaService {
	s.poolCache = cache
	return s
}

// WithDataDictionaryReader wires optional team business notes and personal
// favorite table enrichment into SearchCatalog.
func (s *QuerySchemaService) WithDataDictionaryReader(reader DataDictionaryCatalogReader) *QuerySchemaService {
	s.dataDict = reader
	return s
}

// NewQuerySchemaService wires the service with its dependencies.
func NewQuerySchemaService(
	access *TargetAccessResolver,
	inspector QuerySchemaInspector,
	cache *QuerySchemaCache,
	audit QueryExecutionRepository,
	clock Clock,
) *QuerySchemaService {
	return &QuerySchemaService{
		access:    access,
		inspector: inspector,
		cache:     cache,
		audit:     audit,
		clock:     clock,
	}
}

// ListDatabases returns databases for a target. It resolves target access,
// checks the cache, calls the inspector if needed, writes audit, and returns
// the response.
func (s *QuerySchemaService) ListDatabases(
	ctx context.Context,
	actorID, targetID uint64,
	database, q string,
	page, pageSize int,
	includeSystem, refresh bool,
) (model.DatabaseListResponse, error) {
	// 1. Resolve target access. database selects a PostgreSQL connection.
	// MySQL/TiDB ignore it and keep the legacy empty credential key.
	bound, err := s.access.ResolveMetadata(ctx, actorID, targetID, database)
	if err != nil {
		return model.DatabaseListResponse{}, s.mapAccessError(err)
	}
	if isPGEngine(bound.Target.ConnectionContext.Engine) {
		return s.listPGDatabases(ctx, actorID, targetID, bound, q, page, pageSize, includeSystem, refresh)
	}

	// 2. Check cache (unless refresh). The MySQL key stays database-empty so
	// an optional selector cannot split or collide with the existing entry.
	key := cacheKey("databases", targetID, bound.Credential.CredentialRef, "", "", "", q, page, pageSize, includeSystem)
	if !refresh {
		if cached, ok := s.cache.Get(key); ok {
			// Cache hit — still write audit.
			if aErr := s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaDatabasesListed, "success"); aErr != nil {
				return model.DatabaseListResponse{}, fmt.Errorf("%w: %v", ErrSchemaBackendError, aErr)
			}
			return cached.(model.DatabaseListResponse), nil
		}
	}

	// 3. Call inspector (with singleflight coalescing).
	var resp model.DatabaseListResponse
	val, sfErr, _ := s.cache.DoContext(ctx, key, func(sfCtx context.Context) (any, error) {
		items, pageInfo, iErr := s.inspector.ListDatabases(sfCtx, bound.dsn, q, includeSystem, page, pageSize)
		if iErr != nil {
			return nil, iErr
		}
		// The default database is the one named in the credential DSN. The DSN
		// is part of the cache key via the credential ref, so the cached value
		// stays bound to the credential that produced it. A DSN without a
		// database name (or one that fails to parse) leaves it null; the parse
		// failure is intentionally swallowed so DSN text never surfaces.
		databaseItems := s.toModelDatabases(items)
		var defaultDatabase *string
		if cfg, pErr := drivermysql.ParseDSN(bound.dsn); pErr == nil && cfg.DBName != "" {
			def := cfg.DBName
			defaultDatabase = &def
			for i := range databaseItems {
				if databaseItems[i].Name == def {
					databaseItems[i].IsDefault = true
				}
			}
		}
		return model.DatabaseListResponse{
			TargetResourceID: int64(targetID),
			DefaultDatabase:  defaultDatabase,
			Items:            databaseItems,
			PageInfo:         pageInfo,
		}, nil
	})
	if sfErr != nil {
		// Write audit for failed attempt.
		_ = s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaDatabasesListed, "failed")
		return model.DatabaseListResponse{}, s.mapInspectorError(sfErr)
	}
	resp = val.(model.DatabaseListResponse)

	// 4. Cache the result.
	s.cache.Set(key, resp)

	// 5. Write audit.
	if aErr := s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaDatabasesListed, "success"); aErr != nil {
		return model.DatabaseListResponse{}, fmt.Errorf("%w: %v", ErrSchemaBackendError, aErr)
	}

	return resp, nil
}

// ListSchemas returns the user schemas of one PostgreSQL connection.
// database selects that connection. Other engines are rejected.
func (s *QuerySchemaService) ListSchemas(
	ctx context.Context,
	actorID, targetID uint64,
	database, q string,
	page, pageSize int,
	refresh bool,
) (model.SchemaListResponse, error) {
	bound, err := s.access.ResolveMetadata(ctx, actorID, targetID, database)
	if err != nil {
		return model.SchemaListResponse{}, s.mapAccessError(err)
	}
	if !isPGEngine(bound.Target.ConnectionContext.Engine) {
		return model.SchemaListResponse{}, ErrSchemaValidationFailed
	}
	return s.listPGSchemas(ctx, actorID, targetID, bound, q, page, pageSize, refresh)
}

// ListObjects returns tables and views for one database. PostgreSQL also pins
// a schema. MySQL and TiDB reject a non-empty schema.
func (s *QuerySchemaService) ListObjects(
	ctx context.Context,
	actorID, targetID uint64,
	database, schema, kind, q string,
	page, pageSize int,
	refresh bool,
) (model.ObjectListResponse, error) {
	// 1. Resolve target access.
	bound, err := s.access.ResolveMetadata(ctx, actorID, targetID, database)
	if err != nil {
		return model.ObjectListResponse{}, s.mapAccessError(err)
	}
	if isPGEngine(bound.Target.ConnectionContext.Engine) {
		return s.listPGObjects(ctx, actorID, targetID, bound, schema, kind, q, page, pageSize, refresh)
	}

	// 1b. Validate database is not empty. A schema is a PostgreSQL namespace.
	if database == "" || schema != "" {
		return model.ObjectListResponse{}, ErrSchemaValidationFailed
	}

	// 2. Check cache (unless refresh).
	key := cacheKey("objects", targetID, bound.Credential.CredentialRef, database, "", kind, q, page, pageSize, false)
	if !refresh {
		if cached, ok := s.cache.Get(key); ok {
			if aErr := s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaObjectsListed, "success"); aErr != nil {
				return model.ObjectListResponse{}, fmt.Errorf("%w: %v", ErrSchemaBackendError, aErr)
			}
			return cached.(model.ObjectListResponse), nil
		}
	}

	// 3. Call inspector (with singleflight coalescing).
	var resp model.ObjectListResponse
	val, sfErr, _ := s.cache.DoContext(ctx, key, func(sfCtx context.Context) (any, error) {
		items, pageInfo, iErr := s.inspector.ListObjects(sfCtx, bound.dsn, database, kind, q, page, pageSize)
		if iErr != nil {
			return nil, iErr
		}
		return model.ObjectListResponse{
			TargetResourceID: int64(targetID),
			Database:         database,
			Items:            s.toModelObjects(database, "", items),
			PageInfo:         pageInfo,
		}, nil
	})
	if sfErr != nil {
		_ = s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaObjectsListed, "failed")
		return model.ObjectListResponse{}, s.mapInspectorError(sfErr)
	}
	resp = val.(model.ObjectListResponse)

	// 4. Cache the result.
	s.cache.Set(key, resp)

	// 5. Write audit.
	if aErr := s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaObjectsListed, "success"); aErr != nil {
		return model.ObjectListResponse{}, fmt.Errorf("%w: %v", ErrSchemaBackendError, aErr)
	}

	return resp, nil
}

// ObjectDetails is Schema Inspection for Related Record Navigation: actor and
// target, never a caller-supplied DSN. Inspector errors (including cancel and
// deadline) are returned as-is so navigation can classify them.
func (s *QuerySchemaService) ObjectDetails(ctx context.Context, actorID, targetID uint64, database, name, kind string) (*ObjectDetail, error) {
	bound, err := s.access.Resolve(ctx, actorID, targetID)
	if err != nil {
		return nil, err
	}
	return s.inspector.GetObjectDetails(ctx, bound.dsn, database, name, kind)
}

// GetObjectDetails returns full column, index, and foreign-key metadata for a
// single table or view.
func (s *QuerySchemaService) GetObjectDetails(
	ctx context.Context,
	actorID, targetID uint64,
	database, schema, name, kind string,
	refresh bool,
) (model.ObjectDetailResponse, error) {
	// 1. Resolve target access.
	bound, err := s.access.ResolveMetadata(ctx, actorID, targetID, database)
	if err != nil {
		return model.ObjectDetailResponse{}, s.mapAccessError(err)
	}
	if isPGEngine(bound.Target.ConnectionContext.Engine) {
		return s.getPGObjectDetails(ctx, actorID, targetID, bound, schema, name, kind, refresh)
	}

	// 1b. Validate database is not empty. Schema is PostgreSQL-only.
	if database == "" || schema != "" {
		return model.ObjectDetailResponse{}, ErrSchemaValidationFailed
	}

	// 2. Check cache (unless refresh).
	if refresh {
		s.cache.InvalidateTarget(targetID)
	}
	key := cacheKey("object_details", targetID, bound.Credential.CredentialRef, database, "", kind, name, 0, 0, false)
	if !refresh {
		if cached, ok := s.cache.Get(key); ok {
			if aErr := s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaObjectRead, "success"); aErr != nil {
				return model.ObjectDetailResponse{}, fmt.Errorf("%w: %v", ErrSchemaBackendError, aErr)
			}
			return cached.(model.ObjectDetailResponse), nil
		}
	}

	// 3. Call inspector (with singleflight coalescing).
	var resp model.ObjectDetailResponse
	val, sfErr, _ := s.cache.DoContext(ctx, key, func(sfCtx context.Context) (any, error) {
		detail, iErr := s.inspector.GetObjectDetails(sfCtx, bound.dsn, database, name, kind)
		if iErr != nil {
			return nil, iErr
		}
		return s.toModelObjectDetail(targetID, database, detail), nil
	})
	if sfErr != nil {
		_ = s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaObjectRead, "failed")
		return model.ObjectDetailResponse{}, s.mapInspectorError(sfErr)
	}
	resp = val.(model.ObjectDetailResponse)

	// 4. Cache the result.
	s.cache.Set(key, resp)

	// 5. Write audit.
	if aErr := s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaObjectRead, "success"); aErr != nil {
		return model.ObjectDetailResponse{}, fmt.Errorf("%w: %v", ErrSchemaBackendError, aErr)
	}

	return resp, nil
}

// GetRelationshipMap returns direct inbound and outbound foreign-key
// relationships for one base table.
func (s *QuerySchemaService) GetRelationshipMap(
	ctx context.Context,
	actorID, targetID uint64,
	database, schema, name string,
	refresh bool,
) (model.RelationshipMapResponse, error) {
	// 1. Resolve target access.
	bound, err := s.access.ResolveMetadata(ctx, actorID, targetID, database)
	if err != nil {
		return model.RelationshipMapResponse{}, s.mapAccessError(err)
	}

	// 2. Validate required parameters.
	if database == "" || name == "" {
		return model.RelationshipMapResponse{}, ErrSchemaValidationFailed
	}
	if isPGEngine(bound.Target.ConnectionContext.Engine) {
		return s.getPGRelationshipMap(ctx, actorID, targetID, bound, schema, name, refresh)
	}
	// Schema is a PostgreSQL namespace. Reject it before the engine gate so
	// TiDB does not report "unsupported" for a parameter it cannot accept.
	if schema != "" {
		return model.RelationshipMapResponse{}, ErrSchemaValidationFailed
	}

	// 2b. Gate by engine: only MySQL is supported for relationship maps.
	if !strings.EqualFold(bound.Target.ConnectionContext.Engine, "mysql") {
		_ = s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaRelationshipMapRead, "failed")
		return model.RelationshipMapResponse{}, ErrSchemaRelationshipNotSupported
	}

	// 3. Check cache (unless refresh).
	key := cacheKey("relationship_map", targetID, bound.Credential.CredentialRef, database, "", name, "", 0, 0, false)
	if !refresh {
		if cached, ok := s.cache.Get(key); ok {
			if aErr := s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaRelationshipMapRead, "success"); aErr != nil {
				return model.RelationshipMapResponse{}, ErrSchemaBackendError
			}
			return cached.(model.RelationshipMapResponse), nil
		}
	}

	// 4. Call inspector (with singleflight coalescing).
	var resp model.RelationshipMapResponse
	val, sfErr, _ := s.cache.DoContext(ctx, key, func(sfCtx context.Context) (any, error) {
		result, iErr := s.inspector.GetRelationshipMap(sfCtx, bound.dsn, database, name)
		if iErr != nil {
			return nil, iErr
		}
		return s.toModelRelationshipMap(int64(targetID), result), nil
	})
	if sfErr != nil {
		_ = s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaRelationshipMapRead, "failed")
		return model.RelationshipMapResponse{}, s.mapRelationshipMapError(sfErr)
	}
	resp = val.(model.RelationshipMapResponse)

	// 5. Cache the result.
	s.cache.Set(key, resp)

	// 6. Write audit.
	if aErr := s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaRelationshipMapRead, "success"); aErr != nil {
		return model.RelationshipMapResponse{}, ErrSchemaBackendError
	}

	return resp, nil
}

// GetTableDefinition returns a governed, bounded MySQL SHOW CREATE TABLE
// result for a single verified base table. It resolves target access, verifies
// the object is a BASE TABLE via parameterized information_schema lookup, then
// executes SHOW CREATE TABLE with server-side quoted identifiers. Definition
// text is request-ephemeral: never cached, persisted, logged, or placed in
// query history.
func (s *QuerySchemaService) GetTableDefinition(
	ctx context.Context,
	actorID, targetID uint64,
	database, schema, name string,
) (model.TableDefinitionResponse, error) {
	// 1. Resolve target access.
	bound, err := s.access.ResolveMetadata(ctx, actorID, targetID, database)
	if err != nil {
		return model.TableDefinitionResponse{}, s.mapAccessError(err)
	}

	// 2. Validate required parameters.
	if database == "" || name == "" {
		return model.TableDefinitionResponse{}, ErrSchemaValidationFailed
	}
	if isPGEngine(bound.Target.ConnectionContext.Engine) {
		return s.pgTableDefinition(ctx, actorID, targetID, bound, schema)
	}
	if schema != "" {
		return model.TableDefinitionResponse{}, ErrSchemaValidationFailed
	}

	// 3. Call inspector directly — no cache for table definitions.
	def, iErr := s.inspector.GetTableDefinition(ctx, bound.dsn, database, name)
	if iErr != nil {
		// Write audit for failed attempt.
		_ = s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaTableDefinitionRead, "failed")
		return model.TableDefinitionResponse{}, s.mapTableDefinitionError(iErr)
	}

	// 4. Write audit for successful attempt.
	if aErr := s.audit.InsertAuditEvent(ctx, actorID, targetID, auditSchemaTableDefinitionRead, "success"); aErr != nil {
		return model.TableDefinitionResponse{}, ErrSchemaBackendError
	}

	// 5. Build response.
	return model.TableDefinitionResponse{
		TargetResourceID: int64(targetID),
		Database:         database,
		Name:             name,
		Kind:             model.ObjectKindTable,
		Dialect:          "mysql",
		Definition:       def.Definition,
		Truncated:        def.Truncated,
	}, nil
}

// mapAccessError maps a target-access error to a controlled schema sentinel.
func (s *QuerySchemaService) mapAccessError(err error) error {
	switch {
	case errors.Is(err, ErrQueryTargetNotFound):
		return ErrSchemaTargetNotFound
	case errors.Is(err, ErrSchemaValidationFailed),
		errors.Is(err, ErrSchemaConnectionNotFound),
		errors.Is(err, ErrSchemaConnectionDisabled),
		errors.Is(err, ErrSchemaBindingMismatch),
		errors.Is(err, ErrSchemaNotFound),
		errors.Is(err, ErrSchemaNotUsable),
		errors.Is(err, ErrPGVersionUnsupported):
		return err
	default:
		// Unsupported engine, missing credential, policy block, and secret
		// failure stay a single not-allowed sentinel. The original text is
		// not forwarded: it can carry a resolver detail.
		return ErrSchemaNotAllowed
	}
}

// mapInspectorError maps a raw inspector error to a controlled schema sentinel.
func (s *QuerySchemaService) mapInspectorError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return ErrSchemaTimeout
	}
	return ErrSchemaBackendError
}

// mapTableDefinitionError maps a raw inspector error from GetTableDefinition
// to a controlled schema sentinel. It preserves ErrSchemaObjectNotFound and
// ErrSchemaDefinitionNotSupported.
func (s *QuerySchemaService) mapTableDefinitionError(err error) error {
	if errors.Is(err, ErrSchemaObjectNotFound) {
		return ErrSchemaObjectNotFound
	}
	if errors.Is(err, ErrSchemaDefinitionNotSupported) {
		return ErrSchemaDefinitionNotSupported
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return ErrSchemaTimeout
	}
	return ErrSchemaBackendError
}

// mapRelationshipMapError maps a raw inspector error from GetRelationshipMap
// to a controlled schema sentinel.
func (s *QuerySchemaService) mapRelationshipMapError(err error) error {
	if errors.Is(err, ErrSchemaDefinitionNotSupported) {
		return ErrSchemaRelationshipNotSupported
	}
	if errors.Is(err, ErrSchemaObjectNotFound) {
		return ErrSchemaObjectNotFound
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return ErrSchemaTimeout
	}
	return ErrSchemaBackendError
}
