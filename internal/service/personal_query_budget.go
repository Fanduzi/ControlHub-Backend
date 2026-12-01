package service

import (
	"context"
	"errors"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// PersonalQueryBudget commits admission before execution. The owner is from
// verified machine authentication and cannot be supplied in a query request.
// The evidence transaction links the reservation before settlement.
type PersonalQueryBudget interface {
	Reserve(context.Context, uint64, int) (uint64, error)
	Settle(context.Context, uint64, uint64, uint64, int) error
}

func (s *QueryExecutionService) WithPersonalQueryBudget(b PersonalQueryBudget) *QueryExecutionService {
	s.personalBudget = b
	return s
}

func eligiblePersonalTarget(t model.QueryTarget, allowPG bool) bool {
	return isNonProductionWorkbookTarget(t) && (allowPG || !isPGEngine(t.ConnectionContext.Engine))
}

func isNonProductionSQLTarget(t model.QueryTarget) bool {
	if t.EnvironmentSlug != "dev" && t.EnvironmentSlug != "staging" {
		return false
	}
	if strings.TrimSpace(t.ConnectionContext.Environment) == "" || isProductionEnvironment(t.ConnectionContext.Environment) {
		return false
	}
	engine := t.ConnectionContext.Engine
	return engine == "mysql" || engine == "tidb" || isPGEngine(engine)
}

// isNonProductionWorkbookTarget widens the SQL engines to the other approved
// workbook engines. Each engine still re-checks the operator-owned approval for
// the acting user or personal token owner before reading anything.
func isNonProductionWorkbookTarget(t model.QueryTarget) bool {
	if isNonProductionSQLTarget(t) {
		return true
	}
	if t.EnvironmentSlug != "dev" && t.EnvironmentSlug != "staging" {
		return false
	}
	if strings.TrimSpace(t.ConnectionContext.Environment) == "" || isProductionEnvironment(t.ConnectionContext.Environment) {
		return false
	}
	engine := t.ConnectionContext.Engine
	return engine == "redis" || engine == "mongodb" || engine == "clickhouse"
}

func (s *QueryExecutionService) executePersonal(ctx context.Context, identity model.QueryExecutionIdentity, targetID uint64, req model.QueryExecuteRequest) (model.QueryExecuteResponse, error) {
	var empty model.QueryExecuteResponse
	start := s.clock.Now()
	target, err := s.findTarget(ctx, targetID)
	if err != nil {
		return empty, err
	}
	if !eligiblePersonalTarget(target, s.pgHTTPEntries) {
		return s.reject(ctx, target, identity, nil, "query_not_allowed", "personal query target unavailable", ErrQueryNotAllowed, start)
	}
	if s.personalBudget == nil {
		return s.reject(ctx, target, identity, nil, "query_backend_error", "personal query budget unavailable", ErrQueryBackendFailure, start)
	}
	limit := s.guard.effectiveMaxRows(req.MaxRows)
	reservation, err := s.personalBudget.Reserve(ctx, identity.PersonalOwnerID, limit)
	if err != nil {
		if errors.Is(err, ErrQueryRateLimited) {
			return s.reject(ctx, target, identity, nil, "query_rate_limited", "personal query window exhausted", ErrQueryRateLimited, start)
		}
		if errors.Is(err, ErrQueryNotAllowed) {
			return s.reject(ctx, target, identity, nil, "query_not_allowed", "personal query unavailable", ErrQueryNotAllowed, start)
		}
		return s.reject(ctx, target, identity, nil, "query_backend_error", "personal query budget unavailable", ErrQueryBackendFailure, start)
	}
	identity.ReservationID = reservation
	req.MaxRows = limit
	result, runErr := s.executeGoverned(ctx, identity, targetID, req)
	rows := 0
	if runErr == nil {
		if !personalResultMayLeave(result, limit) {
			runErr = ErrQueryDisclosureBlocked
		} else {
			rows = len(result.Rows)
		}
	}
	// An interrupted transport still settles its attempt; an uncertain store
	// outcome conservatively leaves the reservation charged and returns no data.
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer cancel()
	if err = s.personalBudget.Settle(settleCtx, identity.PersonalOwnerID, reservation, result.ExecutionID, rows); err != nil {
		if errors.Is(err, ErrQueryRateLimited) || errors.Is(err, ErrQueryNotAllowed) {
			return empty, err
		}
		return empty, ErrQueryBackendFailure
	}
	if runErr != nil {
		return empty, runErr
	}
	return result, nil
}

func personalResultMayLeave(result model.QueryExecuteResponse, limit int) bool {
	if result.ExecutionID == 0 || result.Status != model.QueryExecutionSuccess || len(result.Columns) == 0 || result.RowCount != len(result.Rows) || result.RowCount > limit || len(result.CellTruncated) != result.RowCount {
		return false
	}
	for _, col := range result.Columns {
		if !col.CopyAllowed || col.DisplayMode != model.ResultDisclosureRawCopyAllowed {
			return false
		}
	}
	for i, row := range result.Rows {
		if len(row) != len(result.Columns) || len(result.CellTruncated[i]) != len(row) {
			return false
		}
		for _, truncated := range result.CellTruncated[i] {
			if truncated {
				return false
			}
		}
	}
	return true
}
