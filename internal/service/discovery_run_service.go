package service

import (
	"context"
	"fmt"

	"github.com/fan/controlhub/internal/model"
)

// DiscoveryRunRepository defines scoped read access to confirmed discovery runs.
type DiscoveryRunRepository interface {
	ListDiscoveryRuns(ctx context.Context, q model.DiscoveryRunListQuery) (model.DiscoveryRunListResponse, error)
}

// DiscoveryRunService serves read-only discovery run audit projections.
type DiscoveryRunService struct {
	repo DiscoveryRunRepository
}

// NewDiscoveryRunService constructs a DiscoveryRunService.
func NewDiscoveryRunService(repo DiscoveryRunRepository) *DiscoveryRunService {
	return &DiscoveryRunService{repo: repo}
}

// List validates pagination and filter parameters and returns scoped discovery runs.
func (s *DiscoveryRunService) List(ctx context.Context, q model.DiscoveryRunListQuery) (model.DiscoveryRunListResponse, error) {
	if q.Page <= 0 {
		q.Page = model.DefaultPage
	}
	if q.Page > model.MaxPage {
		return model.DiscoveryRunListResponse{}, fmt.Errorf("%w: page exceeds maximum supported value", ErrValidationFailed)
	}
	if q.PageSize <= 0 {
		q.PageSize = model.DefaultDiscoveryRunsPageSize
	}
	if q.PageSize > model.MaxDiscoveryRunsPageSize {
		q.PageSize = model.MaxDiscoveryRunsPageSize
	}
	src, err := model.ValidateDiscoveryRunSource(q.Source)
	if err != nil {
		return model.DiscoveryRunListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	q.Source = src
	st, err := model.ValidateDiscoveryRunStatus(q.Status)
	if err != nil {
		return model.DiscoveryRunListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	q.Status = st
	if err := validateOptionalPositiveID("environmentId", q.EnvironmentID); err != nil {
		return model.DiscoveryRunListResponse{}, err
	}
	resp, err := s.repo.ListDiscoveryRuns(ctx, q)
	if err != nil {
		return model.DiscoveryRunListResponse{}, err
	}
	if resp.Items == nil {
		resp.Items = []model.DiscoveryRun{}
	}
	return resp, nil
}
