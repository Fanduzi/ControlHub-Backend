package api

import (
	"net/http"
	"net/url"

	"github.com/fan/controlhub/internal/service"
)

func handleOwnAIExecutions(svc queryExecutionAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		identity, ok := queryExecutionIdentityFromContext(r.Context())
		if !ok {
			writeQueryExecutionError(w, service.ErrQueryNotAllowed)
			return
		}
		var executionID, beforeID uint64
		values, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(values) > 1 {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		for key, entries := range values {
			if len(entries) != 1 || len(entries[0]) > 20 || (key != "executionId" && key != "beforeId") {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
			id, err := parseUint64IDParam(entries[0], key)
			if err != nil {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
			if key == "executionId" {
				executionID = id
			} else {
				beforeID = id
			}
		}
		page, err := svc.ListOwnAIExecutions(r.Context(), identity, executionID, beforeID)
		if err != nil {
			writeQueryExecutionError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, page)
	}
}
