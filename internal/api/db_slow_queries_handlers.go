package api

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
)

func handleGetDatabaseSlowQueriesTop(svc dbDiagnosticsAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "id"), "database id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}

		q := r.URL.Query()
		sortBy := strings.TrimSpace(q.Get("sortBy"))
		schemaFilter := strings.TrimSpace(q.Get("schema"))
		limit := 20
		if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
			parsed, pErr := strconv.Atoi(raw)
			if pErr != nil || parsed < 1 || parsed > 50 {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "limit must be an integer between 1 and 50")
				return
			}
			limit = parsed
		}

		includeSystem := false
		if raw := strings.TrimSpace(q.Get("includeSystem")); raw != "" {
			parsed, pErr := strconv.ParseBool(raw)
			if pErr != nil {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "includeSystem must be a boolean")
				return
			}
			includeSystem = parsed
		}

		resp, err := svc.GetSlowQueriesTop(r.Context(), actor, resourceID, sortBy, schemaFilter, limit, includeSystem)
		if err != nil {
			writeDBDiagnosticsError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.DBSlowQueryTopItem{}
		}
		for i := range resp.Items {
			if resp.Items[i].RiskTags == nil {
				resp.Items[i].RiskTags = []string{}
			}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetDatabaseSlowQueriesTrends(svc dbDiagnosticsAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "id"), "database id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}

		q := r.URL.Query()
		hours := 24
		if raw := strings.TrimSpace(q.Get("hours")); raw != "" {
			parsed, pErr := strconv.Atoi(raw)
			if pErr != nil || parsed < 1 || parsed > 168 {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "hours must be an integer between 1 and 168")
				return
			}
			hours = parsed
		}
		digestFilter := strings.TrimSpace(q.Get("digest"))
		schemaFilter := strings.TrimSpace(q.Get("schema"))

		resp, err := svc.GetSlowQueriesTrends(r.Context(), actor, resourceID, hours, digestFilter, schemaFilter)
		if err != nil {
			writeDBDiagnosticsError(w, err)
			return
		}
		if resp.Points == nil {
			resp.Points = []model.DBSlowQueryTrendPoint{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleCreateDatabaseSlowQueryIndexDraft(svc dbDiagnosticsAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "id"), "database id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}

		var req model.DBSlowQueryDraftIndexRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, dbDiagMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}

		created, err := svc.CreateSlowQueryIndexDraft(r.Context(), actor, resourceID, req)
		if err != nil {
			writeDBDiagnosticsError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}
