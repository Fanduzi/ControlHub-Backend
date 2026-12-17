package api

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const (
	dataDictionaryNoteUpsertMaxBodyBytes = 8 * 1024
	dataDictionaryFavUpsertMaxBodyBytes  = 4 * 1024
)

type dataDictionaryAPI interface {
	ListNotes(ctx context.Context, filter model.SchemaCatalogNoteFilter) (model.SchemaCatalogNoteListResponse, error)
	UpsertNote(ctx context.Context, actor service.AuthenticatedUser, req model.SchemaCatalogNoteUpsertRequest) (model.SchemaCatalogNote, error)
	DeleteNote(ctx context.Context, actor service.AuthenticatedUser, noteID uint64) error
	ListFavorites(ctx context.Context, actor service.AuthenticatedUser) (model.FavoriteTableListResponse, error)
	UpsertFavorite(ctx context.Context, actor service.AuthenticatedUser, req model.FavoriteTableUpsertRequest) (model.FavoriteTable, error)
	DeleteFavorite(ctx context.Context, actor service.AuthenticatedUser, key model.FavoriteTableDeleteKey) error
	GetERGraph(ctx context.Context, actor service.AuthenticatedUser, targetID uint64, database, schema string, maxTables int) (model.ERGraphResponse, error)
}

func handleListSchemaCatalogNotes(svc dataDictionaryAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		filter, err := parseSchemaCatalogNotesQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.ListNotes(r.Context(), filter)
		if err != nil {
			writeDataDictionaryError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.SchemaCatalogNote{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleUpsertSchemaCatalogNote(svc dataDictionaryAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.SchemaCatalogNoteUpsertRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, dataDictionaryNoteUpsertMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		note, err := svc.UpsertNote(r.Context(), actor, req)
		if err != nil {
			writeDataDictionaryError(w, err)
			return
		}
		if note.Tags == nil {
			note.Tags = []string{}
		}
		writeJSON(w, http.StatusOK, note)
	}
}

func handleDeleteSchemaCatalogNote(svc dataDictionaryAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		noteID, err := parseUint64IDParam(chi.URLParam(r, "id"), "note id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.DeleteNote(r.Context(), actor, noteID); err != nil {
			writeDataDictionaryError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleListFavoriteTables(svc dataDictionaryAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if strings.TrimSpace(r.URL.RawQuery) != "" {
			values, err := url.ParseQuery(r.URL.RawQuery)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "malformed query string")
				return
			}
			for k := range values {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "unsupported query parameter: "+k)
				return
			}
		}
		resp, err := svc.ListFavorites(r.Context(), actor)
		if err != nil {
			writeDataDictionaryError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.FavoriteTable{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleUpsertFavoriteTable(svc dataDictionaryAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.FavoriteTableUpsertRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, dataDictionaryFavUpsertMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		fav, err := svc.UpsertFavorite(r.Context(), actor, req)
		if err != nil {
			writeDataDictionaryError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, fav)
	}
}

func handleDeleteFavoriteTable(svc dataDictionaryAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		key, err := parseFavoriteTableDeleteQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.DeleteFavorite(r.Context(), actor, key); err != nil {
			writeDataDictionaryError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleGetERGraph(svc dataDictionaryAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		targetID, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		database, schema, maxTables, err := parseERGraphQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.GetERGraph(r.Context(), actor, targetID, database, schema, maxTables)
		if err != nil {
			writeQuerySchemaError(w, err)
			return
		}
		if resp.Nodes == nil {
			resp.Nodes = []model.ERGraphNode{}
		}
		for i := range resp.Nodes {
			if resp.Nodes[i].Tags == nil {
				resp.Nodes[i].Tags = []string{}
			}
			if resp.Nodes[i].Columns == nil {
				resp.Nodes[i].Columns = []model.ERGraphColumn{}
			}
		}
		if resp.Edges == nil {
			resp.Edges = []model.ERGraphEdge{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func parseSchemaCatalogNotesQuery(rawQuery string) (model.SchemaCatalogNoteFilter, error) {
	filter := model.SchemaCatalogNoteFilter{Limit: model.SchemaCatalogNotesListLimit}
	if strings.TrimSpace(rawQuery) == "" {
		return filter, nil
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return filter, errors.New("malformed query string")
	}
	for k, vals := range values {
		switch k {
		case "resourceId", "database", "schema", "table", "q":
			if len(vals) != 1 {
				return filter, errors.New(k + " must be specified at most once")
			}
		default:
			return filter, errors.New("unsupported query parameter: " + k)
		}
	}
	if vals, ok := values["resourceId"]; ok {
		v, err := parsePositiveInt64Query(vals[0], "resourceId")
		if err != nil {
			return filter, err
		}
		filter.ResourceID = v
	}
	for field, dst := range map[string]*string{
		"database": &filter.Database,
		"schema":   &filter.Schema,
		"table":    &filter.Table,
		"q":        &filter.Query,
	} {
		if vals, ok := values[field]; ok {
			val := strings.TrimSpace(vals[0])
			if !utf8.ValidString(val) || strings.ContainsRune(val, 0) || utf8.RuneCountInString(val) > model.SchemaCatalogIdentMaxRunes {
				return filter, errors.New("invalid " + field + " parameter")
			}
			*dst = val
		}
	}
	return filter, nil
}

func parseFavoriteTableDeleteQuery(rawQuery string) (model.FavoriteTableDeleteKey, error) {
	var key model.FavoriteTableDeleteKey
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return key, errors.New("malformed query string")
	}
	for k, vals := range values {
		switch k {
		case "resourceId", "database", "schema", "table":
			if len(vals) != 1 {
				return key, errors.New(k + " must be specified at most once")
			}
		default:
			return key, errors.New("unsupported query parameter: " + k)
		}
	}
	resVals, ok := values["resourceId"]
	if !ok || strings.TrimSpace(resVals[0]) == "" {
		return key, errors.New("resourceId is required")
	}
	resID, err := parsePositiveInt64Query(resVals[0], "resourceId")
	if err != nil {
		return key, err
	}
	key.ResourceID = resID
	if dbVals, ok := values["database"]; ok {
		key.Database = dbVals[0]
	}
	if scVals, ok := values["schema"]; ok {
		key.Schema = scVals[0]
	}
	if tblVals, ok := values["table"]; ok {
		key.Table = tblVals[0]
	}
	if err := key.NormalizeAndValidate(); err != nil {
		return key, err
	}
	return key, nil
}

func parseERGraphQuery(rawQuery string) (string, string, int, error) {
	maxTables := model.ERGraphDefaultMaxTables
	if strings.TrimSpace(rawQuery) == "" {
		return "", "", maxTables, nil
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", "", 0, errors.New("malformed query string")
	}
	for k, vals := range values {
		switch k {
		case "database", "schema", "maxTables":
			if len(vals) != 1 {
				return "", "", 0, errors.New(k + " must be specified at most once")
			}
		default:
			return "", "", 0, errors.New("unsupported query parameter: " + k)
		}
	}
	var database, schema string
	if vals, ok := values["database"]; ok {
		database = vals[0]
		if !utf8.ValidString(database) || strings.ContainsRune(database, 0) || len(database) > schemaDatabaseMax {
			return "", "", 0, errors.New("database exceeds maximum length or contains invalid characters")
		}
	}
	if vals, ok := values["schema"]; ok {
		schema = vals[0]
		if !utf8.ValidString(schema) || strings.ContainsRune(schema, 0) || len(schema) > schemaNameMaxLen {
			return "", "", 0, errors.New("schema exceeds maximum length or contains invalid characters")
		}
	}
	if vals, ok := values["maxTables"]; ok {
		v, err := strconv.Atoi(strings.TrimSpace(vals[0]))
		if err != nil || v < 1 || v > model.ERGraphMaxTablesCap {
			return "", "", 0, errors.New("maxTables must be an integer between 1 and 60")
		}
		maxTables = v
	}
	return database, schema, maxTables, nil
}

func parsePositiveInt64Query(raw, field string) (uint64, error) {
	trimmed := strings.TrimSpace(raw)
	v, err := strconv.ParseUint(trimmed, 10, 64)
	if err != nil || v == 0 || v > math.MaxInt64 {
		return 0, errors.New(field + " must be a positive integer")
	}
	return v, nil
}

func writeDataDictionaryError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrValidationFailed), errors.Is(err, service.ErrFavoriteTableLimitExceeded):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrDataDictionaryForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, service.ErrDataDictionaryNoteNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", "schema catalog note not found")
	case errors.Is(err, service.ErrDataDictionaryResourceNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", "database target not found")
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
