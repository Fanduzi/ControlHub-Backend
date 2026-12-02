package service

import (
	"context"
	"fmt"

	"github.com/fan/controlhub/internal/model"
)

type GitServiceCatalogRepository interface {
	SyncGitServiceCatalog(context.Context, uint64, model.GitServiceScan) (model.CollectorScanResult, error)
}

type GitServiceCatalogService struct {
	repo        GitServiceCatalogRepository
	collectorID uint64
}

func NewGitServiceCatalogService(repo GitServiceCatalogRepository, collectorID uint64) *GitServiceCatalogService {
	return &GitServiceCatalogService{repo: repo, collectorID: collectorID}
}

func (s *GitServiceCatalogService) Sync(ctx context.Context, principal model.MachinePrincipalIdentity, scan model.GitServiceScan) (model.CollectorScanResult, error) {
	if s.collectorID == 0 || principal.ID != s.collectorID || principal.PersonalOwnerID != 0 {
		return "", ErrMachineScopeDenied
	}
	if err := scan.Validate(); err != nil {
		return "", fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	return s.repo.SyncGitServiceCatalog(ctx, principal.ID, scan)
}
