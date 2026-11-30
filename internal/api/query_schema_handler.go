// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// querySchemaAPI is the handler-level interface the schema service satisfies.
// Depending on the small interface (not the concrete struct) keeps handlers thin
// and lets handler tests substitute a stub. The actor is never accepted from
// query params — it is read from the auth middleware context.
type querySchemaAPI interface {
	SearchCatalog(ctx context.Context, actorID uint64, targets *service.QueryTargetService, environmentID uint64, term string) (model.SchemaCatalogSearchResponse, error)
	ListDatabases(ctx context.Context, actorID, targetID uint64, database, q string, page, pageSize int, includeSystem, refresh bool) (model.DatabaseListResponse, error)
	ListSchemas(ctx context.Context, actorID, targetID uint64, database, q string, page, pageSize int, refresh bool) (model.SchemaListResponse, error)
	ListObjects(ctx context.Context, actorID, targetID uint64, database, schema, kind, q string, page, pageSize int, refresh bool) (model.ObjectListResponse, error)
	GetObjectDetails(ctx context.Context, actorID, targetID uint64, database, schema, name, kind string, refresh bool) (model.ObjectDetailResponse, error)
	GetTableDefinition(ctx context.Context, actorID, targetID uint64, database, schema, name string) (model.TableDefinitionResponse, error)
	GetRelationshipMap(ctx context.Context, actorID, targetID uint64, database, schema, name string, refresh bool) (model.RelationshipMapResponse, error)
}

// Schema query parameter length caps. Exceeding these is a 400.
const (
	schemaQMaxLen     = 200
	schemaDatabaseMax = 128
	schemaNameMaxLen  = 128
	schemaPageSizeMax = 100
	schemaPageSizeDef = 50
	schemaPageDef     = 1
)

func handleSearchSchemaCatalog(svc querySchemaAPI, targets *service.QueryTargetService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := actorUserIDFromContext(r.Context())
		if !ok || targets == nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "schema search unavailable")
			return
		}
		terms := r.URL.Query()["q"]
		if len(terms) != 1 {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "exactly one search term is required")
			return
		}
		var environmentID uint64
		if scopes, present := r.URL.Query()["environmentId"]; present {
			if len(scopes) != 1 {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "environmentId must have one value")
				return
			}
			id, err := parseUint64IDParam(scopes[0], "environment id")
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
				return
			}
			environmentID = id
		}
		result, err := svc.SearchCatalog(r.Context(), actor, targets, environmentID, terms[0])
		if err != nil {
			writeQuerySchemaError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

// handleListSchemaDatabases handles GET /query-targets/{id}/schema/databases.
// It parses query params (q, page, pageSize, includeSystem, refresh), extracts
// the actor from the verified token, and delegates to the service.
func handleListSchemaDatabases(svc querySchemaAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		targetID, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		q := r.URL.Query().Get("q")
		if len(q) > schemaQMaxLen {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "q exceeds maximum length")
			return
		}
		page, pageSize, err := parseSchemaPagination(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		includeSystem, err := parseBoolParam(r, "includeSystem")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		refresh, err := parseBoolParam(r, "refresh")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		database, err := optionalSchemaIdent(r, "database")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		actorUserID, ok := actorUserIDFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resp, err := svc.ListDatabases(r.Context(), actorUserID, targetID, database, q, page, pageSize, includeSystem, refresh)
		if err != nil {
			writeQuerySchemaError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// handleListSchemaSchemas handles GET /query-targets/{id}/schema/schemas.
// Issue #114 named /connections/{id}/schemas. Frozen G1/G2 and this router
// keep {id} as the target resource and database as the connection selector.
func handleListSchemaSchemas(svc querySchemaAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		targetID, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		database := r.URL.Query().Get("database")
		if database == "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "database is required")
			return
		}
		if len(database) > schemaDatabaseMax {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "database exceeds maximum length")
			return
		}
		q := r.URL.Query().Get("q")
		if len(q) > schemaQMaxLen {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "q exceeds maximum length")
			return
		}
		page, pageSize, err := parseSchemaPagination(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		refresh, err := parseBoolParam(r, "refresh")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		actorUserID, ok := actorUserIDFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resp, err := svc.ListSchemas(r.Context(), actorUserID, targetID, database, q, page, pageSize, refresh)
		if err != nil {
			writeQuerySchemaError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// handleListSchemaObjects handles GET /query-targets/{id}/schema/objects.
// It parses query params (database, kind, q, page, pageSize, refresh), extracts
// the actor from the verified token, and delegates to the service.
func handleListSchemaObjects(svc querySchemaAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		targetID, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		database := r.URL.Query().Get("database")
		if database == "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "database is required")
			return
		}
		if len(database) > schemaDatabaseMax {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "database exceeds maximum length")
			return
		}
		schema, err := optionalSchemaIdent(r, "schema")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		kind := r.URL.Query().Get("kind")
		if kind != "" {
			if err := model.ObjectKind(kind).Validate(); err != nil {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "kind must be table or view")
				return
			}
		}
		q := r.URL.Query().Get("q")
		if len(q) > schemaQMaxLen {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "q exceeds maximum length")
			return
		}
		page, pageSize, err := parseSchemaPagination(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		refresh, err := parseBoolParam(r, "refresh")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		actorUserID, ok := actorUserIDFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resp, err := svc.ListObjects(r.Context(), actorUserID, targetID, database, schema, kind, q, page, pageSize, refresh)
		if err != nil {
			writeQuerySchemaError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// handleGetObjectDetails handles GET /query-targets/{id}/schema/object-details.
// It parses query params (database, name, kind, refresh), extracts the actor
// from the verified token, and delegates to the service.
func handleGetObjectDetails(svc querySchemaAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		targetID, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		database := r.URL.Query().Get("database")
		if database == "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "database is required")
			return
		}
		if len(database) > schemaDatabaseMax {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "database exceeds maximum length")
			return
		}
		schema, err := optionalSchemaIdent(r, "schema")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		name := r.URL.Query().Get("name")
		if name == "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "name is required")
			return
		}
		if len(name) > schemaNameMaxLen {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "name exceeds maximum length")
			return
		}
		kind := r.URL.Query().Get("kind")
		if kind == "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "kind is required")
			return
		}
		if err := model.ObjectKind(kind).Validate(); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "kind must be table or view")
			return
		}
		refresh, err := parseBoolParam(r, "refresh")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		actorUserID, ok := actorUserIDFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resp, err := svc.GetObjectDetails(r.Context(), actorUserID, targetID, database, schema, name, kind, refresh)
		if err != nil {
			writeQuerySchemaError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// handleGetTableDefinition handles GET /query-targets/{id}/schema/table-definition.
// It parses query params (database, name), extracts the actor from the verified
// token, and delegates to the service. The endpoint returns a governed MySQL
// SHOW CREATE TABLE result for a single verified base table.
func handleGetTableDefinition(svc querySchemaAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		targetID, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "schema_validation_failed", err.Error())
			return
		}
		database := r.URL.Query().Get("database")
		if database == "" {
			writeJSONError(w, http.StatusBadRequest, "schema_validation_failed", "database is required")
			return
		}
		if len(database) > schemaDatabaseMax {
			writeJSONError(w, http.StatusBadRequest, "schema_validation_failed", "database exceeds maximum length")
			return
		}
		schema, err := optionalSchemaIdent(r, "schema")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "schema_validation_failed", err.Error())
			return
		}
		name := r.URL.Query().Get("name")
		if name == "" {
			writeJSONError(w, http.StatusBadRequest, "schema_validation_failed", "name is required")
			return
		}
		if len(name) > schemaNameMaxLen {
			writeJSONError(w, http.StatusBadRequest, "schema_validation_failed", "name exceeds maximum length")
			return
		}
		actorUserID, ok := actorUserIDFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resp, err := svc.GetTableDefinition(r.Context(), actorUserID, targetID, database, schema, name)
		if err != nil {
			writeQuerySchemaError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// handleGetRelationshipMap handles GET /query-targets/{id}/schema/relationship-map.
// It parses query params (database, name, refresh), extracts the actor from the
// verified token, and delegates to the service.
func handleGetRelationshipMap(svc querySchemaAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		targetID, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		database := r.URL.Query().Get("database")
		if database == "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "database is required")
			return
		}
		if len(database) > schemaDatabaseMax {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "database exceeds maximum length")
			return
		}
		schema, err := optionalSchemaIdent(r, "schema")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		name := r.URL.Query().Get("name")
		if name == "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "name is required")
			return
		}
		if len(name) > schemaNameMaxLen {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "name exceeds maximum length")
			return
		}
		refresh, err := parseBoolParam(r, "refresh")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		actorUserID, ok := actorUserIDFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resp, err := svc.GetRelationshipMap(r.Context(), actorUserID, targetID, database, schema, name, refresh)
		if err != nil {
			writeQuerySchemaError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// writeQuerySchemaError maps a service sentinel to a controlled HTTP response.
func writeQuerySchemaError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrSchemaValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "schema_validation_failed", err.Error())
	case errors.Is(err, service.ErrSchemaNotAllowed):
		writeJSONError(w, http.StatusForbidden, "schema_not_allowed", err.Error())
	case errors.Is(err, service.ErrSchemaConnectionDisabled):
		writeJSONError(w, http.StatusForbidden, "query_connection_disabled", err.Error())
	case errors.Is(err, service.ErrSchemaNotUsable):
		writeJSONError(w, http.StatusForbidden, "query_schema_not_usable", err.Error())
	case errors.Is(err, service.ErrSchemaBindingMismatch):
		writeJSONError(w, http.StatusForbidden, "dsn_binding_mismatch", err.Error())
	case errors.Is(err, service.ErrSchemaTargetNotFound):
		writeJSONError(w, http.StatusNotFound, "schema_target_not_found", err.Error())
	case errors.Is(err, service.ErrSchemaConnectionNotFound):
		writeJSONError(w, http.StatusNotFound, "query_connection_not_found", err.Error())
	case errors.Is(err, service.ErrSchemaNotFound):
		writeJSONError(w, http.StatusNotFound, "schema_not_found", err.Error())
	case errors.Is(err, service.ErrSchemaDefinitionNotSupported):
		writeJSONError(w, http.StatusBadRequest, "schema_definition_not_supported", err.Error())
	case errors.Is(err, service.ErrPGVersionUnsupported):
		writeJSONError(w, http.StatusBadRequest, service.PGVersionUnsupportedCode, err.Error())
	case errors.Is(err, service.ErrSchemaRelationshipNotSupported):
		writeJSONError(w, http.StatusConflict, "relationship_map_not_supported", err.Error())
	case errors.Is(err, service.ErrSchemaObjectDefinitionUnsupported):
		writeJSONError(w, http.StatusConflict, "query_object_definition_unsupported", err.Error())
	case errors.Is(err, service.ErrSchemaObjectNotFound):
		writeJSONError(w, http.StatusNotFound, "schema_object_not_found", err.Error())
	case errors.Is(err, service.ErrQueryObjectNotFound):
		writeJSONError(w, http.StatusNotFound, "query_object_not_found", err.Error())
	case errors.Is(err, service.ErrSchemaTimeout):
		writeJSONError(w, http.StatusRequestTimeout, "schema_timeout", err.Error())
	case errors.Is(err, service.ErrSchemaBackendError):
		writeJSONError(w, http.StatusBadGateway, "schema_backend_error", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}

// parseSchemaPagination extracts page and pageSize from query params with
// defaults (page=1, pageSize=50) and caps (pageSize max 100).
func parseSchemaPagination(r *http.Request) (int, int, error) {
	page := schemaPageDef
	if raw := r.URL.Query().Get("page"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 {
			return 0, 0, errors.New("page must be a positive integer")
		}
		page = v
	}
	pageSize := schemaPageSizeDef
	if raw := r.URL.Query().Get("pageSize"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 {
			return 0, 0, errors.New("pageSize must be a positive integer")
		}
		if v > schemaPageSizeMax {
			return 0, 0, errors.New("pageSize exceeds maximum of 100")
		}
		pageSize = v
	}
	return page, pageSize, nil
}

// optionalSchemaIdent reads one identity query parameter without trimming.
// Absence is an empty string. The cap matches the existing database/name byte cap.
func optionalSchemaIdent(r *http.Request, name string) (string, error) {
	value := r.URL.Query().Get(name)
	if len(value) > schemaNameMaxLen {
		return "", errors.New(name + " exceeds maximum length")
	}
	return value, nil
}

// parseBoolParam parses a query parameter as a boolean. Accepts "true",
// "false", "1", "0", or absence (returns false). Any other value is a 400.
func parseBoolParam(r *http.Request, name string) (bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return false, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, errors.New(name + " must be a boolean")
	}
	return v, nil
}
