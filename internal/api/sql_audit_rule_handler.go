package api

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const (
	sqlAuditRuleUpdateMaxBodyBytes = 64 * 1024
	sqlAuditRuleResetMaxBodyBytes  = 4 * 1024
)

type sqlAuditRuleAPI interface {
	GetPolicy(ctx context.Context, environmentID uint64) (model.SQLAuditRulePolicyResponse, error)
	Update(ctx context.Context, actor service.AuthenticatedUser, req model.SQLAuditRulePolicyUpdateRequest) (model.SQLAuditRulePolicyResponse, error)
	Reset(ctx context.Context, actor service.AuthenticatedUser, req model.SQLAuditRulePolicyResetRequest) (model.SQLAuditRulePolicyResponse, error)
}

func handleGetSQLAuditRules(svc sqlAuditRuleAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		envID, err := parseSQLAuditRulesEnvironmentQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.GetPolicy(r.Context(), envID)
		if err != nil {
			writeSQLAuditRuleError(w, err)
			return
		}
		if resp.Rules == nil {
			resp.Rules = []model.SQLAuditRulePolicyItem{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleUpdateSQLAuditRules(svc sqlAuditRuleAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.SQLAuditRulePolicyUpdateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlAuditRuleUpdateMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		if req.EnvironmentID == nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "environmentId is required")
			return
		}
		resp, err := svc.Update(r.Context(), actor, req)
		if err != nil {
			writeSQLAuditRuleError(w, err)
			return
		}
		if resp.Rules == nil {
			resp.Rules = []model.SQLAuditRulePolicyItem{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleResetSQLAuditRules(svc sqlAuditRuleAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.SQLAuditRulePolicyResetRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlAuditRuleResetMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		if req.EnvironmentID == nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "environmentId is required")
			return
		}
		resp, err := svc.Reset(r.Context(), actor, req)
		if err != nil {
			writeSQLAuditRuleError(w, err)
			return
		}
		if resp.Rules == nil {
			resp.Rules = []model.SQLAuditRulePolicyItem{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func parseSQLAuditRulesEnvironmentQuery(rawQuery string) (uint64, error) {
	if strings.TrimSpace(rawQuery) == "" {
		return 0, nil
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return 0, errors.New("malformed query string")
	}
	for k := range values {
		if k != "environmentId" {
			return 0, errors.New("unsupported query parameter: " + k)
		}
	}
	rawVals, exists := values["environmentId"]
	if !exists {
		return 0, nil
	}
	if len(rawVals) != 1 {
		return 0, errors.New("environmentId must be specified at most once")
	}
	raw := strings.TrimSpace(rawVals[0])
	if raw == "" {
		return 0, errors.New("environmentId must be a non-negative integer")
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || v > math.MaxInt64 {
		return 0, errors.New("environmentId must be a non-negative integer")
	}
	return v, nil
}

func writeSQLAuditRuleError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "admin role is required")
	case errors.Is(err, service.ErrEnvironmentNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", "environment not found")
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
