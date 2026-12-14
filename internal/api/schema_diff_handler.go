package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/schemadiff"
	"github.com/fan/controlhub/internal/service"
)

const schemaDiffMaxBodyBytes = 64 * 1024

type schemaDiffAPI interface {
	Compare(ctx context.Context, actor service.AuthenticatedUser, req model.SchemaDiffRequest) (model.SchemaDiffResponse, error)
	CreateManagedChange(ctx context.Context, actor service.AuthenticatedUser, req model.SchemaDiffCreateChangeRequest) (model.SchemaDiffCreateChangeResponse, error)
}

func handleSchemaDiffCompare(svc schemaDiffAPI, budget ...service.PersonalQueryBudget) http.HandlerFunc {
	var personalBudget service.PersonalQueryBudget
	if len(budget) > 0 {
		personalBudget = budget[0]
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := resolveHumanOrPersonalActor(r.Context())
		if !ok {
			writeMachineCredentialError(w, service.ErrMachineScopeDenied)
			return
		}
		var req model.SchemaDiffRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, schemaDiffMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		var resp model.SchemaDiffResponse
		if budgetErr, fnErr := runPersonalSRECallSplit(r.Context(), personalBudget, func(ctx context.Context) error {
			var callErr error
			resp, callErr = svc.Compare(ctx, actor, req)
			return callErr
		}); budgetErr != nil {
			if writePersonalSREError(w, budgetErr) {
				return
			}
			writeSchemaDiffError(w, budgetErr)
			return
		} else if fnErr != nil {
			writeSchemaDiffError(w, fnErr)
			return
		}
		if resp.TableDiffs == nil {
			resp.TableDiffs = []schemadiff.TableDiff{}
		}
		if resp.Statements == nil {
			resp.Statements = []schemadiff.SynthesizedStatement{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleSchemaDiffCreateChange(svc schemaDiffAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.SchemaDiffCreateChangeRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, schemaDiffMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		resp, err := svc.CreateManagedChange(r.Context(), actor, req)
		if err != nil {
			writeSchemaDiffError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, resp)
	}
}

func writeSchemaDiffError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrSchemaDiffTargetNotFound):
		writeJSONError(w, http.StatusNotFound, "schema_target_not_found", err.Error())
	case errors.Is(err, service.ErrSchemaDiffEngineMismatch):
		writeJSONError(w, http.StatusUnprocessableEntity, "schema_diff_engine_mismatch", err.Error())
	case errors.Is(err, service.ErrSchemaDiffStale):
		writeJSONError(w, http.StatusConflict, "schema_diff_stale", err.Error())
	case errors.Is(err, service.ErrSchemaDiffStatementNotEligible):
		writeJSONError(w, http.StatusUnprocessableEntity, "schema_diff_statement_not_eligible", err.Error())
	case errors.Is(err, service.ErrSchemaDiffTruncated):
		writeJSONError(w, http.StatusUnprocessableEntity, "schema_diff_truncated", err.Error())
	case errors.Is(err, service.ErrQueryRateLimited):
		w.Header().Set("Retry-After", "5")
		writeJSONError(w, http.StatusTooManyRequests, "query_rate_limited", "live schema diff concurrency limit reached; retry shortly")
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, service.ErrMFAEnrollmentRequired):
		writeJSONError(w, http.StatusForbidden, "mfa_enrollment_required", err.Error())
	case errors.Is(err, service.ErrSchemaValidationFailed), errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrSchemaNotAllowed):
		writeJSONError(w, http.StatusForbidden, "schema_not_allowed", err.Error())
	case errors.Is(err, service.ErrSchemaConnectionDisabled):
		writeJSONError(w, http.StatusForbidden, "query_connection_disabled", err.Error())
	case errors.Is(err, service.ErrSchemaNotUsable):
		writeJSONError(w, http.StatusForbidden, "query_schema_not_usable", err.Error())
	case errors.Is(err, service.ErrSchemaBindingMismatch):
		writeJSONError(w, http.StatusForbidden, "dsn_binding_mismatch", err.Error())
	case errors.Is(err, service.ErrSchemaConnectionNotFound):
		writeJSONError(w, http.StatusNotFound, "query_connection_not_found", err.Error())
	case errors.Is(err, service.ErrQueryTargetNotFound):
		writeJSONError(w, http.StatusNotFound, "query_target_not_found", err.Error())
	case errors.Is(err, service.ErrQueryNotAllowed):
		writeJSONError(w, http.StatusForbidden, "query_not_allowed", err.Error())
	case errors.Is(err, service.ErrSchemaNotFound):
		writeJSONError(w, http.StatusNotFound, "schema_not_found", err.Error())
	case errors.Is(err, service.ErrResourceNotFound):
		writeJSONError(w, http.StatusNotFound, "resource_not_found", err.Error())
	case errors.Is(err, service.ErrPGVersionUnsupported):
		writeJSONError(w, http.StatusBadRequest, service.PGVersionUnsupportedCode, err.Error())
	case errors.Is(err, service.ErrSchemaTimeout):
		writeJSONError(w, http.StatusRequestTimeout, "schema_timeout", err.Error())
	case errors.Is(err, service.ErrSchemaBackendError):
		writeJSONError(w, http.StatusBadGateway, "schema_backend_error", err.Error())
	default:
		writeGovernanceError(w, err)
	}
}
