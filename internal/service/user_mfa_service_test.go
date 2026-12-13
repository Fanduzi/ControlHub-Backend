package service

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/totp"
)

type memoryUserMFAStore struct {
	mu           sync.Mutex
	records      map[uint64]model.UserMFATOTPRecord
	recovery     map[uint64]map[string]*time.Time
	enabledCount int
	regenCount   int
	disableCount int
	resetCount   int
	knownUsers   map[uint64]bool
}

func newMemoryUserMFAStore(knownUsers ...uint64) *memoryUserMFAStore {
	users := make(map[uint64]bool, len(knownUsers))
	for _, id := range knownUsers {
		users[id] = true
	}
	return &memoryUserMFAStore{
		records:    make(map[uint64]model.UserMFATOTPRecord),
		recovery:   make(map[uint64]map[string]*time.Time),
		knownUsers: users,
	}
}

func (m *memoryUserMFAStore) GetByUserID(_ context.Context, userID uint64) (*model.UserMFATOTPRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[userID]
	if !ok {
		return nil, nil
	}
	cp := rec
	if rec.VerifiedAt != nil {
		v := *rec.VerifiedAt
		cp.VerifiedAt = &v
	}
	if rec.LastUsedStep != nil {
		s := *rec.LastUsedStep
		cp.LastUsedStep = &s
	}
	return &cp, nil
}

func (m *memoryUserMFAStore) UpsertPendingEnrollment(_ context.Context, userID uint64, secretCiphertext string, now time.Time) (model.UserMFATOTPRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.records[userID]; ok && existing.Enabled {
		return model.UserMFATOTPRecord{}, ErrMFAAlreadyEnabled
	}
	rec := model.UserMFATOTPRecord{
		UserID:           userID,
		SecretCiphertext: secretCiphertext,
		Enabled:          false,
		EnrolledAt:       now.UTC(),
		UpdatedAt:        now.UTC(),
	}
	m.records[userID] = rec
	return rec, nil
}

func (m *memoryUserMFAStore) CountUnusedRecoveryCodes(_ context.Context, userID uint64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cnt := 0
	for _, usedAt := range m.recovery[userID] {
		if usedAt == nil {
			cnt++
		}
	}
	return cnt, nil
}

func (m *memoryUserMFAStore) EnableWithAudit(_ context.Context, userID uint64, matchedStep int64, recoveryCodeHashes []string, now time.Time) (model.UserMFATOTPRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[userID]
	if !ok {
		return model.UserMFATOTPRecord{}, ErrMFANotEnrolled
	}
	if rec.Enabled {
		return model.UserMFATOTPRecord{}, ErrMFAAlreadyEnabled
	}
	ts := now.UTC()
	step := matchedStep
	rec.Enabled = true
	rec.VerifiedAt = &ts
	rec.LastUsedStep = &step
	rec.UpdatedAt = ts
	m.records[userID] = rec
	bucket := make(map[string]*time.Time, len(recoveryCodeHashes))
	for _, h := range recoveryCodeHashes {
		bucket[h] = nil
	}
	m.recovery[userID] = bucket
	m.enabledCount++
	return rec, nil
}

func (m *memoryUserMFAStore) RegenerateRecoveryCodesWithAudit(_ context.Context, userID uint64, matchedStep int64, recoveryCodeHashes []string, now time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[userID]
	if !ok || !rec.Enabled {
		return 0, ErrMFANotEnabled
	}
	if rec.LastUsedStep != nil && matchedStep <= *rec.LastUsedStep {
		return 0, ErrInvalidMFACode
	}
	step := matchedStep
	rec.LastUsedStep = &step
	rec.UpdatedAt = now.UTC()
	m.records[userID] = rec
	bucket := make(map[string]*time.Time, len(recoveryCodeHashes))
	for _, h := range recoveryCodeHashes {
		bucket[h] = nil
	}
	m.recovery[userID] = bucket
	m.regenCount++
	return len(recoveryCodeHashes), nil
}

func (m *memoryUserMFAStore) ConsumeRecoveryCode(_ context.Context, userID uint64, codeHash string, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	bucket := m.recovery[userID]
	if bucket == nil {
		return false, nil
	}
	usedAt, exists := bucket[codeHash]
	if !exists || usedAt != nil {
		return false, nil
	}
	ts := now.UTC()
	bucket[codeHash] = &ts
	return true, nil
}

func (m *memoryUserMFAStore) AdvanceLoginStep(_ context.Context, userID uint64, matchedStep int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[userID]
	if !ok || !rec.Enabled {
		return false, nil
	}
	if rec.LastUsedStep != nil && matchedStep <= *rec.LastUsedStep {
		return false, nil
	}
	step := matchedStep
	rec.LastUsedStep = &step
	m.records[userID] = rec
	return true, nil
}

func (m *memoryUserMFAStore) ConsumeStepUpStep(_ context.Context, userID uint64, matchedStep int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[userID]
	if !ok || !rec.Enabled {
		return false, ErrMFANotEnabled
	}
	if rec.LastUsedStep != nil && matchedStep <= *rec.LastUsedStep {
		return false, nil
	}
	step := matchedStep
	rec.LastUsedStep = &step
	m.records[userID] = rec
	return true, nil
}

func (m *memoryUserMFAStore) DisableWithAudit(_ context.Context, userID uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[userID]
	if !ok || !rec.Enabled {
		return ErrMFANotEnabled
	}
	delete(m.records, userID)
	delete(m.recovery, userID)
	m.disableCount++
	return nil
}

func (m *memoryUserMFAStore) AdminResetMFAWithAudit(_ context.Context, _, targetUserID uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.knownUsers[targetUserID] {
		return ErrUserNotFound
	}
	delete(m.records, targetUserID)
	delete(m.recovery, targetUserID)
	m.resetCount++
	return nil
}

type fakeMFAPasswordReader struct {
	users map[uint64]struct {
		user model.ManagedUser
		hash string
	}
}

func (f *fakeMFAPasswordReader) FindManagedUserByID(_ context.Context, userID uint64) (*model.ManagedUser, string, error) {
	entry, ok := f.users[userID]
	if !ok {
		return nil, "", nil
	}
	u := entry.user
	return &u, entry.hash, nil
}

type fakeMFACredentialRepo struct {
	users map[string]*model.UserCredential
}

func (r *fakeMFACredentialRepo) FindByEmail(email string) (*model.UserCredential, error) {
	return r.users[strings.ToLower(strings.TrimSpace(email))], nil
}

func (r *fakeMFACredentialRepo) FindByID(id uint64) (*model.UserCredential, error) {
	for _, u := range r.users {
		if u.ID == id {
			return u, nil
		}
	}
	return nil, nil
}

func (*fakeMFACredentialRepo) ChangeRole(uint64, string) error                  { return nil }
func (*fakeMFACredentialRepo) SetActive(uint64, bool) error                     { return nil }
func (*fakeMFACredentialRepo) UpdatePasswordHash(uint64, string) error          { return nil }
func (*fakeMFACredentialRepo) UpgradePasswordHash(uint64, string, string) error { return nil }
func (*fakeMFACredentialRepo) CountLegacyHashUsers() (int64, error)             { return 0, nil }

func TestUserMFAService_LifecycleLoginReplayAndAdminReset(t *testing.T) {
	ctx := context.Background()
	kr, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x55}, credvault.KeySizeBytes), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}

	const userPass = "StrongPass123!"
	userHash := HashPasswordArgon2id(userPass)
	now := time.Date(2026, 12, 10, 10, 0, 15, 0, time.UTC)
	clk := &fakePoolClock{now: now}

	mfaStore := newMemoryUserMFAStore(1, 7)
	credRepo := &fakeMFACredentialRepo{
		users: map[string]*model.UserCredential{
			"alice@example.com": {
				ID: 7, Email: "alice@example.com", RoleName: "editor",
				PasswordHash: userHash, IsActive: true, AuthorizationVersion: 1,
			},
		},
	}
	authSvc := NewAuthService(credRepo, "test-signing-secret-0123456789abcdef").
		WithClock(func() time.Time { return clk.Now() }).
		WithMFATOTP(mfaStore, kr)

	pwReader := &fakeMFAPasswordReader{
		users: map[uint64]struct {
			user model.ManagedUser
			hash string
		}{
			7: {
				user: model.ManagedUser{ID: 7, Email: "alice@example.com", DisplayName: "Alice", Role: "editor", IsActive: true},
				hash: userHash,
			},
		},
	}
	mfaSvc := NewUserMFAService(mfaStore, pwReader, authSvc, kr, clk)
	alice := AuthenticatedUser{ID: 7, Role: "editor", Email: "alice@example.com"}
	admin := AuthenticatedUser{ID: 1, Role: "admin", Email: "admin@example.com"}

	// 1. Initial status is disabled with null timestamps.
	st0, err := mfaSvc.Status(ctx, alice)
	if err != nil || st0.Enabled || st0.EnrolledAt != nil || st0.VerifiedAt != nil {
		t.Fatalf("initial status = (%+v, %v)", st0, err)
	}

	// 2. Enroll generates secret + otpauth URL and encrypts at rest under mfa-totp:7 AAD.
	enr, err := mfaSvc.Enroll(ctx, alice)
	if err != nil {
		t.Fatalf("Enroll: %v", err)
	}
	if len(enr.Secret) != 32 || !strings.HasPrefix(enr.OTPAuthURL, "otpauth://totp/ControlHub:alice@example.com?") {
		t.Fatalf("unexpected enroll response: %+v", enr)
	}
	rawRec := mfaStore.records[7]
	if !strings.HasPrefix(rawRec.SecretCiphertext, "cv1.k1.") || strings.Contains(rawRec.SecretCiphertext, enr.Secret) {
		t.Fatalf("secret must be encrypted at rest, got %q", rawRec.SecretCiphertext)
	}
	if _, err := kr.Decrypt("mfa-totp:99", rawRec.SecretCiphertext); !errors.Is(err, credvault.ErrDecryptFailed) {
		t.Fatalf("cross-user AAD decrypt must fail, got %v", err)
	}

	// While pending (enabled=0), login without TOTP still succeeds!
	if resp, err := authSvc.LoginWithMFAContext(ctx, "alice@example.com", userPass, ""); err != nil || resp.Token == "" {
		t.Fatalf("login before verify should succeed: resp=%+v err=%v", resp, err)
	}

	// 3. Verify rejects malformed code and wrong code, succeeds with live code.
	if _, err := mfaSvc.VerifyAndEnable(ctx, alice, model.UserMFATOTPVerifyRequest{Code: "abc"}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("malformed code err = %v, want ErrValidationFailed", err)
	}
	if _, err := mfaSvc.VerifyAndEnable(ctx, alice, model.UserMFATOTPVerifyRequest{Code: "000000"}); !errors.Is(err, ErrInvalidMFACode) {
		// In the 1-in-1,000,000 chance 000000 is actually valid, try 999999.
		if _, err2 := mfaSvc.VerifyAndEnable(ctx, alice, model.UserMFATOTPVerifyRequest{Code: "999999"}); !errors.Is(err2, ErrInvalidMFACode) {
			t.Fatalf("wrong code err = %v / %v, want ErrInvalidMFACode", err, err2)
		}
	}
	code0, err := totp.GenerateCode(enr.Secret, clk.Now())
	if err != nil {
		t.Fatalf("GenerateCode: %v", err)
	}
	st1, err := mfaSvc.VerifyAndEnable(ctx, alice, model.UserMFATOTPVerifyRequest{Code: code0})
	if err != nil || !st1.Enabled || st1.EnrolledAt == nil || st1.VerifiedAt == nil || st1.RecoveryCodesRemaining != totp.RecoveryCodeCount || len(st1.RecoveryCodes) != totp.RecoveryCodeCount {
		t.Fatalf("VerifyAndEnable = (%+v, %v)", st1, err)
	}
	// Status reports 8 remaining codes and never leaks plaintext codes.
	stAfterVerify, err := mfaSvc.Status(ctx, alice)
	if err != nil || !stAfterVerify.Enabled || stAfterVerify.RecoveryCodesRemaining != totp.RecoveryCodeCount {
		t.Fatalf("Status after verify = (%+v, %v)", stAfterVerify, err)
	}

	// Re-enrolling while already enabled fails with ErrValidationFailed.
	if _, err := mfaSvc.Enroll(ctx, alice); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("re-enroll while enabled err = %v, want ErrValidationFailed", err)
	}

	// 4. Login now requires TOTP or recovery code: missing -> ErrMFARequired, both -> ErrValidationFailed, replayed code0 -> ErrInvalidMFACode!
	if _, err := authSvc.LoginWithMFAContext(ctx, "alice@example.com", userPass, ""); !errors.Is(err, ErrMFARequired) {
		t.Fatalf("login without totp err = %v, want ErrMFARequired", err)
	}
	if _, _, err := authSvc.LoginWithMFARecoveryContext(ctx, "alice@example.com", userPass, code0, st1.RecoveryCodes[0]); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("login with both totpCode and recoveryCode err = %v, want ErrValidationFailed", err)
	}
	if _, err := authSvc.LoginWithMFAContext(ctx, "alice@example.com", userPass, code0); !errors.Is(err, ErrInvalidMFACode) {
		t.Fatalf("login replaying verify code err = %v, want ErrInvalidMFACode", err)
	} else {
		var rej *MFARejectedError
		if !errors.As(err, &rej) || rej.UserID != 7 {
			t.Fatalf("expected MFARejectedError{UserID:7}, got %T %v", err, err)
		}
	}

	// Login with one-time recovery code (case-insensitive / stripped spaces) succeeds once, decrements count to 7, and replay fails!
	recResp, usedRec, err := authSvc.LoginWithMFARecoveryContext(ctx, "alice@example.com", userPass, "", " "+strings.ToLower(st1.RecoveryCodes[0])+" ")
	if err != nil || !usedRec || recResp.Token == "" {
		t.Fatalf("login with recovery code failed: resp=%+v usedRec=%v err=%v", recResp, usedRec, err)
	}
	stAfterRecovery, err := mfaSvc.Status(ctx, alice)
	if err != nil || stAfterRecovery.RecoveryCodesRemaining != totp.RecoveryCodeCount-1 {
		t.Fatalf("Status after recovery code use = (%+v, %v), want 7", stAfterRecovery, err)
	}
	if _, _, err := authSvc.LoginWithMFARecoveryContext(ctx, "alice@example.com", userPass, "", st1.RecoveryCodes[0]); !errors.Is(err, ErrInvalidMFACode) {
		t.Fatalf("replayed recovery code err = %v, want ErrInvalidMFACode", err)
	}

	// Advance clock by 30s -> new code succeeds once, immediate replay fails!
	clk.now = clk.now.Add(30 * time.Second)
	code1, _ := totp.GenerateCode(enr.Secret, clk.Now())
	if resp, err := authSvc.LoginWithMFAContext(ctx, "alice@example.com", userPass, code1); err != nil || resp.Token == "" {
		t.Fatalf("login with fresh totp failed: resp=%+v err=%v", resp, err)
	}
	if _, err := authSvc.LoginWithMFAContext(ctx, "alice@example.com", userPass, code1); !errors.Is(err, ErrInvalidMFACode) {
		t.Fatalf("immediate replay of code1 err = %v, want ErrInvalidMFACode", err)
	}

	// Regenerate recovery codes requires currentPassword + fresh non-replayed TOTP code, and invalidates old unused codes.
	clk.now = clk.now.Add(30 * time.Second)
	codeRegen, _ := totp.GenerateCode(enr.Secret, clk.Now())
	if _, err := mfaSvc.RegenerateRecoveryCodes(ctx, alice, model.UserMFATOTPRecoveryCodesRegenerateRequest{CurrentPassword: "wrong-password", Code: codeRegen}); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("regenerate wrong password err = %v, want ErrInvalidCredentials", err)
	}
	if _, err := mfaSvc.RegenerateRecoveryCodes(ctx, alice, model.UserMFATOTPRecoveryCodesRegenerateRequest{CurrentPassword: userPass, Code: code1}); !errors.Is(err, ErrInvalidMFACode) {
		t.Fatalf("regenerate replayed code err = %v, want ErrInvalidMFACode", err)
	}
	regenResp, err := mfaSvc.RegenerateRecoveryCodes(ctx, alice, model.UserMFATOTPRecoveryCodesRegenerateRequest{CurrentPassword: userPass, Code: codeRegen})
	if err != nil || regenResp.RecoveryCodesRemaining != totp.RecoveryCodeCount || len(regenResp.RecoveryCodes) != totp.RecoveryCodeCount {
		t.Fatalf("RegenerateRecoveryCodes = (%+v, %v)", regenResp, err)
	}
	// Immediate replay of codeRegen fails!
	if _, err := mfaSvc.RegenerateRecoveryCodes(ctx, alice, model.UserMFATOTPRecoveryCodesRegenerateRequest{CurrentPassword: userPass, Code: codeRegen}); !errors.Is(err, ErrInvalidMFACode) {
		t.Fatalf("replayed regenerate code err = %v, want ErrInvalidMFACode", err)
	}
	// Old unused code st1.RecoveryCodes[1] is invalidated; new code regenResp.RecoveryCodes[0] works!
	if _, _, err := authSvc.LoginWithMFARecoveryContext(ctx, "alice@example.com", userPass, "", st1.RecoveryCodes[1]); !errors.Is(err, ErrInvalidMFACode) {
		t.Fatalf("old recovery code after regenerate err = %v, want ErrInvalidMFACode", err)
	}
	if resp, usedRec2, err := authSvc.LoginWithMFARecoveryContext(ctx, "alice@example.com", userPass, "", regenResp.RecoveryCodes[0]); err != nil || !usedRec2 || resp.Token == "" {
		t.Fatalf("new regenerated recovery code failed: resp=%+v usedRec=%v err=%v", resp, usedRec2, err)
	}

	// 5. Disable requires BOTH valid currentPassword AND valid non-replayed TOTP code and clears recovery codes.
	clk.now = clk.now.Add(30 * time.Second)
	code2, _ := totp.GenerateCode(enr.Secret, clk.Now())
	if _, err := mfaSvc.Disable(ctx, alice, model.UserMFATOTPDisableRequest{CurrentPassword: "wrong-password", Code: code2}); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("disable wrong password err = %v, want ErrInvalidCredentials", err)
	}
	if _, err := mfaSvc.Disable(ctx, alice, model.UserMFATOTPDisableRequest{CurrentPassword: userPass, Code: codeRegen}); !errors.Is(err, ErrInvalidMFACode) {
		t.Fatalf("disable replayed code err = %v, want ErrInvalidMFACode", err)
	}
	st2, err := mfaSvc.Disable(ctx, alice, model.UserMFATOTPDisableRequest{CurrentPassword: userPass, Code: code2})
	if err != nil || st2.Enabled || st2.EnrolledAt != nil || st2.VerifiedAt != nil || st2.RecoveryCodesRemaining != 0 {
		t.Fatalf("Disable = (%+v, %v)", st2, err)
	}
	if _, err := mfaSvc.RegenerateRecoveryCodes(ctx, alice, model.UserMFATOTPRecoveryCodesRegenerateRequest{CurrentPassword: userPass, Code: code2}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("regenerate when disabled err = %v, want ErrValidationFailed", err)
	}

	// 6. AdminResetMFA forbids self-reset, returns ErrUserNotFound on missing user, resets target cleanly.
	if _, err := mfaSvc.AdminResetMFA(ctx, admin, admin.ID); !errors.Is(err, ErrSelfActionForbidden) {
		t.Fatalf("self reset err = %v, want ErrSelfActionForbidden", err)
	}
	if _, err := mfaSvc.AdminResetMFA(ctx, admin, 999); !errors.Is(err, ErrUserNotFound) {
		t.Fatalf("missing target reset err = %v, want ErrUserNotFound", err)
	}
	resetResp, err := mfaSvc.AdminResetMFA(ctx, admin, alice.ID)
	if err != nil || resetResp.Status != "mfa_reset" || !resetResp.SessionsRevoked {
		t.Fatalf("AdminResetMFA = (%+v, %v)", resetResp, err)
	}
}

func TestUserMFAService_VerifyStepUpTOTPSingleUse(t *testing.T) {
	ctx := context.Background()
	kr, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x44}, credvault.KeySizeBytes), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	clk := &fakePoolClock{now: time.Date(2026, 12, 13, 12, 0, 15, 0, time.UTC)}
	store := newMemoryUserMFAStore(10)
	authSvc := NewAuthService(&fakeMFACredentialRepo{}, "test-signing-secret-0123456789abcdef").
		WithClock(func() time.Time { return clk.Now() }).
		WithMFATOTP(store, kr)
	svc := NewUserMFAService(store, nil, authSvc, kr, clk)
	actor := AuthenticatedUser{ID: 10, Role: "admin", Email: "ops@example.com"}

	// Unenrolled user -> ErrDBRemediationStepUpRequired.
	if enabled, err := svc.IsUserMFAEnabled(ctx, actor.ID); err != nil || enabled {
		t.Fatalf("IsUserMFAEnabled before enroll = (%v, %v)", enabled, err)
	}
	if _, err := svc.VerifyStepUpTOTP(ctx, actor.ID, "123456"); !errors.Is(err, ErrDBRemediationStepUpRequired) {
		t.Fatalf("unenrolled step-up err = %v, want ErrDBRemediationStepUpRequired", err)
	}

	// Enroll & verify.
	enr, err := svc.Enroll(ctx, actor)
	if err != nil {
		t.Fatalf("Enroll: %v", err)
	}
	code0, _ := totp.GenerateCode(enr.Secret, clk.Now())
	if _, err := svc.VerifyAndEnable(ctx, actor, model.UserMFATOTPVerifyRequest{Code: code0}); err != nil {
		t.Fatalf("VerifyAndEnable: %v", err)
	}
	if enabled, err := svc.IsUserMFAEnabled(ctx, actor.ID); err != nil || !enabled {
		t.Fatalf("IsUserMFAEnabled after enroll = (%v, %v)", enabled, err)
	}

	// Missing code -> ErrDBRemediationStepUpRequired.
	if _, err := svc.VerifyStepUpTOTP(ctx, actor.ID, " "); !errors.Is(err, ErrDBRemediationStepUpRequired) {
		t.Fatalf("missing code err = %v, want ErrDBRemediationStepUpRequired", err)
	}
	// Replaying enrollment step -> ErrInvalidMFACode.
	if _, err := svc.VerifyStepUpTOTP(ctx, actor.ID, code0); !errors.Is(err, ErrInvalidMFACode) {
		t.Fatalf("replayed enrollment code err = %v, want ErrInvalidMFACode", err)
	}

	// Next 30s window -> succeeds once with totp:<step>:<16-hex>, replay fails.
	clk.now = clk.now.Add(30 * time.Second)
	code1, _ := totp.GenerateCode(enr.Secret, clk.Now())
	proof, err := svc.VerifyStepUpTOTP(ctx, actor.ID, code1)
	if err != nil {
		t.Fatalf("VerifyStepUpTOTP(code1): %v", err)
	}
	if !strings.HasPrefix(proof, "totp:") || len(strings.Split(proof, ":")) != 3 || len(strings.Split(proof, ":")[2]) != 16 {
		t.Fatalf("unexpected step-up proof format: %q", proof)
	}
	if _, err := svc.VerifyStepUpTOTP(ctx, actor.ID, code1); !errors.Is(err, ErrInvalidMFACode) {
		t.Fatalf("replay step-up code1 err = %v, want ErrInvalidMFACode", err)
	}
}
