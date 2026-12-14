// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type personalSREDeps struct {
	budget service.PersonalQueryBudget
	envs   *service.EnvironmentService
}

// callerUserIDFromContext resolves the acting human user ID for endpoints that
// accept either an authenticated human session or a personally owned machine
// token. Service machine principals (PersonalOwnerID == 0) are rejected.
func callerUserIDFromContext(ctx context.Context) (uint64, *model.MachinePrincipalIdentity, bool) {
	if machine, ok := machinePrincipalFromContext(ctx); ok {
		if machine.PersonalOwnerID == 0 {
			return 0, nil, false
		}
		return machine.PersonalOwnerID, &machine, true
	}
	if userID, ok := actorUserIDFromContext(ctx); ok && userID > 0 {
		return userID, nil, true
	}
	return 0, nil, false
}

// runPersonalSRECall charges PersonalQueryBudget (1 call, 0 rows) whenever the
// request is authenticated via a personally owned machine credential. Human
// sessions and non-personal service machine credentials execute directly.
func runPersonalSRECall(ctx context.Context, budget service.PersonalQueryBudget, fn func(context.Context) error) error {
	if machine, ok := machinePrincipalFromContext(ctx); ok && machine.PersonalOwnerID > 0 {
		return service.ChargePersonalCallWithBudget(ctx, budget, machine.PersonalOwnerID, fn)
	}
	return fn(ctx)
}

// runPersonalSRECallSplit charges PersonalQueryBudget for personal machine
// callers while keeping budget errors distinct from errors returned by fn so
// service-level rate limits (e.g. live concurrency Retry-After: 5) are never
// misreported as personal budget exhaustion (Retry-After: 1).
func runPersonalSRECallSplit(ctx context.Context, budget service.PersonalQueryBudget, fn func(context.Context) error) (budgetErr error, fnErr error) {
	if machine, ok := machinePrincipalFromContext(ctx); ok && machine.PersonalOwnerID > 0 {
		var innerErr error
		outerErr := service.ChargePersonalCallWithBudget(ctx, budget, machine.PersonalOwnerID, func(runCtx context.Context) error {
			innerErr = fn(runCtx)
			return nil
		})
		if outerErr != nil {
			return outerErr, nil
		}
		return nil, innerErr
	}
	return nil, fn(ctx)
}

// enforcePersonalListProdMFA enforces ADR-2 / [W1-P0-4] on multi-entity and
// aggregate SRE reads when invoked by a personal machine token whose owner lacks
// MFA enrollment while RequireMFAForProductionAccess is active.
// Fail-closed: rejects unless explicitly scoped to a single verified
// non-production environmentId (and explicitTier is not production).
func enforcePersonalListProdMFA(ctx context.Context, envSvc *service.EnvironmentService, environmentID *uint64, explicitTier string) error {
	if !service.IsPersonalMachineContext(ctx) {
		return nil
	}
	state, ok := service.ActorMFAStateFromContext(ctx)
	if !ok || !state.RequireForProductionAccess || state.Enrolled {
		return nil
	}
	if explicitTier == model.EnvironmentTierProduction {
		return service.ErrMFAEnrollmentRequired
	}
	if environmentID == nil || *environmentID == 0 || envSvc == nil {
		return service.ErrMFAEnrollmentRequired
	}
	envs, err := envSvc.ListContext(ctx)
	if err != nil {
		return service.ErrMFAEnrollmentRequired
	}
	for _, env := range envs {
		if env.ID == *environmentID {
			tier := env.EffectiveTier()
			return service.RequireMFAForProductionTier(ctx, &tier)
		}
	}
	return service.ErrMFAEnrollmentRequired
}

// writePersonalSREError writes controlled HTTP responses for personal-token
// scope, MFA, rate-limit, and budget-backend errors, returning true when handled.
func writePersonalSREError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, service.ErrMachineScopeDenied):
		writeMachineCredentialError(w, err)
		return true
	case errors.Is(err, service.ErrMFAEnrollmentRequired):
		writeJSONError(w, http.StatusForbidden, "mfa_enrollment_required", service.ErrMFAEnrollmentRequired.Error())
		return true
	case errors.Is(err, service.ErrQueryRateLimited):
		w.Header().Set("Retry-After", "1")
		writeJSONError(w, http.StatusTooManyRequests, "query_rate_limited", "personal query window exhausted")
		return true
	case errors.Is(err, service.ErrQueryNotAllowed):
		writeJSONError(w, http.StatusForbidden, "query_not_allowed", "personal token access unavailable")
		return true
	case errors.Is(err, service.ErrQueryBackendFailure):
		writeJSONError(w, http.StatusBadGateway, "query_backend_error", "personal budget or audit storage unavailable")
		return true
	default:
		return false
	}
}
