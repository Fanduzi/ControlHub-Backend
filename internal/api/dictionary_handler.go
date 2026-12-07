// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"net/http"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func handleListEnvironments(envService *service.EnvironmentService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		items, err := envService.ListContext(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
			return
		}

		writeJSON(w, http.StatusOK, struct {
			Items []model.Environment `json:"items"`
		}{Items: items})
	}
}

func handleListOwners(ownerService *service.OwnerService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		items, err := ownerService.ListContext(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
			return
		}

		writeJSON(w, http.StatusOK, struct {
			Items []model.Owner `json:"items"`
		}{Items: items})
	}
}

func handleListRoles(roleService *service.RoleService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		items, err := roleService.ListContext(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
			return
		}

		writeJSON(w, http.StatusOK, struct {
			Items []model.Role `json:"items"`
		}{Items: items})
	}
}

func handleListLifecycleStatuses(lifecycleStatusService *service.LifecycleStatusService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		items, err := lifecycleStatusService.List()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
			return
		}

		writeJSON(w, http.StatusOK, struct {
			Items []model.DictionaryItem `json:"items"`
		}{Items: items})
	}
}

func handleListHealthStatuses(healthStatusService *service.HealthStatusService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		items, err := healthStatusService.List()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
			return
		}

		writeJSON(w, http.StatusOK, struct {
			Items []model.DictionaryItem `json:"items"`
		}{Items: items})
	}
}

func handleListResourceTypes(resourceTypeService *service.ResourceTypeService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		items, err := resourceTypeService.List()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
			return
		}

		writeJSON(w, http.StatusOK, struct {
			Items []model.DictionaryItem `json:"items"`
		}{Items: items})
	}
}

func handleListRelationTypes(relationTypeService *service.RelationTypeService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		items, err := relationTypeService.List()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
			return
		}

		writeJSON(w, http.StatusOK, struct {
			Items []model.DictionaryItem `json:"items"`
		}{Items: items})
	}
}

func handleListResourceSubtypes(subtypeService *service.ResourceSubtypeService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		resourceType := r.URL.Query().Get("resourceType")
		if resourceType == "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "resourceType query parameter is required")
			return
		}

		items, err := subtypeService.List(resourceType)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
			return
		}

		writeJSON(w, http.StatusOK, struct {
			ResourceType string                 `json:"resourceType"`
			Subtypes     []model.DictionaryItem `json:"subtypes"`
		}{
			ResourceType: resourceType,
			Subtypes:     items,
		})
	}
}
