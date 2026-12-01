package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/service"
)

func handleSearchRedisKeys(svc *service.RedisWorksheet) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actorID, ok, err := queryApprovalUser(r.Context())
		if err != nil || !ok || svc == nil {
			writeQueryExecutionError(w, service.ErrQueryNotAllowed)
			return
		}
		targetID, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		patterns := r.URL.Query()["pattern"]
		if len(patterns) != 1 {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		result, err := svc.SearchKeys(r.Context(), actorID, targetID, patterns[0])
		if err != nil {
			writeQueryExecutionError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, result)
	}
}
