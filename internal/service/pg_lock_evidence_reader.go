package service

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type pgLockEvidenceReader interface {
	OwnPGLockEvidence(context.Context, uint64, uint64) (model.PGLockEvidence, string, error)
}

func (s *QueryExecutionService) ReadPGLockEvidence(ctx context.Context, identity model.QueryExecutionIdentity, executionID uint64) (model.PGLockEvidence, error) {
	var empty model.PGLockEvidence
	if executionID == 0 || identity.Validate() != nil {
		return empty, ErrQueryValidationFailed
	}
	owner := identity.ID
	if identity.Kind == model.QueryExecutionActorMachine {
		if identity.PersonalOwnerID == 0 || identity.CredentialID == 0 {
			return empty, ErrMachineScopeDenied
		}
		owner = identity.PersonalOwnerID
	}
	if !s.pgLockEvidence || !s.pgHTTPEntries {
		return empty, ErrQueryExecutionNotFound
	}
	store, ok := s.executions.(pgLockEvidenceReader)
	if !ok {
		return empty, ErrQueryBackendFailure
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	data, database, err := store.OwnPGLockEvidence(ctx, owner, executionID)
	if errors.Is(err, context.DeadlineExceeded) {
		return empty, ErrQueryTimeout
	}
	if errors.Is(err, sql.ErrNoRows) {
		return empty, ErrQueryExecutionNotFound
	}
	if err != nil {
		return empty, ErrQueryBackendFailure
	}
	if identity.Kind == model.QueryExecutionActorMachine {
		bound, err := s.resolvePersonalSchemaScope(ctx, identity.ID, data.TargetID, database)
		if err != nil || !isPGEngine(bound.Target.ConnectionContext.Engine) {
			return empty, ErrQueryNotAllowed
		}
		return readPersonalMetadata(ctx, s, identity, bound.Target, "query.execution.lock_evidence.read", func(context.Context) (model.PGLockEvidence, error) { return data, nil })
	}
	target, err := s.findTarget(ctx, data.TargetID)
	if err != nil || !isNonProductionSQLTarget(target) || !isPGEngine(target.ConnectionContext.Engine) {
		return empty, ErrQueryExecutionNotFound
	}
	return data, nil
}
