package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	investigationRunListLimit = 20
)

// ErrInvestigationRunNotFound hides whether a run exists for somebody else.
var ErrInvestigationRunNotFound = fmt.Errorf("%w: investigation run not found", ErrResourceNotFound)

// InvestigationRunRepository stores immutable run evidence. Reads are always
// owner-scoped, so a foreign run ID is indistinguishable from a missing one.
type InvestigationRunRepository interface {
	InsertInvestigationRun(context.Context, uint64, model.SavedInvestigationRun, time.Time) (model.SavedInvestigationRun, error)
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
	evidence, err := s.reviewedEvidence(ctx, serviceID, req)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	execution, err := s.investigationExecution(ctx, owner, req.ExecutionID, evidence.Dependencies)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	return s.persistInvestigation(ctx, owner, evidence, execution, nil, req.Conclusion)
}

// reviewedEvidence is the evidence the operator saw. The signed capture proves
// it was issued by this service for this service CI; nothing is re-read here.
func (s *DeploymentService) reviewedEvidence(ctx context.Context, serviceID uint64, req model.SaveInvestigationRequest) (model.ServiceInvestigation, error) {
	if len(s.captureKey) == 0 {
		return model.ServiceInvestigation{}, fmt.Errorf("%w: investigation capture is not configured", ErrValidationFailed)
	}
	evidence := *req.Evidence
	now := s.clock.Now().UTC()
	if evidence.Service.ServiceID != serviceID || evidence.Selected == nil || evidence.Selected.ServiceID != serviceID {
		return model.ServiceInvestigation{}, ErrResourceNotFound
	}
	if err := s.verifyCapture(req.CaptureToken, serviceID, evidence, now); err != nil {
		return model.ServiceInvestigation{}, fmt.Errorf("%w: %s", ErrValidationFailed, err)
	}
	evidence.CaptureToken = ""
	return evidence, nil
}

// RerunInvestigation samples the same anchored deployment again and stores the
// new evidence as its own run, leaving the earlier run and its conclusion intact.
func (s *DeploymentService) RerunInvestigation(ctx context.Context, owner, runID uint64, conclusion string) (model.SavedInvestigationRun, error) {
	if owner == 0 || runID == 0 || s.runs == nil || len(strings.TrimSpace(conclusion)) > 2000 {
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
	evidence, err := s.investigateService(ctx, previous.ServiceID, previous.Evidence.Selected.EventID, previous.Evidence.Selected)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	var executionID string
	if previous.Execution != nil {
		executionID = previous.Execution.ExecutionID
	}
	execution, err := s.investigationExecution(ctx, owner, executionID, evidence.Dependencies)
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
	runs, err := s.runs.ListInvestigationRuns(ctx, owner, investigationRunListLimit)
	for i := range runs {
		runs[i].Execution = nil
	}
	return runs, err
}

func (s *DeploymentService) GetInvestigation(ctx context.Context, owner, runID uint64) (model.SavedInvestigationRun, error) {
	if owner == 0 || runID == 0 || s.runs == nil {
		return model.SavedInvestigationRun{}, ErrValidationFailed
	}
	run, err := s.runs.GetInvestigationRun(ctx, owner, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.SavedInvestigationRun{}, ErrInvestigationRunNotFound
	}
	if err == nil && run.Execution != nil {
		if _, accessErr := s.investigationExecution(ctx, owner, run.Execution.ExecutionID, run.Evidence.Dependencies); accessErr != nil {
			run.Execution = nil
		}
	}
	return run, err
}

// investigationExecution resolves an optional owned execution reference. Every
// unreadable or foreign reference is refused the same way, so the response
// cannot confirm that another operator's execution exists.
func (s *DeploymentService) investigationExecution(ctx context.Context, owner uint64, raw string, dependencies []model.InvestigationDependency) (*model.InvestigationExecution, error) {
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
	if err != nil || !slices.ContainsFunc(dependencies, func(dep model.InvestigationDependency) bool {
		return dep.ResourceID == evidence.TargetID
	}) {
		return nil, fmt.Errorf("%w: referenced execution evidence is unavailable", ErrValidationFailed)
	}
	return &model.InvestigationExecution{ExecutionID: raw, LockEvidence: &evidence}, nil
}

func (s *DeploymentService) persistInvestigation(ctx context.Context, owner uint64, evidence model.ServiceInvestigation, execution *model.InvestigationExecution, parent *uint64, conclusion string) (model.SavedInvestigationRun, error) {
	run := model.SavedInvestigationRun{
		ServiceID: evidence.Service.ServiceID, EnvironmentID: evidence.EnvironmentID,
		ParentRunID: parent, Conclusion: strings.TrimSpace(conclusion),
		Evidence: evidence, Execution: execution,
	}
	run.Evidence.Deployments = []model.DeploymentReceipt{*evidence.Selected}
	run.Evidence.DeploymentTruncated = false
	// The capture token is short-lived review state, never part of the record.
	run.Evidence.CaptureToken = ""
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	return s.runs.InsertInvestigationRun(ctx, owner, run, now)
}
