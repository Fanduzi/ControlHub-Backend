package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type stubArgonUserRepo struct {
	user *model.UserCredential
}

func (r *stubArgonUserRepo) FindByEmail(string) (*model.UserCredential, error) { return r.user, nil }
func (r *stubArgonUserRepo) FindByID(uint64) (*model.UserCredential, error)    { return r.user, nil }
func (r *stubArgonUserRepo) ChangeRole(uint64, string) error                   { return nil }
func (r *stubArgonUserRepo) SetActive(uint64, bool) error                      { return nil }
func (r *stubArgonUserRepo) UpdatePasswordHash(uint64, string) error           { return nil }
func (r *stubArgonUserRepo) UpgradePasswordHash(uint64, string, string) error  { return nil }
func (r *stubArgonUserRepo) CountLegacyHashUsers() (int64, error)              { return 0, nil }

func TestAuthService_Argon2idConcurrencySemaphoreLimitsBurst(t *testing.T) {
	t.Parallel()

	hash := HashPasswordArgon2id("correct-horse-battery-staple")
	repo := &stubArgonUserRepo{
		user: &model.UserCredential{
			ID:                   1,
			Email:                "alice@example.com",
			RoleName:             "admin",
			PasswordHash:         hash,
			IsActive:             true,
			AuthorizationVersion: 1,
		},
	}
	// Limit to 1 concurrent Argon2id verify with a very short 1ms wait so a
	// concurrent burst deterministically hits ErrLoginConcurrencyLimited.
	svc := NewAuthService(repo, "test-signing-secret").WithArgonConcurrency(1, 1*time.Millisecond)

	const burst = 6
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		limited   atomic.Int32
	)
	wg.Add(burst)
	for range burst {
		go func() {
			defer wg.Done()
			_, err := svc.LoginContext(context.Background(), "alice@example.com", "correct-horse-battery-staple")
			switch {
			case err == nil:
				succeeded.Add(1)
			case errors.Is(err, ErrLoginConcurrencyLimited):
				limited.Add(1)
			default:
				t.Errorf("unexpected login error: %v", err)
			}
		}()
	}
	wg.Wait()

	if succeeded.Load() < 1 {
		t.Fatalf("expected at least 1 login to succeed, got %d", succeeded.Load())
	}
	if limited.Load() < 1 {
		t.Fatalf("expected burst logins to hit ErrLoginConcurrencyLimited, succeeded=%d limited=%d", succeeded.Load(), limited.Load())
	}

	// After the burst finishes, slots are fully released and login succeeds cleanly.
	if _, err := svc.LoginContext(context.Background(), "alice@example.com", "correct-horse-battery-staple"); err != nil {
		t.Fatalf("post-burst login failed: %v", err)
	}
}

type stubOverviewResourceRepo struct {
	ResourceRepository
	calls atomic.Int32
	total atomic.Int32
}

func (r *stubOverviewResourceRepo) GetOverviewSummary(_ context.Context, _ *uint64) (*model.OverviewSummary, error) {
	r.calls.Add(1)
	return &model.OverviewSummary{
		Metrics:            model.OverviewMetrics{Total: int(r.total.Load())},
		AttentionResources: []model.Resource{},
		Environments:       []model.Environment{},
		Owners:             []model.Owner{},
	}, nil
}

func TestResourceService_OverviewSummaryEpochCacheInvalidatesImmediately(t *testing.T) {
	t.Parallel()

	repo := &stubOverviewResourceRepo{}
	repo.total.Store(12)
	var ver atomic.Uint64
	ver.Store(1)

	svc := NewResourceService(repo, nil).WithReadModelVersion(ver.Load)
	ctx := context.Background()

	// 10 repeated calls at version 1 execute repo.GetOverviewSummary only once.
	for i := 0; i < 10; i++ {
		sum, err := svc.GetOverviewSummary(ctx, nil)
		if err != nil {
			t.Fatalf("GetOverviewSummary #%d error = %v", i, err)
		}
		if sum.Metrics.Total != 12 {
			t.Fatalf("GetOverviewSummary #%d total = %d, want 12", i, sum.Metrics.Total)
		}
	}
	if got := repo.calls.Load(); got != 1 {
		t.Fatalf("repo.GetOverviewSummary calls = %d, want 1", got)
	}

	// Advance read-model version (write-through mutation) -> instant cache invalidation.
	repo.total.Store(13)
	ver.Store(2)

	sum, err := svc.GetOverviewSummary(ctx, nil)
	if err != nil {
		t.Fatalf("GetOverviewSummary after bump error = %v", err)
	}
	if sum.Metrics.Total != 13 {
		t.Fatalf("post-bump total = %d, want 13", sum.Metrics.Total)
	}
	if got := repo.calls.Load(); got != 2 {
		t.Fatalf("repo.GetOverviewSummary calls after bump = %d, want 2", got)
	}
}
