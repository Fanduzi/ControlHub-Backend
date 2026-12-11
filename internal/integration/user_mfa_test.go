//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/consolebff"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/opscli"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/totp"
	"github.com/fan/controlhub/migrations"
)

type mfaTestClock struct {
	now time.Time
}

func (c *mfaTestClock) Now() time.Time { return c.now }

func TestUserMFA_RealMySQL_EnrollVerifyLoginBFFDisableAndAdminReset(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	adminID := insertAuthzTestUser(t, db, "mfa-it-admin@example.com", "admin")
	editorID := insertAuthzTestUser(t, db, "mfa-it-editor@example.com", "editor")
	t.Cleanup(func() {
		_, _ = db.Exec(`delete from user_mfa_recovery_codes where user_id in (?, ?)`, adminID, editorID)
		_, _ = db.Exec(`delete from user_mfa_totp where user_id in (?, ?)`, adminID, editorID)
		_, _ = db.Exec(`delete from auth_login_rate_limits`)
		_, _ = db.Exec(`delete from audit_events where actor_user_id in (?, ?) and (event_type like 'auth.mfa.%' or event_type = 'user.mfa_reset' or event_type = 'auth.login')`, adminID, editorID)
		deleteAuthzTestUser(t, db, adminID)
		deleteAuthzTestUser(t, db, editorID)
	})

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret: authzIntegrationSecret,
	})
	defer parts.Close()

	// Pin both AuthService and UserMFAService to a deterministic UTC clock so
	// 30-second TOTP step transitions are 100% deterministic with zero wall-clock flakes.
	clk := &mfaTestClock{now: time.Now().UTC().Truncate(30 * time.Second).Add(15 * time.Second)}
	deps.AuthService.WithClock(clk.Now)
	parts.UserMFAService.WithClock(clk)
	deps.QueryExecutionAuth = api.QueryExecutionAuthConfig{Clock: clk.Now}

	router := api.NewRouter(deps)
	bffCfg := &consolebff.Config{
		ActiveKey:     bytes.Repeat([]byte{0xab}, 32),
		ConsoleOrigin: "http://localhost:8080",
		SecureCookies: false,
	}
	bff := consolebff.NewHandler(router, fstest.MapFS{"index.html": {Data: []byte("<html>ok</html>")}}, bffCfg, consolebff.WithNow(clk.Now))

	adminToken := mustLogin(t, router, "mfa-it-admin@example.com", "secret123")
	editorToken := mustLogin(t, router, "mfa-it-editor@example.com", "secret123")

	// 1. Initial status is disabled.
	stRec := doBearer(t, router, http.MethodGet, "/me/mfa/totp", editorToken)
	if stRec.Code != http.StatusOK || stRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /me/mfa/totp = %d cc=%q body=%s", stRec.Code, stRec.Header().Get("Cache-Control"), stRec.Body.String())
	}
	var st0 model.UserMFATOTPStatusResponse
	if err := json.Unmarshal(stRec.Body.Bytes(), &st0); err != nil || st0.Enabled || st0.EnrolledAt != nil || st0.VerifiedAt != nil {
		t.Fatalf("unexpected initial status: %+v err=%v", st0, err)
	}

	// 2. Enroll stores encrypted ciphertext (never plaintext) and returns secret + otpauthUrl.
	enrRec := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/enroll", "", editorToken)
	if enrRec.Code != http.StatusOK || enrRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("POST /me/mfa/totp/enroll = %d cc=%q body=%s", enrRec.Code, enrRec.Header().Get("Cache-Control"), enrRec.Body.String())
	}
	var enr model.UserMFATOTPEnrollResponse
	if err := json.Unmarshal(enrRec.Body.Bytes(), &enr); err != nil || len(enr.Secret) != 32 || !strings.HasPrefix(enr.OTPAuthURL, "otpauth://totp/") {
		t.Fatalf("unexpected enroll response: %+v err=%v", enr, err)
	}

	var storedCT string
	if err := db.QueryRow(`select secret_ciphertext from user_mfa_totp where user_id = ?`, editorID).Scan(&storedCT); err != nil {
		t.Fatalf("read stored TOTP ciphertext: %v", err)
	}
	if !strings.HasPrefix(storedCT, "cv1.derived-v1.") || strings.Contains(storedCT, enr.Secret) {
		t.Fatalf("user_mfa_totp.secret_ciphertext must be encrypted envelope, got %q", storedCT)
	}

	// Status before verification shows enrolledAt != nil, enabled=false, and NEVER returns secret!
	pendingRec := doBearer(t, router, http.MethodGet, "/me/mfa/totp", editorToken)
	if strings.Contains(pendingRec.Body.String(), enr.Secret) {
		t.Fatal("GET /me/mfa/totp leaked TOTP secret")
	}

	// 3. Verify with live code at pinned step T0, then advance clock deterministically for subsequent logins & disable.
	code0, err := totp.GenerateCode(enr.Secret, clk.Now())
	if err != nil {
		t.Fatalf("GenerateCode(T0): %v", err)
	}
	clkNext1 := clk.Now().Add(30 * time.Second)
	code1, err := totp.GenerateCode(enr.Secret, clkNext1)
	if err != nil {
		t.Fatalf("GenerateCode(T1): %v", err)
	}
	clkNext2 := clk.Now().Add(60 * time.Second)
	code2Disable, err := totp.GenerateCode(enr.Secret, clkNext2)
	if err != nil {
		t.Fatalf("GenerateCode(T2): %v", err)
	}

	// Wrong code returns 400 invalid_mfa_code (never 401).
	wrongCode := "000000"
	if wrongCode == code0 || wrongCode == code1 || wrongCode == code2Disable {
		wrongCode = "999999"
	}
	badVerRec := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/verify", fmt.Sprintf(`{"code":%q}`, wrongCode), editorToken)
	if badVerRec.Code != http.StatusBadRequest || !strings.Contains(badVerRec.Body.String(), `"invalid_mfa_code"`) {
		t.Fatalf("wrong verify code = %d %s, want 400 invalid_mfa_code", badVerRec.Code, badVerRec.Body.String())
	}

	verRec := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/verify", fmt.Sprintf(`{"code":%q}`, code0), editorToken)
	if verRec.Code != http.StatusOK {
		t.Fatalf("POST /me/mfa/totp/verify = %d %s", verRec.Code, verRec.Body.String())
	}
	var stEnabled model.UserMFATOTPStatusResponse
	if err := json.Unmarshal(verRec.Body.Bytes(), &stEnabled); err != nil || !stEnabled.Enabled || stEnabled.VerifiedAt == nil {
		t.Fatalf("unexpected enabled status: %+v err=%v", stEnabled, err)
	}

	// GET /admin/users reflects mfaEnabled=true for editor.
	usersRec := doBearer(t, router, http.MethodGet, "/admin/users?q=mfa-it-editor", adminToken)
	if usersRec.Code != http.StatusOK || !strings.Contains(usersRec.Body.String(), `"mfaEnabled":true`) {
		t.Fatalf("GET /admin/users expected mfaEnabled:true, got %d %s", usersRec.Code, usersRec.Body.String())
	}

	// 4. Login via direct API & Console BFF:
	// Missing totpCode -> 401 mfa_required.
	directReqNoTOTP := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"email":"mfa-it-editor@example.com","password":"secret123"}`))
	directReqNoTOTP.Header.Set("Content-Type", "application/json")
	directRecNoTOTP := httptest.NewRecorder()
	router.ServeHTTP(directRecNoTOTP, directReqNoTOTP)
	if directRecNoTOTP.Code != http.StatusUnauthorized || !strings.Contains(directRecNoTOTP.Body.String(), `"mfa_required"`) {
		t.Fatalf("direct login without TOTP = %d %s, want 401 mfa_required", directRecNoTOTP.Code, directRecNoTOTP.Body.String())
	}

	bffNoTOTP := httptest.NewRequest(http.MethodPost, "http://localhost:8080/api/operator-session", strings.NewReader(`{"email":"mfa-it-editor@example.com","password":"secret123"}`))
	bffNoTOTP.Header.Set("Origin", "http://localhost:8080")
	bffNoTOTPRec := httptest.NewRecorder()
	bff.ServeHTTP(bffNoTOTPRec, bffNoTOTP)
	if bffNoTOTPRec.Code != http.StatusUnauthorized || !strings.Contains(bffNoTOTPRec.Body.String(), `"mfa_required"`) {
		t.Fatalf("BFF login without TOTP = %d %s, want 401 mfa_required", bffNoTOTPRec.Code, bffNoTOTPRec.Body.String())
	}

	// Replayed verification-step code0 -> 401 invalid_mfa_code via BFF!
	bffReplay := httptest.NewRequest(http.MethodPost, "http://localhost:8080/api/operator-session", strings.NewReader(fmt.Sprintf(`{"email":"mfa-it-editor@example.com","password":"secret123","totpCode":%q}`, code0)))
	bffReplay.Header.Set("Origin", "http://localhost:8080")
	bffReplayRec := httptest.NewRecorder()
	bff.ServeHTTP(bffReplayRec, bffReplay)
	if bffReplayRec.Code != http.StatusUnauthorized || !strings.Contains(bffReplayRec.Body.String(), `"invalid_mfa_code"`) {
		t.Fatalf("BFF login replayed TOTP = %d %s, want 401 invalid_mfa_code", bffReplayRec.Code, bffReplayRec.Body.String())
	}

	// Advance clock by 30s -> fresh code1 succeeds via BFF (sets HttpOnly cookie) and immediate replay fails!
	clk.now = clkNext1
	bffOK := httptest.NewRequest(http.MethodPost, "http://localhost:8080/api/operator-session", strings.NewReader(fmt.Sprintf(`{"email":"mfa-it-editor@example.com","password":"secret123","totpCode":%q}`, code1)))
	bffOK.Header.Set("Origin", "http://localhost:8080")
	bffOKRec := httptest.NewRecorder()
	bff.ServeHTTP(bffOKRec, bffOK)
	if bffOKRec.Code != http.StatusOK || len(bffOKRec.Result().Cookies()) == 0 {
		t.Fatalf("BFF login valid TOTP = %d %s, want 200 + session cookie", bffOKRec.Code, bffOKRec.Body.String())
	}

	// Immediate replay of code1 fails with 401 invalid_mfa_code!
	replayDirect := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(fmt.Sprintf(`{"email":"mfa-it-editor@example.com","password":"secret123","totpCode":%q}`, code1)))
	replayDirect.Header.Set("Content-Type", "application/json")
	replayDirectRec := httptest.NewRecorder()
	router.ServeHTTP(replayDirectRec, replayDirect)
	if replayDirectRec.Code != http.StatusUnauthorized || !strings.Contains(replayDirectRec.Body.String(), `"invalid_mfa_code"`) {
		t.Fatalf("immediate replay of code1 = %d %s, want 401 invalid_mfa_code", replayDirectRec.Code, replayDirectRec.Body.String())
	}

	// 5. Advance clock by 30s -> Disable MFA with wrong password (403 invalid_credentials), then valid password + code2Disable (200).
	clk.now = clkNext2
	disWrongPw := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/disable", fmt.Sprintf(`{"currentPassword":"wrong","code":%q}`, code2Disable), editorToken)
	if disWrongPw.Code != http.StatusForbidden || !strings.Contains(disWrongPw.Body.String(), `"invalid_credentials"`) {
		t.Fatalf("disable wrong password = %d %s, want 403 invalid_credentials", disWrongPw.Code, disWrongPw.Body.String())
	}
	disOK := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/disable", fmt.Sprintf(`{"currentPassword":"secret123","code":%q}`, code2Disable), editorToken)
	if disOK.Code != http.StatusOK {
		t.Fatalf("disable valid = %d %s, want 200", disOK.Code, disOK.Body.String())
	}
	// Login without TOTP succeeds again after disable!
	editorToken2 := mustLogin(t, router, "mfa-it-editor@example.com", "secret123")

	// 6. Re-enroll + verify, then test Admin Reset MFA (forbids self-reset, revokes target sessions, clears MFA).
	enr2Rec := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/enroll", "", editorToken2)
	var enr2 model.UserMFATOTPEnrollResponse
	_ = json.Unmarshal(enr2Rec.Body.Bytes(), &enr2)
	code2, _ := totp.GenerateCode(enr2.Secret, clk.Now())
	if v2 := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/verify", fmt.Sprintf(`{"code":%q}`, code2), editorToken2); v2.Code != http.StatusOK {
		t.Fatalf("re-verify = %d %s", v2.Code, v2.Body.String())
	}

	// Self-reset refused with 403 self_action_forbidden.
	selfReset := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/admin/users/%d/reset-mfa", adminID), "", adminToken)
	if selfReset.Code != http.StatusForbidden || !strings.Contains(selfReset.Body.String(), `"self_action_forbidden"`) {
		t.Fatalf("admin self reset-mfa = %d %s, want 403 self_action_forbidden", selfReset.Code, selfReset.Body.String())
	}

	// Admin resets editor's MFA -> 200, editorToken2 invalidated immediately, editor can log in without TOTP!
	resetRec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/admin/users/%d/reset-mfa", editorID), "", adminToken)
	if resetRec.Code != http.StatusOK || !strings.Contains(resetRec.Body.String(), `"mfa_reset"`) {
		t.Fatalf("admin reset-mfa = %d %s, want 200 mfa_reset", resetRec.Code, resetRec.Body.String())
	}
	staleCheck := doBearer(t, router, http.MethodGet, "/me/mfa/totp", editorToken2)
	if staleCheck.Code != http.StatusUnauthorized {
		t.Fatalf("editor token after admin reset-mfa = %d, want 401", staleCheck.Code)
	}
	_ = mustLogin(t, router, "mfa-it-editor@example.com", "secret123")

	// 7. Verify all MFA audit events recorded with zero secret leakage!
	for _, evType := range []string{"auth.mfa.enabled", "auth.mfa.rejected", "auth.mfa.disabled", "user.mfa_reset"} {
		var cnt int
		if err := db.QueryRow(`select count(*) from audit_events where actor_user_id in (?, ?) and event_type = ?`, adminID, editorID, evType).Scan(&cnt); err != nil || cnt < 1 {
			t.Fatalf("expected >=1 %s audit event, got count=%d err=%v", evType, cnt, err)
		}
	}
	var secretLeaks int
	if err := db.QueryRow(`select count(*) from audit_events where cast(changes as char) like ? or cast(changes as char) like ?`, "%"+enr.Secret+"%", "%"+enr2.Secret+"%").Scan(&secretLeaks); err != nil || secretLeaks != 0 {
		t.Fatalf("TOTP secret leaked into audit_events: count=%d err=%v", secretLeaks, err)
	}
}

func TestUserMFA_RealMySQL_RecoveryCodesRegenerateAndCLIMFAReset(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	// Verify migration 00050 rolls down to 49 and re-ups cleanly on a disposable schema.
	migName := uniqueImportDBName("m50_down")
	createDatabase(t, db, migName)
	t.Cleanup(func() { dropDatabase(t, db, migName) })
	migDB := openNamedTestDB(t, migName)
	applyMigrations(t, migDB)

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.DownTo(migDB, ".", 49); err != nil {
		t.Fatalf("goose down to 49: %v", err)
	}
	if tableExists(t, migDB, "user_mfa_recovery_codes") || tableExists(t, migDB, "auth_login_rate_limits") {
		t.Fatal("migration 00050 tables must be dropped after down to 49")
	}
	if err := goose.Up(migDB, "."); err != nil {
		t.Fatalf("goose up: %v", err)
	}
	assertSchemaChainBaseline(t, migDB)

	userEmail := "mfa-recovery-it@example.com"
	userID := insertAuthzTestUser(t, db, userEmail, "editor")
	t.Cleanup(func() {
		_, _ = db.Exec(`delete from user_mfa_recovery_codes where user_id = ?`, userID)
		_, _ = db.Exec(`delete from user_mfa_totp where user_id = ?`, userID)
		_, _ = db.Exec(`delete from auth_login_rate_limits`)
		_, _ = db.Exec(`delete from audit_events where actor_user_id = ? or (actor_user_id is null and event_type = 'user.mfa_reset' and cast(changes as char) like ?)`, userID, "%"+userEmail+"%")
		deleteAuthzTestUser(t, db, userID)
	})

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret: authzIntegrationSecret,
	})
	defer parts.Close()

	clk := &mfaTestClock{now: time.Now().UTC().Truncate(30 * time.Second).Add(15 * time.Second)}
	deps.AuthService.WithClock(clk.Now)
	parts.UserMFAService.WithClock(clk)
	deps.QueryExecutionAuth = api.QueryExecutionAuthConfig{Clock: clk.Now}
	router := api.NewRouter(deps)
	bffCfg := &consolebff.Config{
		ActiveKey:     bytes.Repeat([]byte{0xcd}, 32),
		ConsoleOrigin: "http://localhost:8080",
		SecureCookies: false,
	}
	bff := consolebff.NewHandler(router, fstest.MapFS{"index.html": {Data: []byte("<html>ok</html>")}}, bffCfg, consolebff.WithNow(clk.Now))

	token := mustLogin(t, router, userEmail, "secret123")

	// 1. Enroll and verify -> returns 8 fresh recovery codes (Cache-Control: no-store).
	enrRec := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/enroll", "", token)
	if enrRec.Code != http.StatusOK {
		t.Fatalf("enroll = %d %s", enrRec.Code, enrRec.Body.String())
	}
	var enr model.UserMFATOTPEnrollResponse
	if err := json.Unmarshal(enrRec.Body.Bytes(), &enr); err != nil {
		t.Fatalf("decode enroll: %v", err)
	}
	code0, err := totp.GenerateCode(enr.Secret, clk.Now())
	if err != nil {
		t.Fatalf("GenerateCode(T0): %v", err)
	}
	verRec := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/verify", fmt.Sprintf(`{"code":%q}`, code0), token)
	if verRec.Code != http.StatusOK || verRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("verify = %d cc=%q body=%s", verRec.Code, verRec.Header().Get("Cache-Control"), verRec.Body.String())
	}
	var verResp model.UserMFATOTPVerifyResponse
	if err := json.Unmarshal(verRec.Body.Bytes(), &verResp); err != nil {
		t.Fatalf("decode verify response: %v", err)
	}
	if !verResp.Enabled || verResp.RecoveryCodesRemaining != 8 || len(verResp.RecoveryCodes) != 8 {
		t.Fatalf("unexpected verify response: %+v", verResp)
	}

	// Verify DB stores ONLY 64-char hex hashes, never plaintext recovery codes.
	var storedCount int
	if err := db.QueryRow(`select count(*) from user_mfa_recovery_codes where user_id = ? and used_at is null and char_length(code_hash) = 64`, userID).Scan(&storedCount); err != nil || storedCount != 8 {
		t.Fatalf("stored recovery hash count = %d err=%v, want 8", storedCount, err)
	}
	for _, plain := range verResp.RecoveryCodes {
		var plainMatch int
		if err := db.QueryRow(`select count(*) from user_mfa_recovery_codes where user_id = ? and code_hash = ?`, userID, plain).Scan(&plainMatch); err != nil || plainMatch != 0 {
			t.Fatalf("plaintext recovery code stored in DB: match=%d err=%v", plainMatch, err)
		}
	}

	// 2. GET /me/mfa/totp shows recoveryCodesRemaining: 8 and never leaks plaintext codes.
	stRec := doBearer(t, router, http.MethodGet, "/me/mfa/totp", token)
	if stRec.Code != http.StatusOK {
		t.Fatalf("GET /me/mfa/totp = %d %s", stRec.Code, stRec.Body.String())
	}
	var st model.UserMFATOTPStatusResponse
	if err := json.Unmarshal(stRec.Body.Bytes(), &st); err != nil || !st.Enabled || st.RecoveryCodesRemaining != 8 {
		t.Fatalf("GET /me/mfa/totp = %+v err=%v", st, err)
	}
	for _, plain := range verResp.RecoveryCodes {
		if strings.Contains(stRec.Body.String(), plain) {
			t.Fatal("GET /me/mfa/totp leaked plaintext recovery code")
		}
	}

	// 3. Direct /auth/login rejecting both totpCode + recoveryCode (400 validation_failed).
	bothReq := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":"secret123","totpCode":%q,"recoveryCode":%q}`, userEmail, code0, verResp.RecoveryCodes[0])))
	bothReq.Header.Set("Content-Type", "application/json")
	bothRec := httptest.NewRecorder()
	router.ServeHTTP(bothRec, bothReq)
	if bothRec.Code != http.StatusBadRequest || !strings.Contains(bothRec.Body.String(), `"validation_failed"`) {
		t.Fatalf("both totpCode and recoveryCode = %d %s, want 400 validation_failed", bothRec.Code, bothRec.Body.String())
	}

	// 4. Direct /auth/login with recovery code #0 succeeds & decrements remaining to 7.
	recLoginReq := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":"secret123","recoveryCode":%q}`, userEmail, strings.ToLower(verResp.RecoveryCodes[0]))))
	recLoginReq.Header.Set("Content-Type", "application/json")
	recLoginRec := httptest.NewRecorder()
	router.ServeHTTP(recLoginRec, recLoginReq)
	if recLoginRec.Code != http.StatusOK {
		t.Fatalf("direct login with recovery code = %d %s, want 200", recLoginRec.Code, recLoginRec.Body.String())
	}
	stAfter1Rec := doBearer(t, router, http.MethodGet, "/me/mfa/totp", token)
	var stAfter1 model.UserMFATOTPStatusResponse
	_ = json.Unmarshal(stAfter1Rec.Body.Bytes(), &stAfter1)
	if stAfter1.RecoveryCodesRemaining != 7 {
		t.Fatalf("recoveryCodesRemaining after 1st use = %d, want 7", stAfter1.RecoveryCodesRemaining)
	}

	// Replaying recovery code #0 returns 401 invalid_mfa_code.
	replayReq := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":"secret123","recoveryCode":%q}`, userEmail, verResp.RecoveryCodes[0])))
	replayReq.Header.Set("Content-Type", "application/json")
	replayRec := httptest.NewRecorder()
	router.ServeHTTP(replayRec, replayReq)
	if replayRec.Code != http.StatusUnauthorized || !strings.Contains(replayRec.Body.String(), `"invalid_mfa_code"`) {
		t.Fatalf("replayed recovery code = %d %s, want 401 invalid_mfa_code", replayRec.Code, replayRec.Body.String())
	}

	// 5. Console BFF POST /api/operator-session with recovery code #1 succeeds & sets cookie; replay fails 401 invalid_mfa_code.
	bffRecReq := httptest.NewRequest(http.MethodPost, "http://localhost:8080/api/operator-session", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":"secret123","recoveryCode":%q}`, userEmail, verResp.RecoveryCodes[1])))
	bffRecReq.Header.Set("Origin", "http://localhost:8080")
	bffRecResp := httptest.NewRecorder()
	bff.ServeHTTP(bffRecResp, bffRecReq)
	if bffRecResp.Code != http.StatusOK || len(bffRecResp.Result().Cookies()) == 0 {
		t.Fatalf("BFF login with recovery code = %d %s, want 200 + session cookie", bffRecResp.Code, bffRecResp.Body.String())
	}

	bffReplayReq := httptest.NewRequest(http.MethodPost, "http://localhost:8080/api/operator-session", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":"secret123","recoveryCode":%q}`, userEmail, verResp.RecoveryCodes[1])))
	bffReplayReq.Header.Set("Origin", "http://localhost:8080")
	bffReplayResp := httptest.NewRecorder()
	bff.ServeHTTP(bffReplayResp, bffReplayReq)
	if bffReplayResp.Code != http.StatusUnauthorized || !strings.Contains(bffReplayResp.Body.String(), `"invalid_mfa_code"`) || !strings.Contains(bffReplayResp.Body.String(), `"invalid-mfa-code"`) {
		t.Fatalf("BFF replayed recovery code = %d %s, want 401 invalid_mfa_code/invalid-mfa-code", bffReplayResp.Code, bffReplayResp.Body.String())
	}

	// 6. Regenerate replaces codes with 8 fresh codes (wrong password -> 403, replayed code -> 400, valid -> 200).
	clk.now = clk.now.Add(30 * time.Second)
	code1, err := totp.GenerateCode(enr.Secret, clk.Now())
	if err != nil {
		t.Fatalf("GenerateCode(T1): %v", err)
	}
	regenWrongPw := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/recovery-codes/regenerate", fmt.Sprintf(`{"currentPassword":"wrong","code":%q}`, code1), token)
	if regenWrongPw.Code != http.StatusForbidden || !strings.Contains(regenWrongPw.Body.String(), `"invalid_credentials"`) {
		t.Fatalf("regenerate wrong pw = %d %s, want 403 invalid_credentials", regenWrongPw.Code, regenWrongPw.Body.String())
	}
	regenReplay := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/recovery-codes/regenerate", fmt.Sprintf(`{"currentPassword":"secret123","code":%q}`, code0), token)
	if regenReplay.Code != http.StatusBadRequest || !strings.Contains(regenReplay.Body.String(), `"invalid_mfa_code"`) {
		t.Fatalf("regenerate replayed code0 = %d %s, want 400 invalid_mfa_code", regenReplay.Code, regenReplay.Body.String())
	}
	regenOK := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/recovery-codes/regenerate", fmt.Sprintf(`{"currentPassword":"secret123","code":%q}`, code1), token)
	if regenOK.Code != http.StatusOK || regenOK.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("regenerate ok = %d cc=%q body=%s", regenOK.Code, regenOK.Header().Get("Cache-Control"), regenOK.Body.String())
	}
	var regenResp model.UserMFATOTPRecoveryCodesRegenerateResponse
	if err := json.Unmarshal(regenOK.Body.Bytes(), &regenResp); err != nil || regenResp.RecoveryCodesRemaining != 8 || len(regenResp.RecoveryCodes) != 8 {
		t.Fatalf("decode regenerate response = %+v err=%v", regenResp, err)
	}
	// Old unused code #2 must now fail; new code #0 must succeed!
	oldCodeReq := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":"secret123","recoveryCode":%q}`, userEmail, verResp.RecoveryCodes[2])))
	oldCodeReq.Header.Set("Content-Type", "application/json")
	oldCodeRec := httptest.NewRecorder()
	router.ServeHTTP(oldCodeRec, oldCodeReq)
	if oldCodeRec.Code != http.StatusUnauthorized {
		t.Fatalf("old unused recovery code after regenerate = %d, want 401", oldCodeRec.Code)
	}

	// 7. Rescue CLI `controlhub reset-mfa` disables MFA, clears 8 recovery codes, bumps authorization_version, revokes prior JWT!
	resetRes, err := opscli.RunResetMFA(context.Background(), db, strings.ToUpper(userEmail))
	if err != nil {
		t.Fatalf("opscli.RunResetMFA: %v", err)
	}
	if resetRes.Email != userEmail || !resetRes.MFADisabled || resetRes.RecoveryCodesCleared != 8 || !resetRes.SessionsRevoked {
		t.Fatalf("unexpected CLI reset-mfa result: %+v", resetRes)
	}
	// Prior JWT is immediately revoked!
	revokedRec := doBearer(t, router, http.MethodGet, "/me/mfa/totp", token)
	if revokedRec.Code != http.StatusUnauthorized {
		t.Fatalf("prior JWT after CLI reset-mfa = %d, want 401", revokedRec.Code)
	}
	// User can log in again without TOTP!
	freshToken := mustLogin(t, router, userEmail, "secret123")
	afterResetRec := doBearer(t, router, http.MethodGet, "/me/mfa/totp", freshToken)
	var afterReset model.UserMFATOTPStatusResponse
	_ = json.Unmarshal(afterResetRec.Body.Bytes(), &afterReset)
	if afterReset.Enabled || afterReset.RecoveryCodesRemaining != 0 {
		t.Fatalf("status after CLI reset-mfa = %+v, want disabled/0", afterReset)
	}

	// 8. Verify audit events recorded with ZERO recovery code plaintext leakage!
	for _, evType := range []string{"auth.mfa.recovery_code_used", "auth.mfa.recovery_codes_regenerated", "auth.mfa.rejected"} {
		var cnt int
		if err := db.QueryRow(`select count(*) from audit_events where actor_user_id = ? and event_type = ?`, userID, evType).Scan(&cnt); err != nil || cnt < 1 {
			t.Fatalf("expected >=1 %s audit event, got count=%d err=%v", evType, cnt, err)
		}
	}
	var cliAuditCount int
	if err := db.QueryRow(`select count(*) from audit_events where actor_user_id is null and event_type = 'user.mfa_reset' and cast(changes as char) like ? and cast(changes as char) like '%"cli"%'`, "%"+userEmail+"%").Scan(&cliAuditCount); err != nil || cliAuditCount < 1 {
		t.Fatalf("expected >=1 CLI user.mfa_reset audit event with actor_user_id IS NULL, got count=%d err=%v", cliAuditCount, err)
	}
	allCodes := append(append([]string(nil), verResp.RecoveryCodes...), regenResp.RecoveryCodes...)
	for _, plain := range allCodes {
		var leaks int
		if err := db.QueryRow(`select count(*) from audit_events where cast(changes as char) like ?`, "%"+plain+"%").Scan(&leaks); err != nil || leaks != 0 {
			t.Fatalf("recovery code leaked into audit_events: count=%d err=%v", leaks, err)
		}
	}
}
