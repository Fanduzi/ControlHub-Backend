package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type complianceAPI interface {
	GetPosture(ctx context.Context, actor service.AuthenticatedUser, window string) (model.CompliancePostureResponse, error)
	ListExports(ctx context.Context, actor service.AuthenticatedUser, page, pageSize int) (model.ComplianceEvidenceExportListResponse, error)
	ExportEvidencePack(ctx context.Context, actor service.AuthenticatedUser, req model.ComplianceEvidencePackRequest) (model.ComplianceEvidencePackOutput, error)
}

var complianceEvidencePackAllowedFields = map[string][]string{
	"from":               nil,
	"to":                 nil,
	"artifacts":          nil,
	"maxRowsPerArtifact": nil,
}

var minComplianceExportTime = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

func handleGetCompliancePosture(svc complianceAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if !isGlobalAdminActor(actor) {
			writeJSONError(w, http.StatusForbidden, "forbidden", "global admin role required to view compliance posture")
			return
		}

		q := r.URL.Query()
		window := ""
		if vals, present := q["window"]; present {
			if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "window must be one of 7d, 30d, or 90d")
				return
			}
			window = strings.TrimSpace(vals[0])
		}
		res, err := svc.GetPosture(r.Context(), actor, window)
		if err != nil {
			writeComplianceError(w, err)
			return
		}
		if res.Controls == nil {
			res.Controls = []model.ComplianceControlResult{}
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleListComplianceEvidencePacks(svc complianceAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if !isGlobalAdminActor(actor) {
			writeJSONError(w, http.StatusForbidden, "forbidden", "global admin role required to list compliance evidence packs")
			return
		}

		q := r.URL.Query()
		page := model.DefaultPage
		if vals, present := q["page"]; present {
			if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "page must be between 1 and 100000")
				return
			}
			parsed, err := strconv.Atoi(strings.TrimSpace(vals[0]))
			if err != nil || parsed < 1 || parsed > 100000 {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "page must be between 1 and 100000")
				return
			}
			page = parsed
		}
		pageSize := model.DefaultPageSize
		if vals, present := q["pageSize"]; present {
			if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "pageSize must be between 1 and 100")
				return
			}
			parsed, err := strconv.Atoi(strings.TrimSpace(vals[0]))
			if err != nil || parsed < 1 || parsed > model.MaxPageSize {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "pageSize must be between 1 and 100")
				return
			}
			pageSize = parsed
		}

		res, err := svc.ListExports(r.Context(), actor, page, pageSize)
		if err != nil {
			writeComplianceError(w, err)
			return
		}
		if res.Items == nil {
			res.Items = []model.ComplianceEvidenceExportRecord{}
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleExportComplianceEvidencePack(svc complianceAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if !isGlobalAdminActor(actor) {
			writeJSONError(w, http.StatusForbidden, "forbidden", "global admin role required to export compliance evidence packs")
			return
		}

		var rawReq struct {
			From               *string   `json:"from,omitempty"`
			To                 *string   `json:"to,omitempty"`
			Artifacts          *[]string `json:"artifacts,omitempty"`
			MaxRowsPerArtifact *int      `json:"maxRowsPerArtifact,omitempty"`
		}
		if err := decodeStrictUserAdminBody(r, true, complianceEvidencePackAllowedFields, &rawReq,
			nullScalarField{"from", "string"},
			nullScalarField{"to", "string"},
			nullScalarField{"artifacts", "array"},
			nullScalarField{"maxRowsPerArtifact", "integer"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}

		var req model.ComplianceEvidencePackRequest
		if rawReq.Artifacts != nil {
			if len(*rawReq.Artifacts) == 0 {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "artifacts must contain at least one artifact name when provided")
				return
			}
			req.Artifacts = *rawReq.Artifacts
		}
		if rawReq.From != nil {
			t, err := time.Parse(time.RFC3339, strings.TrimSpace(*rawReq.From))
			if err != nil || t.UTC().Before(minComplianceExportTime) {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "from must be a valid RFC3339 timestamp on or after 1980-01-01T00:00:00Z")
				return
			}
			utc := t.UTC()
			req.From = &utc
		}
		if rawReq.To != nil {
			t, err := time.Parse(time.RFC3339, strings.TrimSpace(*rawReq.To))
			if err != nil || t.UTC().Before(minComplianceExportTime) {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "to must be a valid RFC3339 timestamp on or after 1980-01-01T00:00:00Z")
				return
			}
			utc := t.UTC()
			req.To = &utc
		}
		if rawReq.MaxRowsPerArtifact != nil {
			if *rawReq.MaxRowsPerArtifact < 1 || *rawReq.MaxRowsPerArtifact > model.MaxComplianceExportMaxRows {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", fmt.Sprintf("maxRowsPerArtifact must be between 1 and %d", model.MaxComplianceExportMaxRows))
				return
			}
			req.MaxRowsPerArtifact = *rawReq.MaxRowsPerArtifact
		}

		out, err := svc.ExportEvidencePack(r.Context(), actor, req)
		if err != nil {
			writeComplianceError(w, err)
			return
		}

		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="controlhub-compliance-%s.zip"`, out.Record.ExportKey))
		w.Header().Set("X-ControlHub-Evidence-Export-Key", out.Record.ExportKey)
		w.Header().Set("X-ControlHub-Evidence-Archive-SHA256", out.Record.ArchiveSHA256)
		w.Header().Set("X-ControlHub-Evidence-Manifest-SHA256", out.Record.ManifestSHA256)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out.ZipBytes)
	}
}

func writeComplianceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "global admin role required")
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrComplianceExportTooLarge):
		writeJSONError(w, http.StatusRequestEntityTooLarge, "compliance_export_too_large", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
