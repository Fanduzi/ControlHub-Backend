package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/fan/controlhub/internal/pgsql"
	"github.com/fan/controlhub/internal/service"
)

// writeQueryExecutionError maps a service sentinel to a controlled HTTP response.
// No guard, policy, credential, or target-database validation issue becomes a 500.
// ErrQueryDisclosureBlocked is matched before ErrQueryNotAllowed because execute
// rejections wrap both; matching the other way published query_not_allowed.
// PG governed-path errors the sentinels do not cover — *pgsql.RejectError and
// the connection/version sentinels — reach writePGGovernedError before the
// internal-error default.
func writeQueryExecutionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrMFAEnrollmentRequired):
		writeJSONError(w, http.StatusForbidden, "mfa_enrollment_required", service.ErrMFAEnrollmentRequired.Error())
	case errors.Is(err, service.ErrQueryPageOutOfRange):
		writeJSONError(w, http.StatusBadRequest, "page_out_of_range", err.Error())
	case errors.Is(err, service.ErrQueryValidationFailed), errors.Is(err, service.ErrQueryResultTooLarge):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrQueryDisclosureBlocked):
		writeDisclosureBlockedError(w, err)
	case errors.Is(err, service.ErrQueryNotAllowed):
		writeJSONError(w, http.StatusForbidden, "query_not_allowed", err.Error())
	case errors.Is(err, service.ErrQueryRateLimited):
		w.Header().Set("Retry-After", "1")
		writeJSONError(w, http.StatusTooManyRequests, "query_rate_limited", err.Error())
	case errors.Is(err, service.ErrQueryIndexRequired):
		writeJSONError(w, http.StatusBadRequest, "query_index_required", err.Error())
	case errors.Is(err, service.ErrQueryTargetNotFound):
		writeJSONError(w, http.StatusNotFound, "query_target_not_found", err.Error())
	case errors.Is(err, service.ErrQueryTimeout), errors.Is(err, context.DeadlineExceeded):
		writeJSONError(w, http.StatusRequestTimeout, "query_timeout", err.Error())
	case errors.Is(err, context.Canceled):
		// A caller-cancelled PG attempt is the cancelled terminal record on
		// the wire family — same fixed backend verdict the MySQL path
		// publishes (query_canceled → 502), never the driver text.
		writeJSONError(w, http.StatusBadGateway, "query_backend_error", "query canceled")
	case errors.Is(err, service.ErrQueryBackendFailure):
		writeJSONError(w, http.StatusBadGateway, "query_backend_error", err.Error())
	case errors.Is(err, service.ErrQueryExecutionAlreadyExists):
		// Claim occupancy sentinels: safe fixed codes with no row, occupant,
		// or claim detail — the client learns only the dedup verdict.
		writeJSONError(w, http.StatusConflict, "execution_already_exists", err.Error())
	case errors.Is(err, service.ErrQueryExecutionConflict):
		writeJSONError(w, http.StatusConflict, "client_execution_id_conflict", err.Error())
	case errors.Is(err, service.ErrResultContractUpgradeRequired):
		// T8-B wiring convention: the capability refusal is a post-finalize
		// delivery refusal — the attempt already recorded success — so the
		// response is a controlled 409 with no result payload.
		writeJSONError(w, http.StatusConflict, "result_contract_upgrade_required", err.Error())
	default:
		if writePGGovernedError(w, err) {
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}

// writePGGovernedError maps the controlled PostgreSQL vocabulary the shared
// sentinels do not cover. *pgsql.RejectError carries an already-safe
// code/message; the connection-scope and pool-factory sentinels reuse their
// documented query/schema-surface conventions. Every code maps to a fixed
// status — an unlisted RejectError code is a wiring defect and surfaces the
// same internal_error the unclassified default publishes, never a guessed
// class. Returns true when it wrote a response.
func writePGGovernedError(w http.ResponseWriter, err error) bool {
	var reject *pgsql.RejectError
	switch {
	case errors.As(err, &reject):
		switch reject.Code {
		case "validation_failed",
			"page_out_of_range",
			"unsupported_limit_offset_form":
			writeJSONError(w, http.StatusBadRequest, reject.Code, reject.Error())
		case "query_object_not_found",
			"schema_not_found":
			writeJSONError(w, http.StatusNotFound, reject.Code, reject.Error())
		case "query_not_allowed",
			"query_schema_not_usable",
			"query_reference_not_witnessable",
			"query_dependency_not_approved",
			"query_binding_mismatch":
			writeJSONError(w, http.StatusForbidden, reject.Code, reject.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
		}
	case errors.Is(err, service.ErrSchemaConnectionNotFound):
		writeJSONError(w, http.StatusNotFound, "query_connection_not_found", err.Error())
	case errors.Is(err, service.ErrSchemaConnectionDisabled):
		writeJSONError(w, http.StatusForbidden, "query_connection_disabled", err.Error())
	case errors.Is(err, service.ErrSchemaBindingMismatch):
		writeJSONError(w, http.StatusForbidden, "dsn_binding_mismatch", err.Error())
	case errors.Is(err, service.ErrSchemaNotFound):
		writeJSONError(w, http.StatusNotFound, "schema_not_found", err.Error())
	case errors.Is(err, service.ErrSchemaNotUsable):
		writeJSONError(w, http.StatusForbidden, "query_schema_not_usable", err.Error())
	case errors.Is(err, service.ErrPGVersionUnsupported):
		writeJSONError(w, http.StatusBadRequest, service.PGVersionUnsupportedCode, err.Error())
	case errors.Is(err, service.ErrPGConnectFailed), errors.Is(err, service.ErrPGVersionReadFailed):
		writeJSONError(w, http.StatusBadGateway, "query_backend_error", err.Error())
	case errors.Is(err, pgsql.ErrEvidenceUnavailable):
		writeJSONError(w, http.StatusBadGateway, "query_backend_error", "query verification evidence unavailable")
	default:
		return false
	}
	return true
}

// writeNavigationError maps a service sentinel to a controlled HTTP response.
// It reuses the same error mapping as writeQueryExecutionError since navigation
// shares the same governance and sentinel vocabulary. Disclosure is matched
// before not-allowed for the same wrap-order reason as writeQueryExecutionError.
func writeNavigationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrMFAEnrollmentRequired):
		writeJSONError(w, http.StatusForbidden, "mfa_enrollment_required", service.ErrMFAEnrollmentRequired.Error())
	case errors.Is(err, service.ErrQueryValidationFailed),
		errors.Is(err, service.ErrQueryResultTooLarge),
		errors.Is(err, service.ErrNavigationSourceNotFound),
		errors.Is(err, service.ErrNavigationValueMismatch):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrQueryDisclosureBlocked):
		writeDisclosureBlockedError(w, err)
	case errors.Is(err, service.ErrQueryNotAllowed):
		writeJSONError(w, http.StatusForbidden, "query_not_allowed", err.Error())
	case errors.Is(err, service.ErrQueryTargetNotFound):
		writeJSONError(w, http.StatusNotFound, "query_target_not_found", err.Error())
	case errors.Is(err, service.ErrQueryTimeout), errors.Is(err, context.DeadlineExceeded):
		writeJSONError(w, http.StatusRequestTimeout, "query_timeout", err.Error())
	case errors.Is(err, context.Canceled):
		writeJSONError(w, http.StatusBadGateway, "query_backend_error", "query canceled")
	case errors.Is(err, service.ErrQueryBackendFailure):
		writeJSONError(w, http.StatusBadGateway, "query_backend_error", err.Error())
	case errors.Is(err, service.ErrQueryExecutionAlreadyExists):
		writeJSONError(w, http.StatusConflict, "execution_already_exists", err.Error())
	case errors.Is(err, service.ErrQueryExecutionConflict):
		writeJSONError(w, http.StatusConflict, "client_execution_id_conflict", err.Error())
	case errors.Is(err, service.ErrResultContractUpgradeRequired):
		writeJSONError(w, http.StatusConflict, "result_contract_upgrade_required", err.Error())
	default:
		if writePGGovernedError(w, err) {
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}

func writeDisclosureBlockedError(w http.ResponseWriter, err error) {
	var blocked *service.DisclosureBlockedError
	if errors.As(err, &blocked) {
		if safe := blocked.Sanitized(); safe != nil {
			if details := safe.Details(); len(details) > 0 {
				writeJSONFieldError(w, http.StatusForbidden, "query_result_disclosure_blocked", safe.SafeMessage(), details)
				return
			}
		}
	}
	writeJSONError(w, http.StatusForbidden, "query_result_disclosure_blocked", service.ErrQueryDisclosureBlocked.Error())
}
