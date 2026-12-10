// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const maxResourceLabelFilterLength = 128

type errorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

type manualOverrideRequest struct {
	Value           any    `json:"value"`
	ExpectedVersion uint64 `json:"expectedVersion"`
}

type clearManualOverrideRequest struct {
	ExpectedVersion uint64 `json:"expectedVersion"`
}

func handleListResources(resourceService *service.ResourceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query, err := parseResourceListQuery(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		items, pageInfo, err := resourceService.List(r.Context(), query)
		if err != nil {
			writeServiceError(w, err)
			return
		}

		writeJSON(w, http.StatusOK, struct {
			Items    []model.Resource `json:"items"`
			PageInfo *model.PageInfo  `json:"pageInfo"`
		}{Items: items, PageInfo: pageInfo})
	}
}

func handleGetOverviewSummary(resourceService *service.ResourceService, envService *service.EnvironmentService, ownerService *service.OwnerService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		envIDs, err := parseUint64QueryValues(q["environmentId"], "environmentId")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if len(envIDs) > 1 {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "environmentId must be specified once")
			return
		}
		var envID *uint64
		if len(envIDs) == 1 {
			envID = &envIDs[0]
		}
		summary, err := resourceService.GetOverviewSummary(r.Context(), envID)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		if envService != nil {
			envs, err := envService.ListContext(r.Context())
			if err != nil {
				writeServiceError(w, err)
				return
			}
			summary.Environments = envs
		}
		if ownerService != nil {
			owners, err := ownerService.ListContext(r.Context())
			if err != nil {
				writeServiceError(w, err)
				return
			}
			summary.Owners = owners
		}
		if summary.AttentionResources == nil {
			summary.AttentionResources = []model.Resource{}
		}
		if summary.Environments == nil {
			summary.Environments = []model.Environment{}
		}
		if summary.Owners == nil {
			summary.Owners = []model.Owner{}
		}
		writeJSON(w, http.StatusOK, summary)
	}
}

func handleGetResource(resourceService *service.ResourceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		item, err := resourceService.GetContext(r.Context(), id)
		if err != nil {
			writeServiceError(w, err)
			return
		}

		writeJSON(w, http.StatusOK, struct {
			Resource interface{} `json:"resource"`
		}{Resource: item})
	}
}

func handleGetResourceEffectiveValues(resourceService *service.ResourceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		values, err := resourceService.GetEffectiveValues(r.Context(), id)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Values map[string]model.EffectiveValue `json:"values"`
		}{Values: values})
	}
}

func handleSetResourceOverride(resourceService *service.ResourceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var input manualOverrideRequest
		if err := decodeJSONBody(r, &input); err != nil {
			writeJSONError(w, http.StatusBadRequest, "malformed_json", "request body must be valid JSON")
			return
		}
		actorUserID, ok := actorUserIDFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		version, err := resourceService.SetManualOverride(r.Context(), actorUserID, id, chi.URLParam(r, "field"), input.Value, input.ExpectedVersion)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Version uint64 `json:"version"`
		}{Version: version})
	}
}

func handleClearResourceOverride(resourceService *service.ResourceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var input clearManualOverrideRequest
		if err := decodeJSONBody(r, &input); err != nil {
			writeJSONError(w, http.StatusBadRequest, "malformed_json", "request body must be valid JSON")
			return
		}
		actorUserID, ok := actorUserIDFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if err := resourceService.ClearManualOverride(r.Context(), actorUserID, id, chi.URLParam(r, "field"), input.ExpectedVersion); err != nil {
			writeServiceError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleCreateResource(resourceService *service.ResourceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input model.ResourceCreateInput
		if err := decodeJSONBody(r, &input); err != nil {
			writeJSONError(w, http.StatusBadRequest, "malformed_json", "request body must be valid JSON")
			return
		}

		actorUserID, ok := actorUserIDFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}

		created, err := resourceService.CreateInventory(r.Context(), actorUserID, input)
		if err != nil {
			writeServiceError(w, err)
			return
		}

		writeJSON(w, http.StatusCreated, created)
	}
}

func handlePatchResource(resourceService *service.ResourceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var patch model.ResourcePatchRequest
		if err := decodeJSONBody(r, &patch); err != nil {
			writeJSONError(w, http.StatusBadRequest, "malformed_json", "request body must be valid JSON")
			return
		}

		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}

		actorUserID, ok := actorUserIDFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}

		updated, err := resourceService.UpdateInventory(r.Context(), actorUserID, id, patch)
		if err != nil {
			writeServiceError(w, err)
			return
		}

		writeJSON(w, http.StatusOK, updated)
	}
}

func handleRecordHealthObservation(resourceService *service.ResourceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var observation model.HealthObservation
		if err := decodeJSONBody(r, &observation); err != nil {
			writeJSONError(w, http.StatusBadRequest, "malformed_json", "request body must be valid JSON")
			return
		}
		if machine, ok := machinePrincipalFromContext(r.Context()); ok {
			observation.Observer = "machine:" + machine.Name
		}
		if err := resourceService.ObserveHealth(r.Context(), id, observation); err != nil {
			writeServiceError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handlePreviewBulkResourceMutation(resourceService *service.ResourceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var request service.BulkResourceMutationRequest
		if err := decodeJSONBody(r, &request); err != nil {
			writeJSONError(w, http.StatusBadRequest, "malformed_json", "request body must be valid JSON")
			return
		}
		preview, err := resourceService.PreviewBulkResourceMutation(r.Context(), request)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, preview)
	}
}

func handleConfirmBulkResourceMutation(resourceService *service.ResourceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Request             service.BulkResourceMutationRequest `json:"request"`
			ReviewedFingerprint string                              `json:"reviewedFingerprint"`
		}
		if err := decodeJSONBody(r, &input); err != nil {
			writeJSONError(w, http.StatusBadRequest, "malformed_json", "request body must be valid JSON")
			return
		}
		actorUserID, ok := actorUserIDFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		preview, err := resourceService.ConfirmBulkResourceMutation(r.Context(), input.Request, input.ReviewedFingerprint, actorUserID)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, preview)
	}
}

func handleGetResourceProfile(resourceService *service.ResourceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		profile, err := resourceService.GetProfileContext(r.Context(), id)
		if err != nil {
			writeServiceError(w, err)
			return
		}

		writeJSON(w, http.StatusOK, profile)
	}
}

func handleArchiveResource(resourceService *service.ResourceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req model.ArchiveRequest
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "malformed_json", "request body must be valid JSON")
			return
		}

		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		actorUserID, ok := actorUserIDFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		archived, err := resourceService.ArchiveInventory(r.Context(), actorUserID, id, req)
		if err != nil {
			writeServiceError(w, err)
			return
		}

		writeJSON(w, http.StatusOK, archived)
	}
}

func handleUnarchiveResource(resourceService *service.ResourceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		actorUserID, ok := actorUserIDFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		unarchived, err := resourceService.UnarchiveInventory(r.Context(), actorUserID, id)
		if err != nil {
			writeServiceError(w, err)
			return
		}

		writeJSON(w, http.StatusOK, unarchived)
	}
}

func parseResourceListQuery(r *http.Request) (model.ResourceListQuery, error) {
	q := r.URL.Query()
	page, pageSize := model.NormalizePagination(
		parseIntDefault(q.Get("page"), model.DefaultPage),
		parseIntDefault(q.Get("pageSize"), model.DefaultPageSize),
	)
	ids, err := parseUint64QueryValues(q["id"], "id")
	if err != nil {
		return model.ResourceListQuery{}, err
	}
	if len(ids) > model.MaxResourceIDFilterCount {
		return model.ResourceListQuery{}, fmt.Errorf("at most %d id filters are allowed", model.MaxResourceIDFilterCount)
	}
	environmentIDs, err := parseUint64QueryValues(q["environmentId"], "environmentId")
	if err != nil {
		return model.ResourceListQuery{}, err
	}
	ownerIDs, err := parseUint64QueryValues(q["ownerId"], "ownerId")
	if err != nil {
		return model.ResourceListQuery{}, err
	}
	if len(ownerIDs) > 1 {
		return model.ResourceListQuery{}, errors.New("ownerId must be specified once")
	}
	var ownerID *uint64
	if len(ownerIDs) == 1 {
		ownerID = &ownerIDs[0]
	}
	labels := make([]model.ResourceLabelFilter, 0, len(q["label"]))
	for _, raw := range q["label"] {
		if raw == "" || utf8.RuneCountInString(raw) > maxResourceLabelFilterLength {
			return model.ResourceListQuery{}, fmt.Errorf("label must contain 1 to %d characters", maxResourceLabelFilterLength)
		}
		key, value, ok := strings.Cut(raw, ":")
		if key == "" || (ok && value == "") {
			return model.ResourceListQuery{}, errors.New("label must use key or key:value format")
		}
		labels = append(labels, model.ResourceLabelFilter{Key: key, Value: value})
	}
	return model.ResourceListQuery{
		IDs:              ids,
		ResourceTypes:    model.DedupStrings(q["resourceType"]),
		ResourceSubtypes: model.DedupStrings(q["resourceSubtype"]),
		EnvironmentIDs:   environmentIDs,
		LifecycleStatus:  model.DedupStrings(q["lifecycleStatus"]),
		HealthStatuses:   model.DedupStrings(q["healthStatus"]),
		Query:            q.Get("q"),
		OwnerID:          ownerID,
		LabelFilters:     labels,
		IncludeArchived:  q.Get("includeArchived") == "true",
		ArchivedOnly:     q.Get("archivedOnly") == "true",
		Page:             page,
		PageSize:         pageSize,
	}, nil
}

func parseIntDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

func parseUint64IDParam(raw, name string) (uint64, error) {
	if raw == "" {
		return 0, fmt.Errorf("%s is required", name)
	}
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return id, nil
}

func parseUint64QueryValues(values []string, name string) ([]uint64, error) {
	if len(values) == 0 {
		return nil, nil
	}
	seen := make(map[uint64]bool, len(values))
	result := make([]uint64, 0, len(values))
	for _, raw := range values {
		if raw == "" {
			return nil, fmt.Errorf("%s must be a positive integer", name)
		}
		id, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || id == 0 {
			return nil, fmt.Errorf("%s must be a positive integer", name)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		result = append(result, id)
	}
	if len(result) == 0 {
		return nil, nil
	}
	return result, nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorResponse{Error: code, Message: message})
}

func writeServiceError(w http.ResponseWriter, err error) {
	switch {
	case errors.As(err, new(*service.ValidationError)):
		var ve *service.ValidationError
		errors.As(err, &ve)
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "validation_failed",
			"message": ve.Message,
			"details": ve.Fields,
		})
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrEnvironmentNotFound):
		writeJSONError(w, http.StatusNotFound, "environment_not_found", err.Error())
	case errors.Is(err, service.ErrOwnerNotFound):
		writeJSONError(w, http.StatusNotFound, "owner_not_found", err.Error())
	case errors.Is(err, service.ErrResourceNotFound):
		writeJSONError(w, http.StatusNotFound, "resource_not_found", err.Error())
	case errors.Is(err, service.ErrRelationNotFound):
		writeJSONError(w, http.StatusNotFound, "relation_not_found", err.Error())
	case errors.Is(err, service.ErrResourceNameConflict):
		writeJSONError(w, http.StatusConflict, "resource_name_conflict", err.Error())
	case errors.Is(err, service.ErrResourceAliasConflict):
		writeJSONError(w, http.StatusConflict, "resource_alias_conflict", err.Error())
	case errors.Is(err, service.ErrResourceExternalIdentifierConflict):
		writeJSONError(w, http.StatusConflict, "resource_external_identifier_conflict", err.Error())
	case errors.Is(err, service.ErrResourceConflict):
		writeJSONError(w, http.StatusConflict, "resource_conflict", err.Error())
	case errors.Is(err, service.ErrBulkResourceMutationConflict):
		writeJSONError(w, http.StatusConflict, "bulk_resource_mutation_conflict", err.Error())
	case errors.Is(err, service.ErrRelationConflict):
		writeJSONError(w, http.StatusConflict, "relation_conflict", err.Error())
	case errors.Is(err, service.ErrResourceArchived):
		writeJSONError(w, http.StatusConflict, "resource_archived", "resource is archived")
	case errors.Is(err, service.ErrProfileNotSupported):
		writeJSONError(w, http.StatusBadRequest, "profile_not_supported", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
