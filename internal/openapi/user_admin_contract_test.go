// Package openapi_test verifies the embedded OpenAPI contract.
package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIUserAdminAndReadinessContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load OpenAPI: %v", err)
	}

	// GET /readyz must stay public and document 200 and 503 with ReadinessResponse.
	readyz := operationAt(t, doc, "/readyz", "GET")
	if readyz.Security == nil || len(*readyz.Security) != 0 {
		t.Fatalf("GET /readyz must declare public security: [], got %#v", readyz.Security)
	}
	for _, status := range []string{"200", "503"} {
		if readyz.Responses.Value(status) == nil {
			t.Fatalf("GET /readyz missing documented response %s", status)
		}
	}

	// All 6 user management and self-service security routes must stay operator-session-only.
	for _, route := range []struct {
		path, method string
		statuses     []string
	}{
		{"/admin/users", "GET", []string{"200", "400", "401", "403"}},
		{"/admin/users", "POST", []string{"201", "400", "401", "403", "409", "429"}},
		{"/admin/users/{id}", "PATCH", []string{"200", "400", "401", "403", "404", "409", "429"}},
		{"/admin/users/{id}/revoke-sessions", "POST", []string{"200", "400", "401", "403", "404"}},
		{"/admin/users/{id}/reset-mfa", "POST", []string{"200", "400", "401", "403", "404"}},
		{"/me/password", "POST", []string{"200", "400", "401", "403", "429"}},
		{"/me/sessions/revoke-all", "POST", []string{"200", "400", "401", "403", "429"}},
		{"/me/mfa/totp", "GET", []string{"200", "401", "403"}},
		{"/me/mfa/totp/enroll", "POST", []string{"200", "400", "401", "403"}},
		{"/me/mfa/totp/verify", "POST", []string{"200", "400", "401", "403"}},
		{"/me/mfa/totp/recovery-codes/regenerate", "POST", []string{"200", "400", "401", "403", "429"}},
		{"/me/mfa/totp/disable", "POST", []string{"200", "400", "401", "403", "409", "429"}},
		{"/security-policy/me", "GET", []string{"200", "401", "403"}},
		{"/admin/security-policy", "GET", []string{"200", "401", "403"}},
		{"/admin/security-policy", "PUT", []string{"200", "400", "401", "403", "409"}},
		{"/admin/teams", "GET", []string{"200", "400", "401", "403"}},
		{"/admin/teams", "POST", []string{"201", "400", "401", "403", "404", "409"}},
		{"/admin/teams/{id}", "PATCH", []string{"200", "400", "401", "403", "404", "409"}},
		{"/admin/teams/{id}", "DELETE", []string{"204", "400", "401", "403", "404"}},
		{"/admin/teams/{id}/members", "GET", []string{"200", "400", "401", "403", "404"}},
		{"/admin/teams/{id}/members/{userId}", "PUT", []string{"200", "400", "401", "403", "404", "409"}},
		{"/admin/teams/{id}/members/{userId}", "DELETE", []string{"204", "400", "401", "403", "404", "409"}},
		{"/admin/teams/{id}/scopes", "PUT", []string{"200", "400", "401", "403", "404", "409"}},
	} {
		op := operationAt(t, doc, route.path, route.method)
		if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") {
			t.Fatalf("%s %s must require bearerAuth", route.method, route.path)
		}
		if hasSecurity(*op.Security, "machineCredential") {
			t.Fatalf("%s %s must stay operator-session-only (no machineCredential)", route.method, route.path)
		}
		if _, hasScope := op.Extensions["x-machine-scope"]; hasScope {
			t.Fatalf("%s %s must not declare x-machine-scope", route.method, route.path)
		}
		for _, status := range route.statuses {
			if op.Responses.Value(status) == nil {
				t.Fatalf("%s %s missing documented response %s", route.method, route.path, status)
			}
		}
	}

	// Controlled error enum must publish all user-management and MFA error codes.
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	for _, code := range []string{"last_admin_protected", "self_action_forbidden", "user_email_conflict", "mfa_required", "invalid_mfa_code"} {
		if !slices.Contains(errEnum, any(code)) {
			t.Fatalf("ErrorResponse.error enum missing %s", code)
		}
	}

	// UserMFATOTPStatusResponse must expose nullable enrolledAt/verifiedAt and never secret.
	mfaStatus := doc.Components.Schemas["UserMFATOTPStatusResponse"]
	if mfaStatus == nil || mfaStatus.Value == nil {
		t.Fatal("UserMFATOTPStatusResponse schema missing")
	}
	for _, field := range []string{"enrolledAt", "verifiedAt"} {
		prop := mfaStatus.Value.Properties[field]
		if prop == nil || prop.Value == nil || !prop.Value.Nullable {
			t.Fatalf("UserMFATOTPStatusResponse.%s must be nullable", field)
		}
	}
	if mfaStatus.Value.Properties["recoveryCodesRemaining"] == nil || !slices.Contains(mfaStatus.Value.Required, "recoveryCodesRemaining") {
		t.Fatal("UserMFATOTPStatusResponse must require recoveryCodesRemaining")
	}
	if _, leaked := mfaStatus.Value.Properties["secret"]; leaked {
		t.Fatal("UserMFATOTPStatusResponse must never expose secret")
	}
	if _, leaked := mfaStatus.Value.Properties["recoveryCodes"]; leaked {
		t.Fatal("UserMFATOTPStatusResponse must never expose recoveryCodes")
	}
	mfaVerify := doc.Components.Schemas["UserMFATOTPVerifyResponse"]
	if mfaVerify == nil || mfaVerify.Value == nil || mfaVerify.Value.Properties["recoveryCodes"] == nil || mfaVerify.Value.Properties["recoveryCodesRemaining"] == nil {
		t.Fatal("UserMFATOTPVerifyResponse must document recoveryCodes and recoveryCodesRemaining")
	}
	mfaRegen := doc.Components.Schemas["UserMFATOTPRecoveryCodesRegenerateResponse"]
	if mfaRegen == nil || mfaRegen.Value == nil || mfaRegen.Value.Properties["recoveryCodes"] == nil || mfaRegen.Value.Properties["recoveryCodesRemaining"] == nil {
		t.Fatal("UserMFATOTPRecoveryCodesRegenerateResponse must document recoveryCodes and recoveryCodesRemaining")
	}
	loginReq := doc.Components.Schemas["LoginRequest"]
	if loginReq == nil || loginReq.Value == nil || loginReq.Value.Properties["totpCode"] == nil || loginReq.Value.Properties["recoveryCode"] == nil {
		t.Fatal("LoginRequest must document optional totpCode and recoveryCode")
	}
	if slices.Contains(loginReq.Value.Required, "totpCode") || slices.Contains(loginReq.Value.Required, "recoveryCode") {
		t.Fatal("LoginRequest.totpCode and recoveryCode must remain optional")
	}

	// ManagedUser must expose required fields and never expose passwordHash.
	userSchema := doc.Components.Schemas["ManagedUser"].Value
	if userSchema == nil {
		t.Fatal("ManagedUser schema missing")
	}
	for _, field := range []string{"id", "email", "displayName", "role", "accessMode", "isActive", "createdAt"} {
		if userSchema.Properties[field] == nil || !slices.Contains(userSchema.Required, field) {
			t.Fatalf("ManagedUser.%s must be present and required", field)
		}
	}
	if _, leaked := userSchema.Properties["passwordHash"]; leaked {
		t.Fatal("ManagedUser schema must never expose passwordHash")
	}
	if got := userSchema.Properties["role"].Value.Enum; !slices.Equal(got, []any{"admin", "editor", "viewer"}) {
		t.Fatalf("ManagedUser.role enum = %v, want [admin editor viewer]", got)
	}
}
