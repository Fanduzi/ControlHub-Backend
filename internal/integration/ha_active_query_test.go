//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/migrations"
)

func TestHAActiveQuery_RealMySQL_CrossReplicaVisibilityAndKill(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	// Verify migration 00049 rolls down and re-ups cleanly on a disposable schema with every column commented.
	migName := uniqueImportDBName("m49_down")
	createDatabase(t, db, migName)
	t.Cleanup(func() { dropDatabase(t, db, migName) })
	migDB := openNamedTestDB(t, migName)
	applyMigrations(t, migDB)

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.DownTo(migDB, ".", 48); err != nil {
		t.Fatalf("goose down to 48: %v", err)
	}
	if tableExists(t, migDB, "active_query_leases") || tableExists(t, migDB, "user_mfa_totp") {
		t.Fatal("migration 00049 tables must be dropped after down")
	}
	if err := goose.Up(migDB, "."); err != nil {
		t.Fatalf("goose up: %v", err)
	}
	for _, tbl := range []string{"active_query_leases", "user_mfa_totp"} {
		if !tableExists(t, migDB, tbl) {
			t.Fatalf("%s missing after migration 00049 up", tbl)
		}
		var uncommented int
		if err := migDB.QueryRow(`
			select count(*)
			from information_schema.columns
			where table_schema = DATABASE()
			  and table_name = ?
			  and trim(column_comment) = ''
		`, tbl).Scan(&uncommented); err != nil || uncommented != 0 {
			t.Fatalf("%s uncommented columns = %d err=%v, want 0", tbl, uncommented, err)
		}
	}

	leaseRepo := mysql.NewActiveQueryLeaseRepository(db)

	regA := service.NewActiveQueryRegistry().WithLeaseStore(leaseRepo, "replica-a-it")
	defer regA.Close()
	regB := service.NewActiveQueryRegistry().WithLeaseStore(leaseRepo, "replica-b-it")
	defer regB.Close()

	execCtx, execCancel := context.WithCancel(context.Background())
	defer execCancel()

	ownerID := uint64(701)
	ownerEmail := "ha-owner@example.com"
	activeID, unregister := regA.Register(service.ActiveQueryMeta{
		TargetResourceID:  901,
		TargetDisplayName: "Orders HA MySQL",
		Engine:            "mysql",
		Database:          "orders",
		ActorType:         model.ActiveQueryActorOperator,
		ActorUserID:       &ownerID,
		ActorEmail:        &ownerEmail,
		OwnerUserID:       &ownerID,
		StartedAt:         time.Now().UTC(),
	}, execCancel)
	t.Cleanup(func() {
		unregister()
		_, _ = db.Exec(`delete from active_query_leases where active_id = ?`, activeID)
	})

	// 1. Visible from replica-b for owner and admin, hidden from foreign editor (404 isolation).
	now := time.Now().UTC()
	ownerVisible := regB.ListContext(context.Background(), service.AuthenticatedUser{ID: ownerID, Role: "editor"}, now)
	if len(ownerVisible) != 1 || ownerVisible[0].ActiveID != activeID {
		t.Fatalf("replica-b owner list = %+v, want [%s]", ownerVisible, activeID)
	}
	adminVisible := regB.ListContext(context.Background(), service.AuthenticatedUser{ID: 1, Role: "admin"}, now)
	if len(adminVisible) != 1 || adminVisible[0].ActiveID != activeID {
		t.Fatalf("replica-b admin list = %+v, want [%s]", adminVisible, activeID)
	}
	foreignVisible := regB.ListContext(context.Background(), service.AuthenticatedUser{ID: 702, Role: "editor"}, now)
	if len(foreignVisible) != 0 {
		t.Fatalf("replica-b foreign list = %+v, want empty", foreignVisible)
	}
	if _, _, ok := regB.KillContext(context.Background(), service.AuthenticatedUser{ID: 702, Role: "editor"}, activeID, now); ok {
		t.Fatal("foreign editor kill on replica-b must fail with 404 isolation")
	}

	// 2. Kill from replica-b -> replica-a's context is canceled within <1s!
	killStart := time.Now()
	snap, firstCancel, ok := regB.KillContext(context.Background(), service.AuthenticatedUser{ID: 1, Role: "admin"}, activeID, time.Now().UTC())
	if !ok || !firstCancel || snap.KilledByUserID != 1 {
		t.Fatalf("replica-b kill = (snap=%+v first=%v ok=%v), want ok+first", snap, firstCancel, ok)
	}

	// Idempotent second kill from replica-b returns winning killer without firstCancel=true.
	snap2, firstCancel2, ok2 := regB.KillContext(context.Background(), service.AuthenticatedUser{ID: 2, Role: "admin"}, activeID, time.Now().UTC())
	if !ok2 || firstCancel2 || snap2.KilledByUserID != 1 {
		t.Fatalf("second replica-b kill = (snap=%+v first=%v ok=%v), want idempotent winner=1", snap2, firstCancel2, ok2)
	}

	select {
	case <-execCtx.Done():
		if elapsed := time.Since(killStart); elapsed >= time.Second {
			t.Fatalf("cross-replica cancel took %s, want < 1s", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out (>1s) waiting for replica-a context cancellation after replica-b kill")
	}

	// 3. Unregister removes DB lease cleanly.
	unregister()
	afterUnreg := regB.ListContext(context.Background(), service.AuthenticatedUser{ID: 1, Role: "admin"}, time.Now().UTC())
	if len(afterUnreg) != 0 {
		t.Fatalf("expected 0 live leases after unregister, got %+v", afterUnreg)
	}
}
