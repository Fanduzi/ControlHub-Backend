//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/readmodel"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
)

func TestPhase3_ControlPlaneReadModel_LinearizabilityAndReplicaEpochSync(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	storeA := readmodel.NewStore(db, readmodel.WithPollInterval(0))
	defer storeA.Close()
	storeB := readmodel.NewStore(db, readmodel.WithPollInterval(0))
	defer storeB.Close()

	userRepoA := mysql.NewUserRepository(db).WithReadModel(storeA)
	userRepoB := mysql.NewUserRepository(db).WithReadModel(storeB)
	authA := service.NewAuthService(userRepoA, "phase3-linearizability-secret")
	authB := service.NewAuthService(userRepoB, "phase3-linearizability-secret")

	machineRepoA := mysql.NewMachinePrincipalRepository(db).WithReadModel(storeA)
	machineSvcA := service.NewMachinePrincipalService(machineRepoA).WithPersonalQueries()

	resRepoA := mysql.NewResourceRepository(db).WithReadModel(storeA)

	// Load initial snapshots on both replicas.
	if _, err := storeA.Snapshot(ctx); err != nil {
		t.Fatalf("storeA initial Snapshot: %v", err)
	}
	if _, err := storeB.Snapshot(ctx); err != nil {
		t.Fatalf("storeB initial Snapshot: %v", err)
	}

	// Create a dedicated test admin user for linearizability checks.
	var roleID uint64
	if err := db.QueryRowContext(ctx, `SELECT id FROM roles WHERE name = 'admin' LIMIT 1`).Scan(&roleID); err != nil {
		t.Fatalf("find admin role: %v", err)
	}
	res, err := db.ExecContext(ctx, `INSERT INTO users (email, display_name, password_hash, role_id, is_active, authorization_version) VALUES (?, ?, ?, ?, 1, 1)`,
		"phase3-lin@example.com", "Phase 3 Lin", service.HashPasswordArgon2id("phase3-pass-123"), roleID)
	if err != nil {
		t.Fatalf("insert test user: %v", err)
	}
	uid, _ := res.LastInsertId()
	admin := &model.UserCredential{ID: uint64(uid), Email: "phase3-lin@example.com", RoleName: "admin", IsActive: true, AuthorizationVersion: 1}
	if _, err := storeA.Refresh(ctx); err != nil {
		t.Fatalf("refresh storeA: %v", err)
	}
	if _, err := storeB.Refresh(ctx); err != nil {
		t.Fatalf("refresh storeB: %v", err)
	}
	loginResp, err := authA.LoginContext(ctx, "phase3-lin@example.com", "phase3-pass-123")
	if err != nil {
		t.Fatalf("login test user: %v", err)
	}

	// 1. VerifyToken succeeds from lock-free snapshot on both replicas.
	uA, err := authA.VerifyTokenContext(ctx, loginResp.Token)
	if err != nil || uA.ID != admin.ID || uA.Role != "admin" {
		t.Fatalf("authA.VerifyTokenContext = (%+v, %v)", uA, err)
	}
	if _, err := authB.VerifyTokenContext(ctx, loginResp.Token); err != nil {
		t.Fatalf("authB.VerifyTokenContext = %v", err)
	}

	// 2. Machine credential issuance + immediate revocation AND external raw SQL
	// owner deactivation (0 ms staleness — mirrors cmd/bootstrap-admin and
	// e2e/personal-token-reactivation.spec.ts).
	issue, err := machineSvcA.Create(ctx, *uA, model.MachinePrincipalCreateRequest{
		Name:   "phase3-lin-machine",
		Scopes: []model.MachineScope{model.MachineScopeInventoryRead},
	})
	if err != nil {
		t.Fatalf("machineSvcA.Create: %v", err)
	}
	if _, err := machineSvcA.Authenticate(ctx, issue.Secret, model.MachineScopeInventoryRead); err != nil {
		t.Fatalf("machineSvcA.Authenticate before revoke: %v", err)
	}
	if err := machineSvcA.Revoke(ctx, *uA, issue.Credential.ID); err != nil {
		t.Fatalf("machineSvcA.Revoke: %v", err)
	}
	if _, err := machineSvcA.Authenticate(ctx, issue.Secret, model.MachineScopeInventoryRead); !errors.Is(err, service.ErrMachineCredentialRevoked) {
		t.Fatalf("post-revoke Authenticate err = %v, want ErrMachineCredentialRevoked", err)
	}

	personalIssue, err := machineSvcA.CreateOwn(ctx, *uA, model.PersonalMachinePrincipalCreateRequest{
		Name: "phase3-lin-personal",
	})
	if err != nil {
		t.Fatalf("machineSvcA.CreateOwned: %v", err)
	}
	if _, err := machineSvcA.Authenticate(ctx, personalIssue.Secret, model.MachineScopeGovernedSelect); err != nil {
		t.Fatalf("personal Authenticate before SQL deactivation: %v", err)
	}
	// Simulate an external process (e.g. cmd/bootstrap-admin or mysql CLI)
	// deactivating the owner directly in MySQL without notifying Go memory.
	if _, err := db.ExecContext(ctx, `UPDATE users SET is_active = 0, authorization_version = authorization_version + 1 WHERE id = ?`, admin.ID); err != nil {
		t.Fatalf("external SQL deactivate: %v", err)
	}
	if _, err := authA.VerifyTokenContext(ctx, loginResp.Token); !errors.Is(err, service.ErrInvalidToken) {
		t.Fatalf("VerifyToken after external SQL deactivate = %v, want ErrInvalidToken", err)
	}
	if _, err := machineSvcA.Authenticate(ctx, personalIssue.Secret, model.MachineScopeGovernedSelect); !errors.Is(err, service.ErrMachineCredentialRevoked) {
		t.Fatalf("personal Authenticate after external SQL deactivate = %v, want ErrMachineCredentialRevoked", err)
	}
	// Reactivating via external SQL bumps authorization_version again: the old
	// personal token MUST remain revoked!
	if _, err := db.ExecContext(ctx, `UPDATE users SET is_active = 1, authorization_version = authorization_version + 1 WHERE id = ?`, admin.ID); err != nil {
		t.Fatalf("external SQL reactivate: %v", err)
	}
	if _, err := machineSvcA.Authenticate(ctx, personalIssue.Secret, model.MachineScopeGovernedSelect); !errors.Is(err, service.ErrMachineCredentialRevoked) {
		t.Fatalf("personal Authenticate after external SQL reactivate = %v, want ErrMachineCredentialRevoked", err)
	}
	loginResp, err = authA.LoginContext(ctx, "phase3-lin@example.com", "phase3-pass-123")
	if err != nil {
		t.Fatalf("re-login after external SQL reactivate: %v", err)
	}

	// 3. Separate repository instance (constructed without WithReadModel, e.g.
	// admin CLI or direct helper on the same *sql.DB) immediately notifies all
	// registered stores synchronously via readmodel.NotifyDB.
	standaloneUsers := mysql.NewUserRepository(db)
	if err := standaloneUsers.ChangeRole(admin.ID, "editor"); err != nil {
		t.Fatalf("standaloneUsers.ChangeRole: %v", err)
	}
	if _, err := authA.VerifyTokenContext(ctx, loginResp.Token); !errors.Is(err, service.ErrInvalidToken) {
		t.Fatalf("post-standalone ChangeRole VerifyToken = %v, want ErrInvalidToken", err)
	}
	if err := standaloneUsers.ChangeRole(admin.ID, "admin"); err != nil {
		t.Fatalf("standaloneUsers.ChangeRole restore: %v", err)
	}
	loginResp, err = authA.LoginContext(ctx, "phase3-lin@example.com", "phase3-pass-123")
	if err != nil {
		t.Fatalf("re-login after role restore: %v", err)
	}

	// 4. Resource create -> CMDB in-memory search -> Replica B SyncEpoch -> archive linearizability.
	var envID, ownerID uint64
	if err := db.QueryRowContext(ctx, `SELECT id FROM environments LIMIT 1`).Scan(&envID); err != nil {
		t.Fatalf("select env: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT id FROM owners LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("select owner: %v", err)
	}
	resRepoB := mysql.NewResourceRepository(db).WithReadModel(storeB)
	created, err := resRepoA.CreateResource(ctx, model.ResourceCreateInput{
		ResourceType:    model.ResourceTypeService,
		Name:            "phase3-rcu-search-needle",
		DisplayName:     "Phase 3 RCU Needle Service",
		EnvironmentID:   envID,
		OwnerID:         ownerID,
		LifecycleStatus: model.LifecycleStatusRunning,
		HealthStatus:    model.HealthStatusHealthy,
		Origin:          "manual",
	})
	if err != nil {
		t.Fatalf("CreateResource: %v", err)
	}
	found, total, err := resRepoA.ListResources(ctx, model.ResourceListQuery{Query: "rcu-search-needle", Page: 1, PageSize: 20})
	if err != nil || total != 1 || len(found) != 1 || found[0].ID != created.ID {
		t.Fatalf("ListResources search after create = (%v, total=%d, err=%v)", found, total, err)
	}
	if err := storeB.SyncEpoch(ctx); err != nil {
		t.Fatalf("storeB.SyncEpoch after create: %v", err)
	}
	foundB, totalB, err := resRepoB.ListResources(ctx, model.ResourceListQuery{Query: "rcu-search-needle", Page: 1, PageSize: 20})
	if err != nil || totalB != 1 || len(foundB) != 1 || foundB[0].ID != created.ID {
		t.Fatalf("Replica B ListResources search after SyncEpoch = (%v, total=%d, err=%v)", foundB, totalB, err)
	}
	if _, err := resRepoA.ArchiveResource(ctx, created.ID, "done"); err != nil {
		t.Fatalf("ArchiveResource: %v", err)
	}
	foundAfterArchive, totalAfterArchive, err := resRepoA.ListResources(ctx, model.ResourceListQuery{Query: "rcu-search-needle", Page: 1, PageSize: 20})
	if err != nil || totalAfterArchive != 0 || len(foundAfterArchive) != 0 {
		t.Fatalf("ListResources search after archive = (%v, total=%d, err=%v)", foundAfterArchive, totalAfterArchive, err)
	}

	// 5. User deactivation immediately invalidates on BOTH Replica A and Replica B
	// with 0 ms lag (even before SyncEpoch).
	if err := authA.SetUserActive(admin.ID, false); err != nil {
		t.Fatalf("authA.SetUserActive(false): %v", err)
	}
	if _, err := authA.VerifyTokenContext(ctx, loginResp.Token); !errors.Is(err, service.ErrInvalidToken) {
		t.Fatalf("Replica A post-deactivate VerifyToken = %v, want ErrInvalidToken", err)
	}
	if _, err := authB.VerifyTokenContext(ctx, loginResp.Token); !errors.Is(err, service.ErrInvalidToken) {
		t.Fatalf("Replica B post-deactivate VerifyToken = %v, want ErrInvalidToken", err)
	}
}

func TestPhase3_AuditGroupCommitter_RealMySQLConcurrentDurability(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	committer := mysql.NewAuditGroupCommitter(db, mysql.AuditGroupCommitConfig{
		Window:   2 * time.Millisecond,
		MaxBatch: 16,
	})
	defer committer.Close()

	repo := mysql.NewQueryExecutionRepository(db).WithAuditGroupCommitter(committer)

	var targetID, actorID uint64
	if err := db.QueryRowContext(ctx, `SELECT id FROM resources LIMIT 1`).Scan(&targetID); err != nil {
		t.Fatalf("select target resource: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT id FROM users LIMIT 1`).Scan(&actorID); err != nil {
		t.Fatalf("select actor user: %v", err)
	}

	var beforeAuditCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE event_type = 'query.executed' AND target_resource_id = ?`, targetID).Scan(&beforeAuditCount); err != nil {
		t.Fatalf("count before audits: %v", err)
	}

	const concurrency = 16
	ids := make([]uint64, concurrency)
	errs := make([]error, concurrency)
	var wg sync.WaitGroup
	wg.Add(concurrency)
	for i := range concurrency {
		go func(idx int) {
			defer wg.Done()
			rec := model.QueryExecutionRecord{
				TargetResourceID: targetID,
				ActorUserID:      actorID,
				Engine:           "mysql",
				StatementDigest:  fmt.Sprintf("digest-%02d", idx),
				StatementPreview: fmt.Sprintf("SELECT %d", idx),
				FullStatement:    fmt.Sprintf("SELECT %d", idx),
				Status:           model.QueryExecutionSuccess,
				RowCount:         1,
				DurationMs:       3,
			}
			ids[idx], errs[idx] = repo.InsertExecutionWithAudit(ctx, rec, "query.executed", "success")
		}(i)
	}
	wg.Wait()

	seen := make(map[uint64]bool, concurrency)
	for i := range concurrency {
		if errs[i] != nil {
			t.Fatalf("goroutine %d InsertExecutionWithAudit error = %v", i, errs[i])
		}
		if ids[i] == 0 {
			t.Fatalf("goroutine %d returned zero execution ID", i)
		}
		if seen[ids[i]] {
			t.Fatalf("duplicate execution ID %d", ids[i])
		}
		seen[ids[i]] = true

		// Verify the exact row committed durably in MySQL with its matching digest.
		var digest string
		if err := db.QueryRowContext(ctx, `SELECT statement_digest FROM query_executions WHERE id = ?`, ids[i]).Scan(&digest); err != nil {
			t.Fatalf("read committed execution %d: %v", ids[i], err)
		}
		wantDigest := fmt.Sprintf("digest-%02d", i)
		if digest != wantDigest {
			t.Fatalf("execution id=%d digest=%q, want %q (group commit ID mismatch!)", ids[i], digest, wantDigest)
		}
	}

	var afterAuditCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE event_type = 'query.executed' AND target_resource_id = ?`, targetID).Scan(&afterAuditCount); err != nil {
		t.Fatalf("count after audits: %v", err)
	}
	if afterAuditCount-beforeAuditCount != concurrency {
		t.Fatalf("committed audit events delta = %d, want %d", afterAuditCount-beforeAuditCount, concurrency)
	}
}

// TestPhase3_EmpiricalBenchmarks measures real MySQL 8.0 Before vs After
// latencies and throughput when CONTROLHUB_RUN_PERF_BENCH=1 is set.
func TestPhase3_EmpiricalBenchmarks(t *testing.T) {
	if os.Getenv("CONTROLHUB_RUN_PERF_BENCH") != "1" {
		t.Skip("set CONTROLHUB_RUN_PERF_BENCH=1 to run empirical MySQL 8.0 before/after benchmarks")
	}
	db := setupTestDB(t)
	ctx := context.Background()

	// Seed a test user and 200 resources to simulate realistic CMDB scale.
	var roleID, envID, ownerID uint64
	if err := db.QueryRowContext(ctx, `SELECT id FROM roles WHERE name = 'admin' LIMIT 1`).Scan(&roleID); err != nil {
		t.Fatalf("select role: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT id FROM environments LIMIT 1`).Scan(&envID); err != nil {
		t.Fatalf("select env: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT id FROM owners LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("select owner: %v", err)
	}
	uRes, err := db.ExecContext(ctx, `INSERT INTO users (email, display_name, password_hash, role_id, is_active, authorization_version) VALUES (?, ?, ?, ?, 1, 1)`,
		"bench-admin@example.com", "Bench Admin", service.HashPasswordArgon2id("bench-pass-123"), roleID)
	if err != nil {
		t.Fatalf("insert bench user: %v", err)
	}
	uid, _ := uRes.LastInsertId()

	rawResRepo := mysql.NewResourceRepository(db)
	for i := 0; i < 200; i++ {
		name := fmt.Sprintf("bench-svc-%03d", i)
		if i == 173 {
			name = "payments-ledger-primary"
		}
		if _, err := rawResRepo.CreateResource(ctx, model.ResourceCreateInput{
			ResourceType:    model.ResourceTypeService,
			Name:            name,
			DisplayName:     "Bench Service " + name,
			EnvironmentID:   envID,
			OwnerID:         ownerID,
			LifecycleStatus: model.LifecycleStatusRunning,
			HealthStatus:    model.HealthStatusHealthy,
			Origin:          "manual",
		}); err != nil {
			t.Fatalf("seed bench resource %d: %v", i, err)
		}
	}

	store := readmodel.NewStore(db, readmodel.WithPollInterval(0))
	defer store.Close()
	if _, err := store.Refresh(ctx); err != nil {
		t.Fatalf("initial store refresh: %v", err)
	}

	// 1. Auth VerifyToken: JOIN+hash vs PK-only + RCU Role lookup (0 ms lag durable auth)
	rawUserRepo := mysql.NewUserRepository(db)
	rcuUserRepo := mysql.NewUserRepository(db).WithReadModel(store)
	rawAuth := service.NewAuthService(rawUserRepo, "bench-secret")
	rcuAuth := service.NewAuthService(rcuUserRepo, "bench-secret")
	loginResp, err := rawAuth.LoginContext(ctx, "bench-admin@example.com", "bench-pass-123")
	if err != nil {
		t.Fatalf("bench login: %v", err)
	}

	const authN = 200
	t0 := time.Now()
	for range authN {
		if _, err := rawAuth.VerifyTokenContext(ctx, loginResp.Token); err != nil {
			t.Fatal(err)
		}
	}
	rawAuthAvg := time.Since(t0) / authN

	t0 = time.Now()
	for range authN {
		if _, err := rcuAuth.VerifyTokenContext(ctx, loginResp.Token); err != nil {
			t.Fatal(err)
		}
	}
	rcuAuthAvg := time.Since(t0) / authN
	t.Logf("BENCH Auth.VerifyToken (live durable): join_with_hash=%v/op vs pk_rcu_role=%v/op (speedup=%.2fx)", rawAuthAvg, rcuAuthAvg, float64(rawAuthAvg)/float64(rcuAuthAvg))

	// 2. Overview Summary: Live MySQL vs Epoch-Cached RCU Overview
	rawRelRepo := mysql.NewRelationRepository(db)
	rcuResRepo := mysql.NewResourceRepository(db).WithReadModel(store)
	rawResSvc := service.NewResourceService(rawResRepo, rawRelRepo)
	rcuResSvc := service.NewResourceService(rcuResRepo, rawRelRepo).WithReadModelVersion(store.Version)
	// Warm RCU overview once.
	if _, err := rcuResSvc.GetOverviewSummary(ctx, nil); err != nil {
		t.Fatal(err)
	}

	const ovN = 50
	t0 = time.Now()
	for range ovN {
		if _, err := rawResSvc.GetOverviewSummary(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	rawOvAvg := time.Since(t0) / ovN

	const rcuOvN = 5000
	t0 = time.Now()
	for range rcuOvN {
		if _, err := rcuResSvc.GetOverviewSummary(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	rcuOvAvg := time.Since(t0) / rcuOvN
	t.Logf("BENCH OverviewSummary (200+ CIs): live_mysql=%v/op vs rcu_cached=%v/op (speedup=%.1fx)", rawOvAvg, rcuOvAvg, float64(rawOvAvg)/float64(rcuOvAvg))

	// 3. CMDB Search (12-way LIKE vs RCU SearchResourceIDs + Epoch-Cached ResourceService.List)
	const searchN = 50
	t0 = time.Now()
	for range searchN {
		if _, _, err := rawResSvc.List(ctx, model.ResourceListQuery{Query: "payments-ledger", Page: 1, PageSize: 20}); err != nil {
			t.Fatal(err)
		}
	}
	rawSearchAvg := time.Since(t0) / searchN

	// Warm once, then measure epoch-cached hit latency.
	if _, _, err := rcuResSvc.List(ctx, model.ResourceListQuery{Query: "payments-ledger", Page: 1, PageSize: 20}); err != nil {
		t.Fatal(err)
	}
	const rcuSearchN = 5000
	t0 = time.Now()
	for range rcuSearchN {
		if _, _, err := rcuResSvc.List(ctx, model.ResourceListQuery{Query: "payments-ledger", Page: 1, PageSize: 20}); err != nil {
			t.Fatal(err)
		}
	}
	rcuSearchAvg := time.Since(t0) / rcuSearchN

	const missSearchN = 5000
	t0 = time.Now()
	for range missSearchN {
		if _, _, err := rcuResRepo.ListResources(ctx, model.ResourceListQuery{Query: "no-such-needle-xyz", Page: 1, PageSize: 20}); err != nil {
			t.Fatal(err)
		}
	}
	rcuMissAvg := time.Since(t0) / missSearchN
	t.Logf("BENCH CMDB Search (200+ CIs): live_12way_like=%v/op vs rcu_cached_hit=%v/op (%.1fx) | rcu_miss=%v/op (%.1fx)",
		rawSearchAvg, rcuSearchAvg, float64(rawSearchAvg)/float64(rcuSearchAvg), rcuMissAvg, float64(rawSearchAvg)/float64(rcuMissAvg))

	// 4. Synchronous AuditGroupCommitter vs Direct Single-Tx at 32 concurrency
	var targetID uint64
	if err := db.QueryRowContext(ctx, `SELECT id FROM resources LIMIT 1`).Scan(&targetID); err != nil {
		t.Fatal(err)
	}
	directExecRepo := mysql.NewQueryExecutionRepository(db)
	committer := mysql.NewAuditGroupCommitter(db)
	defer committer.Close()
	groupedExecRepo := mysql.NewQueryExecutionRepository(db).WithAuditGroupCommitter(committer)

	runAuditBurst := func(repo *mysql.QueryExecutionRepository, workers, perWorker int) (time.Duration, float64) {
		start := time.Now()
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := range workers {
			go func(wid int) {
				defer wg.Done()
				for i := range perWorker {
					rec := model.QueryExecutionRecord{
						TargetResourceID: targetID,
						ActorUserID:      uint64(uid),
						Engine:           "mysql",
						StatementDigest:  fmt.Sprintf("b-%d-%d", wid, i),
						StatementPreview: "SELECT 1",
						Status:           model.QueryExecutionSuccess,
						RowCount:         1,
						DurationMs:       1,
					}
					if _, err := repo.InsertExecutionWithAudit(ctx, rec, "query.executed", "success"); err != nil {
						t.Errorf("InsertExecutionWithAudit: %v", err)
					}
				}
			}(w)
		}
		wg.Wait()
		dur := time.Since(start)
		return dur, float64(workers*perWorker) / dur.Seconds()
	}

	directDur, directOPS := runAuditBurst(directExecRepo, 32, 10)
	groupedDur, groupedOPS := runAuditBurst(groupedExecRepo, 32, 10)
	t.Logf("BENCH Execution+Audit Commit (32c x 10 = 320 commits): direct=%v (%.0f commits/s) vs group_commit=%v (%.0f commits/s, speedup=%.1fx)",
		directDur, directOPS, groupedDur, groupedOPS, groupedOPS/directOPS)
}
