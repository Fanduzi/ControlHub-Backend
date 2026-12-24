package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func handleGetDatabasesHealthSummary(svc dbDiagnosticsAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var actorPtr *service.AuthenticatedUser
		if actor, ok := actorFromContext(r.Context()); ok {
			actorPtr = &actor
		} else if _, _, ok := callerUserIDFromContext(r.Context()); !ok {
			writeMachineCredentialError(w, service.ErrMachineScopeDenied)
			return
		}

		envID, grade, err := parseDBFleetHealthSummaryQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}

		var resp model.DBFleetHealthSummaryResponse
		budgetErr, fnErr := runPersonalSRECallSplit(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			resp, callErr = svc.GetFleetHealthSummary(ctx, actorPtr, envID, grade)
			return callErr
		})
		if budgetErr != nil {
			writePersonalSREError(w, budgetErr)
			return
		}
		if fnErr != nil {
			writeDBDiagnosticsError(w, fnErr)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.DBFleetHealthSummaryItem{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func parseDBFleetHealthSummaryQuery(rawQuery string) (*uint64, string, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, "", errors.New("invalid query parameters")
	}
	var envID *uint64
	var grade string
	for key, vals := range values {
		if len(vals) != 1 {
			return nil, "", errors.New(key + " must be a single value")
		}
		val := strings.TrimSpace(vals[0])
		switch key {
		case "environmentId":
			id, pErr := parseSingleUint64QueryParam("environmentId", vals)
			if pErr != nil {
				return nil, "", pErr
			}
			envID = &id
		case "grade":
			g, gErr := model.ValidateDBHealthGrade(val)
			if gErr != nil {
				return nil, "", gErr
			}
			grade = g
		default:
			return nil, "", errors.New("unsupported query parameter: " + key)
		}
	}
	return envID, grade, nil
}

func handleGetDatabaseHealthProfile(svc dbDiagnosticsAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var actorPtr *service.AuthenticatedUser
		if actor, ok := actorFromContext(r.Context()); ok {
			actorPtr = &actor
		} else if _, _, ok := callerUserIDFromContext(r.Context()); !ok {
			writeMachineCredentialError(w, service.ErrMachineScopeDenied)
			return
		}
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "id"), "database id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		refresh, err := parseHealthProfileQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}

		var resp model.DBHealthProfileResponse
		budgetErr, fnErr := runPersonalSRECallSplit(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			resp, callErr = svc.GetHealthProfile(ctx, actorPtr, resourceID, refresh)
			return callErr
		})
		if budgetErr != nil {
			writePersonalSREError(w, budgetErr)
			return
		}
		if fnErr != nil {
			writeDBDiagnosticsError(w, fnErr)
			return
		}
		model.NormalizeDBHealthProfileResponse(&resp)
		writeJSON(w, http.StatusOK, resp)
	}
}

func parseHealthProfileQuery(rawQuery string) (bool, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return false, errors.New("invalid query parameters")
	}
	refresh := false
	for key, vals := range values {
		if len(vals) != 1 {
			return false, errors.New(key + " must be a single value")
		}
		val := strings.TrimSpace(vals[0])
		switch key {
		case "refresh":
			if val == "" {
				return false, errors.New("refresh must be a boolean")
			}
			b, pErr := strconv.ParseBool(val)
			if pErr != nil {
				return false, errors.New("refresh must be a boolean")
			}
			refresh = b
		default:
			return false, errors.New("unsupported query parameter: " + key)
		}
	}
	return refresh, nil
}

func handleGetDatabaseTableLifecycle(svc dbDiagnosticsAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var actorPtr *service.AuthenticatedUser
		if actor, ok := actorFromContext(r.Context()); ok {
			actorPtr = &actor
		} else if _, _, ok := callerUserIDFromContext(r.Context()); !ok {
			writeMachineCredentialError(w, service.ErrMachineScopeDenied)
			return
		}
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "id"), "database id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		query, err := parseDBTableLifecycleQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}

		var resp model.DBTableLifecycleResponse
		budgetErr, fnErr := runPersonalSRECallSplit(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			resp, callErr = svc.GetTableLifecycle(ctx, actorPtr, resourceID, query)
			return callErr
		})
		if budgetErr != nil {
			writePersonalSREError(w, budgetErr)
			return
		}
		if fnErr != nil {
			writeDBDiagnosticsError(w, fnErr)
			return
		}
		model.NormalizeDBTableLifecycleResponse(&resp)
		writeJSON(w, http.StatusOK, resp)
	}
}

func parseDBTableLifecycleQuery(rawQuery string) (model.DBTableLifecycleQuery, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return model.DBTableLifecycleQuery{}, errors.New("invalid query parameters")
	}
	var q model.DBTableLifecycleQuery
	for key, vals := range values {
		if len(vals) != 1 {
			return q, errors.New(key + " must be a single value")
		}
		val := strings.TrimSpace(vals[0])
		switch key {
		case "database":
			q.Database = val
		case "table":
			q.Table = val
		case "days":
			if val == "" {
				return q, errors.New("days must be an integer between 1 and 90")
			}
			n, pErr := strconv.Atoi(val)
			if pErr != nil || n < model.MinDBTableLifecycleDays || n > model.MaxDBTableLifecycleDays {
				return q, errors.New("days must be an integer between 1 and 90")
			}
			q.Days = n
		case "eventType":
			types, tErr := model.ParseDBLifecycleEventTypes(val)
			if tErr != nil {
				return q, tErr
			}
			q.EventTypes = types
		case "refresh":
			if val == "" {
				return q, errors.New("refresh must be a boolean")
			}
			b, pErr := strconv.ParseBool(val)
			if pErr != nil {
				return q, errors.New("refresh must be a boolean")
			}
			q.Refresh = b
		default:
			return q, errors.New("unsupported query parameter: " + key)
		}
	}
	return q.ValidateAndNormalize()
}

func handleListDBHealthScoringPolicies(svc dbDiagnosticsAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		resp, err := svc.ListHealthScoringPolicies(r.Context(), actor)
		if err != nil {
			writeDBDiagnosticsError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.DBHealthScoringPolicy{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

type dbHealthScoringWeightsInput struct {
	SchemaDesign     *int `json:"schemaDesign"`
	IndexHygiene     *int `json:"indexHygiene"`
	StorageBloat     *int `json:"storageBloat"`
	CapacityRunway   *int `json:"capacityRunway"`
	RuntimeStability *int `json:"runtimeStability"`
}

type dbHealthScoringThresholdsInput struct {
	LargeTableGiB     *float64 `json:"largeTableGib"`
	BloatPctWarn      *float64 `json:"bloatPctWarn"`
	BloatPctCrit      *float64 `json:"bloatPctCrit"`
	AutoIncPctWarn    *float64 `json:"autoIncPctWarn"`
	AutoIncPctCrit    *float64 `json:"autoIncPctCrit"`
	UnusedIndexMinMiB *float64 `json:"unusedIndexMinMib"`
	CapacityTargetGiB *float64 `json:"capacityTargetGib"`
	RunwayDaysWarn    *int     `json:"runwayDaysWarn"`
	RunwayDaysCrit    *int     `json:"runwayDaysCrit"`
}

type dbHealthScoringPolicyUpsertInput struct {
	Weights         *dbHealthScoringWeightsInput    `json:"weights"`
	Thresholds      *dbHealthScoringThresholdsInput `json:"thresholds"`
	ExpectedVersion json.RawMessage                 `json:"expectedVersion,omitempty"`
}

func (in dbHealthScoringPolicyUpsertInput) toRequest() (model.DBHealthScoringPolicyUpsertRequest, error) {
	if in.Weights == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("weights is required")
	}
	if in.Weights.SchemaDesign == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("weights.schemaDesign is required")
	}
	if in.Weights.IndexHygiene == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("weights.indexHygiene is required")
	}
	if in.Weights.StorageBloat == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("weights.storageBloat is required")
	}
	if in.Weights.CapacityRunway == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("weights.capacityRunway is required")
	}
	if in.Weights.RuntimeStability == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("weights.runtimeStability is required")
	}

	if in.Thresholds == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("thresholds is required")
	}
	if in.Thresholds.LargeTableGiB == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("thresholds.largeTableGib is required")
	}
	if in.Thresholds.BloatPctWarn == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("thresholds.bloatPctWarn is required")
	}
	if in.Thresholds.BloatPctCrit == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("thresholds.bloatPctCrit is required")
	}
	if in.Thresholds.AutoIncPctWarn == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("thresholds.autoIncPctWarn is required")
	}
	if in.Thresholds.AutoIncPctCrit == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("thresholds.autoIncPctCrit is required")
	}
	if in.Thresholds.UnusedIndexMinMiB == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("thresholds.unusedIndexMinMib is required")
	}
	if in.Thresholds.CapacityTargetGiB == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("thresholds.capacityTargetGib is required")
	}
	if in.Thresholds.RunwayDaysWarn == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("thresholds.runwayDaysWarn is required")
	}
	if in.Thresholds.RunwayDaysCrit == nil {
		return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("thresholds.runwayDaysCrit is required")
	}

	var expectedVer *uint64
	if rawVer := bytes.TrimSpace(in.ExpectedVersion); len(rawVer) > 0 {
		if bytes.Equal(rawVer, []byte("null")) {
			return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("expectedVersion must be a positive integer")
		}
		var v uint64
		if err := json.Unmarshal(rawVer, &v); err != nil || v == 0 {
			return model.DBHealthScoringPolicyUpsertRequest{}, errors.New("expectedVersion must be a positive integer")
		}
		expectedVer = &v
	}

	return model.DBHealthScoringPolicyUpsertRequest{
		Weights: model.DBHealthScoringWeights{
			SchemaDesign:     *in.Weights.SchemaDesign,
			IndexHygiene:     *in.Weights.IndexHygiene,
			StorageBloat:     *in.Weights.StorageBloat,
			CapacityRunway:   *in.Weights.CapacityRunway,
			RuntimeStability: *in.Weights.RuntimeStability,
		},
		Thresholds: model.DBHealthScoringThresholds{
			LargeTableGiB:     *in.Thresholds.LargeTableGiB,
			BloatPctWarn:      *in.Thresholds.BloatPctWarn,
			BloatPctCrit:      *in.Thresholds.BloatPctCrit,
			AutoIncPctWarn:    *in.Thresholds.AutoIncPctWarn,
			AutoIncPctCrit:    *in.Thresholds.AutoIncPctCrit,
			UnusedIndexMinMiB: *in.Thresholds.UnusedIndexMinMiB,
			CapacityTargetGiB: *in.Thresholds.CapacityTargetGiB,
			RunwayDaysWarn:    *in.Thresholds.RunwayDaysWarn,
			RunwayDaysCrit:    *in.Thresholds.RunwayDaysCrit,
		},
		ExpectedVersion: expectedVer,
	}, nil
}

func handleUpsertDBHealthScoringPolicy(svc dbDiagnosticsAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		scopeKey := strings.TrimSpace(chi.URLParam(r, "scopeKey"))
		if _, err := model.ValidateDBHealthPolicyScopeKey(scopeKey); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var rawIn dbHealthScoringPolicyUpsertInput
		if status, code, msg, ok := decodeGovernanceJSONBody(r, dbDiagMaxBodyBytes, false, &rawIn); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		req, err := rawIn.toRequest()
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.UpsertHealthScoringPolicy(r.Context(), actor, scopeKey, req)
		if err != nil {
			writeDBDiagnosticsError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteDBHealthScoringPolicy(svc dbDiagnosticsAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		scopeKey := strings.TrimSpace(chi.URLParam(r, "scopeKey"))
		if _, err := model.ValidateDBHealthPolicyScopeKey(scopeKey); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.DeleteHealthScoringPolicy(r.Context(), actor, scopeKey); err != nil {
			writeDBDiagnosticsError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
