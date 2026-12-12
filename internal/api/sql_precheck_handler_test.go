package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fan/controlhub/internal/service"
)

func TestWriteSQLPrecheckError_MapsPGConnectionSentinels(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{
			name:       "pg connection not found maps to 404 query_connection_not_found",
			err:        fmt.Errorf("wrapped: %w", service.ErrSchemaConnectionNotFound),
			wantStatus: http.StatusNotFound,
			wantCode:   "query_connection_not_found",
		},
		{
			name:       "pg connection disabled maps to 403 query_connection_disabled",
			err:        fmt.Errorf("wrapped: %w", service.ErrSchemaConnectionDisabled),
			wantStatus: http.StatusForbidden,
			wantCode:   "query_connection_disabled",
		},
		{
			name:       "pg binding mismatch maps to 403 dsn_binding_mismatch",
			err:        fmt.Errorf("wrapped: %w", service.ErrSchemaBindingMismatch),
			wantStatus: http.StatusForbidden,
			wantCode:   "dsn_binding_mismatch",
		},
		{
			name:       "target unsupported maps to 409 sql_precheck_target_unsupported",
			err:        service.ErrSQLPrecheckTargetUnsupported,
			wantStatus: http.StatusConflict,
			wantCode:   "sql_precheck_target_unsupported",
		},
		{
			name:       "precheck not found maps to 404 sql_precheck_not_found",
			err:        service.ErrSQLPrecheckNotFound,
			wantStatus: http.StatusNotFound,
			wantCode:   "sql_precheck_not_found",
		},
		{
			name:       "rate limited maps to 429 query_rate_limited",
			err:        service.ErrQueryRateLimited,
			wantStatus: http.StatusTooManyRequests,
			wantCode:   "query_rate_limited",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeSQLPrecheckError(rec, tc.err)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			var body struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("unmarshal error body: %v", err)
			}
			if body.Error != tc.wantCode {
				t.Fatalf("error = %q, want %q", body.Error, tc.wantCode)
			}
		})
	}
}
