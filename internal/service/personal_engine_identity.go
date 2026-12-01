package service

import "github.com/fan/controlhub/internal/model"

// personalApprovalUser maps an execution identity onto the user whose
// operator-owned approval governs the attempt. A human acts for themselves. A
// personal machine credential acts for its owner, so the approval file and its
// users list stay the single authorization source for both. A service principal
// has no owner and therefore no approval user.
func personalApprovalUser(identity model.QueryExecutionIdentity) (uint64, error) {
	if identity.Validate() != nil {
		return 0, ErrQueryNotAllowed
	}
	if identity.Kind == model.QueryExecutionActorUser {
		return identity.ID, nil
	}
	if identity.PersonalOwnerID != 0 {
		return identity.PersonalOwnerID, nil
	}
	return 0, ErrQueryNotAllowed
}
