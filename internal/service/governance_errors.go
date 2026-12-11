package service

import "errors"

// Wave 1 Change Governance, Maintenance/Freeze Window, and Governed Runbook
// sentinel errors mapped deterministically to closed controlled error codes.
var (
	ErrGovernanceWindowNotFound         = errors.New("governance window not found")
	ErrGovernanceWindowAlreadyCancelled = errors.New("governance window is already cancelled")

	ErrChangeRequestNotFound      = errors.New("change request not found")
	ErrChangeInvalidTransition    = errors.New("change request cannot transition from its current status")
	ErrChangeSpecChanged          = errors.New("change request specification changed since approval")
	ErrChangeApprovalExpired      = errors.New("change request approval has expired")
	ErrChangeFreezeActive         = errors.New("operation is blocked by an active change freeze window")
	ErrChangeFreezeOverrideDenied = errors.New("active change freeze does not permit emergency override")
	ErrSelfApprovalForbidden      = errors.New("requester cannot approve or override their own request")

	ErrRunbookTargetNotFound       = errors.New("runbook target not found")
	ErrRunbookTargetConflict       = errors.New("runbook target name already exists")
	ErrRunbookTargetInUse          = errors.New("runbook target is referenced by runbooks or executions and cannot be deleted")
	ErrRunbookTargetDisabled       = errors.New("runbook target is disabled")
	ErrRunbookTargetVersionChanged = errors.New("runbook target was modified after approval; request fresh approval")

	ErrRunbookNotFound              = errors.New("runbook not found")
	ErrRunbookSlugConflict          = errors.New("runbook slug already exists")
	ErrRunbookNotPublished          = errors.New("runbook must be published before creating an execution")
	ErrRunbookExecutionNotFound     = errors.New("runbook execution not found")
	ErrRunbookExecutionInvalidState = errors.New("runbook execution cannot perform this transition in its current state")
	ErrRunbookApprovalExpired       = errors.New("runbook execution approval has expired")
)
