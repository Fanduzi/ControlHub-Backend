package service

import (
	"context"
	"errors"

	"github.com/fan/controlhub/internal/model"
)

// Personal metadata uses a call reservation with zero delivered business rows.
// The machine audit must commit before the projection can leave the service.
func readPersonalMetadata[T any](ctx context.Context, s *QueryExecutionService, identity model.QueryExecutionIdentity, target model.QueryTarget, event string, read func(context.Context) (T, error)) (T, error) {
	var empty T
	if !eligiblePersonalTarget(target, s.pgHTTPEntries) {
		return empty, ErrQueryNotAllowed
	}
	if s.personalBudget == nil || s.personalSchema == nil {
		return empty, ErrQueryBackendFailure
	}
	reservation, err := s.personalBudget.Reserve(ctx, identity.PersonalOwnerID, 1)
	if err != nil {
		if errors.Is(err, ErrQueryRateLimited) || errors.Is(err, ErrQueryNotAllowed) {
			return empty, err
		}
		return empty, ErrQueryBackendFailure
	}
	result, readErr := read(ctx)
	if ctx.Err() != nil {
		readErr = ErrQueryTimeout
	}
	evidence, cancel := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer cancel()
	settleErr := s.personalBudget.Settle(evidence, identity.PersonalOwnerID, reservation, 0, 0)
	outcome := "success"
	if readErr != nil || settleErr != nil {
		outcome = "failed"
	}
	if err := s.personalSchema.InsertPersonalMetadataAudit(evidence, identity.ID, target.ResourceID, event, outcome); err != nil || settleErr != nil {
		return empty, ErrQueryBackendFailure
	}
	if readErr != nil {
		return empty, readErr
	}
	return result, nil
}
