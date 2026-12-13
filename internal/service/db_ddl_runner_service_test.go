package service_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type fakeClock struct {
	now time.Time
}

func (c *fakeClock) Now() time.Time { return c.now }

type memDDLRunnerRepo struct {
	nextID  uint64
	runners map[uint64]model.DBDDLRunnerRecord
	inUse   map[uint64]bool
	nowFn   func() time.Time
}

func newMemDDLRunnerRepo(clock *fakeClock) *memDDLRunnerRepo {
	return &memDDLRunnerRepo{
		nextID:  1,
		runners: make(map[uint64]model.DBDDLRunnerRecord),
		inUse:   make(map[uint64]bool),
		nowFn:   clock.Now,
	}
}

func (r *memDDLRunnerRepo) ListRunners(ctx context.Context) ([]model.DBDDLRunner, error) {
	out := make([]model.DBDDLRunner, 0, len(r.runners))
	for _, rec := range r.runners {
		out = append(out, rec.DBDDLRunner)
	}
	return out, nil
}

func (r *memDDLRunnerRepo) GetRunnerByID(ctx context.Context, id uint64) (*model.DBDDLRunnerRecord, error) {
	rec, ok := r.runners[id]
	if !ok {
		return nil, service.ErrDBDDLRunnerNotFound
	}
	cp := rec
	return &cp, nil
}

func (r *memDDLRunnerRepo) VerifyRunnerScopeAndResources(ctx context.Context, scopeEnvID *uint64, resourceIDs []uint64) error {
	return nil
}

func (r *memDDLRunnerRepo) CreateRunnerWithAudit(ctx context.Context, actorUserID uint64, rec model.DBDDLRunnerRecord, now time.Time) (model.DBDDLRunner, error) {
	id := r.nextID
	r.nextID++
	rec.ID = id
	rec.Version = 1
	rec.CreatedByUserID = actorUserID
	rec.CreatedAt = now
	rec.UpdatedAt = now
	r.runners[id] = rec
	return rec.DBDDLRunner, nil
}

func (r *memDDLRunnerRepo) UpdateRunnerWithAudit(ctx context.Context, actorUserID, id uint64, in service.DBDDLRunnerUpdateInput) (model.DBDDLRunner, error) {
	rec, ok := r.runners[id]
	if !ok {
		return model.DBDDLRunner{}, service.ErrDBDDLRunnerNotFound
	}
	if in.ExpectedVersion != nil && rec.Version != *in.ExpectedVersion {
		return model.DBDDLRunner{}, service.ErrDBDDLRunnerConflict
	}
	rec.Status = in.Status
	rec.AllowedResourceIDs = append([]uint64(nil), in.AllowedResourceIDs...)
	rec.AllowedModes = append([]string(nil), in.AllowedModes...)
	rec.PinnedImageDigest = in.PinnedImageDigest
	rec.Version++
	rec.UpdatedByUserID = &actorUserID
	rec.UpdatedAt = in.Now
	r.runners[id] = rec
	return rec.DBDDLRunner, nil
}

func (r *memDDLRunnerRepo) RotateRunnerTokenWithAudit(ctx context.Context, actorUserID, id uint64, newTokenHash string, graceMinutes int, now time.Time) (model.DBDDLRunner, *time.Time, error) {
	rec, ok := r.runners[id]
	if !ok {
		return model.DBDDLRunner{}, nil, service.ErrDBDDLRunnerNotFound
	}
	if rec.Status == model.DDLRunnerStatusRevoked {
		return model.DBDDLRunner{}, nil, service.ErrDBDDLRunnerConflict
	}
	prev := rec.TokenHash
	exp := now.Add(time.Duration(graceMinutes) * time.Minute)
	rec.PreviousTokenHash = &prev
	rec.PreviousTokenExpiresAt = &exp
	rec.TokenHash = newTokenHash
	rec.Version++
	rec.UpdatedByUserID = &actorUserID
	rec.UpdatedAt = now
	r.runners[id] = rec
	return rec.DBDDLRunner, &exp, nil
}

func (r *memDDLRunnerRepo) DeleteRunnerWithAudit(ctx context.Context, actorUserID, id uint64) error {
	if _, ok := r.runners[id]; !ok {
		return service.ErrDBDDLRunnerNotFound
	}
	if r.inUse[id] {
		return service.ErrDBDDLRunnerInUse
	}
	delete(r.runners, id)
	return nil
}

func (r *memDDLRunnerRepo) AuthenticateRunnerTokenHash(ctx context.Context, tokenHash string) (*model.DBDDLRunnerRecord, error) {
	now := r.nowFn()
	for _, rec := range r.runners {
		if rec.Status == model.DDLRunnerStatusRevoked {
			continue
		}
		if rec.TokenHash == tokenHash {
			cp := rec
			return &cp, nil
		}
		if rec.PreviousTokenHash != nil && *rec.PreviousTokenHash == tokenHash && rec.PreviousTokenExpiresAt != nil && now.Before(*rec.PreviousTokenExpiresAt) {
			cp := rec
			return &cp, nil
		}
	}
	return nil, service.ErrDDLRunnerUnauthorized
}

func (r *memDDLRunnerRepo) RecordRunnerHeartbeat(ctx context.Context, runnerID uint64, toolVersionsJSON json.RawMessage) (model.DDLRunnerHeartbeatResponse, error) {
	rec, ok := r.runners[runnerID]
	if !ok {
		return model.DDLRunnerHeartbeatResponse{}, service.ErrDDLRunnerUnauthorized
	}
	now := r.nowFn()
	rec.LastHeartbeatAt = &now
	r.runners[runnerID] = rec
	return model.DDLRunnerHeartbeatResponse{
		RunnerID:        rec.ID,
		RunnerKey:       rec.RunnerKey,
		Status:          rec.Status,
		LastHeartbeatAt: now,
	}, nil
}

func (r *memDDLRunnerRepo) ClaimNextRunnerJob(ctx context.Context, runner model.DBDDLRunner, leaseTTL time.Duration) (*service.DDLRunnerClaimedRow, error) {
	return nil, nil
}

func (r *memDDLRunnerRepo) RenewRunnerLeaseAndPoll(ctx context.Context, runnerID, execID uint64, req model.DDLRunnerLeaseRequest, leaseTTL time.Duration) (model.DDLRunnerLeaseResponse, error) {
	return model.DDLRunnerLeaseResponse{}, nil
}

func (r *memDDLRunnerRepo) CompleteRunnerJobWithAudit(ctx context.Context, runnerID, execID uint64, req model.DDLRunnerCompleteRequest) (model.DDLRunnerCompleteResponse, error) {
	return model.DDLRunnerCompleteResponse{ExecutionID: execID, Status: req.Outcome}, nil
}

func TestDBDDLRunnerServiceLifecycleAuthRotationAndDigestPin(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	repo := newMemDDLRunnerRepo(clock)
	svc := service.NewDBDDLRunnerService(repo, nil, clock)
	ctx := context.Background()

	admin := service.AuthenticatedUser{
		ID:          1,
		Role:        "admin",
		AccessMode:  model.AccessModeGlobal,
		AccessScope: model.AccessScope{Unrestricted: true},
	}
	editor := service.AuthenticatedUser{
		ID:          2,
		Role:        "editor",
		AccessMode:  model.AccessModeGlobal,
		AccessScope: model.AccessScope{Unrestricted: true},
	}
	scopedAdmin := service.AuthenticatedUser{
		ID:         3,
		Role:       "admin",
		AccessMode: model.AccessModeScoped,
	}

	// Non-admin and scoped-admin must be denied.
	if _, err := svc.ListRunners(ctx, editor); !errors.Is(err, service.ErrQueryCredentialForbidden) {
		t.Fatalf("editor ListRunners err = %v, want ErrQueryCredentialForbidden", err)
	}
	if _, err := svc.ListRunners(ctx, scopedAdmin); !errors.Is(err, service.ErrQueryCredentialForbidden) {
		t.Fatalf("scopedAdmin ListRunners err = %v, want ErrQueryCredentialForbidden", err)
	}

	digest := "sha256:" + strings.Repeat("c", 64)
	created, err := svc.CreateRunner(ctx, admin, model.DBDDLRunnerCreateRequest{
		Name:               "prod-ghost-runner-1",
		AllowedResourceIDs: []uint64{101, 102},
		AllowedModes:       []string{model.DDLRunnerModeMySQLGhost, model.DDLRunnerModeBinlogVizFlashback},
		PinnedImageDigest:  digest,
	})
	if err != nil {
		t.Fatalf("CreateRunner failed: %v", err)
	}
	if !model.IsValidDDLRunnerToken(created.Token) {
		t.Fatalf("issued token %q is not valid chdr_<64-hex>", created.Token)
	}

	// Verify only SHA-256 hash is persisted, never plaintext token.
	stored := repo.runners[created.Runner.ID]
	sum := sha256.Sum256([]byte(created.Token))
	if stored.TokenHash != hex.EncodeToString(sum[:]) || stored.TokenHash == created.Token {
		t.Fatalf("expected SHA-256 token hash persisted, got %q", stored.TokenHash)
	}

	// Authenticate with matching digest succeeds; wrong or missing digest returns ErrDDLRunnerDigestMismatch.
	authed, err := svc.AuthenticateRunner(ctx, created.Token, digest)
	if err != nil || authed.ID != created.Runner.ID {
		t.Fatalf("AuthenticateRunner(valid) = %+v, err=%v", authed, err)
	}
	if _, err := svc.AuthenticateRunner(ctx, created.Token, "sha256:"+strings.Repeat("d", 64)); !errors.Is(err, service.ErrDDLRunnerDigestMismatch) {
		t.Fatalf("AuthenticateRunner(wrong digest) err = %v, want ErrDDLRunnerDigestMismatch", err)
	}
	if _, err := svc.AuthenticateRunner(ctx, created.Token, ""); !errors.Is(err, service.ErrDDLRunnerDigestMismatch) {
		t.Fatalf("AuthenticateRunner(empty digest) err = %v, want ErrDDLRunnerDigestMismatch", err)
	}

	// Non-chdr tokens must be rejected with ErrDDLRunnerUnauthorized.
	if _, err := svc.AuthenticateRunner(ctx, "chmp_"+strings.Repeat("a", 64), digest); !errors.Is(err, service.ErrDDLRunnerUnauthorized) {
		t.Fatalf("AuthenticateRunner(chmp_) err = %v, want ErrDDLRunnerUnauthorized", err)
	}

	// Rotate token with invalid graceMinutes (0 or 61) must fail validation.
	badGrace := 61
	if _, err := svc.RotateToken(ctx, admin, created.Runner.ID, model.DBDDLRunnerRotateTokenRequest{GraceMinutes: &badGrace}); !errors.Is(err, service.ErrValidationFailed) {
		t.Fatalf("RotateToken(61m) err = %v, want ErrValidationFailed", err)
	}

	// Valid rotation (10m grace): both new AND old tokens work during overlap.
	grace := 10
	rotated, err := svc.RotateToken(ctx, admin, created.Runner.ID, model.DBDDLRunnerRotateTokenRequest{GraceMinutes: &grace})
	if err != nil {
		t.Fatalf("RotateToken failed: %v", err)
	}
	if rotated.Token == created.Token || !model.IsValidDDLRunnerToken(rotated.Token) {
		t.Fatalf("expected fresh rotated token, got %q", rotated.Token)
	}
	if _, err := svc.AuthenticateRunner(ctx, rotated.Token, digest); err != nil {
		t.Fatalf("new token should authenticate: %v", err)
	}
	if _, err := svc.AuthenticateRunner(ctx, created.Token, digest); err != nil {
		t.Fatalf("previous token should authenticate during grace overlap: %v", err)
	}

	// Advance clock past grace window -> previous token must be rejected, new token still works!
	clock.now = clock.now.Add(11 * time.Minute)
	if _, err := svc.AuthenticateRunner(ctx, created.Token, digest); !errors.Is(err, service.ErrDDLRunnerUnauthorized) {
		t.Fatalf("expired previous token err = %v, want ErrDDLRunnerUnauthorized", err)
	}
	if _, err := svc.AuthenticateRunner(ctx, rotated.Token, digest); err != nil {
		t.Fatalf("new token should still authenticate after grace expiry: %v", err)
	}

	// Revoke runner -> even valid token must fail authentication.
	revokedStatus := model.DDLRunnerStatusRevoked
	ver := rotated.Runner.Version
	if _, err := svc.UpdateRunner(ctx, admin, created.Runner.ID, model.DBDDLRunnerUpdateRequest{
		Status:          &revokedStatus,
		ExpectedVersion: &ver,
	}); err != nil {
		t.Fatalf("UpdateRunner(revoked) failed: %v", err)
	}
	if _, err := svc.AuthenticateRunner(ctx, rotated.Token, digest); !errors.Is(err, service.ErrDDLRunnerUnauthorized) {
		t.Fatalf("revoked runner auth err = %v, want ErrDDLRunnerUnauthorized", err)
	}

	// Referenced runner cannot be deleted (ErrDBDDLRunnerInUse).
	repo.inUse[created.Runner.ID] = true
	if err := svc.DeleteRunner(ctx, admin, created.Runner.ID); !errors.Is(err, service.ErrDBDDLRunnerInUse) {
		t.Fatalf("DeleteRunner(in use) err = %v, want ErrDBDDLRunnerInUse", err)
	}
}
