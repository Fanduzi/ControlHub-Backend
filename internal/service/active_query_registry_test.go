// Package service provides unit tests for the in-memory active query registry and kill flow.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func u64Ptr(v uint64) *uint64 { return &v }

func TestActiveQueryRegistry_RegisterListUnregisterAndOrdering(t *testing.T) {
	reg := NewActiveQueryRegistry()
	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	idNewer, unregNewer := reg.Register(ActiveQueryMeta{
		TargetResourceID:  22,
		TargetDisplayName: "Orders MySQL",
		Engine:            "mysql",
		Database:          "orders",
		ActorType:         model.ActiveQueryActorOperator,
		ActorUserID:       u64Ptr(7),
		ActorEmail:        strPtr("alice@example.com"),
		OwnerUserID:       u64Ptr(7),
		StartedAt:         base.Add(3 * time.Second),
	}, func() {})
	defer unregNewer()

	idOlder, unregOlder := reg.Register(ActiveQueryMeta{
		TargetResourceID:  23,
		TargetDisplayName: "Billing PG",
		Engine:            "postgresql",
		Database:          "billing",
		Schema:            strPtr("public"),
		ActorType:         model.ActiveQueryActorOperator,
		ActorUserID:       u64Ptr(7),
		ActorEmail:        strPtr("alice@example.com"),
		OwnerUserID:       u64Ptr(7),
		StartedAt:         base,
	}, func() {})

	if !model.IsValidActiveQueryID(idNewer) || !model.IsValidActiveQueryID(idOlder) {
		t.Fatalf("generated IDs must match aq_<32 hex>, got %q and %q", idNewer, idOlder)
	}
	if idNewer == idOlder {
		t.Fatalf("expected distinct active IDs, both were %q", idNewer)
	}

	now := base.Add(5 * time.Second)
	items := reg.List(AuthenticatedUser{ID: 7, Role: "editor"}, now)
	if len(items) != 2 {
		t.Fatalf("len(items) = %d, want 2", len(items))
	}
	if items[0].ActiveID != idOlder || items[1].ActiveID != idNewer {
		t.Fatalf("order = [%s, %s], want longest-running first [%s, %s]", items[0].ActiveID, items[1].ActiveID, idOlder, idNewer)
	}
	if items[0].ElapsedMs != 5000 || items[1].ElapsedMs != 2000 {
		t.Fatalf("elapsedMs = [%d, %d], want [5000, 2000]", items[0].ElapsedMs, items[1].ElapsedMs)
	}
	if items[0].Schema == nil || *items[0].Schema != "public" || items[1].Schema != nil {
		t.Fatalf("schemas = [%v, %v], want [public, nil]", items[0].Schema, items[1].Schema)
	}
	if !items[0].CanKill || !items[1].CanKill {
		t.Fatal("expected CanKill=true on visible active queries")
	}

	// Clock skew before StartedAt clamps ElapsedMs to 0.
	skewed := reg.List(AuthenticatedUser{ID: 7, Role: "editor"}, base.Add(-1*time.Second))
	if skewed[0].ElapsedMs != 0 || skewed[1].ElapsedMs != 0 {
		t.Fatalf("expected negative elapsedMs clamped to 0, got [%d, %d]", skewed[0].ElapsedMs, skewed[1].ElapsedMs)
	}

	// Unregister is idempotent.
	unregOlder()
	unregOlder()
	after := reg.List(AuthenticatedUser{ID: 7, Role: "editor"}, now)
	if len(after) != 1 || after[0].ActiveID != idNewer {
		t.Fatalf("after unregister got %+v, want only %s", after, idNewer)
	}
}

func TestActiveQueryRegistry_VisibilityAndKillIsolation(t *testing.T) {
	reg := NewActiveQueryRegistry()
	now := time.Date(2026, 12, 6, 12, 0, 10, 0, time.UTC)

	var editorOwnCanceled, otherUserCanceled, personalMCPCanceled, serviceMCPCanceled atomic.Bool

	ownID, u1 := reg.Register(ActiveQueryMeta{
		TargetResourceID: 1, TargetDisplayName: "DB-1", Engine: "mysql", Database: "orders",
		ActorType: model.ActiveQueryActorOperator, ActorUserID: u64Ptr(7), OwnerUserID: u64Ptr(7),
		StartedAt: now.Add(-4 * time.Second),
	}, func() { editorOwnCanceled.Store(true) })
	defer u1()

	personalID, u2 := reg.Register(ActiveQueryMeta{
		TargetResourceID: 2, TargetDisplayName: "DB-2", Engine: "postgresql", Database: "app",
		ActorType: model.ActiveQueryActorMachine, ActorMachinePrincipalID: u64Ptr(91),
		ActorMachinePrincipalName: strPtr("alice-mcp"), OwnerUserID: u64Ptr(7),
		StartedAt: now.Add(-3 * time.Second),
	}, func() { personalMCPCanceled.Store(true) })
	defer u2()

	otherID, u3 := reg.Register(ActiveQueryMeta{
		TargetResourceID: 3, TargetDisplayName: "DB-3", Engine: "mysql", Database: "hr",
		ActorType: model.ActiveQueryActorOperator, ActorUserID: u64Ptr(8), OwnerUserID: u64Ptr(8),
		StartedAt: now.Add(-2 * time.Second),
	}, func() { otherUserCanceled.Store(true) })
	defer u3()

	var lockCheckPassed atomic.Bool
	serviceID, u4 := reg.Register(ActiveQueryMeta{
		TargetResourceID: 4, TargetDisplayName: "DB-4", Engine: "clickhouse", Database: "analytics",
		ActorType: model.ActiveQueryActorMachine, ActorMachinePrincipalID: u64Ptr(99),
		ActorMachinePrincipalName: strPtr("nightly-collector"),
		StartedAt:                 now.Add(-1 * time.Second),
	}, func() {
		// Calling List inside cancel proves Kill invokes cancel OUTSIDE the mutex.
		_ = reg.List(AuthenticatedUser{ID: 1, Role: "admin"}, now)
		lockCheckPassed.Store(true)
		serviceMCPCanceled.Store(true)
	})
	defer u4()

	editor := AuthenticatedUser{ID: 7, Role: "editor"}
	admin := AuthenticatedUser{ID: 1, Role: "admin"}

	// Editor sees only own run + own personal MCP run.
	editorItems := reg.List(editor, now)
	if len(editorItems) != 2 || editorItems[0].ActiveID != ownID || editorItems[1].ActiveID != personalID {
		t.Fatalf("editor items = %+v, want [%s, %s]", editorItems, ownID, personalID)
	}

	// Admin sees all 4 runs.
	adminItems := reg.List(admin, now)
	if len(adminItems) != 4 {
		t.Fatalf("admin items len = %d, want 4", len(adminItems))
	}

	// Editor cannot kill another user's run or a service machine run (404 isolation, cancel never invoked).
	if _, _, ok := reg.Kill(editor, otherID, now); ok {
		t.Fatal("editor must not be able to kill another operator's query")
	}
	if otherUserCanceled.Load() {
		t.Fatal("other user's cancel func was invoked by foreign editor")
	}
	if _, _, ok := reg.Kill(editor, serviceID, now); ok {
		t.Fatal("editor must not be able to kill a service machine query")
	}
	if serviceMCPCanceled.Load() {
		t.Fatal("service machine cancel func was invoked by non-admin editor")
	}

	// Editor CAN kill their own personal MCP run.
	snap, firstCancel, ok := reg.Kill(editor, personalID, now)
	if !ok || !firstCancel || !snap.CancelRequested || !personalMCPCanceled.Load() {
		t.Fatalf("editor failed to kill own personal MCP query: ok=%v first=%v snap=%+v canceled=%v", ok, firstCancel, snap, personalMCPCanceled.Load())
	}

	// Admin CAN kill any run, and cancel executes outside the lock.
	snap, firstCancel, ok = reg.Kill(admin, serviceID, now)
	if !ok || !firstCancel || !snap.CancelRequested || !serviceMCPCanceled.Load() || !lockCheckPassed.Load() {
		t.Fatalf("admin failed to kill service machine query outside lock: ok=%v first=%v canceled=%v lockFree=%v", ok, firstCancel, serviceMCPCanceled.Load(), lockCheckPassed.Load())
	}
	if editorOwnCanceled.Load() {
		t.Fatal("unrelated query was canceled")
	}
}

type activeQueryChangesAuditRepo struct {
	*fakeExecRepo
	mu         sync.Mutex
	killAudits []struct {
		actor   uint64
		target  uint64
		event   string
		result  string
		changes []model.AuditChange
	}
	changesErr error
}

func (r *activeQueryChangesAuditRepo) InsertAuditEventWithChanges(_ context.Context, actor, target uint64, event, result string, changes []model.AuditChange) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.changesErr != nil {
		return r.changesErr
	}
	r.killAudits = append(r.killAudits, struct {
		actor   uint64
		target  uint64
		event   string
		result  string
		changes []model.AuditChange
	}{actor, target, event, result, append([]model.AuditChange(nil), changes...)})
	return nil
}

type blockingQueryExecutor struct {
	started chan struct{}
	once    sync.Once
}

func (b *blockingQueryExecutor) block(ctx context.Context) (QueryDatabaseResult, error) {
	b.once.Do(func() { close(b.started) })
	<-ctx.Done()
	return QueryDatabaseResult{}, ctx.Err()
}

func (b *blockingQueryExecutor) Query(ctx context.Context, _ string, _ GuardedQuery) (QueryDatabaseResult, error) {
	return b.block(ctx)
}

func (b *blockingQueryExecutor) QueryTemplate(ctx context.Context, _ string, _ GuardedTemplateStatement) (QueryDatabaseResult, error) {
	return b.block(ctx)
}

func (b *blockingQueryExecutor) QueryRelatedRecords(ctx context.Context, _ string, _ RelatedRecordsQueryInput) (QueryDatabaseResult, error) {
	return b.block(ctx)
}

func TestQueryExecutionService_ActiveQueryKillCancelsAndAudits(t *testing.T) {
	target := model.QueryTarget{
		ResourceID:   22,
		ResourceName: "orders-mysql",
		DisplayName:  "Orders MySQL Staging",
		ResourceType: model.ResourceTypeDatabaseInstance,
		ConnectionContext: model.QueryTargetConnectionContext{
			Environment: "Staging",
			Engine:      "mysql",
			Host:        "db.internal",
			Port:        3306,
		},
	}
	baseRepo := &fakeExecRepo{
		credentials: map[uint64]model.QueryCredentialMetadata{
			22: {
				ResourceID:        22,
				Engine:            "mysql",
				CredentialRef:     "ORDERS_RO",
				Enabled:           true,
				EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
			},
		},
	}
	auditRepo := &activeQueryChangesAuditRepo{fakeExecRepo: baseRepo}
	blocking := &blockingQueryExecutor{started: make(chan struct{})}
	fixedNow := time.Date(2026, 12, 6, 12, 30, 0, 0, time.UTC)

	svc := NewQueryExecutionService(
		fakeTargetRepo{targets: []model.QueryTarget{target}},
		auditRepo,
		&fakeResolver{dsns: map[string]string{"ORDERS_RO": testResolverDSN}},
		blocking,
		NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}),
		fixedClock{now: fixedNow},
		nil,
		&fakeDisclosureService{},
	)

	const secretSQL = "SELECT 42 AS sensitive_literal_marker_xyz"
	execDone := make(chan error, 1)
	go func() {
		ctx := WithActiveQueryActorEmail(context.Background(), "alice@example.com")
		_, err := svc.Execute(ctx, model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: 7}, 22, model.QueryExecuteRequest{
			Statement: secretSQL,
		})
		execDone <- err
	}()

	select {
	case <-blocking.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for query to enter executor")
	}

	// Foreign non-admin sees nothing.
	otherItems, err := svc.ListActiveQueries(context.Background(), AuthenticatedUser{ID: 8, Role: "editor"})
	if err != nil || len(otherItems) != 0 {
		t.Fatalf("other editor saw %+v (err=%v), want empty", otherItems, err)
	}

	// Owner sees the live query with full metadata and ZERO SQL text.
	ownerItems, err := svc.ListActiveQueries(context.Background(), AuthenticatedUser{ID: 7, Role: "editor"})
	if err != nil || len(ownerItems) != 1 {
		t.Fatalf("owner items = %+v (err=%v), want 1", ownerItems, err)
	}
	item := ownerItems[0]
	if item.TargetResourceID != 22 || item.TargetDisplayName != "Orders MySQL Staging" || item.Engine != "mysql" || item.Database != "sandbox" {
		t.Fatalf("unexpected active item metadata: %+v", item)
	}
	if item.ActorType != model.ActiveQueryActorOperator || item.ActorEmail == nil || *item.ActorEmail != "alice@example.com" {
		t.Fatalf("unexpected actor fields: %+v", item)
	}
	encodedItem, _ := json.Marshal(item)
	if strings.Contains(string(encodedItem), "sensitive_literal_marker_xyz") {
		t.Fatalf("active query item leaked SQL: %s", encodedItem)
	}

	// Validation: bad activeId and >200-rune reason fail cleanly without canceling.
	if _, err := svc.KillActiveQuery(context.Background(), AuthenticatedUser{ID: 1, Role: "admin"}, "bad-id", ""); !errors.Is(err, ErrQueryValidationFailed) {
		t.Fatalf("bad activeId err = %v, want ErrQueryValidationFailed", err)
	}
	if _, err := svc.KillActiveQuery(context.Background(), AuthenticatedUser{ID: 1, Role: "admin"}, item.ActiveID, strings.Repeat("x", 201)); !errors.Is(err, ErrQueryValidationFailed) {
		t.Fatalf("oversized reason err = %v, want ErrQueryValidationFailed", err)
	}
	if _, err := svc.KillActiveQuery(context.Background(), AuthenticatedUser{ID: 8, Role: "editor"}, item.ActiveID, "nope"); !errors.Is(err, ErrActiveQueryNotFound) {
		t.Fatalf("foreign kill err = %v, want ErrActiveQueryNotFound", err)
	}

	// Admin kills the query with reason; real execution unblocks with cancellation.
	res, err := svc.KillActiveQuery(context.Background(), AuthenticatedUser{ID: 1, Role: "admin"}, item.ActiveID, "  runaway query  ")
	if err != nil {
		t.Fatalf("KillActiveQuery: %v", err)
	}
	if res.ActiveID != item.ActiveID || res.Status != model.ActiveQueryKillStatusCancelRequested || res.KilledByUserID != 1 {
		t.Fatalf("unexpected kill result: %+v", res)
	}

	select {
	case execErr := <-execDone:
		if !errors.Is(execErr, ErrQueryBackendFailure) || !strings.Contains(execErr.Error(), "query canceled") {
			t.Fatalf("killed execution err = %v, want query canceled backend failure", execErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for killed query to terminate")
	}

	// Entry is unregistered after execution exits.
	after, err := svc.ListActiveQueries(context.Background(), AuthenticatedUser{ID: 1, Role: "admin"})
	if err != nil || len(after) != 0 {
		t.Fatalf("expected empty active queries after termination, got %+v (err=%v)", after, err)
	}

	// Audit event was written with safe metadata and ZERO SQL text.
	auditRepo.mu.Lock()
	defer auditRepo.mu.Unlock()
	if len(auditRepo.killAudits) != 1 {
		t.Fatalf("killAudits len = %d, want 1", len(auditRepo.killAudits))
	}
	ev := auditRepo.killAudits[0]
	if ev.actor != 1 || ev.target != 22 || ev.event != "query_execution.killed" || ev.result != "cancel_requested" {
		t.Fatalf("unexpected kill audit header: %+v", ev)
	}
	rawChanges, _ := json.Marshal(ev.changes)
	for _, want := range []string{item.ActiveID, `"mysql"`, `"sandbox"`, `"operator"`, `"runaway query"`} {
		if !strings.Contains(string(rawChanges), want) {
			t.Fatalf("audit changes missing %s: %s", want, rawChanges)
		}
	}
	if strings.Contains(string(rawChanges), "sensitive_literal_marker_xyz") {
		t.Fatalf("audit changes leaked SQL: %s", rawChanges)
	}
}

func TestQueryExecutionService_KillProceedsEvenWhenAuditFailsOrNil(t *testing.T) {
	svc := NewQueryExecutionService(nil, nil, nil, nil, nil, fixedClock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}, nil, nil)
	var canceled atomic.Bool
	id, unreg := svc.activeQueries.Register(ActiveQueryMeta{
		TargetResourceID: 22, TargetDisplayName: "DB", Engine: "postgresql", Database: "app",
		ActorType: model.ActiveQueryActorOperator, ActorUserID: u64Ptr(7), OwnerUserID: u64Ptr(7),
	}, func() { canceled.Store(true) })
	defer unreg()

	res, err := svc.KillActiveQuery(context.Background(), AuthenticatedUser{ID: 7, Role: "editor"}, id, "stop")
	if err != nil || !canceled.Load() || res.ActiveID != id {
		t.Fatalf("nil-repo kill failed: res=%+v err=%v canceled=%v", res, err, canceled.Load())
	}

	// Also prove failing audit repo does not undo cancellation.
	auditRepo := &activeQueryChangesAuditRepo{fakeExecRepo: &fakeExecRepo{}, changesErr: errors.New("audit down")}
	svc2 := NewQueryExecutionService(nil, auditRepo, nil, nil, nil, fixedClock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}, nil, nil)
	var canceled2 atomic.Bool
	id2, unreg2 := svc2.activeQueries.Register(ActiveQueryMeta{
		TargetResourceID: 22, TargetDisplayName: "DB", Engine: "postgresql", Database: "app",
		ActorType: model.ActiveQueryActorOperator, ActorUserID: u64Ptr(7), OwnerUserID: u64Ptr(7),
	}, func() { canceled2.Store(true) })
	defer unreg2()

	if _, err := svc2.KillActiveQuery(context.Background(), AuthenticatedUser{ID: 7, Role: "editor"}, id2, ""); err != nil || !canceled2.Load() {
		t.Fatalf("failing-audit kill failed: err=%v canceled=%v", err, canceled2.Load())
	}
}

type activeQueryPolicyReader struct{}

func (activeQueryPolicyReader) ListByTarget(context.Context, uint64) ([]model.ResultDisclosurePolicy, error) {
	return nil, nil
}
func (activeQueryPolicyReader) GetByScope(context.Context, uint64, string, string, string, string) (model.ResultDisclosurePolicy, error) {
	return model.ResultDisclosurePolicy{}, nil
}

func TestQueryExecutionService_PGClaimedActiveQueryKill(t *testing.T) {
	target := model.QueryTarget{
		ResourceID:      31,
		ResourceName:    "billing-pg",
		DisplayName:     "Billing PG Staging",
		EnvironmentSlug: "staging",
		ResourceType:    model.ResourceTypeDatabaseInstance,
		ConnectionContext: model.QueryTargetConnectionContext{
			Environment: "Staging",
			Engine:      "postgresql",
			Host:        "pg.internal",
			Port:        5432,
		},
	}
	repo := &fakeExecRepo{
		credentials: map[uint64]model.QueryCredentialMetadata{
			31: {
				ResourceID:        31,
				DatabaseName:      "billing",
				DefaultSchema:     "public",
				Engine:            "postgresql",
				CredentialRef:     "PG_BILLING_RO",
				Enabled:           true,
				EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
			},
		},
	}
	started := make(chan struct{})
	svc := NewQueryExecutionService(
		fakeTargetRepo{targets: []model.QueryTarget{target}},
		repo,
		&fakeResolver{dsns: map[string]string{"PG_BILLING_RO": "postgres://ro:pw@pg.internal:5432/billing?sslmode=disable"}},
		nil,
		NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}),
		fixedClock{now: time.Date(2026, 12, 6, 12, 45, 0, 0, time.UTC)},
		nil,
		nil,
	).WithPGClaimOrchestration(activeQueryPolicyReader{}).WithPGHTTPEntries()
	svc.pgOutcomeFn = func(ctx context.Context, _ PGDisclosureInput) (*PGDisclosedResult, *PGAttemptEvidence, error) {
		close(started)
		<-ctx.Done()
		return nil, &PGAttemptEvidence{Stage: PGStageExecute, Status: model.QueryExecutionCancelled, RemoteState: model.QueryExecutionRemoteStopped}, ctx.Err()
	}

	done := make(chan error, 1)
	go func() {
		ctx := WithActiveQueryMachinePrincipalName(context.Background(), "alice-personal-mcp")
		_, err := svc.ExecutePGClaimed(ctx, model.QueryExecutionIdentity{
			Kind:            model.QueryExecutionActorMachine,
			ID:              91,
			PersonalOwnerID: 7,
		}, 31, PGClaimedExecuteRequest{
			ClientExecutionID: "pg-kill-test-1",
			Database:          "billing",
			Schema:            "analytics",
			Statement:         "SELECT 1 AS secret_pg_marker",
			Page:              1,
			PageSize:          10,
		})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for PG query to start")
	}

	// Owner 7 sees their personal MCP PostgreSQL query with database + schema + machine name.
	items, err := svc.ListActiveQueries(context.Background(), AuthenticatedUser{ID: 7, Role: "editor"})
	if err != nil || len(items) != 1 {
		t.Fatalf("owner PG items = %+v (err=%v), want 1", items, err)
	}
	it := items[0]
	if it.Engine != "postgresql" || it.Database != "billing" || it.Schema == nil || *it.Schema != "analytics" {
		t.Fatalf("unexpected PG scope: %+v", it)
	}
	if it.ActorType != model.ActiveQueryActorMachine || it.ActorMachinePrincipalID == nil || *it.ActorMachinePrincipalID != 91 ||
		it.ActorMachinePrincipalName == nil || *it.ActorMachinePrincipalName != "alice-personal-mcp" ||
		it.OwnerUserID == nil || *it.OwnerUserID != 7 || it.ActorUserID != nil {
		t.Fatalf("unexpected personal MCP actor fields: %+v", it)
	}

	// Owner 7 kills their own personal MCP PG query.
	if _, err := svc.KillActiveQuery(context.Background(), AuthenticatedUser{ID: 7, Role: "editor"}, it.ActiveID, "stop mcp"); err != nil {
		t.Fatalf("owner kill personal MCP PG query: %v", err)
	}

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("PG execution err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for killed PG query to exit")
	}

	if after, err := svc.ListActiveQueries(context.Background(), AuthenticatedUser{ID: 1, Role: "admin"}); err != nil || len(after) != 0 {
		t.Fatalf("after PG kill expected empty list, got %+v (err=%v)", after, err)
	}
}

func TestActiveQueryRegistry_ConcurrentAccess(t *testing.T) {
	reg := NewActiveQueryRegistry()
	now := time.Now().UTC()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		userID := uint64(i%4 + 1)
		wg.Add(1)
		go func(uid uint64) {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			id, unreg := reg.Register(ActiveQueryMeta{
				TargetResourceID: uid, TargetDisplayName: "DB", Engine: "mysql", Database: "db",
				ActorType: model.ActiveQueryActorOperator, ActorUserID: u64Ptr(uid), OwnerUserID: u64Ptr(uid),
				StartedAt: now,
			}, cancel)
			defer unreg()
			_ = reg.List(AuthenticatedUser{ID: uid, Role: "editor"}, now.Add(time.Second))
			_, _, _ = reg.Kill(AuthenticatedUser{ID: 1, Role: "admin"}, id, now)
			<-ctx.Done()
		}(userID)
	}
	wg.Wait()
	if items := reg.List(AuthenticatedUser{ID: 1, Role: "admin"}, now); len(items) != 0 {
		t.Fatalf("expected 0 active queries after concurrent test, got %d", len(items))
	}
}

func TestKillActiveQuery_IdempotentSingleAudit(t *testing.T) {
	auditRepo := &activeQueryChangesAuditRepo{fakeExecRepo: &fakeExecRepo{}}
	fixedNow := time.Date(2026, 12, 6, 13, 0, 0, 0, time.UTC)
	svc := NewQueryExecutionService(
		fakeTargetRepo{},
		auditRepo,
		&fakeResolver{},
		nil,
		NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}),
		fixedClock{now: fixedNow},
		nil,
		nil,
	)

	var cancelCalls atomic.Int32
	activeID, unregister := svc.activeQueries.Register(ActiveQueryMeta{
		TargetResourceID:  77,
		TargetDisplayName: "Prod MySQL",
		Engine:            "mysql",
		Database:          "orders",
		ActorType:         model.ActiveQueryActorOperator,
		ActorUserID:       u64Ptr(10),
		OwnerUserID:       u64Ptr(10),
		StartedAt:         fixedNow.Add(-2 * time.Second),
	}, func() {
		cancelCalls.Add(1)
	})
	defer unregister()

	firstAdmin := AuthenticatedUser{ID: 1, Role: "admin"}
	secondAdmin := AuthenticatedUser{ID: 2, Role: "admin"}

	res1, err := svc.KillActiveQuery(context.Background(), firstAdmin, activeID, "first kill")
	if err != nil {
		t.Fatalf("first KillActiveQuery failed: %v", err)
	}
	res2, err := svc.KillActiveQuery(context.Background(), secondAdmin, activeID, "duplicate kill")
	if err != nil {
		t.Fatalf("second KillActiveQuery failed: %v", err)
	}

	if cancelCalls.Load() != 1 {
		t.Fatalf("cancel invoked %d times, want 1", cancelCalls.Load())
	}
	if res1.KilledByUserID != firstAdmin.ID || res2.KilledByUserID != firstAdmin.ID {
		t.Fatalf("expected winning killedByUserId=%d on both calls, got res1=%+v res2=%+v", firstAdmin.ID, res1, res2)
	}
	if !res1.KilledAt.Equal(fixedNow) || !res2.KilledAt.Equal(fixedNow) {
		t.Fatalf("expected winning killedAt=%v on both calls, got res1=%v res2=%v", fixedNow, res1.KilledAt, res2.KilledAt)
	}

	auditRepo.mu.Lock()
	auditCount := len(auditRepo.killAudits)
	auditRepo.mu.Unlock()
	if auditCount != 1 {
		t.Fatalf("recorded %d kill audit events, want exactly 1", auditCount)
	}
}
