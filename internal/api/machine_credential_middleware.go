// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type machinePrincipalContextKey struct{}

type machineCredentialAPI interface {
	Authenticate(context.Context, string, model.MachineScope) (model.MachinePrincipalIdentity, error)
}

func machinePrincipalFromContext(ctx context.Context) (model.MachinePrincipalIdentity, bool) {
	identity, ok := ctx.Value(machinePrincipalContextKey{}).(model.MachinePrincipalIdentity)
	return identity, ok
}

func singleAuthorizationHeader(r *http.Request) (string, bool) {
	values := r.Header.Values("Authorization")
	if len(values) > 1 {
		return "", false
	}
	if len(values) == 0 {
		return "", true
	}
	return values[0], true
}

func withMachinePrincipalContext(ctx context.Context, identity model.MachinePrincipalIdentity) context.Context {
	ctx = context.WithValue(ctx, machinePrincipalContextKey{}, identity)
	ctx = service.WithActiveQueryMachinePrincipalName(ctx, identity.Name)
	if identity.PersonalOwnerID == 0 {
		// Service machine principals are explicitly scoped by MachineScope, not
		// by human team ownership.
		ctx = model.WithAccessScope(ctx, model.UnrestrictedAccessScope())
	} else {
		// Personal tokens inherit the live team AccessScope and MFA state of
		// their owning operator (B4, M4, ADR-2).
		ctx = model.WithAccessScope(ctx, identity.AccessScope)
		ctx = service.WithActorMFAState(ctx, identity.OwnerMFAEnrolled, identity.PolicyRequireMFAProdAccess)
		ctx = service.WithPersonalMachineCaller(ctx, identity.PersonalOwnerID, identity.ID)
	}
	return ctx
}

func requireMachineCredential(svc machineCredentialAPI, scope model.MachineScope) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHeader, ok := singleAuthorizationHeader(r)
			if !ok {
				writeJSONError(w, http.StatusUnauthorized, "machine_credential_invalid", "ambiguous authorization header")
				return
			}
			const prefix = "Bearer "
			token := strings.TrimPrefix(authHeader, prefix)
			if token == authHeader {
				writeJSONError(w, http.StatusUnauthorized, "machine_credential_invalid", "machine credential is required")
				return
			}
			identity, err := svc.Authenticate(r.Context(), token, scope)
			if err != nil {
				writeMachineCredentialError(w, err)
				return
			}
			next.ServeHTTP(w, r.WithContext(withMachinePrincipalContext(r.Context(), identity)))
		})
	}
}

func requireUserOrMachineCredential(svc machineCredentialAPI, scope model.MachineScope, requireUser func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		machine := requireMachineCredential(svc, scope)(next)
		user := requireUser(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHeader, ok := singleAuthorizationHeader(r)
			if !ok {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", controlledUnauthorizedMessage)
				return
			}
			if strings.HasPrefix(authHeader, "Bearer chmp_") {
				machine.ServeHTTP(w, r)
				return
			}
			user.ServeHTTP(w, r)
		})
	}
}

// requireUserOrPersonalCredential admits either an authenticated human session
// or a personally owned machine credential carrying the required scope. Service
// machine principals (PersonalOwnerID == 0), repeated Authorization headers,
// and unwired machine credential services fail closed.
func requireUserOrPersonalCredential(svc machineCredentialAPI, scope model.MachineScope, requireUser func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return requireUserOrPersonalAnyCredential(svc, []model.MachineScope{scope}, requireUser)
}

// requireUserOrPersonalAnyCredential admits either an authenticated human
// session or a personally owned machine credential carrying at least one of the
// allowed scopes. Service machine principals (PersonalOwnerID == 0), repeated
// Authorization headers, and unwired machine credential services fail closed.
func requireUserOrPersonalAnyCredential(svc machineCredentialAPI, scopes []model.MachineScope, requireUser func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		user := requireUser(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHeader, ok := singleAuthorizationHeader(r)
			if !ok {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", controlledUnauthorizedMessage)
				return
			}
			if strings.HasPrefix(authHeader, "Bearer chmp_") {
				if svc == nil || len(scopes) == 0 {
					writeMachineCredentialError(w, service.ErrMachineScopeDenied)
					return
				}
				token := strings.TrimPrefix(authHeader, "Bearer ")
				var (
					identity model.MachinePrincipalIdentity
					err      error
				)
				for _, scope := range scopes {
					identity, err = svc.Authenticate(r.Context(), token, scope)
					if err == nil || !errors.Is(err, service.ErrMachineScopeDenied) {
						break
					}
				}
				if err != nil {
					writeMachineCredentialError(w, err)
					return
				}
				if identity.PersonalOwnerID == 0 {
					writeMachineCredentialError(w, service.ErrMachineScopeDenied)
					return
				}
				next.ServeHTTP(w, r.WithContext(withMachinePrincipalContext(r.Context(), identity)))
				return
			}
			user.ServeHTTP(w, r)
		})
	}
}

// requireUserOrPersonalScopeSets admits either an authenticated human session or
// a personally owned machine credential satisfying at least one AND-set of scopes
// (e.g. [sql_change:draft] OR [governed-select AND ops:read]). Service machine
// principals (PersonalOwnerID == 0) and unwired services fail closed.
func requireUserOrPersonalScopeSets(svc machineCredentialAPI, scopeSets [][]model.MachineScope, requireUser func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		user := requireUser(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHeader, ok := singleAuthorizationHeader(r)
			if !ok {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", controlledUnauthorizedMessage)
				return
			}
			if strings.HasPrefix(authHeader, "Bearer chmp_") {
				if svc == nil || len(scopeSets) == 0 {
					writeMachineCredentialError(w, service.ErrMachineScopeDenied)
					return
				}
				token := strings.TrimPrefix(authHeader, "Bearer ")
				var (
					matched  model.MachinePrincipalIdentity
					found    bool
					lastErr  error = service.ErrMachineScopeDenied
					terminal bool
				)
				for _, set := range scopeSets {
					if len(set) == 0 {
						continue
					}
					identity, err := svc.Authenticate(r.Context(), token, set[0])
					if err != nil {
						lastErr = err
						if !errors.Is(err, service.ErrMachineScopeDenied) {
							terminal = true
							break
						}
						continue
					}
					if identity.PersonalOwnerID == 0 {
						lastErr = service.ErrMachineScopeDenied
						terminal = true
						break
					}
					allPresent := true
					for _, reqScope := range set[1:] {
						has := false
						for _, granted := range identity.Scopes {
							if granted == reqScope {
								has = true
								break
							}
						}
						if !has {
							allPresent = false
							break
						}
					}
					if allPresent {
						matched = identity
						found = true
						break
					}
					lastErr = service.ErrMachineScopeDenied
				}
				if terminal || !found {
					writeMachineCredentialError(w, lastErr)
					return
				}
				next.ServeHTTP(w, r.WithContext(withMachinePrincipalContext(r.Context(), matched)))
				return
			}
			user.ServeHTTP(w, r)
		})
	}
}

func writeMachineCredentialError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrMachineScopeDenied):
		writeJSONError(w, http.StatusForbidden, "machine_scope_denied", "machine credential scope is not permitted")
	case errors.Is(err, service.ErrMachineCredentialExpired):
		writeJSONError(w, http.StatusUnauthorized, "machine_credential_expired", "machine credential is not active")
	case errors.Is(err, service.ErrMachineCredentialRevoked):
		writeJSONError(w, http.StatusUnauthorized, "machine_credential_revoked", "machine credential is not active")
	default:
		writeJSONError(w, http.StatusUnauthorized, "machine_credential_invalid", "machine credential is not valid")
	}
}
