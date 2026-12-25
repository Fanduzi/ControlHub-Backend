// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// actorContextKey is the unexported context key for the authenticated actor's
// user id. An empty-struct key avoids collisions with other packages.
type actorContextKey struct{}

// actorRoleContextKey is the unexported context key for the authenticated
// actor's current server-owned role. Handlers read it for role gates; the role
// is loaded during VerifyToken from durable authorization state, never from a
// client-supplied claim alone.
type actorRoleContextKey struct{}

// actorEmailContextKey stores the authenticated actor's email from durable
// server-owned user state.
type actorEmailContextKey struct{}

// actorUserContextKey stores the full live AuthenticatedUser resolved during
// VerifyTokenContext so handlers can inspect MFA enrollment, security policy,
// access mode, and scope without extra lookups.
type actorUserContextKey struct{}

// MaxQueryTokenAge is the fixed eight-hour freshness bound for governed-query
// bearer credentials. This is a backend contract (Issue #21): no deployment
// setting may extend it.
const MaxQueryTokenAge = 8 * time.Hour

// QueryExecutionAuthConfig carries the clock injection for query execution
// freshness checks. Clock is injected for tests and defaults to time.Now
// when nil.
type QueryExecutionAuthConfig struct {
	Clock func() time.Time
}

// controlledUnauthorizedMessage is the single client-visible text for every
// unauthenticated outcome (missing, malformed, expired, revoked, disabled,
// Authorization Version mismatch). It must not disclose which check failed.
const controlledUnauthorizedMessage = "unauthorized"

func withAuthenticatedUserContext(ctx context.Context, user *service.AuthenticatedUser) context.Context {
	ctx = context.WithValue(ctx, actorContextKey{}, user.ID)
	ctx = context.WithValue(ctx, actorRoleContextKey{}, user.Role)
	ctx = context.WithValue(ctx, actorEmailContextKey{}, user.Email)
	ctx = context.WithValue(ctx, actorUserContextKey{}, *user)
	ctx = service.WithAuthenticatedActor(ctx, *user)
	ctx = service.WithActiveQueryActorEmail(ctx, user.Email)
	ctx = model.WithAccessScope(ctx, user.AccessScope)
	ctx = service.WithActorMFAState(ctx, user.MFAEnrolled, user.SecurityPolicy.RequireMFAForProductionAccess)
	return ctx
}

// requireAuthenticatedActor is the chi middleware factory for the base actor
// check: verify token structure/signature and current Authorization Version,
// enforce the fixed MaxQueryTokenAge freshness bound, enforce live workspace
// MFA policy compliance, and store actor identity and live AccessScope in ctx.
func requireAuthenticatedActor(authService *service.AuthService, cfg QueryExecutionAuthConfig, emitter service.AuthAuditEmitter) func(http.Handler) http.Handler {
	return requireAuthenticatedActorWithOptions(authService, cfg, emitter, false)
}

func requireAuthenticatedActorWithOptions(authService *service.AuthService, cfg QueryExecutionAuthConfig, emitter service.AuthAuditEmitter, allowMFAPending bool) func(http.Handler) http.Handler {
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user, ok := verifyBearer(authService, emitter, w, r)
			if !ok {
				return
			}
			// Fixed eight-hour freshness bound (Issue #21). Applies to all
			// protected routes, including ordinary reads.
			if clock().Sub(user.IssuedAt) >= MaxQueryTokenAge {
				emitter.EmitAuthAudit("auth.bearer", "rejected", &user.ID, nil)
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", controlledUnauthorizedMessage)
				return
			}
			if !allowMFAPending && user.RequiresMFAEnrollment() {
				writeJSONError(w, http.StatusForbidden, "mfa_enrollment_required", service.ErrMFAEnrollmentRequired.Error())
				return
			}
			next.ServeHTTP(w, r.WithContext(withAuthenticatedUserContext(r.Context(), user)))
		})
	}
}

// requireAdminActor is the chi middleware factory for admin-only routes.
// It emits auth.authorization denied with the verified actor. The target
// resource id is populated ONLY for routes matching /resources/{id} (and
// sub-paths like /resources/{id}/profile). All other routes — including
// /query-targets/{id} — pass nil to avoid storing non-resource IDs in the
// audit_events.target_resource_id column.
func requireAdminActor(emitter service.AuthAuditEmitter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			role, _ := actorRoleFromContext(r.Context())
			if role != "admin" {
				var actorID *uint64
				if id, ok := actorUserIDFromContext(r.Context()); ok {
					actorID = &id
				}
				var targetID *uint64
				if id, ok := extractResourceIDFromPath(r.URL.Path); ok {
					targetID = &id
				}
				emitter.EmitAuthAudit("auth.authorization", "denied", actorID, targetID)
				writeJSONError(w, http.StatusForbidden, "forbidden", "admin role is required")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// requireNonViewerActor blocks operator sessions with the read-only "viewer"
// role from performing persistent non-admin mutations while allowing editors,
// admins, and already-authorized machine credentials (whose actor role is
// absent) through untouched.
func requireNonViewerActor(emitter service.AuthAuditEmitter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			role, ok := actorRoleFromContext(r.Context())
			if ok && role == "viewer" {
				var actorID *uint64
				if id, hasID := actorUserIDFromContext(r.Context()); hasID {
					actorID = &id
				}
				var targetID *uint64
				if id, hasTarget := extractResourceIDFromPath(r.URL.Path); hasTarget {
					targetID = &id
				}
				emitter.EmitAuthAudit("auth.authorization", "denied", actorID, targetID)
				writeJSONError(w, http.StatusForbidden, "forbidden", "read-only viewer role cannot perform this action")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// extractResourceIDFromPath parses a positive integer after /resources/ in the
// URL path. Returns (id, true) only for paths like /resources/{id} or
// /resources/{id}/... . Returns (0, false) for all other paths including
// /query-targets/{id}, /resource-relations/{id}, or malformed paths.
func extractResourceIDFromPath(path string) (uint64, bool) {
	const prefix = "/resources/"
	if !strings.HasPrefix(path, prefix) {
		return 0, false
	}
	rest := path[len(prefix):]
	end := strings.Index(rest, "/")
	if end < 0 {
		end = len(rest)
	}
	if end == 0 {
		return 0, false
	}
	parsed, err := strconv.ParseUint(rest[:end], 10, 64)
	if err != nil || parsed == 0 {
		return 0, false
	}
	return parsed, true
}

// requireFreshQueryActor is the chi middleware factory mounted on query
// execute/history and admin routes. It performs the base current-state check,
// enforces the fixed eight-hour freshness bound, and enforces live workspace
// MFA compliance.
func requireFreshQueryActor(authService *service.AuthService, cfg QueryExecutionAuthConfig, emitter service.AuthAuditEmitter) func(http.Handler) http.Handler {
	return requireAuthenticatedActorWithOptions(authService, cfg, emitter, false)
}

// requireFreshQueryActorAllowMFAPending admits authenticated operators who are
// required to enroll in TOTP MFA so they can inspect /security-policy/me,
// enroll/verify TOTP, rotate their password, or revoke their own sessions (M3).
func requireFreshQueryActorAllowMFAPending(authService *service.AuthService, cfg QueryExecutionAuthConfig, emitter service.AuthAuditEmitter) func(http.Handler) http.Handler {
	return requireAuthenticatedActorWithOptions(authService, cfg, emitter, true)
}

// verifyBearer extracts the bearer token from the Authorization header, verifies
// it via the auth service (signature + current Authorization Version + active
// state), and writes a generic 401 on any failure. On success it returns the
// authenticated user with the current server-owned role.
func verifyBearer(authService *service.AuthService, emitter service.AuthAuditEmitter, w http.ResponseWriter, r *http.Request) (*service.AuthenticatedUser, bool) {
	const prefix = "Bearer "
	values := r.Header.Values("Authorization")
	if len(values) > 1 {
		emitter.EmitAuthAudit("auth.bearer", "rejected", nil, nil)
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", controlledUnauthorizedMessage)
		return nil, false
	}
	header := ""
	if len(values) == 1 {
		header = values[0]
	}
	if header == "" {
		// Missing Authorization is absence of a credential, not a rejected
		// supplied credential (ADR 2026-08-15): the same controlled 401 with
		// no auth.bearer rejected audit event.
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", controlledUnauthorizedMessage)
		return nil, false
	}
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		emitter.EmitAuthAudit("auth.bearer", "rejected", nil, nil)
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", controlledUnauthorizedMessage)
		return nil, false
	}
	token := strings.TrimSpace(header[len(prefix):])
	if token == "" {
		emitter.EmitAuthAudit("auth.bearer", "rejected", nil, nil)
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", controlledUnauthorizedMessage)
		return nil, false
	}
	if strings.HasPrefix(token, "chmp_") {
		writeMachineCredentialError(w, service.ErrMachineScopeDenied)
		return nil, false
	}
	user, err := authService.VerifyTokenContext(r.Context(), token)
	if err != nil {
		emitter.EmitAuthAudit("auth.bearer", "rejected", nil, nil)
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", controlledUnauthorizedMessage)
		return nil, false
	}
	return user, true
}

// actorUserIDFromContext returns the authenticated actor user id stored by the
// auth middleware, if present. Handlers use this instead of trusting any actor
// id supplied in request JSON or query parameters.
func actorUserIDFromContext(ctx context.Context) (uint64, bool) {
	id, ok := ctx.Value(actorContextKey{}).(uint64)
	return id, ok
}

// actorRoleFromContext returns the authenticated actor's current role stored by
// the auth middleware, if present. The role is taken from verified current
// authorization state, never from the request body.
func actorRoleFromContext(ctx context.Context) (string, bool) {
	role, ok := ctx.Value(actorRoleContextKey{}).(string)
	return role, ok
}

func actorEmailFromContext(ctx context.Context) string {
	email, _ := ctx.Value(actorEmailContextKey{}).(string)
	return email
}

func actorUserFromContext(ctx context.Context) (service.AuthenticatedUser, bool) {
	user, ok := ctx.Value(actorUserContextKey{}).(service.AuthenticatedUser)
	return user, ok
}
