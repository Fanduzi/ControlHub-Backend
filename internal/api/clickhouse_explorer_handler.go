package api

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/service"
)

func handleGetClickHouseSchema(s *service.CHPreview) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		identity, ok := queryExecutionIdentityFromContext(r.Context())
		if !ok || s == nil {
			writeQueryExecutionError(w, service.ErrQueryNotAllowed)
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		if len(r.URL.Query()) > 0 {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		schema, err := s.GetSchema(r.Context(), identity, id)
		if err != nil {
			writeQueryExecutionError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, schema)
	}
}

func handleListClickHousePartitions(s *service.CHPreview) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		identity, ok := queryExecutionIdentityFromContext(r.Context())
		if !ok || s == nil {
			writeQueryExecutionError(w, service.ErrQueryNotAllowed)
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		query := r.URL.Query()
		for key := range query {
			if key != "table" && key != "limit" {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
		}
		tables := query["table"]
		if len(tables) != 1 || len(tables[0]) < 1 || len(tables[0]) > 128 {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		limit := 0
		if limits, present := query["limit"]; present {
			if len(limits) != 1 {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
			n, parseErr := strconv.Atoi(limits[0])
			if parseErr != nil || strconv.Itoa(n) != limits[0] || n < 1 || n > 100 {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
			limit = n
		}
		partitions, err := s.ListPartitions(r.Context(), identity, id, tables[0], limit)
		if err != nil {
			writeQueryExecutionError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, partitions)
	}
}
