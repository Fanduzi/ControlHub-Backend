package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/model"
)

type pgLockEvidenceInput struct {
	ExecutionID string `json:"executionId" jsonschema:"Exact decimal ID of your completed PostgreSQL execution"`
}

func (u *Upstream) getPGLockEvidence(ctx context.Context, _ *mcp.CallToolRequest, in pgLockEvidenceInput) (*mcp.CallToolResult, model.PGLockEvidence, error) {
	var evidence model.PGLockEvidence
	id, err := strconv.ParseUint(in.ExecutionID, 10, 64)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != in.ExecutionID {
		return nil, evidence, errors.New("executionId must be an exact positive decimal ID")
	}
	if err := u.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          "/me/query-executions/" + in.ExecutionID + "/lock-evidence",
		out:           &evidence,
		strict:        true,
		requiredScope: model.MachineScopeGovernedSelect,
	}); err != nil {
		return nil, model.PGLockEvidence{}, err
	}
	validWait := evidence.Status == model.PGLockWaitObserved && evidence.Wait != nil && !evidence.Wait.ObservedAt.IsZero()
	noWait := evidence.Status == model.PGLockNotObserved && evidence.Wait == nil
	if evidence.ExecutionID != in.ExecutionID || evidence.TargetID == 0 || evidence.RecordedAt.IsZero() || !(validWait || noWait) {
		return nil, model.PGLockEvidence{}, errors.New("invalid PostgreSQL lock evidence response")
	}
	return nil, evidence, nil
}
