//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/opscli"
)

func TestAuditPrune_RealMySQL_SafetyFloorDryRunAndChunkedDelete(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	now := time.Now().UTC().Truncate(time.Second)
	oldTime := now.AddDate(0, 0, -120)
	recentTime := now.AddDate(0, 0, -5)

	const oldEventType = "audit.prune.it.old"
	const recentEventType = "audit.prune.it.recent"
	t.Cleanup(func() {
		_, _ = db.Exec(`delete from audit_events where event_type in (?, ?)`, oldEventType, recentEventType)
	})

	// Seed 5 aged audit rows (120 days old) and 2 recent audit rows (5 days old).
	for i := 0; i < 5; i++ {
		if _, err := db.Exec(`
			insert into audit_events (actor_user_id, target_resource_id, event_type, result, created_at)
			values (null, null, ?, 'succeeded', ?)
		`, oldEventType, oldTime.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("seed old audit event %d: %v", i, err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := db.Exec(`
			insert into audit_events (actor_user_id, target_resource_id, event_type, result, created_at)
			values (null, null, ?, 'succeeded', ?)
		`, recentEventType, recentTime.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("seed recent audit event %d: %v", i, err)
		}
	}

	// 1. Hard safety floor rejects --before-days < 7 before touching DB.
	if _, err := opscli.RunAuditPrune(context.Background(), db, opscli.AuditPruneOptions{
		BeforeDays: 6,
		BatchSize:  100,
		DryRun:     false,
	}, now); err == nil {
		t.Fatal("expected safety floor rejection for before-days=6")
	}

	// 2. Dry-run reports eligible rows without deleting any.
	dryRes, err := opscli.RunAuditPrune(context.Background(), db, opscli.AuditPruneOptions{
		BeforeDays: 90,
		BatchSize:  2,
		DryRun:     true,
	}, now)
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if !dryRes.DryRun || dryRes.EligibleCount < 5 || dryRes.DeletedCount != 0 {
		t.Fatalf("unexpected dry-run result: %+v", dryRes)
	}
	var oldBefore int
	if err := db.QueryRow(`select count(*) from audit_events where event_type = ?`, oldEventType).Scan(&oldBefore); err != nil || oldBefore != 5 {
		t.Fatalf("dry-run modified old rows: count=%d err=%v", oldBefore, err)
	}

	// 3. Execute mode deletes aged rows in bounded chunks (batch-size=2 => >=3 batches for 5 rows) while preserving recent rows!
	execRes, err := opscli.RunAuditPrune(context.Background(), db, opscli.AuditPruneOptions{
		BeforeDays: 90,
		BatchSize:  2,
		DryRun:     false,
	}, now)
	if err != nil {
		t.Fatalf("execute prune failed: %v", err)
	}
	if execRes.DryRun || execRes.DeletedCount < 5 || execRes.Batches < 3 {
		t.Fatalf("unexpected execute prune result: %+v (want deleted>=5 batches>=3)", execRes)
	}

	var oldAfter, recentAfter int
	if err := db.QueryRow(`select count(*) from audit_events where event_type = ?`, oldEventType).Scan(&oldAfter); err != nil || oldAfter != 0 {
		t.Fatalf("old audit rows remaining = %d err=%v, want 0", oldAfter, err)
	}
	if err := db.QueryRow(`select count(*) from audit_events where event_type = ?`, recentEventType).Scan(&recentAfter); err != nil || recentAfter != 2 {
		t.Fatalf("recent audit rows remaining = %d err=%v, want 2", recentAfter, err)
	}
}
