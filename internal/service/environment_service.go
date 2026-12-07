// Package service provides thin service for environment dictionary listing.
package service

import (
	"context"

	"github.com/fan/controlhub/internal/model"
)

type EnvironmentRepository interface {
	ListEnvironments() ([]model.Environment, error)
}

type EnvironmentService struct {
	repo EnvironmentRepository
}

func NewEnvironmentService(repo EnvironmentRepository) *EnvironmentService {
	return &EnvironmentService{repo: repo}
}

func (s *EnvironmentService) List() ([]model.Environment, error) {
	return s.ListContext(context.Background())
}

func (s *EnvironmentService) ListContext(ctx context.Context) ([]model.Environment, error) {
	if r, ok := s.repo.(interface {
		ListEnvironmentsContext(context.Context) ([]model.Environment, error)
	}); ok {
		return r.ListEnvironmentsContext(ctx)
	}
	return s.repo.ListEnvironments()
}
