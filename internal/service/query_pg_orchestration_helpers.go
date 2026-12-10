package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/pgsql"
)

// resolvePGClaimedDefaults resolves the three environment-dependent defaults
// every keyed entry shares: an empty schema falls back to the connection's
// configured default_schema (an explicit name is kept verbatim), maxRows
// takes the default then the shared caps, and the attempt timeout follows the
// canonical environment tier.
func resolvePGClaimedDefaults(access BoundTargetAccess, schema string, maxRows int) (string, int, time.Duration) {
	if schema == "" {
		schema = access.Credential.DefaultSchema
	}
	maxRows = resolvePGClaimMaxRowsForTarget(access.Target, maxRows)
	timeout := defaultQueryTimeout
	if access.Target.IsProductionEnvironment() {
		timeout = productionQueryTimeout
	}
	return schema, maxRows, timeout
}

// resolvePGClaimMaxRowsForTarget applies the default then the shared caps:
// production clamps to productionHardMaxRows first, then the workbench hard bound.
func resolvePGClaimMaxRowsForTarget(target model.QueryTarget, requested int) int {
	maxRows := requested
	if maxRows <= 0 {
		maxRows = pgClaimDefaultMaxRows
	}
	maxRows = clampProductionMaxRowsForTarget(target, maxRows)
	if maxRows > pgClaimHardMaxRows {
		maxRows = pgClaimHardMaxRows
	}
	return maxRows
}

// resolvePGClaimMaxRows applies the default then the shared caps by environment name.
func resolvePGClaimMaxRows(environment string, requested int) int {
	maxRows := requested
	if maxRows <= 0 {
		maxRows = pgClaimDefaultMaxRows
	}
	maxRows = clampProductionMaxRows(environment, maxRows)
	if maxRows > pgClaimHardMaxRows {
		maxRows = pgClaimHardMaxRows
	}
	return maxRows
}

// pgClaimedTerminalEvidence maps the attempt's classified outcome to the
// fixed evidence code/message persisted with the keyed terminal row.
func pgClaimedTerminalEvidence(execErr error, status model.QueryExecutionStatus) (code, msg string) {
	if execErr == nil {
		return "", ""
	}
	var re *pgsql.RejectError
	switch {
	case status == model.QueryExecutionRejected && errors.Is(execErr, ErrQueryDisclosureBlocked):
		return "query_result_disclosure_blocked", "query blocked by result disclosure policy"
	case status == model.QueryExecutionRejected && errors.As(execErr, &re) && re.Code != "":
		return re.Code, "query rejected by governance"
	case status == model.QueryExecutionRejected:
		return "query_rejected", "query rejected by governance"
	case status == model.QueryExecutionTimeout:
		return "query_timeout", "query exceeded the time limit"
	case status == model.QueryExecutionCancelled:
		return "query_cancelled", "query canceled"
	default:
		return "query_backend_error", "target database query failed"
	}
}

// accessErrMessage reduces an access-resolution error to its fixed denial text.
func accessErrMessage(err error) string {
	var accessErr *TargetAccessError
	if errors.As(err, &accessErr) {
		return accessErr.Error()
	}
	return "target is not enabled for execution"
}

// rejectPGClaimedAccess records the existing NULL-key rejected pair for an
// access refusal after a resolved target, then returns the refusal.
func (s *QueryExecutionService) rejectPGClaimedAccess(ctx context.Context, target model.QueryTarget, identity model.QueryExecutionIdentity, kind pgClaimedEntryKind, database, schema, digest string, accessErr error, start time.Time) (PGClaimedOutcome, error) {
	rec := s.buildPGClaimEvidenceRecord(target, identity, kind, database, schema, digest,
		model.QueryExecutionRejected, "query_not_allowed", accessErrMessage(accessErr), start)
	if _, perr := s.persistEvidencePair(ctx, rec, kind.evidenceKind()); perr != nil {
		return PGClaimedOutcome{}, errPersistAttempt
	}
	return PGClaimedOutcome{}, pgAccessRefusalError(accessErr)
}

// pgAccessRefusalError picks the transport-visible identity of an access
// refusal by sentinel classification — never by message text.
func pgAccessRefusalError(accessErr error) error {
	switch {
	case errors.Is(accessErr, ErrSchemaConnectionNotFound):
		return ErrSchemaConnectionNotFound
	case errors.Is(accessErr, ErrSchemaConnectionDisabled):
		return ErrSchemaConnectionDisabled
	case errors.Is(accessErr, ErrSchemaBindingMismatch):
		return ErrSchemaBindingMismatch
	}
	return fmt.Errorf("%w: %s", ErrQueryNotAllowed, accessErrMessage(accessErr))
}

// failPGClaimedAccess records the NULL-key failed pair for a claim-store
// admission failure or a backend read fault.
func (s *QueryExecutionService) failPGClaimedAccess(ctx context.Context, target model.QueryTarget, identity model.QueryExecutionIdentity, kind pgClaimedEntryKind, database, schema, digest string, start time.Time) (PGClaimedOutcome, error) {
	rec := s.buildPGClaimEvidenceRecord(target, identity, kind, database, schema, digest,
		model.QueryExecutionFailed, "query_backend_error", "target database query failed", start)
	if _, perr := s.persistEvidencePair(ctx, rec, kind.evidenceKind()); perr != nil {
		return PGClaimedOutcome{}, errPersistAttempt
	}
	return PGClaimedOutcome{}, ErrQueryBackendFailure
}

// buildPGClaimEvidenceRecord constructs the NULL-key evidence row for a
// pre-claim refusal/failure under the real request actor.
func (s *QueryExecutionService) buildPGClaimEvidenceRecord(target model.QueryTarget, identity model.QueryExecutionIdentity, kind pgClaimedEntryKind, database, schema, digest string, status model.QueryExecutionStatus, code, msg string, start time.Time) model.QueryExecutionRecord {
	rec := model.QueryExecutionRecord{
		ReservationID:    identity.ReservationID,
		TargetResourceID: target.ResourceID,
		Engine:           target.ConnectionContext.Engine,
		DatabaseName:     database,
		SchemaName:       schema,
		StatementDigest:  digest,
		StatementPreview: pgClaimedWithheldPreview,
		Status:           status,
		DurationMs:       s.clock.Now().Sub(start).Milliseconds(),
		ErrorCode:        code,
		ErrorMessage:     msg,
		CreatedAt:        s.clock.Now(),
	}
	if identity.Kind == model.QueryExecutionActorUser {
		rec.ActorUserID = identity.ID
	} else {
		rec.ActorMachinePrincipalID = identity.ID
	}
	return rec
}
