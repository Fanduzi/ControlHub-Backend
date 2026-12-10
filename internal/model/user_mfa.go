package model

import "time"

// UserMFATOTPRecord is the internal persistence record for an operator's
// RFC 6238 TOTP MFA enrollment. SecretCiphertext and LastUsedStep must never
// be serialized into HTTP responses or audit logs.
type UserMFATOTPRecord struct {
	UserID           uint64     `json:"-"`
	SecretCiphertext string     `json:"-"`
	Enabled          bool       `json:"enabled"`
	EnrolledAt       time.Time  `json:"enrolledAt"`
	VerifiedAt       *time.Time `json:"verifiedAt"`
	LastUsedStep     *int64     `json:"-"`
	UpdatedAt        time.Time  `json:"updatedAt"`
}

// UserMFATOTPStatusResponse is the non-secret TOTP status returned by
// GET /me/mfa/totp and POST /me/mfa/totp/disable.
type UserMFATOTPStatusResponse struct {
	Enabled                bool       `json:"enabled"`
	EnrolledAt             *time.Time `json:"enrolledAt"`
	VerifiedAt             *time.Time `json:"verifiedAt"`
	RecoveryCodesRemaining int        `json:"recoveryCodesRemaining"`
}

// UserMFATOTPVerifyResponse is the one-time response returned by
// POST /me/mfa/totp/verify with Cache-Control: no-store. It is a superset of
// UserMFATOTPStatusResponse carrying the freshly generated one-time recovery codes.
type UserMFATOTPVerifyResponse struct {
	Enabled                bool       `json:"enabled"`
	EnrolledAt             *time.Time `json:"enrolledAt"`
	VerifiedAt             *time.Time `json:"verifiedAt"`
	RecoveryCodesRemaining int        `json:"recoveryCodesRemaining"`
	RecoveryCodes          []string   `json:"recoveryCodes"`
}

// UserMFATOTPRecoveryCodesRegenerateRequest requires both currentPassword and a
// live 6-digit TOTP code for POST /me/mfa/totp/recovery-codes/regenerate.
type UserMFATOTPRecoveryCodesRegenerateRequest struct {
	CurrentPassword string `json:"currentPassword"`
	Code            string `json:"code"`
}

// UserMFATOTPRecoveryCodesRegenerateResponse is the one-time response returned
// by POST /me/mfa/totp/recovery-codes/regenerate with Cache-Control: no-store.
type UserMFATOTPRecoveryCodesRegenerateResponse struct {
	RecoveryCodes          []string `json:"recoveryCodes"`
	RecoveryCodesRemaining int      `json:"recoveryCodesRemaining"`
}

// UserMFATOTPEnrollResponse is the one-time enrollment payload returned by
// POST /me/mfa/totp/enroll with Cache-Control: no-store.
type UserMFATOTPEnrollResponse struct {
	Secret     string    `json:"secret"`
	OTPAuthURL string    `json:"otpauthUrl"`
	Issuer     string    `json:"issuer"`
	Account    string    `json:"account"`
	EnrolledAt time.Time `json:"enrolledAt"`
}

// UserMFATOTPVerifyRequest carries the 6-digit verification code for
// POST /me/mfa/totp/verify.
type UserMFATOTPVerifyRequest struct {
	Code string `json:"code"`
}

// UserMFATOTPDisableRequest requires both currentPassword and a valid 6-digit
// TOTP code for POST /me/mfa/totp/disable.
type UserMFATOTPDisableRequest struct {
	CurrentPassword string `json:"currentPassword"`
	Code            string `json:"code"`
}
