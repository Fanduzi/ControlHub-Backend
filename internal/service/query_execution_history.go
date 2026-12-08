package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// ListHistory returns the mixed execution history for a target — terminal
// execution rows plus entries derived from unlinked claim occupancy rows —
// with cursor-based pagination. actorRole "admin" sees all target rows; other
// roles see only the typed identity's own rows (a user identity never sees
// machine rows and vice versa). History is readable without credential
// readiness — it is an audit record, and a disabled connection never blocks
// reads. Unknown targets return ErrQueryTargetNotFound (404).
//
// Claim-derived entries carry a derived display status only: running inside
// the recorded-budget expiry window, unknown past it. A broken claim link is
// an evidence fault — the read fails closed, never fabricating a state.
//
// Mode selection is explicit and unambiguous:
//   - No ?page= supplied (Page == 0): cursor mode over the mixed ordering
//     (activity time, row kind, stable identity). The first page has no
//     boundary predicate (Cursor == nil); continuation pages add a
//     strictly-older-than predicate. Cursor mode never runs COUNT, never
//     uses OFFSET, and requests PageSize+1 rows to detect a next page.
//   - ?page= supplied (Page > 0): legacy offset mode with COUNT and OFFSET.
//     NextCursor is nil; PageInfo is populated.
//
// The handler rejects page+cursor together with a 400 validation_failed, so the
// service never sees both.
func (s *QueryExecutionService) ListHistory(ctx context.Context, identity model.QueryExecutionIdentity, actorRole string, targetID uint64, q model.QueryExecutionListQuery) (*model.QueryExecutionCursorPage, error) {
	target, err := s.findTarget(ctx, targetID)
	if err != nil {
		return nil, err
	}
	if err := identity.Validate(); err != nil {
		return nil, fmt.Errorf("%w: invalid execution identity", ErrQueryValidationFailed)
	}

	scope := "all"
	if actorRole != "admin" {
		scope = fmt.Sprintf("%s:%d", identity.Kind, identity.ID)
	}
	_, pageSize := model.NormalizePagination(0, q.PageSize)
	queryHash := model.ComputeQueryHash(targetID, q.Status, q.From, q.To, q.Database, q.ClientExecutionID, pageSize, scope)

	var page *model.QueryExecutionCursorPage
	if q.Page > 0 {
		page, err = s.listHistoryOffset(ctx, identity, actorRole, target, q)
	} else {
		page, err = s.listHistoryCursor(ctx, identity, actorRole, target, q, queryHash)
	}
	if err == nil && identity.Kind == model.QueryExecutionActorUser {
		s.attachHistoryPGLockEvidence(ctx, identity.ID, target, page.Items)
	}
	return page, err
}

type personalExecutionHistoryReader interface {
	ListOwnAIExecutions(ctx context.Context, owner, executionID, beforeID uint64) (model.PersonalExecutionPage, error)
}

func (s *QueryExecutionService) ListOwnAIExecutions(ctx context.Context, identity model.QueryExecutionIdentity, executionID, beforeID uint64) (model.PersonalExecutionPage, error) {
	if identity.Validate() != nil || identity.Kind != model.QueryExecutionActorUser {
		return model.PersonalExecutionPage{}, ErrQueryNotAllowed
	}
	if executionID != 0 && beforeID != 0 {
		return model.PersonalExecutionPage{}, ErrQueryValidationFailed
	}
	reader, ok := s.executions.(personalExecutionHistoryReader)
	if !ok {
		return model.PersonalExecutionPage{}, ErrQueryBackendFailure
	}
	page, err := reader.ListOwnAIExecutions(ctx, identity.ID, executionID, beforeID)
	if err != nil {
		return model.PersonalExecutionPage{}, ErrQueryBackendFailure
	}
	if executionID != 0 && len(page.Items) == 1 && isPGEngine(page.Items[0].Engine) {
		readCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if evidence, err := s.ReadPGLockEvidence(readCtx, identity, executionID); err == nil {
			page.Items[0].LockEvidence = &evidence
		}
	}
	return page, nil
}

func (s *QueryExecutionService) GetExecutionStatement(ctx context.Context, actorUserID, targetID, executionID uint64) (model.QueryExecutionStatementResponse, error) {
	reader, ok := s.executions.(queryExecutionStatementReader)
	if !ok {
		return model.QueryExecutionStatementResponse{}, errors.New("query execution statement reader is required")
	}
	response, err := reader.GetSuccessfulExecutionStatement(ctx, executionID, targetID, actorUserID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.QueryExecutionStatementResponse{}, ErrQueryExecutionNotFound
	}
	return response, err
}

func (s *QueryExecutionService) listHistoryCursor(ctx context.Context, identity model.QueryExecutionIdentity, actorRole string, target model.QueryTarget, q model.QueryExecutionListQuery, queryHash string) (*model.QueryExecutionCursorPage, error) {
	if q.Cursor != nil {
		if err := model.ValidateCursor(*q.Cursor, queryHash); err != nil {
			return nil, fmt.Errorf("%w: invalid cursor: %v", ErrQueryValidationFailed, err)
		}
	}

	_, pageSize := model.NormalizePagination(0, q.PageSize)
	originalPageSize := pageSize
	pageSize++ // sentinel: request one extra to detect next page

	listQ := model.QueryExecutionListQuery{
		TargetResourceID:  target.ResourceID,
		PageSize:          pageSize,
		Database:          q.Database,
		ClientExecutionID: q.ClientExecutionID,
		Status:            q.Status,
		From:              q.From,
		To:                q.To,
		Mode:              model.PaginationModeCursor,
		Cursor:            q.Cursor,
	}
	if actorRole != "admin" {
		id := identity
		listQ.Actor = &id
	}

	items, _, err := s.executions.ListExecutions(ctx, listQ)
	if err != nil {
		return nil, err
	}

	if err := s.projectHistoryItems(items, identity, target); err != nil {
		return nil, err
	}

	var nextCursor *string
	if len(items) > originalPageSize {
		items = items[:originalPageSize]
		last := items[len(items)-1]
		var boundary time.Time
		var ref string
		if last.Kind == model.QueryExecutionListItemClaim {
			boundary = *last.ClaimedAt
			ref = *last.ClientExecutionID
		} else {
			boundary = *last.CreatedAt
			ref = strconv.FormatUint(*last.ID, 10)
		}
		cs, encErr := model.EncodeCursor(boundary, last.Kind, ref, queryHash)
		if encErr != nil {
			return nil, fmt.Errorf("%w: encode cursor: %v", ErrQueryBackendFailure, encErr)
		}
		nextCursor = &cs
	}

	return &model.QueryExecutionCursorPage{
		Items:      items,
		NextCursor: nextCursor,
	}, nil
}

func (s *QueryExecutionService) listHistoryOffset(ctx context.Context, identity model.QueryExecutionIdentity, actorRole string, target model.QueryTarget, q model.QueryExecutionListQuery) (*model.QueryExecutionCursorPage, error) {
	page, pageSize := model.NormalizePagination(q.Page, q.PageSize)
	listQ := model.QueryExecutionListQuery{
		TargetResourceID:  target.ResourceID,
		Page:              page,
		PageSize:          pageSize,
		Database:          q.Database,
		ClientExecutionID: q.ClientExecutionID,
		Status:            q.Status,
		From:              q.From,
		To:                q.To,
		Mode:              model.PaginationModeOffset,
	}
	if actorRole != "admin" {
		id := identity
		listQ.Actor = &id
	}

	items, total, err := s.executions.ListExecutions(ctx, listQ)
	if err != nil {
		return nil, err
	}

	if err := s.projectHistoryItems(items, identity, target); err != nil {
		return nil, err
	}

	pageInfo := model.NewPageInfo(page, pageSize, total)
	return &model.QueryExecutionCursorPage{
		Items:    items,
		PageInfo: &pageInfo,
	}, nil
}

// claimStateGrace is the fixed grace beyond a claim's recorded attempt budget
// after which an unlinked claim derives "unknown" instead of "running" —
// the frozen statement_timeout+60s threshold.
const claimStateGrace = 60 * time.Second

// deriveClaimViewStatus maps an unlinked claim to its display state. The
// threshold is claimed_at + the budget recorded at admission + the fixed
// grace — never a mutable environment value read later. A claim with no
// recorded budget (pre-T10-C rows) derives unknown: the missing budget is an
// evidence gap — "we cannot show the attempt is unfinished" — never a proven
// expiry, and inventing a budget would fabricate a window that never existed.
// A budget that cannot form a duration is corrupt evidence, not a valid
// window. "unknown" asserts only that no terminal result was observed —
// never that the backend died or the statement failed.
func deriveClaimViewStatus(claimedAt time.Time, attemptTimeoutMs int64, now time.Time) model.QueryExecutionViewStatus {
	if attemptTimeoutMs <= 0 || attemptTimeoutMs > math.MaxInt64/int64(time.Millisecond) {
		return model.QueryExecutionViewUnknown
	}
	expiry := claimedAt.Add(time.Duration(attemptTimeoutMs) * time.Millisecond).Add(claimStateGrace)
	if !now.Before(expiry) {
		return model.QueryExecutionViewUnknown
	}
	return model.QueryExecutionViewRunning
}

// projectHistoryItems fills read-model fields on the mixed set: claim entries
// inherit the target's engine and derive running/unknown; execution rows get
// restore eligibility. A flagged broken claim link is an evidence fault —
// the read fails closed rather than rendering a fabricated state.
func (s *QueryExecutionService) projectHistoryItems(items []model.QueryExecutionListItem, identity model.QueryExecutionIdentity, target model.QueryTarget) error {
	now := s.clock.Now()
	for i := range items {
		it := &items[i]
		if it.Actor.DisplayName == "" {
			if it.Actor.Kind == model.QueryExecutionActorMachine {
				it.Actor.DisplayName = model.UnknownHistoryMachineActorDisplayName
			} else {
				it.Actor.DisplayName = model.UnknownHistoryActorDisplayName
			}
		}
		if it.Kind == model.QueryExecutionListItemClaim {
			if it.ClaimLinkBroken {
				return fmt.Errorf("%w: claim link is broken", ErrQueryBackendFailure)
			}
			it.Engine = target.ConnectionContext.Engine
			it.Status = deriveClaimViewStatus(*it.ClaimedAt, it.ClaimAttemptTimeoutMs, now)
			continue
		}
		it.CanRestore = identity.Kind == model.QueryExecutionActorUser &&
			it.ActorUserID == identity.ID &&
			it.ActorMachinePrincipalID == 0 &&
			it.Status == model.QueryExecutionViewStatus(model.QueryExecutionSuccess) &&
			it.HasFullStatement
	}
	return nil
}
