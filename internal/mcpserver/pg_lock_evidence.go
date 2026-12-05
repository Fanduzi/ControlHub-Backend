package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/fan/controlhub/internal/model"
)

type pgLockEvidenceInput struct {
	ExecutionID string `json:"executionId"`
}

func (c *client) getPGLockEvidence(ctx context.Context, in pgLockEvidenceInput) (any, error) {
	id, err := strconv.ParseUint(in.ExecutionID, 10, 64)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != in.ExecutionID {
		return nil, errors.New("executionId must be an exact positive decimal ID")
	}
	var evidence model.PGLockEvidence
	if err := c.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          "/me/query-executions/" + in.ExecutionID + "/lock-evidence",
		out:           &evidence,
		strict:        true,
		requiredScope: model.MachineScopeGovernedSelect,
	}); err != nil {
		return nil, err
	}
	validWait := evidence.Status == model.PGLockWaitObserved && evidence.Wait != nil && !evidence.Wait.ObservedAt.IsZero()
	noWait := evidence.Status == model.PGLockNotObserved && evidence.Wait == nil
	if evidence.ExecutionID != in.ExecutionID || evidence.TargetID == 0 || evidence.RecordedAt.IsZero() || !(validWait || noWait) {
		return nil, errors.New("invalid PostgreSQL lock evidence response")
	}
	return evidence, nil
}
