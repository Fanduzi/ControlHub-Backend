package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func handleGitServiceCatalogScan(catalog *service.GitServiceCatalogService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, _ := machinePrincipalFromContext(r.Context())
		scan, err := decodeCatalogScan(http.MaxBytesReader(w, r.Body, model.MaxGitServiceCatalogBytes))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "expected one bounded catalog scan with an explicit service member")
			return
		}
		result, err := catalog.Sync(r.Context(), principal, scan)
		switch {
		case errors.Is(err, service.ErrMachineScopeDenied):
			writeMachineCredentialError(w, err)
		case errors.Is(err, service.ErrCollectorScanConflict):
			writeJSONError(w, http.StatusConflict, "collector_scan_conflict", "catalog scan ID was already used with different content")
		case errors.Is(err, service.ErrCollectorStateLimit):
			writeJSONError(w, http.StatusConflict, "collector_state_limit", "collector state limit reached")
		case err != nil:
			writeServiceError(w, err)
		default:
			writeJSON(w, http.StatusOK, struct {
				Result model.CollectorScanResult `json:"result"`
			}{Result: result})
		}
	}
}

func decodeCatalogScan(body io.Reader) (model.GitServiceScan, error) {
	var scan model.GitServiceScan
	dec := json.NewDecoder(body)
	invalid := errors.New("invalid catalog scan")
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return scan, invalid
	}
	dec.DisallowUnknownFields()
	fields := map[string]any{"scanId": &scan.ScanID, "result": &scan.Result, "revision": &scan.Revision, "service": &scan.Service}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return scan, invalid
		}
		field, _ := token.(string)
		target, ok := fields[field]
		if !ok || dec.Decode(target) != nil {
			return scan, invalid
		}
		delete(fields, field)
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return scan, invalid
	}
	if _, err := dec.Token(); err != io.EOF || fields["service"] != nil {
		return scan, invalid
	}
	return scan, nil
}
