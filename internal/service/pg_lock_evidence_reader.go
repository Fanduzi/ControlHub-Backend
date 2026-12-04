package service

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type pgLockEvidenceReader interface {
	OwnPGLockEvidence(context.Context, uint64, uint64) (model.PGLockEvidence, string, error)
}

type ownedExecutionSummaryReader interface {
	OwnExecutionSummary(context.Context, uint64, uint64) (model.InvestigationExecutionSummary, error)
}

type pgLockEvidencePageReader interface {
	OwnPGLockEvidencePage(context.Context, uint64, uint64, []uint64) (map[string]*model.PGLockEvidence, error)
}

func (s *QueryExecutionService) attachHistoryPGLockEvidence(ctx context.Context, owner uint64, target model.QueryTarget, items []model.QueryExecutionListItem) {
	if !s.pgLockEvidence || !s.pgHTTPEntries || !isPGEngine(target.ConnectionContext.Engine) || !isNonProductionSQLTarget(target) {
		return
	}
	reader, ok := s.executions.(pgLockEvidencePageReader)
	if !ok {
		return
	}
	var ids []uint64
	for _, item := range items {
		if item.ID != nil {
			ids = append(ids, *item.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	page, err := reader.OwnPGLockEvidencePage(readCtx, owner, target.ResourceID, ids)
	if err != nil {
		return
	}
	for i := range items {
		if id := items[i].ID; id != nil {
			items[i].LockEvidence = page[strconv.FormatUint(*id, 10)]
		}
	}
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

// ReadOwnedExecutionSummary returns non-sensitive execution metadata for an
// owned non-production query execution across any supported workbook engine.
func (s *QueryExecutionService) ReadOwnedExecutionSummary(ctx context.Context, owner, executionID uint64) (model.InvestigationExecutionSummary, error) {
	var empty model.InvestigationExecutionSummary
	if owner == 0 || executionID == 0 {
		return empty, ErrQueryValidationFailed
	}
	store, ok := s.executions.(ownedExecutionSummaryReader)
	if !ok {
		return empty, ErrQueryBackendFailure
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	summary, err := store.OwnExecutionSummary(readCtx, owner, executionID)
	if errors.Is(err, context.DeadlineExceeded) {
		return empty, ErrQueryTimeout
	}
	if errors.Is(err, sql.ErrNoRows) {
		return empty, ErrQueryExecutionNotFound
	}
	if err != nil {
		return empty, ErrQueryBackendFailure
	}
	target, err := s.findTarget(readCtx, summary.TargetID)
	if err != nil || !isNonProductionWorkbookTarget(target) {
		return empty, ErrQueryExecutionNotFound
	}
	if isPGEngine(target.ConnectionContext.Engine) && !s.pgHTTPEntries {
		return empty, ErrQueryExecutionNotFound
	}
	return summary, nil
}
