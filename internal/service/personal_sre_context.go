package service

import (
	"context"
	"errors"
)

var (
	ErrPostmortemDraftNotFound        = errors.New("postmortem draft not found")
	ErrPostmortemDraftAlreadyPromoted = errors.New("postmortem draft has already been promoted")
	ErrSLONotFound                    = errors.New("service SLO not found")
	ErrSLOConflict                    = errors.New("a service SLO with the same resource, sliKind, and windowDays already exists")
)

type personalMachineCallerContextKey struct{}

// PersonalMachineCaller records verified personal machine credential identity
// on ctx so SRE services can enforce personal-token production MFA gates (ADR-2)
// and separate machine vs human audit attribution (ADR-3).
type PersonalMachineCaller struct {
	OwnerUserID        uint64
	MachinePrincipalID uint64
}

// WithPersonalMachineCaller attaches a verified personal machine token caller to ctx.
func WithPersonalMachineCaller(ctx context.Context, ownerUserID, machinePrincipalID uint64) context.Context {
	if ownerUserID == 0 || machinePrincipalID == 0 {
		return ctx
	}
	return context.WithValue(ctx, personalMachineCallerContextKey{}, PersonalMachineCaller{
		OwnerUserID:        ownerUserID,
		MachinePrincipalID: machinePrincipalID,
	})
}

// PersonalMachineCallerFromContext extracts the verified personal machine caller if present.
func PersonalMachineCallerFromContext(ctx context.Context) (PersonalMachineCaller, bool) {
	if ctx == nil {
		return PersonalMachineCaller{}, false
	}
	caller, ok := ctx.Value(personalMachineCallerContextKey{}).(PersonalMachineCaller)
	return caller, ok && caller.OwnerUserID > 0 && caller.MachinePrincipalID > 0
}

// IsPersonalMachineContext reports whether ctx is executing under a personal machine token.
func IsPersonalMachineContext(ctx context.Context) bool {
	_, ok := PersonalMachineCallerFromContext(ctx)
	return ok
}

// RequirePersonalMFAForProductionTier enforces RequireMFAForProductionTier strictly
// when the caller is a personal machine token (ADR-2 / [W1-P0-4]).
// Human sessions and service principals are unaffected by this read gate.
func RequirePersonalMFAForProductionTier(ctx context.Context, environmentTier *string) error {
	if !IsPersonalMachineContext(ctx) {
		return nil
	}
	return RequireMFAForProductionTier(ctx, environmentTier)
}

// ChargePersonalCallWithBudget enforces the per-owner PersonalQueryBudget
// (1 call reserved, 0 business rows settled) for any personal-token SRE/BYOA call.
// Fails closed with ErrQueryBackendFailure when budget is unwired.
func ChargePersonalCallWithBudget(ctx context.Context, budget PersonalQueryBudget, ownerID uint64, fn func(context.Context) error) error {
	if ownerID == 0 {
		return ErrMachineScopeDenied
	}
	if budget == nil {
		return ErrQueryBackendFailure
	}
	reservation, err := budget.Reserve(ctx, ownerID, 1)
	if err != nil {
		if errors.Is(err, ErrQueryRateLimited) || errors.Is(err, ErrQueryNotAllowed) {
			return err
		}
		return ErrQueryBackendFailure
	}
	runErr := fn(ctx)
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer cancel()
	if settleErr := budget.Settle(settleCtx, ownerID, reservation, 0, 0); settleErr != nil {
		return ErrQueryBackendFailure
	}
	return runErr
}
