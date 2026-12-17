// Package model provides domain entities for the resource management system.
package model

import "time"

// ManagedUser is the safe operational projection of a ControlHub operator
// account. Password hashes and internal authorization versions are never
// included in HTTP responses.
type ManagedUser struct {
	ID          uint64    `json:"id"`
	Email       string    `json:"email"`
	DisplayName string    `json:"displayName"`
	AvatarKey   string    `json:"avatarKey"`
	Role        string    `json:"role"`
	AccessMode  string    `json:"accessMode"`
	IsActive    bool      `json:"isActive"`
	MFAEnabled  bool      `json:"mfaEnabled"`
	CreatedAt   time.Time `json:"createdAt"`
}

// UserProfileResponse is the self-service operator profile projection returned
// by GET /me/profile and PATCH /me/profile.
type UserProfileResponse struct {
	UserID      uint64 `json:"userId"`
	Email       string `json:"email"`
	DisplayName string `json:"displayName"`
	AvatarKey   string `json:"avatarKey"`
	Role        string `json:"role"`
	MFAEnabled  bool   `json:"mfaEnabled"`
}

// UpdateOwnProfileRequest is the partial self-service profile update payload
// accepted by PATCH /me/profile. Nil pointer fields leave the stored attribute
// unchanged.
type UpdateOwnProfileRequest struct {
	DisplayName *string `json:"displayName,omitempty"`
	AvatarKey   *string `json:"avatarKey,omitempty"`
}

// ManagedUserListFilter holds optional query filters for GET /admin/users.
type ManagedUserListFilter struct {
	Query  string
	Role   string
	Status string // "", "all", "active", "disabled"
}

// ManagedUserListResponse is the response envelope for GET /admin/users.
type ManagedUserListResponse struct {
	Items []ManagedUser `json:"items"`
}

// CreateUserRequest is the validated payload for POST /admin/users.
type CreateUserRequest struct {
	Email       string  `json:"email"`
	DisplayName string  `json:"displayName"`
	Role        string  `json:"role"`
	AccessMode  *string `json:"accessMode,omitempty"`
	Password    string  `json:"password"`
}

// UpdateUserRequest is the partial update payload for PATCH /admin/users/{id}.
// Nil pointer fields leave the stored attribute unchanged.
type UpdateUserRequest struct {
	DisplayName *string `json:"displayName,omitempty"`
	Role        *string `json:"role,omitempty"`
	AccessMode  *string `json:"accessMode,omitempty"`
	IsActive    *bool   `json:"isActive,omitempty"`
	Password    *string `json:"password,omitempty"`
}

// ChangeOwnPasswordRequest is the validated payload for POST /me/password.
type ChangeOwnPasswordRequest struct {
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword"`
}

// RevokeOwnSessionsRequest is the validated payload for POST /me/sessions/revoke-all.
type RevokeOwnSessionsRequest struct {
	CurrentPassword string `json:"currentPassword"`
}

// SessionMutationResponse confirms an operation that rotated authorization_version
// so all prior operator sessions and bearer credentials are immediately invalidated.
type SessionMutationResponse struct {
	Status          string `json:"status"`
	SessionsRevoked bool   `json:"sessionsRevoked"`
}

// ReadinessResponse is the non-secret readiness report served by GET /readyz.
type ReadinessResponse struct {
	Status                string `json:"status"`
	Reason                string `json:"reason,omitempty"`
	SchemaVersion         int64  `json:"schemaVersion,omitempty"`
	ExpectedSchemaVersion int64  `json:"expectedSchemaVersion,omitempty"`
}
