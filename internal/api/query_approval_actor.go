package api

import (
	"context"

	"github.com/fan/controlhub/internal/service"
)

// queryApprovalUser returns the user whose operator-owned approval governs this
// request. A human acts for themselves; a personally owned machine credential
// acts for its owner. Service principals have no owner and are refused.
func queryApprovalUser(ctx context.Context) (uint64, bool, error) {
	if id, ok := actorUserIDFromContext(ctx); ok && id != 0 {
		return id, true, nil
	}
	if machine, ok := machinePrincipalFromContext(ctx); ok && machine.PersonalOwnerID != 0 {
		return machine.PersonalOwnerID, true, nil
	}
	return 0, false, service.ErrQueryNotAllowed
}
