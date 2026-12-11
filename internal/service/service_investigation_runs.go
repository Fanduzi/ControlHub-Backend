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

// InvestigationRunRepository stores immutable run evidence. Owner-scoped reads
// hide foreign runs; visible reads return caller-owned or explicitly shared runs.
type InvestigationRunRepository interface {
	InsertInvestigationRun(context.Context, uint64, model.SavedInvestigationRun, time.Time) (model.SavedInvestigationRun, error)
	ListInvestigationRuns(context.Context, uint64, int) ([]model.SavedInvestigationRun, error)
	GetInvestigationRun(context.Context, uint64, uint64) (model.SavedInvestigationRun, error)
}

// VisibleInvestigationRunRepository extends InvestigationRunRepository with
// team-shared reads while preserving 404 isolation for foreign personal runs.
type VisibleInvestigationRunRepository interface {
	ListVisibleInvestigationRuns(context.Context, uint64, string, int) ([]model.SavedInvestigationRun, error)
	GetVisibleInvestigationRun(context.Context, uint64, uint64) (model.SavedInvestigationRun, error)
}

// MachineInvestigationRunRepository extends InvestigationRunRepository so
// personal-token draft writes retain the human owner on service_investigation_runs
// while attributing audit_events to actor_machine_principal_id (actor_user_id = NULL).
type MachineInvestigationRunRepository interface {
	InsertPersonalMachineInvestigationRun(ctx context.Context, owner, machinePrincipalID uint64, run model.SavedInvestigationRun, now time.Time) (model.SavedInvestigationRun, error)
}

// ExecutionEvidenceReader proves the caller can already read one execution.
type ExecutionEvidenceReader interface {
	ReadPGLockEvidence(context.Context, model.QueryExecutionIdentity, uint64) (model.PGLockEvidence, error)
}

// OwnedExecutionSummaryReader resolves non-sensitive execution metadata across
// all non-production workbook engines owned by the caller (interactive or personal AI).
type OwnedExecutionSummaryReader interface {
	ReadOwnedExecutionSummary(context.Context, uint64, uint64) (model.InvestigationExecutionSummary, error)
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
	visibility := req.Visibility
	if visibility == "" {
		visibility = model.InvestigationVisibilityPersonal
	}
	return s.persistInvestigation(ctx, owner, 0, visibility, evidence, execution, nil, req.Conclusion)
}

// SavePersonalInvestigation saves a personal-only investigation draft on behalf
// of a personally owned machine credential. Explicit visibility="personal" is
// mandatory, the owner's personal budget is enforced fail-closed, and the audit
// row attributes actor_machine_principal_id = identity.ID while owner_user_id
// remains identity.PersonalOwnerID.
func (s *DeploymentService) SavePersonalInvestigation(ctx context.Context, identity model.MachinePrincipalIdentity, serviceID uint64, req model.SaveInvestigationRequest) (model.SavedInvestigationRun, error) {
	if identity.ID == 0 || identity.PersonalOwnerID == 0 {
		return model.SavedInvestigationRun{}, ErrMachineScopeDenied
	}
	if req.Visibility != model.InvestigationVisibilityPersonal {
		return model.SavedInvestigationRun{}, ErrMachineScopeDenied
	}
	if serviceID == 0 || s.runs == nil || req.Validate() != nil {
		return model.SavedInvestigationRun{}, ErrValidationFailed
	}
	if _, ok := s.runs.(MachineInvestigationRunRepository); !ok {
		return model.SavedInvestigationRun{}, ErrQueryBackendFailure
	}
	var saved model.SavedInvestigationRun
	err := s.ChargePersonalCall(ctx, identity.PersonalOwnerID, func(ctx context.Context) error {
		evidence, err := s.reviewedEvidence(ctx, serviceID, req)
		if err != nil {
			return err
		}
		execution, err := s.investigationExecution(ctx, identity.PersonalOwnerID, req.ExecutionID, evidence.Dependencies)
		if err != nil {
			return err
		}
		saved, err = s.persistInvestigation(ctx, identity.PersonalOwnerID, identity.ID, model.InvestigationVisibilityPersonal, evidence, execution, nil, req.Conclusion)
		return err
	})
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	return saved, nil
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

// RerunInvestigation samples the same anchored deployment again for an owner-scoped
// run and stores the new evidence as its own run, leaving the earlier run intact.
func (s *DeploymentService) RerunInvestigation(ctx context.Context, owner, runID uint64, conclusion, visibility string) (model.SavedInvestigationRun, error) {
	return s.rerunInvestigationWithVisibility(ctx, owner, runID, conclusion, visibility, false)
}

// RerunVisibleInvestigation samples the same anchored deployment again for a
// caller-owned or team-shared run. When a teammate reruns a shared run, the new
// run belongs to the teammate and never inherits the prior owner's private executionId.
func (s *DeploymentService) RerunVisibleInvestigation(ctx context.Context, caller, runID uint64, conclusion, visibility string) (model.SavedInvestigationRun, error) {
	return s.rerunInvestigationWithVisibility(ctx, caller, runID, conclusion, visibility, true)
}

func (s *DeploymentService) rerunInvestigationWithVisibility(ctx context.Context, caller, runID uint64, conclusion, visibility string, allowShared bool) (model.SavedInvestigationRun, error) {
	if caller == 0 || runID == 0 || s.runs == nil || len(strings.TrimSpace(conclusion)) > 2000 {
		return model.SavedInvestigationRun{}, ErrValidationFailed
	}
	if visibility != "" && !model.ValidInvestigationVisibility(visibility) {
		return model.SavedInvestigationRun{}, ErrValidationFailed
	}
	var (
		previous model.SavedInvestigationRun
		err      error
	)
	if allowShared {
		if visibleRepo, ok := s.runs.(VisibleInvestigationRunRepository); ok {
			previous, err = visibleRepo.GetVisibleInvestigationRun(ctx, caller, runID)
		} else {
			previous, err = s.runs.GetInvestigationRun(ctx, caller, runID)
			previous.OwnedByCaller = true
		}
	} else {
		previous, err = s.runs.GetInvestigationRun(ctx, caller, runID)
		previous.OwnedByCaller = true
	}
	if errors.Is(err, sql.ErrNoRows) {
		return model.SavedInvestigationRun{}, ErrInvestigationRunNotFound
	}
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	if !s.investigationServiceInScope(ctx, previous.ServiceID) {
		return model.SavedInvestigationRun{}, ErrInvestigationRunNotFound
	}
	if previous.Evidence.Selected == nil {
		return model.SavedInvestigationRun{}, ErrInvestigationRunNotFound
	}
	evidence, err := s.investigateService(ctx, previous.ServiceID, previous.Evidence.Selected.EventID, previous.Evidence.Selected)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	var execution *model.InvestigationExecution
	if previous.OwnedByCaller && previous.Execution != nil && previous.Execution.ExecutionID != "" {
		execution, err = s.investigationExecution(ctx, caller, previous.Execution.ExecutionID, evidence.Dependencies)
		if err != nil {
			return model.SavedInvestigationRun{}, err
		}
	}
	if strings.TrimSpace(conclusion) == "" {
		conclusion = previous.Conclusion
	}
	targetVisibility := visibility
	if targetVisibility == "" {
		targetVisibility = previous.Visibility
		if targetVisibility == "" {
			targetVisibility = model.InvestigationVisibilityPersonal
		}
	}
	return s.persistInvestigation(ctx, caller, 0, targetVisibility, evidence, execution, &previous.ID, conclusion)
}

func (s *DeploymentService) investigationServiceInScope(ctx context.Context, serviceID uint64) bool {
	scope, ok := model.AccessScopeFromContext(ctx)
	if !ok || scope.Unrestricted {
		return true
	}
	if s.topology == nil || s.topology.repo == nil {
		return false
	}
	res, err := s.topology.repo.GetResourceContext(ctx, serviceID)
	if err != nil || res == nil {
		return false
	}
	return scope.Allows(res.EnvironmentID, res.OwnerID)
}

// filterInvestigationRunsEvidenceForScope re-filters persisted dependency and
// execution-target references against the reader's live AccessScope so a scoped
// operator reading a shared (or previously saved) investigation run never sees
// out-of-scope dependency names, IDs, or target metadata.
func (s *DeploymentService) filterInvestigationRunsEvidenceForScope(ctx context.Context, runs []model.SavedInvestigationRun) error {
	scope, ok := model.AccessScopeFromContext(ctx)
	if !ok || scope.Unrestricted || len(runs) == 0 {
		return nil
	}
	seen := make(map[uint64]struct{})
	ids := make([]uint64, 0)
	hasAnyRef := false
	for i := range runs {
		if len(runs[i].Evidence.Dependencies) > 0 {
			hasAnyRef = true
		}
		for _, dep := range runs[i].Evidence.Dependencies {
			if dep.ResourceID == 0 {
				continue
			}
			if _, dup := seen[dep.ResourceID]; !dup {
				seen[dep.ResourceID] = struct{}{}
				ids = append(ids, dep.ResourceID)
			}
		}
		if runs[i].Execution != nil && runs[i].Execution.Summary != nil {
			hasAnyRef = true
			if tid := runs[i].Execution.Summary.TargetID; tid != 0 {
				if _, dup := seen[tid]; !dup {
					seen[tid] = struct{}{}
					ids = append(ids, tid)
				}
			}
		}
	}
	if !hasAnyRef {
		return nil
	}
	if s.topology == nil || s.topology.repo == nil {
		for i := range runs {
			runs[i].Evidence.Dependencies = []model.InvestigationDependency{}
			if runs[i].Execution != nil && runs[i].Execution.Summary != nil {
				execCopy := *runs[i].Execution
				execCopy.Summary = nil
				runs[i].Execution = &execCopy
			}
		}
		return nil
	}
	var visible map[uint64]*model.Resource
	if len(ids) > 0 {
		var err error
		visible, err = s.topology.repo.GetResourcesByIDsContext(ctx, ids)
		if err != nil {
			return err
		}
	}
	inScope := func(id uint64) bool {
		if id == 0 {
			return false
		}
		res, found := visible[id]
		return found && res != nil && scope.Allows(res.EnvironmentID, res.OwnerID)
	}
	for i := range runs {
		deps := make([]model.InvestigationDependency, 0, len(runs[i].Evidence.Dependencies))
		for _, dep := range runs[i].Evidence.Dependencies {
			if inScope(dep.ResourceID) {
				deps = append(deps, dep)
			}
		}
		runs[i].Evidence.Dependencies = deps
		if runs[i].Execution != nil && runs[i].Execution.Summary != nil && !inScope(runs[i].Execution.Summary.TargetID) {
			execCopy := *runs[i].Execution
			execCopy.Summary = nil
			runs[i].Execution = &execCopy
		}
	}
	return nil
}

func (s *DeploymentService) ListInvestigations(ctx context.Context, owner uint64) ([]model.SavedInvestigationRun, error) {
	if owner == 0 || s.runs == nil {
		return nil, ErrValidationFailed
	}
	runs, err := s.runs.ListInvestigationRuns(ctx, owner, investigationRunListLimit)
	if err != nil {
		return nil, err
	}
	filtered := runs[:0]
	for i := range runs {
		if !s.investigationServiceInScope(ctx, runs[i].ServiceID) {
			continue
		}
		runs[i].Execution = nil
		if runs[i].Visibility == "" {
			runs[i].Visibility = model.InvestigationVisibilityPersonal
		}
		runs[i].OwnedByCaller = true
		filtered = append(filtered, runs[i])
	}
	if err := s.filterInvestigationRunsEvidenceForScope(ctx, filtered); err != nil {
		return nil, err
	}
	return filtered, nil
}

func (s *DeploymentService) ListVisibleInvestigations(ctx context.Context, caller uint64, scope string) ([]model.SavedInvestigationRun, error) {
	if caller == 0 || s.runs == nil {
		return nil, ErrValidationFailed
	}
	if scope == "" {
		scope = model.InvestigationScopeAll
	}
	if !model.ValidInvestigationScope(scope) {
		return nil, ErrValidationFailed
	}
	var (
		runs []model.SavedInvestigationRun
		err  error
	)
	if visibleRepo, ok := s.runs.(VisibleInvestigationRunRepository); ok {
		runs, err = visibleRepo.ListVisibleInvestigationRuns(ctx, caller, scope, investigationRunListLimit)
	} else if scope == model.InvestigationScopeShared {
		runs = []model.SavedInvestigationRun{}
	} else {
		runs, err = s.runs.ListInvestigationRuns(ctx, caller, investigationRunListLimit)
		for i := range runs {
			runs[i].OwnedByCaller = true
		}
	}
	if err != nil {
		return nil, err
	}
	filtered := runs[:0]
	for i := range runs {
		if !s.investigationServiceInScope(ctx, runs[i].ServiceID) {
			continue
		}
		if runs[i].Visibility == "" {
			runs[i].Visibility = model.InvestigationVisibilityPersonal
		}
		if runs[i].Execution != nil && !runs[i].OwnedByCaller {
			runs[i].Execution = &model.InvestigationExecution{
				OwnerOnlyRedacted: true,
			}
		} else {
			runs[i].Execution = nil
		}
		filtered = append(filtered, runs[i])
	}
	if err := s.filterInvestigationRunsEvidenceForScope(ctx, filtered); err != nil {
		return nil, err
	}
	return filtered, nil
}

func (s *DeploymentService) GetInvestigation(ctx context.Context, owner, runID uint64) (model.SavedInvestigationRun, error) {
	if owner == 0 || runID == 0 || s.runs == nil {
		return model.SavedInvestigationRun{}, ErrValidationFailed
	}
	run, err := s.runs.GetInvestigationRun(ctx, owner, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.SavedInvestigationRun{}, ErrInvestigationRunNotFound
	}
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	if !s.investigationServiceInScope(ctx, run.ServiceID) {
		return model.SavedInvestigationRun{}, ErrInvestigationRunNotFound
	}
	if run.Visibility == "" {
		run.Visibility = model.InvestigationVisibilityPersonal
	}
	run.OwnedByCaller = true
	single := []model.SavedInvestigationRun{run}
	if err := s.filterInvestigationRunsEvidenceForScope(ctx, single); err != nil {
		return model.SavedInvestigationRun{}, err
	}
	run = single[0]
	if run.Execution != nil {
		freshExec, accessErr := s.investigationExecution(ctx, owner, run.Execution.ExecutionID, run.Evidence.Dependencies)
		if accessErr != nil {
			run.Execution = nil
		} else if freshExec == nil || freshExec.LockEvidence == nil {
			run.Execution.LockEvidence = nil
		}
	}
	return run, nil
}

// GetVisibleInvestigation reads a run owned by caller or marked shared.
// For non-owner viewers of a shared run, private executionId and lockEvidence
// are stripped while non-sensitive execution summary metadata stays visible
// (subject to the reader's live AccessScope on the referenced target).
func (s *DeploymentService) GetVisibleInvestigation(ctx context.Context, caller, runID uint64) (model.SavedInvestigationRun, error) {
	if caller == 0 || runID == 0 || s.runs == nil {
		return model.SavedInvestigationRun{}, ErrValidationFailed
	}
	var (
		run model.SavedInvestigationRun
		err error
	)
	if visibleRepo, ok := s.runs.(VisibleInvestigationRunRepository); ok {
		run, err = visibleRepo.GetVisibleInvestigationRun(ctx, caller, runID)
	} else {
		run, err = s.runs.GetInvestigationRun(ctx, caller, runID)
		run.OwnedByCaller = true
	}
	if errors.Is(err, sql.ErrNoRows) {
		return model.SavedInvestigationRun{}, ErrInvestigationRunNotFound
	}
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	if !s.investigationServiceInScope(ctx, run.ServiceID) {
		return model.SavedInvestigationRun{}, ErrInvestigationRunNotFound
	}
	if run.Visibility == "" {
		run.Visibility = model.InvestigationVisibilityPersonal
	}
	single := []model.SavedInvestigationRun{run}
	if err := s.filterInvestigationRunsEvidenceForScope(ctx, single); err != nil {
		return model.SavedInvestigationRun{}, err
	}
	run = single[0]
	if run.Execution != nil {
		if run.OwnedByCaller {
			freshExec, accessErr := s.investigationExecution(ctx, caller, run.Execution.ExecutionID, run.Evidence.Dependencies)
			if accessErr != nil {
				run.Execution = nil
			} else if freshExec == nil || freshExec.LockEvidence == nil {
				run.Execution.LockEvidence = nil
			}
		} else {
			run.Execution = &model.InvestigationExecution{
				Summary:           run.Execution.Summary,
				OwnerOnlyRedacted: true,
			}
		}
	}
	return run, nil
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
	if summaryReader, ok := s.executions.(OwnedExecutionSummaryReader); ok {
		summary, err := summaryReader.ReadOwnedExecutionSummary(readCtx, owner, id)
		if err != nil || !slices.ContainsFunc(dependencies, func(dep model.InvestigationDependency) bool {
			return dep.ResourceID == summary.TargetID
		}) {
			return nil, fmt.Errorf("%w: referenced execution evidence is unavailable", ErrValidationFailed)
		}
		var lockEvidence *model.PGLockEvidence
		if strings.EqualFold(strings.TrimSpace(summary.Engine), "postgresql") {
			if pgEv, pgErr := s.executions.ReadPGLockEvidence(readCtx, model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: owner}, id); pgErr == nil {
				lockEvidence = &pgEv
			}
		}
		return &model.InvestigationExecution{ExecutionID: raw, Summary: &summary, LockEvidence: lockEvidence}, nil
	}
	evidence, err := s.executions.ReadPGLockEvidence(readCtx, model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: owner}, id)
	if err != nil || !slices.ContainsFunc(dependencies, func(dep model.InvestigationDependency) bool {
		return dep.ResourceID == evidence.TargetID
	}) {
		return nil, fmt.Errorf("%w: referenced execution evidence is unavailable", ErrValidationFailed)
	}
	return &model.InvestigationExecution{ExecutionID: raw, LockEvidence: &evidence}, nil
}

func (s *DeploymentService) persistInvestigation(ctx context.Context, owner, machinePrincipalID uint64, visibility string, evidence model.ServiceInvestigation, execution *model.InvestigationExecution, parent *uint64, conclusion string) (model.SavedInvestigationRun, error) {
	if visibility == "" {
		visibility = model.InvestigationVisibilityPersonal
	}
	run := model.SavedInvestigationRun{
		ServiceID: evidence.Service.ServiceID, EnvironmentID: evidence.EnvironmentID,
		Visibility: visibility, OwnedByCaller: true,
		ParentRunID: parent, Conclusion: strings.TrimSpace(conclusion),
		Evidence: evidence, Execution: execution,
	}
	run.Evidence.Deployments = []model.DeploymentReceipt{*evidence.Selected}
	run.Evidence.DeploymentTruncated = false
	// The capture token is short-lived review state, never part of the record.
	run.Evidence.CaptureToken = ""
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	if machinePrincipalID != 0 {
		machineRepo, ok := s.runs.(MachineInvestigationRunRepository)
		if !ok {
			return model.SavedInvestigationRun{}, ErrQueryBackendFailure
		}
		saved, err := machineRepo.InsertPersonalMachineInvestigationRun(ctx, owner, machinePrincipalID, run, now)
		if err != nil {
			if errors.Is(err, ErrResourceNotFound) || errors.Is(err, ErrValidationFailed) || errors.Is(err, ErrMachineScopeDenied) {
				return model.SavedInvestigationRun{}, err
			}
			return model.SavedInvestigationRun{}, ErrQueryBackendFailure
		}
		return saved, nil
	}
	return s.runs.InsertInvestigationRun(ctx, owner, run, now)
}
