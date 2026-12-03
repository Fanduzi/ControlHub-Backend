package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	investigationConclusionLimit = 2000
	investigationRunListLimit    = 20
)

// ErrInvestigationRunNotFound hides whether a run exists for somebody else.
var ErrInvestigationRunNotFound = fmt.Errorf("%w: investigation run not found", ErrResourceNotFound)

// InvestigationRunRepository stores immutable run evidence. Reads are always
// owner-scoped, so a foreign run ID is indistinguishable from a missing one.
type InvestigationRunRepository interface {
	InsertInvestigationRun(context.Context, uint64, model.SavedInvestigationRun, []byte, time.Time) (model.SavedInvestigationRun, error)
	ListInvestigationRuns(context.Context, uint64, int) ([]model.SavedInvestigationRun, error)
	GetInvestigationRun(context.Context, uint64, uint64) (model.SavedInvestigationRun, error)
}

// ExecutionEvidenceReader proves the caller can already read one execution.
type ExecutionEvidenceReader interface {
	ReadPGLockEvidence(context.Context, model.QueryExecutionIdentity, uint64) (model.PGLockEvidence, error)
}

func (s *DeploymentService) WithInvestigationRuns(runs InvestigationRunRepository) *DeploymentService {
	s.runs = runs
	return s
}

func (s *DeploymentService) WithExecutionEvidence(executions ExecutionEvidenceReader) *DeploymentService {
	s.executions = executions
	return s
}

func (s *DeploymentService) SaveInvestigation(ctx context.Context, owner, serviceID uint64, req model.SaveInvestigationRequest) (model.SavedInvestigationRun, error) {
	if owner == 0 || serviceID == 0 || s.runs == nil || req.Validate() != nil {
		return model.SavedInvestigationRun{}, ErrValidationFailed
	}
	execution, err := s.investigationExecution(ctx, owner, req.ExecutionID)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	evidence, err := s.InvestigateService(ctx, serviceID, req.Deployment)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	if evidence.Selected == nil {
		return model.SavedInvestigationRun{}, fmt.Errorf("%w: the deployment must be selected before saving", ErrValidationFailed)
	}
	return s.persistInvestigation(ctx, owner, evidence, execution, nil, req.Conclusion)
}

// RerunInvestigation samples the same anchored deployment again and stores the
// new evidence as its own run, leaving the earlier run and its conclusion intact.
func (s *DeploymentService) RerunInvestigation(ctx context.Context, owner, runID uint64, conclusion string) (model.SavedInvestigationRun, error) {
	if owner == 0 || runID == 0 || s.runs == nil {
		return model.SavedInvestigationRun{}, ErrValidationFailed
	}
	previous, err := s.runs.GetInvestigationRun(ctx, owner, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.SavedInvestigationRun{}, ErrInvestigationRunNotFound
	}
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	if previous.Evidence.Selected == nil {
		return model.SavedInvestigationRun{}, ErrInvestigationRunNotFound
	}
	var executionID string
	if previous.Execution != nil {
		executionID = strconv.FormatUint(previous.Execution.ExecutionID, 10)
	}
	execution, err := s.investigationExecution(ctx, owner, executionID)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	evidence, err := s.InvestigateService(ctx, previous.ServiceID, previous.Evidence.Selected.EventID)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	if strings.TrimSpace(conclusion) == "" {
		conclusion = previous.Conclusion
	}
	return s.persistInvestigation(ctx, owner, evidence, execution, &previous.ID, conclusion)
}

func (s *DeploymentService) ListInvestigations(ctx context.Context, owner uint64) ([]model.SavedInvestigationRun, error) {
	if owner == 0 || s.runs == nil {
		return nil, ErrValidationFailed
	}
	return s.runs.ListInvestigationRuns(ctx, owner, investigationRunListLimit)
}

func (s *DeploymentService) GetInvestigation(ctx context.Context, owner, runID uint64) (model.SavedInvestigationRun, error) {
	if owner == 0 || runID == 0 || s.runs == nil {
		return model.SavedInvestigationRun{}, ErrValidationFailed
	}
	run, err := s.runs.GetInvestigationRun(ctx, owner, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.SavedInvestigationRun{}, ErrInvestigationRunNotFound
	}
	return run, err
}

// investigationExecution resolves an optional owned execution reference. Every
// unreadable or foreign reference is refused the same way, so the response
// cannot confirm that another operator's execution exists.
func (s *DeploymentService) investigationExecution(ctx context.Context, owner uint64, raw string) (*model.InvestigationExecution, error) {
	if raw == "" {
		return nil, nil
	}
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != raw {
		return nil, fmt.Errorf("%w: execution evidence must be a decimal execution ID", ErrValidationFailed)
	}
	if s.executions == nil {
		return nil, fmt.Errorf("%w: referenced execution evidence is unavailable", ErrValidationFailed)
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	evidence, err := s.executions.ReadPGLockEvidence(readCtx, model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: owner}, id)
	if err != nil {
		return nil, fmt.Errorf("%w: referenced execution evidence is unavailable", ErrValidationFailed)
	}
	return &model.InvestigationExecution{ExecutionID: id, LockEvidence: &evidence}, nil
}

func (s *DeploymentService) persistInvestigation(ctx context.Context, owner uint64, evidence model.ServiceInvestigation, execution *model.InvestigationExecution, parent *uint64, conclusion string) (model.SavedInvestigationRun, error) {
	run := model.SavedInvestigationRun{
		ServiceID: evidence.Service.ServiceID, EnvironmentID: evidence.EnvironmentID,
		ParentRunID: parent, Conclusion: strings.TrimSpace(conclusion),
		Evidence: evidence, Execution: execution,
	}
	encoded, err := json.Marshal(evidence)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	return s.runs.InsertInvestigationRun(ctx, owner, run, encoded, now)
}
