// Package service provides thin service for owner dictionary listing.
package service

import (
	"context"

	"github.com/fan/controlhub/internal/model"
)

type OwnerRepository interface {
	ListOwners() ([]model.Owner, error)
}

type OwnerService struct {
	repo OwnerRepository
}

func NewOwnerService(repo OwnerRepository) *OwnerService {
	return &OwnerService{repo: repo}
}

func (s *OwnerService) List() ([]model.Owner, error) {
	return s.ListContext(context.Background())
}

func (s *OwnerService) ListContext(ctx context.Context) ([]model.Owner, error) {
	if r, ok := s.repo.(interface {
		ListOwnersContext(context.Context) ([]model.Owner, error)
	}); ok {
		return r.ListOwnersContext(ctx)
	}
	return s.repo.ListOwners()
}
