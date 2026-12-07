// Package service provides thin service for role dictionary listing.
package service

import (
	"context"

	"github.com/fan/controlhub/internal/model"
)

type RoleRepository interface {
	ListRoles() ([]model.Role, error)
}

type RoleService struct {
	repo RoleRepository
}

func NewRoleService(repo RoleRepository) *RoleService {
	return &RoleService{repo: repo}
}

func (s *RoleService) List() ([]model.Role, error) {
	return s.ListContext(context.Background())
}

func (s *RoleService) ListContext(ctx context.Context) ([]model.Role, error) {
	if r, ok := s.repo.(interface {
		ListRolesContext(context.Context) ([]model.Role, error)
	}); ok {
		return r.ListRolesContext(ctx)
	}
	return s.repo.ListRoles()
}
