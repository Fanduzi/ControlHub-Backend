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

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/totp"
)

type stubUserMFABoundaryAPI struct{}

func (*stubUserMFABoundaryAPI) Status(context.Context, service.AuthenticatedUser) (model.UserMFATOTPStatusResponse, error) {
	return model.UserMFATOTPStatusResponse{Enabled: false}, nil
}

func (*stubUserMFABoundaryAPI) Enroll(_ context.Context, actor service.AuthenticatedUser) (model.UserMFATOTPEnrollResponse, error) {
	return model.UserMFATOTPEnrollResponse{
		Secret:     "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP",
		OTPAuthURL: "otpauth://totp/ControlHub:" + actor.Email + "?algorithm=SHA1&digits=6&issuer=ControlHub&period=30&secret=JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP",
		Issuer:     "ControlHub",
		Account:    actor.Email,
		EnrolledAt: time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC),
	}, nil
}

func (*stubUserMFABoundaryAPI) VerifyAndEnable(context.Context, service.AuthenticatedUser, model.UserMFATOTPVerifyRequest) (model.UserMFATOTPVerifyResponse, error) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	return model.UserMFATOTPVerifyResponse{
		Enabled:                true,
		EnrolledAt:             &now,
		VerifiedAt:             &now,
		RecoveryCodesRemaining: 8,
		RecoveryCodes: []string{
			"ABCDE-FGHJK", "LMNPQ-RSTUV", "WXYZ2-34567", "89ABC-DEFGH",
			"JKLMN-PQRST", "UVWXY-Z2345", "6789A-BCDEF", "GHJKL-MNPQR",
		},
	}, nil
}

func (*stubUserMFABoundaryAPI) RegenerateRecoveryCodes(context.Context, service.AuthenticatedUser, model.UserMFATOTPRecoveryCodesRegenerateRequest) (model.UserMFATOTPRecoveryCodesRegenerateResponse, error) {
	return model.UserMFATOTPRecoveryCodesRegenerateResponse{
		RecoveryCodes: []string{
			"ABCDE-FGHJK", "LMNPQ-RSTUV", "WXYZ2-34567", "89ABC-DEFGH",
			"JKLMN-PQRST", "UVWXY-Z2345", "6789A-BCDEF", "GHJKL-MNPQR",
		},
		RecoveryCodesRemaining: 8,
	}, nil
}

func (*stubUserMFABoundaryAPI) Disable(context.Context, service.AuthenticatedUser, model.UserMFATOTPDisableRequest) (model.UserMFATOTPStatusResponse, error) {
	return model.UserMFATOTPStatusResponse{Enabled: false}, nil
}

func (*stubUserMFABoundaryAPI) AdminResetMFA(context.Context, service.AuthenticatedUser, uint64) (model.SessionMutationResponse, error) {
	return model.SessionMutationResponse{Status: "mfa_reset", SessionsRevoked: true}, nil
}

type failingUserMFAAPI struct{ err error }

func (f *failingUserMFAAPI) Status(context.Context, service.AuthenticatedUser) (model.UserMFATOTPStatusResponse, error) {
	return model.UserMFATOTPStatusResponse{}, f.err
}
func (f *failingUserMFAAPI) Enroll(context.Context, service.AuthenticatedUser) (model.UserMFATOTPEnrollResponse, error) {
	return model.UserMFATOTPEnrollResponse{}, f.err
}
func (f *failingUserMFAAPI) VerifyAndEnable(context.Context, service.AuthenticatedUser, model.UserMFATOTPVerifyRequest) (model.UserMFATOTPVerifyResponse, error) {
	return model.UserMFATOTPVerifyResponse{}, f.err
}
func (f *failingUserMFAAPI) RegenerateRecoveryCodes(context.Context, service.AuthenticatedUser, model.UserMFATOTPRecoveryCodesRegenerateRequest) (model.UserMFATOTPRecoveryCodesRegenerateResponse, error) {
	return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, f.err
}
func (f *failingUserMFAAPI) Disable(context.Context, service.AuthenticatedUser, model.UserMFATOTPDisableRequest) (model.UserMFATOTPStatusResponse, error) {
	return model.UserMFATOTPStatusResponse{}, f.err
}
func (f *failingUserMFAAPI) AdminResetMFA(context.Context, service.AuthenticatedUser, uint64) (model.SessionMutationResponse, error) {
	return model.SessionMutationResponse{}, f.err
}

type staticAuthMFATOTPStore struct {
	rec           *model.UserMFATOTPRecord
	advanced      bool
	recoveryCodes map[string]bool
}

func (s *staticAuthMFATOTPStore) GetByUserID(_ context.Context, userID uint64) (*model.UserMFATOTPRecord, error) {
	if s.rec == nil || s.rec.UserID != userID {
		return nil, nil
	}
	cp := *s.rec
	return &cp, nil
}

func (s *staticAuthMFATOTPStore) AdvanceLoginStep(_ context.Context, userID uint64, step int64) (bool, error) {
	if s.rec == nil || s.rec.UserID != userID || !s.rec.Enabled {
		return false, nil
	}
	if s.rec.LastUsedStep != nil && step <= *s.rec.LastUsedStep {
		return false, nil
	}
	st := step
	s.rec.LastUsedStep = &st
	s.advanced = true
	return true, nil
}

func (s *staticAuthMFATOTPStore) ConsumeRecoveryCode(_ context.Context, userID uint64, codeHash string, _ time.Time) (bool, error) {
	if s.rec == nil || s.rec.UserID != userID || !s.rec.Enabled || s.recoveryCodes == nil {
		return false, nil
	}
	unused, ok := s.recoveryCodes[codeHash]
	if !ok || !unused {
		return false, nil
	}
	s.recoveryCodes[codeHash] = false
	return true, nil
}

type recordingAuthAuditEmitter struct {
	events []struct {
		eventType string
		result    string
		actorID   *uint64
	}
}

func (r *recordingAuthAuditEmitter) EmitAuthAudit(eventType, result string, actorUserID *uint64, _ *uint64) error {
	r.events = append(r.events, struct {
		eventType string
		result    string
		actorID   *uint64
	}{eventType: eventType, result: result, actorID: actorUserID})
	return nil
}

func TestUserMFAHandlers_StrictJSONHeadersAndErrorMapping(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	adminToken := mintToken(t, "test-secret", 1, "admin", now)
	editorToken := mintToken(t, "test-secret", 7, "editor", now)

	makeRouter := func(svc userMFAAPI) http.Handler {
		server := NewTestServer()
		deps := server.deps
		deps.AuthService = newMiddlewareAuthService("test-secret")
		deps.UserMFAService = svc
		deps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: func() time.Time { return now }}
		return NewRouter(deps)
	}

	r := makeRouter(&stubUserMFABoundaryAPI{})

	// GET /me/mfa/totp returns 200 + Cache-Control: no-store.
	getReq := httptest.NewRequest(http.MethodGet, "/me/mfa/totp", nil)
	getReq.Header.Set("Authorization", "Bearer "+editorToken)
	getRec := httptest.NewRecorder()
	r.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK || getRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /me/mfa/totp = %d cc=%q", getRec.Code, getRec.Header().Get("Cache-Control"))
	}

	// POST /me/mfa/totp/enroll accepts empty body and sets Cache-Control: no-store.
	enrReq := httptest.NewRequest(http.MethodPost, "/me/mfa/totp/enroll", nil)
	enrReq.Header.Set("Authorization", "Bearer "+editorToken)
	enrRec := httptest.NewRecorder()
	r.ServeHTTP(enrRec, enrReq)
	if enrRec.Code != http.StatusOK || enrRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("POST enroll = %d cc=%q body=%s", enrRec.Code, enrRec.Header().Get("Cache-Control"), enrRec.Body.String())
	}

	// Unknown JSON field on verify rejected with 400 validation_failed.
	badVerifyReq := httptest.NewRequest(http.MethodPost, "/me/mfa/totp/verify", strings.NewReader(`{"code":"123456","extra":true}`))
	badVerifyReq.Header.Set("Authorization", "Bearer "+editorToken)
	badVerifyRec := httptest.NewRecorder()
	r.ServeHTTP(badVerifyRec, badVerifyReq)
	assertAPIError(t, badVerifyRec, http.StatusBadRequest, "validation_failed")

	// Error mapping checks: ErrInvalidMFACode -> 400 invalid_mfa_code (never 401!),
	// ErrInvalidCredentials -> 403 invalid_credentials (never 401!), ErrSelfActionForbidden -> 403 self_action_forbidden.
	rInvalidCode := makeRouter(&failingUserMFAAPI{err: service.ErrInvalidMFACode})
	vReq := httptest.NewRequest(http.MethodPost, "/me/mfa/totp/verify", strings.NewReader(`{"code":"123456"}`))
	vReq.Header.Set("Authorization", "Bearer "+editorToken)
	vRec := httptest.NewRecorder()
	rInvalidCode.ServeHTTP(vRec, vReq)
	assertAPIError(t, vRec, http.StatusBadRequest, "invalid_mfa_code")

	rWrongPw := makeRouter(&failingUserMFAAPI{err: service.ErrInvalidCredentials})
	dReq := httptest.NewRequest(http.MethodPost, "/me/mfa/totp/disable", strings.NewReader(`{"currentPassword":"wrong","code":"123456"}`))
	dReq.Header.Set("Authorization", "Bearer "+editorToken)
	dRec := httptest.NewRecorder()
	rWrongPw.ServeHTTP(dRec, dReq)
	assertAPIError(t, dRec, http.StatusForbidden, "invalid_credentials")

	// Regenerate recovery codes: strict JSON, Cache-Control: no-store, 403 on wrong password, 400 on invalid_mfa_code.
	regenBadReq := httptest.NewRequest(http.MethodPost, "/me/mfa/totp/recovery-codes/regenerate", strings.NewReader(`{"currentPassword":"ok","code":"123456","unknown":1}`))
	regenBadReq.Header.Set("Authorization", "Bearer "+editorToken)
	regenBadRec := httptest.NewRecorder()
	r.ServeHTTP(regenBadRec, regenBadReq)
	assertAPIError(t, regenBadRec, http.StatusBadRequest, "validation_failed")

	regenOKReq := httptest.NewRequest(http.MethodPost, "/me/mfa/totp/recovery-codes/regenerate", strings.NewReader(`{"currentPassword":"ok","code":"123456"}`))
	regenOKReq.Header.Set("Authorization", "Bearer "+editorToken)
	regenOKRec := httptest.NewRecorder()
	r.ServeHTTP(regenOKRec, regenOKReq)
	if regenOKRec.Code != http.StatusOK || regenOKRec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(regenOKRec.Body.String(), `"recoveryCodesRemaining":8`) {
		t.Fatalf("POST regenerate = %d cc=%q body=%s", regenOKRec.Code, regenOKRec.Header().Get("Cache-Control"), regenOKRec.Body.String())
	}

	regenWrongPwReq := httptest.NewRequest(http.MethodPost, "/me/mfa/totp/recovery-codes/regenerate", strings.NewReader(`{"currentPassword":"wrong","code":"123456"}`))
	regenWrongPwReq.Header.Set("Authorization", "Bearer "+editorToken)
	regenWrongPwRec := httptest.NewRecorder()
	rWrongPw.ServeHTTP(regenWrongPwRec, regenWrongPwReq)
	assertAPIError(t, regenWrongPwRec, http.StatusForbidden, "invalid_credentials")

	regenBadCodeReq := httptest.NewRequest(http.MethodPost, "/me/mfa/totp/recovery-codes/regenerate", strings.NewReader(`{"currentPassword":"ok","code":"123456"}`))
	regenBadCodeReq.Header.Set("Authorization", "Bearer "+editorToken)
	regenBadCodeRec := httptest.NewRecorder()
	rInvalidCode.ServeHTTP(regenBadCodeRec, regenBadCodeReq)
	assertAPIError(t, regenBadCodeRec, http.StatusBadRequest, "invalid_mfa_code")

	rSelf := makeRouter(&failingUserMFAAPI{err: service.ErrSelfActionForbidden})
	sReq := httptest.NewRequest(http.MethodPost, "/admin/users/1/reset-mfa", nil)
	sReq.Header.Set("Authorization", "Bearer "+adminToken)
	sRec := httptest.NewRecorder()
	rSelf.ServeHTTP(sRec, sReq)
	assertAPIError(t, sRec, http.StatusForbidden, "self_action_forbidden")

	// Non-admin editor blocked from POST /admin/users/7/reset-mfa with 403.
	edResetReq := httptest.NewRequest(http.MethodPost, "/admin/users/7/reset-mfa", nil)
	edResetReq.Header.Set("Authorization", "Bearer "+editorToken)
	edResetRec := httptest.NewRecorder()
	r.ServeHTTP(edResetRec, edResetReq)
	assertAPIError(t, edResetRec, http.StatusForbidden, "forbidden")
}

func TestHandleLogin_MFARequiredInvalidAndSuccess(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 15, 0, time.UTC)
	kr, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x44}, credvault.KeySizeBytes), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	secret, err := totp.GenerateSecret()
	if err != nil {
		t.Fatalf("GenerateSecret: %v", err)
	}
	ct, _, err := kr.Encrypt("mfa-totp:1", secret)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	server := NewTestServer()
	emitter := &recordingAuthAuditEmitter{}
	recKey, err := totp.DeriveRecoveryCodeKey([]byte("test-secret"))
	if err != nil {
		t.Fatalf("DeriveRecoveryCodeKey: %v", err)
	}
	const validRecoveryCode = "ABCDE-FGHJK"
	recHash, err := totp.HashRecoveryCode(recKey, 1, validRecoveryCode)
	if err != nil {
		t.Fatalf("HashRecoveryCode: %v", err)
	}
	mfaStore := &staticAuthMFATOTPStore{
		rec: &model.UserMFATOTPRecord{
			UserID:           1,
			SecretCiphertext: ct,
			Enabled:          true,
			EnrolledAt:       now,
		},
		recoveryCodes: map[string]bool{recHash: true},
	}
	server.deps.AuthService.WithClock(func() time.Time { return now }).WithMFATOTP(mfaStore, kr)
	server.deps.AuthAuditEmitter = emitter
	router := NewRouter(server.deps)

	// Missing totpCode -> 401 mfa_required.
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"email":"admin@example.com","password":"secret123"}`))
	req1.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec1, req1)
	assertAPIError(t, rec1, http.StatusUnauthorized, "mfa_required")

	// Invalid totpCode -> 401 invalid_mfa_code + auth.mfa.rejected audit event with actorUserID=1.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"email":"admin@example.com","password":"secret123","totpCode":"000001"}`))
	req2.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec2, req2)
	assertAPIError(t, rec2, http.StatusUnauthorized, "invalid_mfa_code")
	foundMFAReject := false
	for _, ev := range emitter.events {
		if ev.eventType == "auth.mfa.rejected" && ev.result == "rejected" && ev.actorID != nil && *ev.actorID == 1 {
			foundMFAReject = true
		}
	}
	if !foundMFAReject {
		t.Fatalf("expected auth.mfa.rejected audit for actor 1, got %+v", emitter.events)
	}

	// Valid totpCode -> 200 OK with token.
	code, _ := totp.GenerateCode(secret, now)
	payload, _ := json.Marshal(model.LoginRequest{Email: "admin@example.com", Password: "secret123", TOTPCode: code})
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/auth/login", bytes.NewReader(payload))
	req3.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("valid TOTP login = %d %s, want 200", rec3.Code, rec3.Body.String())
	}

	// Replaying the same totpCode -> 401 invalid_mfa_code!
	rec4 := httptest.NewRecorder()
	req4 := httptest.NewRequest(http.MethodPost, "/auth/login", bytes.NewReader(payload))
	req4.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec4, req4)
	assertAPIError(t, rec4, http.StatusUnauthorized, "invalid_mfa_code")

	// Submitting both totpCode and recoveryCode -> 400 validation_failed!
	bothPayload, _ := json.Marshal(model.LoginRequest{Email: "admin@example.com", Password: "secret123", TOTPCode: code, RecoveryCode: validRecoveryCode})
	recBoth := httptest.NewRecorder()
	reqBoth := httptest.NewRequest(http.MethodPost, "/auth/login", bytes.NewReader(bothPayload))
	reqBoth.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recBoth, reqBoth)
	assertAPIError(t, recBoth, http.StatusBadRequest, "validation_failed")

	// Valid recoveryCode -> 200 OK + auth.mfa.recovery_code_used audit event, then replay -> 401 invalid_mfa_code!
	recPayload, _ := json.Marshal(model.LoginRequest{Email: "admin@example.com", Password: "secret123", RecoveryCode: validRecoveryCode})
	rec5 := httptest.NewRecorder()
	req5 := httptest.NewRequest(http.MethodPost, "/auth/login", bytes.NewReader(recPayload))
	req5.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec5, req5)
	if rec5.Code != http.StatusOK {
		t.Fatalf("valid recoveryCode login = %d %s, want 200", rec5.Code, rec5.Body.String())
	}
	foundRecoveryUsed := false
	for _, ev := range emitter.events {
		if ev.eventType == "auth.mfa.recovery_code_used" && ev.result == "succeeded" && ev.actorID != nil && *ev.actorID == 1 {
			foundRecoveryUsed = true
		}
	}
	if !foundRecoveryUsed {
		t.Fatalf("expected auth.mfa.recovery_code_used audit for actor 1, got %+v", emitter.events)
	}

	rec6 := httptest.NewRecorder()
	req6 := httptest.NewRequest(http.MethodPost, "/auth/login", bytes.NewReader(recPayload))
	req6.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec6, req6)
	assertAPIError(t, rec6, http.StatusUnauthorized, "invalid_mfa_code")
}
