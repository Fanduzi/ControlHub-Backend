package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/service"
)

func handleListMongoCollections(svc *service.MongoWorksheet) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity, ok := queryExecutionIdentityFromContext(r.Context())
		if !ok || svc == nil {
			writeQueryExecutionError(w, service.ErrQueryNotAllowed)
			return
		}
		targetID, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		if len(r.URL.Query()) > 0 {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		result, err := svc.ListCollections(r.Context(), identity, targetID)
		if err != nil {
			writeQueryExecutionError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, result)
	}
}
