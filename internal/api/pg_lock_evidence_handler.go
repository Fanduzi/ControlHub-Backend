package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type pgLockEvidenceAPI interface {
	ReadPGLockEvidence(context.Context, model.QueryExecutionIdentity, uint64) (model.PGLockEvidence, error)
}

func handlePGLockEvidence(svc pgLockEvidenceAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		idText := chi.URLParam(r, "executionId")
		id, err := strconv.ParseUint(idText, 10, 64)
		if err != nil || id == 0 || strconv.FormatUint(id, 10) != idText || r.URL.RawQuery != "" {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		identity, ok := queryExecutionIdentityFromContext(r.Context())
		if !ok {
			writeQueryExecutionError(w, service.ErrQueryNotAllowed)
			return
		}
		data, err := svc.ReadPGLockEvidence(r.Context(), identity, id)
		switch {
		case errors.Is(err, service.ErrQueryExecutionNotFound):
			writeJSONError(w, http.StatusNotFound, "query_execution_not_found", "execution evidence unavailable")
		case errors.Is(err, service.ErrMachineScopeDenied):
			writeMachineCredentialError(w, err)
		case err != nil:
			writeQueryExecutionError(w, err)
		default:
			writeJSON(w, http.StatusOK, data)
		}
	}
}
