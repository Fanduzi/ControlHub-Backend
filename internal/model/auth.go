// Package model provides domain entities for the resource management system.
package model

// UserCredential is the durable server-owned authentication and authorization
// state for one user. AuthorizationVersion and IsActive are the authoritative
// inputs for Backend Bearer Credential acceptance; a role embedded in a signed
// token is never authoritative.
type UserCredential struct {
	ID                   uint64         `json:"id"`
	Email                string         `json:"email"`
	DisplayName          string         `json:"-"`
	AvatarKey            string         `json:"-"`
	RoleName             string         `json:"roleName"`
	PasswordHash         string         `json:"-"`
	IsActive             bool           `json:"-"`
	AccessMode           string         `json:"-"`
	AuthorizationVersion uint64         `json:"-"`
	MFAEnrolled          bool           `json:"-"`
	SecurityPolicy       SecurityPolicy `json:"-"`
	AccessScope          AccessScope    `json:"-"`
}

type LoginRequest struct {
	Email        string `json:"email"`
	Password     string `json:"password"`
	TOTPCode     string `json:"totpCode,omitempty"`
	RecoveryCode string `json:"recoveryCode,omitempty"`
}

type LoginResponse struct {
	Token       string `json:"token"`
	Role        string `json:"role"`
	UserID      uint64 `json:"userId"`
	Email       string `json:"email,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
	AvatarKey   string `json:"avatarKey,omitempty"`
}
