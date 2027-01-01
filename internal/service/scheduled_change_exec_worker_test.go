package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type fakeScheduledExecRepo struct {
	cand       *ScheduledChangeCandidate
	safety     ScheduledChangePreDispatchCheck
	safetyErr  error
	admitErr   error
	heldStatus string
	heldReason string
	admitted   bool
	claimed    bool
}

func (f *fakeScheduledExecRepo) ClaimNextDueScheduledChange(context.Context, string, time.Duration, time.Time) (*ScheduledChangeCandidate, error) {
	if f.claimed || f.cand == nil {
		return nil, nil
	}
	f.claimed = true
	return f.cand, nil
}

func (f *fakeScheduledExecRepo) EvaluateScheduledPreDispatchSafety(context.Context, ScheduledChangeCandidate, time.Time) (ScheduledChangePreDispatchCheck, error) {
	if f.safetyErr != nil {
		return ScheduledChangePreDispatchCheck{}, f.safetyErr
	}
	return f.safety, nil
}

func (f *fakeScheduledExecRepo) MarkScheduledChangeHeldOrCancelledWithAudit(_ context.Context, _ ScheduledChangeCandidate, nextStatus, reason string, _ time.Time) error {
	f.heldStatus = nextStatus
	f.heldReason = reason
	return nil
}

func (f *fakeScheduledExecRepo) AdmitScheduledExecutionWithAudit(_ context.Context, cand ScheduledChangeCandidate, _ time.Time) (model.ChangeSQLExecution, error) {
	if f.admitErr != nil {
		return model.ChangeSQLExecution{}, f.admitErr
	}
	f.admitted = true
	return model.ChangeSQLExecution{ID: 77, ExecutionKey: "SQLEXEC-000077", ChangeRequestID: cand.ChangeID, Status: model.SQLExecStatusQueued, Engine: "mysql", ExecutionMode: "mysql_instant"}, nil
}

func TestScheduledChangeExecWorker_ProcessOnceTransitions(t *testing.T) {
	now := time.Date(2026, 12, 25, 5, 0, 0, 0, time.UTC)
	userID := uint64(7)
	baseCand := &ScheduledChangeCandidate{
		ChangeID:                 15,
		ChangeKey:                "CHG-000015",
		ChangeTitle:              "Scheduled DDL",
		LeaseToken:               "lease1234",
		ScheduledExecuteAt:       now.Add(-10 * time.Second),
		ScheduledByUserID:        &userID,
		ScheduledExpectedPlanSHA: strings.Repeat("a", 64),
	}

	cases := []struct {
		name       string
		safety     ScheduledChangePreDispatchCheck
		wantStatus string
		wantAdmit  bool
	}{
		{"invalid_cancels", ScheduledChangePreDispatchCheck{InvalidReason: "approval_expired"}, model.ChangeScheduleStatusCancelled, false},
		{"freeze_holds", ScheduledChangePreDispatchCheck{FreezeBlocked: true}, model.ChangeScheduleStatusHeldFreeze, false},
		{"lag_holds", ScheduledChangePreDispatchCheck{LagBlocked: true, LagDetail: "lag 8000ms >= 5000ms"}, model.ChangeScheduleStatusHeldLag, false},
		{"busy_holds", ScheduledChangePreDispatchCheck{BusyBlocked: true}, model.ChangeScheduleStatusHeldBusy, false},
		{"clean_dispatches", ScheduledChangePreDispatchCheck{}, "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &fakeScheduledExecRepo{cand: baseCand, safety: tc.safety}
			w := NewScheduledChangeExecWorker(repo, fixedPreflightClock{now: now}, ScheduledChangeExecWorkerOptions{})
			processed, err := w.ProcessOnce(context.Background())
			if err != nil {
				t.Fatalf("ProcessOnce: %v", err)
			}
			if processed != 1 {
				t.Fatalf("processed = %d, want 1", processed)
			}
			if repo.heldStatus != tc.wantStatus {
				t.Fatalf("heldStatus = %q, want %q (reason=%q)", repo.heldStatus, tc.wantStatus, repo.heldReason)
			}
			if repo.admitted != tc.wantAdmit {
				t.Fatalf("admitted = %v, want %v", repo.admitted, tc.wantAdmit)
			}
		})
	}

	t.Run("indeterminate diagnostic read error does not dispatch", func(t *testing.T) {
		repo := &fakeScheduledExecRepo{cand: baseCand, safetyErr: errors.New("diagnostics db read timeout")}
		w := NewScheduledChangeExecWorker(repo, fixedPreflightClock{now: now}, ScheduledChangeExecWorkerOptions{})
		if _, err := w.ProcessOnce(context.Background()); err != nil {
			t.Fatalf("ProcessOnce: %v", err)
		}
		if repo.admitted || repo.heldStatus != "" {
			t.Fatalf("indeterminate read must not dispatch or cancel: admitted=%v heldStatus=%q", repo.admitted, repo.heldStatus)
		}
	})

	t.Run("maintenance window invalidated before final admission cancels cleanly", func(t *testing.T) {
		repo := &fakeScheduledExecRepo{cand: baseCand, admitErr: ErrScheduledWindowInvalid}
		w := NewScheduledChangeExecWorker(repo, fixedPreflightClock{now: now}, ScheduledChangeExecWorkerOptions{})
		if _, err := w.ProcessOnce(context.Background()); err != nil {
			t.Fatalf("ProcessOnce: %v", err)
		}
		if repo.admitted || repo.heldStatus != model.ChangeScheduleStatusCancelled {
			t.Fatalf("invalidated window must cancel with zero dispatch: admitted=%v heldStatus=%q", repo.admitted, repo.heldStatus)
		}
	})

	t.Run("expired lease fencing error neither dispatches nor cancels", func(t *testing.T) {
		repo := &fakeScheduledExecRepo{cand: baseCand, admitErr: ErrSQLExecInvalidState}
		w := NewScheduledChangeExecWorker(repo, fixedPreflightClock{now: now}, ScheduledChangeExecWorkerOptions{})
		if _, err := w.ProcessOnce(context.Background()); err != nil {
			t.Fatalf("ProcessOnce: %v", err)
		}
		if repo.admitted || repo.heldStatus != "" {
			t.Fatalf("expired lease must neither dispatch nor cancel: admitted=%v heldStatus=%q", repo.admitted, repo.heldStatus)
		}
	})

	for _, reason := range []string{"scheduler_revoked", "scheduler_mfa_required", "scheduler_scope_revoked"} {
		t.Run("pre-dispatch "+reason+" cancels with exact reason", func(t *testing.T) {
			repo := &fakeScheduledExecRepo{
				cand:   baseCand,
				safety: ScheduledChangePreDispatchCheck{InvalidReason: reason},
			}
			w := NewScheduledChangeExecWorker(repo, fixedPreflightClock{now: now}, ScheduledChangeExecWorkerOptions{})
			if _, err := w.ProcessOnce(context.Background()); err != nil {
				t.Fatalf("ProcessOnce: %v", err)
			}
			if repo.admitted {
				t.Fatal("revoked scheduler must never dispatch")
			}
			if repo.heldStatus != model.ChangeScheduleStatusCancelled || repo.heldReason != reason {
				t.Fatalf("got status=%q reason=%q, want cancelled/%q", repo.heldStatus, repo.heldReason, reason)
			}
		})
	}

	t.Run("admission ErrScheduledOperatorRevoked cancels cleanly", func(t *testing.T) {
		repo := &fakeScheduledExecRepo{
			cand:     baseCand,
			admitErr: fmt.Errorf("%w (scheduler_revoked)", ErrScheduledOperatorRevoked),
		}
		w := NewScheduledChangeExecWorker(repo, fixedPreflightClock{now: now}, ScheduledChangeExecWorkerOptions{})
		if _, err := w.ProcessOnce(context.Background()); err != nil {
			t.Fatalf("ProcessOnce: %v", err)
		}
		if repo.admitted {
			t.Fatal("revoked operator at admission must never dispatch")
		}
		if repo.heldStatus != model.ChangeScheduleStatusCancelled {
			t.Fatalf("heldStatus = %q, want %q", repo.heldStatus, model.ChangeScheduleStatusCancelled)
		}
		if !strings.Contains(repo.heldReason, "scheduler_revoked") {
			t.Fatalf("heldReason = %q, want detail containing scheduler_revoked", repo.heldReason)
		}
	})

	t.Run("transient DB error during pre-dispatch leaves schedule armed for retry", func(t *testing.T) {
		repo := &fakeScheduledExecRepo{
			cand:      baseCand,
			safetyErr: errors.New("driver: bad connection"),
		}
		w := NewScheduledChangeExecWorker(repo, fixedPreflightClock{now: now}, ScheduledChangeExecWorkerOptions{})
		if _, err := w.ProcessOnce(context.Background()); err != nil {
			t.Fatalf("ProcessOnce: %v", err)
		}
		if repo.admitted || repo.heldStatus != "" {
			t.Fatalf("transient pre-dispatch DB error must not dispatch or cancel: admitted=%v heldStatus=%q reason=%q", repo.admitted, repo.heldStatus, repo.heldReason)
		}
	})

	t.Run("transient DB error during admission leaves schedule armed for retry", func(t *testing.T) {
		repo := &fakeScheduledExecRepo{
			cand:     baseCand,
			admitErr: errors.New("driver: bad connection"),
		}
		w := NewScheduledChangeExecWorker(repo, fixedPreflightClock{now: now}, ScheduledChangeExecWorkerOptions{})
		if _, err := w.ProcessOnce(context.Background()); err != nil {
			t.Fatalf("ProcessOnce: %v", err)
		}
		if repo.admitted || repo.heldStatus != "" {
			t.Fatalf("transient admission DB error must not dispatch or cancel: admitted=%v heldStatus=%q reason=%q", repo.admitted, repo.heldStatus, repo.heldReason)
		}
	})
}

type fakeScheduleServiceRepo struct {
	SQLExecRepository
	preflight SQLExecSchedulePreflight
	scheduled bool
	cancelled bool
	proofRef  string
}

func (f *fakeScheduleServiceRepo) GetSchedulePreflight(context.Context, uint64) (SQLExecSchedulePreflight, error) {
	return f.preflight, nil
}
func (f *fakeScheduleServiceRepo) ScheduleExecutionWithAudit(_ context.Context, _ AuthenticatedUser, changeID uint64, _ model.ChangeSQLExecutionScheduleRequest, proofRef string, _ time.Time) (model.ChangeRequest, error) {
	f.scheduled = true
	f.proofRef = proofRef
	return model.ChangeRequest{ID: changeID, Status: model.ChangeStatusApproved, ScheduledExecution: &model.ChangeScheduledExecutionSummary{Status: model.ChangeScheduleStatusArmed}}, nil
}
func (f *fakeScheduleServiceRepo) CancelScheduledExecutionWithAudit(_ context.Context, _ AuthenticatedUser, changeID uint64, _ string, _ time.Time) (model.ChangeRequest, error) {
	f.cancelled = true
	return model.ChangeRequest{ID: changeID, Status: model.ChangeStatusApproved, ScheduledExecution: &model.ChangeScheduledExecutionSummary{Status: model.ChangeScheduleStatusCancelled}}, nil
}

type stubScheduleStepUp struct {
	ref       string
	err       error
	usedCodes map[string]bool
}

func (s *stubScheduleStepUp) VerifyStepUpTOTP(_ context.Context, _ uint64, code string) (string, error) {
	if strings.TrimSpace(code) == "" {
		return "", ErrDBRemediationStepUpRequired
	}
	if s.err != nil {
		return "", s.err
	}
	if s.usedCodes != nil {
		if s.usedCodes[code] {
			return "", ErrInvalidMFACode
		}
		s.usedCodes[code] = true
	}
	return s.ref, nil
}
func (s *stubScheduleStepUp) IsUserMFAEnabled(context.Context, uint64) (bool, error) {
	return true, nil
}

func TestSQLExecService_ScheduleValidationAndStepUp(t *testing.T) {
	now := time.Date(2026, 12, 25, 5, 0, 0, 0, time.UTC)
	exp := now.Add(24 * time.Hour)
	prod := model.EnvironmentTierProduction
	stg := model.EnvironmentTierStaging
	actor := AuthenticatedUser{ID: 7, Role: "editor"}
	sha := strings.Repeat("a", 64)

	planID := uint64(3)
	t.Run("past timestamp rejected", func(t *testing.T) {
		repo := &fakeScheduleServiceRepo{preflight: SQLExecSchedulePreflight{
			SQLExecAdmitPreflight: SQLExecAdmitPreflight{
				ChangeID: 10, ChangeStatus: model.ChangeStatusApproved, ExecutionKind: model.ChangeExecutionKindManagedSQL,
				ParentEnvironmentTier: &stg, TargetEnvironmentTier: stg, ApprovedPlanID: &planID, ApprovedPlanSHA256: sha,
			},
			ApprovalExpiresAt: &exp,
		}}
		svc := NewSQLExecService(repo, nil, fixedPreflightClock{now: now})
		_, err := svc.ScheduleExecution(context.Background(), actor, 10, model.ChangeSQLExecutionScheduleRequest{
			ScheduledExecuteAt: now.Add(-time.Minute), ExpectedPlanSHA256: sha,
		})
		if !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("past schedule err = %v, want ErrValidationFailed", err)
		}
	})

	t.Run("after approval expiry rejected", func(t *testing.T) {
		repo := &fakeScheduleServiceRepo{preflight: SQLExecSchedulePreflight{
			SQLExecAdmitPreflight: SQLExecAdmitPreflight{
				ChangeID: 10, ChangeStatus: model.ChangeStatusApproved, ExecutionKind: model.ChangeExecutionKindManagedSQL,
				ParentEnvironmentTier: &stg, TargetEnvironmentTier: stg, ApprovedPlanID: &planID, ApprovedPlanSHA256: sha,
			},
			ApprovalExpiresAt: &exp,
		}}
		svc := NewSQLExecService(repo, nil, fixedPreflightClock{now: now})
		_, err := svc.ScheduleExecution(context.Background(), actor, 10, model.ChangeSQLExecutionScheduleRequest{
			ScheduledExecuteAt: exp.Add(time.Minute), ExpectedPlanSHA256: sha,
		})
		if !errors.Is(err, ErrChangeApprovalExpired) && !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("after approvalExpiresAt err = %v, want ErrChangeApprovalExpired or ErrValidationFailed", err)
		}
	})

	t.Run("production requires Step-Up TOTP proof", func(t *testing.T) {
		repo := &fakeScheduleServiceRepo{preflight: SQLExecSchedulePreflight{
			SQLExecAdmitPreflight: SQLExecAdmitPreflight{
				ChangeID: 10, ChangeStatus: model.ChangeStatusApproved, ExecutionKind: model.ChangeExecutionKindManagedSQL,
				ParentEnvironmentTier: &prod, TargetEnvironmentTier: prod, ApprovedPlanID: &planID, ApprovedPlanSHA256: sha,
			},
			ApprovalExpiresAt: &exp,
		}}
		svc := NewSQLExecService(repo, &stubScheduleStepUp{err: ErrDBRemediationStepUpRequired}, fixedPreflightClock{now: now})
		_, err := svc.ScheduleExecution(context.Background(), actor, 10, model.ChangeSQLExecutionScheduleRequest{
			ScheduledExecuteAt: now.Add(time.Hour), ExpectedPlanSHA256: sha,
		})
		if !errors.Is(err, ErrSQLExecStepUpRequired) {
			t.Fatalf("prod without TOTP err = %v, want ErrSQLExecStepUpRequired", err)
		}

		// Valid TOTP stores sealed proof ref and arms schedule.
		svcOK := NewSQLExecService(repo, &stubScheduleStepUp{ref: "totp:step:12345"}, fixedPreflightClock{now: now})
		got, err := svcOK.ScheduleExecution(context.Background(), actor, 10, model.ChangeSQLExecutionScheduleRequest{
			ScheduledExecuteAt: now.Add(time.Hour), ExpectedPlanSHA256: sha, TOTPCode: "123456",
		})
		if err != nil || !repo.scheduled || repo.proofRef != "totp:step:12345" || got.ScheduledExecution == nil {
			t.Fatalf("prod valid TOTP schedule failed: got=%+v proof=%q err=%v", got, repo.proofRef, err)
		}
	})

	t.Run("nil parent (global) with staging target requires single-use Step-Up TOTP and blocks replay", func(t *testing.T) {
		repo := &fakeScheduleServiceRepo{preflight: SQLExecSchedulePreflight{
			SQLExecAdmitPreflight: SQLExecAdmitPreflight{
				ChangeID: 11, ChangeStatus: model.ChangeStatusApproved, ExecutionKind: model.ChangeExecutionKindManagedSQL,
				ParentEnvironmentTier: nil, TargetEnvironmentTier: stg, ApprovedPlanID: &planID, ApprovedPlanSHA256: sha,
			},
			ApprovalExpiresAt: &exp,
		}}
		stepUp := &stubScheduleStepUp{ref: "totp:step:global-99", usedCodes: map[string]bool{}}
		svc := NewSQLExecService(repo, stepUp, fixedPreflightClock{now: now})

		// Missing TOTP code MUST fail closed (never mint nonprod: proof).
		if _, err := svc.ScheduleExecution(context.Background(), actor, 11, model.ChangeSQLExecutionScheduleRequest{
			ScheduledExecuteAt: now.Add(time.Hour), ExpectedPlanSHA256: sha,
		}); !errors.Is(err, ErrSQLExecStepUpRequired) {
			t.Fatalf("nil parent + staging without TOTP err = %v, want ErrSQLExecStepUpRequired", err)
		}
		if repo.scheduled || strings.HasPrefix(repo.proofRef, "nonprod:") {
			t.Fatalf("nil parent + staging must never mint nonprod proof: scheduled=%v proof=%q", repo.scheduled, repo.proofRef)
		}

		// Valid single-use TOTP code succeeds and stores verified totp proof ref.
		got, err := svc.ScheduleExecution(context.Background(), actor, 11, model.ChangeSQLExecutionScheduleRequest{
			ScheduledExecuteAt: now.Add(time.Hour), ExpectedPlanSHA256: sha, TOTPCode: "654321",
		})
		if err != nil || !repo.scheduled || repo.proofRef != "totp:step:global-99" || got.ScheduledExecution == nil {
			t.Fatalf("nil parent + staging valid TOTP failed: got=%+v proof=%q err=%v", got, repo.proofRef, err)
		}

		// Replaying the exact same TOTP code is rejected.
		if _, err := svc.ScheduleExecution(context.Background(), actor, 11, model.ChangeSQLExecutionScheduleRequest{
			ScheduledExecuteAt: now.Add(time.Hour), ExpectedPlanSHA256: sha, TOTPCode: "654321",
		}); !errors.Is(err, ErrInvalidMFACode) {
			t.Fatalf("nil parent + staging TOTP replay err = %v, want ErrInvalidMFACode", err)
		}
	})

	t.Run("cancel schedule succeeds", func(t *testing.T) {
		repo := &fakeScheduleServiceRepo{}
		svc := NewSQLExecService(repo, nil, fixedPreflightClock{now: now})
		got, err := svc.CancelScheduledExecution(context.Background(), actor, 10, model.ChangeSQLExecutionScheduleCancelRequest{Reason: "postponed"})
		if err != nil || !repo.cancelled || got.ScheduledExecution.Status != model.ChangeScheduleStatusCancelled {
			t.Fatalf("cancel schedule failed: got=%+v err=%v", got, err)
		}
	})
}
