package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type stubDBDDLRunnerService struct {
	expectedToken  string
	expectedDigest string
	runner         model.DBDDLRunner
}

func (s *stubDBDDLRunnerService) ListRunners(ctx context.Context, actor service.AuthenticatedUser) (model.DBDDLRunnerListResponse, error) {
	return model.DBDDLRunnerListResponse{Items: []model.DBDDLRunner{s.runner}}, nil
}

func (s *stubDBDDLRunnerService) CreateRunner(ctx context.Context, actor service.AuthenticatedUser, req model.DBDDLRunnerCreateRequest) (model.DBDDLRunnerIssueResponse, error) {
	return model.DBDDLRunnerIssueResponse{Runner: s.runner, Token: s.expectedToken}, nil
}

func (s *stubDBDDLRunnerService) UpdateRunner(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.DBDDLRunnerUpdateRequest) (model.DBDDLRunner, error) {
	return s.runner, nil
}

func (s *stubDBDDLRunnerService) RotateToken(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.DBDDLRunnerRotateTokenRequest) (model.DBDDLRunnerIssueResponse, error) {
	return model.DBDDLRunnerIssueResponse{Runner: s.runner, Token: s.expectedToken}, nil
}

func (s *stubDBDDLRunnerService) DeleteRunner(ctx context.Context, actor service.AuthenticatedUser, id uint64) error {
	return nil
}

func (s *stubDBDDLRunnerService) AuthenticateRunner(ctx context.Context, rawToken, presentedDigest string) (model.DBDDLRunner, error) {
	if rawToken != s.expectedToken {
		return model.DBDDLRunner{}, service.ErrDDLRunnerUnauthorized
	}
	if s.expectedDigest != "" && presentedDigest != s.expectedDigest {
		return model.DBDDLRunner{}, service.ErrDDLRunnerDigestMismatch
	}
	return s.runner, nil
}

func (s *stubDBDDLRunnerService) RecordHeartbeat(ctx context.Context, runner model.DBDDLRunner, req model.DDLRunnerHeartbeatRequest) (model.DDLRunnerHeartbeatResponse, error) {
	return model.DDLRunnerHeartbeatResponse{
		RunnerID:        runner.ID,
		RunnerKey:       runner.RunnerKey,
		Status:          runner.Status,
		LastHeartbeatAt: time.Now().UTC(),
	}, nil
}

func (s *stubDBDDLRunnerService) ClaimJob(ctx context.Context, runner model.DBDDLRunner) (model.DDLRunnerClaimedJob, error) {
	return model.DDLRunnerClaimedJob{Claimed: false}, nil
}

func (s *stubDBDDLRunnerService) RenewLease(ctx context.Context, runner model.DBDDLRunner, execID uint64, req model.DDLRunnerLeaseRequest) (model.DDLRunnerLeaseResponse, error) {
	return model.DDLRunnerLeaseResponse{
		Renewed:        true,
		LeaseExpiresAt: time.Now().UTC().Add(90 * time.Second),
		ControlSignal:  model.SQLExecSignalNone,
	}, nil
}

func (s *stubDBDDLRunnerService) CompleteJob(ctx context.Context, runner model.DBDDLRunner, execID uint64, req model.DDLRunnerCompleteRequest) (model.DDLRunnerCompleteResponse, error) {
	return model.DDLRunnerCompleteResponse{ExecutionID: execID, Status: req.Outcome}, nil
}

func TestDDLRunnerProtocolAuthBoundary(t *testing.T) {
	validToken := "chdr_" + strings.Repeat("e", 64)
	validDigest := "sha256:" + strings.Repeat("f", 64)
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

	stub := &stubDBDDLRunnerService{
		expectedToken:  validToken,
		expectedDigest: validDigest,
		runner: model.DBDDLRunner{
			ID:                 7,
			Name:               "runner-alpha",
			RunnerKey:          "rk_alpha",
			AllowedResourceIDs: []uint64{10},
			AllowedModes:       []string{model.DDLRunnerModeMySQLGhost},
			PinnedImageDigest:  validDigest,
			Status:             model.DDLRunnerStatusActive,
			Version:            1,
			CreatedByUserID:    1,
			CreatedAt:          now,
			UpdatedAt:          now,
		},
	}

	adminToken := mintToken(t, "test-secret", 1, "admin", now)
	editorToken := mintToken(t, "test-secret", 2, "editor", now)

	server := NewTestServer()
	deps := server.deps
	deps.AuthService = newMiddlewareAuthService("test-secret")
	deps.DBDDLRunnerService = stub
	router := NewRouter(deps)

	// 1. /ddl-runner/* MUST reject missing token, Operator JWT, and chmp_* with 401 unauthorized.
	for _, tc := range []struct {
		name string
		auth string
	}{
		{"missing", ""},
		{"operator jwt", "Bearer " + adminToken},
		{"machine chmp token", "Bearer chmp_" + strings.Repeat("1", 64)},
	} {
		req := httptest.NewRequest(http.MethodPost, "/ddl-runner/heartbeat", bytes.NewReader([]byte(`{}`)))
		req.Header.Set("Content-Type", "application/json")
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("POST /ddl-runner/heartbeat (%s) status = %d, want 401 (body=%s)", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 2. Valid chdr_* with mismatched image digest -> 403 ddl_runner_digest_mismatch.
	reqBadDigest := httptest.NewRequest(http.MethodPost, "/ddl-runner/heartbeat", bytes.NewReader([]byte(`{}`)))
	reqBadDigest.Header.Set("Content-Type", "application/json")
	reqBadDigest.Header.Set("Authorization", "Bearer "+validToken)
	reqBadDigest.Header.Set(model.DDLRunnerImageDigestHeader, "sha256:"+strings.Repeat("0", 64))
	recBadDigest := httptest.NewRecorder()
	router.ServeHTTP(recBadDigest, reqBadDigest)
	if recBadDigest.Code != http.StatusForbidden {
		t.Fatalf("mismatched digest status = %d, want 403", recBadDigest.Code)
	}
	var errEnv struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(recBadDigest.Body.Bytes(), &errEnv)
	if errEnv.Error != "ddl_runner_digest_mismatch" {
		t.Fatalf("mismatched digest error = %q, want ddl_runner_digest_mismatch", errEnv.Error)
	}

	// 3. Valid chdr_* + matching digest -> 200 OK with Cache-Control: no-store.
	reqOK := httptest.NewRequest(http.MethodPost, "/ddl-runner/claim", bytes.NewReader([]byte(`{}`)))
	reqOK.Header.Set("Content-Type", "application/json")
	reqOK.Header.Set("Authorization", "Bearer "+validToken)
	reqOK.Header.Set(model.DDLRunnerImageDigestHeader, validDigest)
	recOK := httptest.NewRecorder()
	router.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("valid /ddl-runner/claim status = %d, want 200 (body=%s)", recOK.Code, recOK.Body.String())
	}
	if recOK.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on /ddl-runner/claim, got %q", recOK.Header().Get("Cache-Control"))
	}

	// 4. Admin /admin/db-ddl-runners MUST reject runner chdr_* tokens (401) and non-admin operators (403).
	reqRunnerOnAdmin := httptest.NewRequest(http.MethodGet, "/admin/db-ddl-runners", nil)
	reqRunnerOnAdmin.Header.Set("Authorization", "Bearer "+validToken)
	recRunnerOnAdmin := httptest.NewRecorder()
	router.ServeHTTP(recRunnerOnAdmin, reqRunnerOnAdmin)
	if recRunnerOnAdmin.Code != http.StatusUnauthorized {
		t.Fatalf("chdr_ token on /admin/db-ddl-runners status = %d, want 401", recRunnerOnAdmin.Code)
	}

	reqEditorOnAdmin := httptest.NewRequest(http.MethodGet, "/admin/db-ddl-runners", nil)
	reqEditorOnAdmin.Header.Set("Authorization", "Bearer "+editorToken)
	recEditorOnAdmin := httptest.NewRecorder()
	router.ServeHTTP(recEditorOnAdmin, reqEditorOnAdmin)
	if recEditorOnAdmin.Code != http.StatusForbidden {
		t.Fatalf("editor on /admin/db-ddl-runners status = %d, want 403", recEditorOnAdmin.Code)
	}

	// 5. Global admin GET /admin/db-ddl-runners succeeds and never leaks token_hash.
	reqAdmin := httptest.NewRequest(http.MethodGet, "/admin/db-ddl-runners", nil)
	reqAdmin.Header.Set("Authorization", "Bearer "+adminToken)
	recAdmin := httptest.NewRecorder()
	router.ServeHTTP(recAdmin, reqAdmin)
	if recAdmin.Code != http.StatusOK {
		t.Fatalf("admin GET /admin/db-ddl-runners status = %d, want 200 (body=%s)", recAdmin.Code, recAdmin.Body.String())
	}
	if strings.Contains(recAdmin.Body.String(), "tokenHash") || strings.Contains(recAdmin.Body.String(), "chdr_") {
		t.Fatalf("secret leaked in GET /admin/db-ddl-runners response: %s", recAdmin.Body.String())
	}
}
