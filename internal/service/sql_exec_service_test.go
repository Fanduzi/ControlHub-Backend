package service

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqlexec"
	"github.com/fan/controlhub/internal/sqllint"
)

func newTestExecKeyring(t *testing.T) *credvault.Keyring {
	t.Helper()
	var key [credvault.KeySizeBytes]byte
	if _, err := rand.Read(key[:]); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	kr, err := credvault.NewKeyring("k1", key[:], nil)
	if err != nil {
		t.Fatalf("new keyring: %v", err)
	}
	return kr
}

type stubDBExecCredRepo struct {
	creds          map[uint64]model.DBExecCredentialRecord
	liveRes        map[uint64]DBExecLiveResourceInfo
	nextID         uint64
	lastUpdateIn   DBExecCredentialUpdateInput
	lastTestAudit  bool
	testAuditCount int
}

func (r *stubDBExecCredRepo) ListCredentials(context.Context) ([]model.DBExecCredential, error) {
	out := make([]model.DBExecCredential, 0, len(r.creds))
	for _, c := range r.creds {
		out = append(out, c.DBExecCredential)
	}
	return out, nil
}

func (r *stubDBExecCredRepo) ListScopedEnabledCredentials(_ context.Context, resourceID *uint64) ([]model.DBExecCredentialSummary, error) {
	out := make([]model.DBExecCredentialSummary, 0, len(r.creds))
	for _, c := range r.creds {
		if !c.Enabled {
			continue
		}
		if resourceID != nil && c.ResourceID != *resourceID {
			continue
		}
		if info, ok := r.liveRes[c.ResourceID]; ok && info.Archived {
			continue
		}
		out = append(out, model.DBExecCredentialSummary{
			ID:                  c.ID,
			Name:                c.Name,
			ResourceID:          c.ResourceID,
			ResourceName:        c.ResourceName,
			Engine:              c.Engine,
			AllowedDatabases:    c.AllowedDatabases,
			AllowedModes:        c.AllowedModes,
			MaxDMLRowsPerChange: c.MaxDMLRowsPerChange,
			Enabled:             c.Enabled,
		})
	}
	return out, nil
}

func (r *stubDBExecCredRepo) GetCredentialByID(_ context.Context, id uint64) (*model.DBExecCredentialRecord, error) {
	c, ok := r.creds[id]
	if !ok {
		return nil, ErrDBExecCredentialNotFound
	}
	cp := c
	return &cp, nil
}

func (r *stubDBExecCredRepo) GetLiveResourceInfo(_ context.Context, resourceID uint64) (*DBExecLiveResourceInfo, error) {
	info, ok := r.liveRes[resourceID]
	if !ok {
		return nil, nil
	}
	cp := info
	return &cp, nil
}

func (r *stubDBExecCredRepo) CreateCredentialWithAudit(_ context.Context, _ uint64, rec model.DBExecCredentialRecord, now time.Time) (model.DBExecCredential, error) {
	r.nextID++
	rec.ID = r.nextID
	rec.Version = 1
	rec.PolicyVersion = 1
	rec.RotatedAt = now
	rec.CreatedAt = now
	rec.UpdatedAt = now
	r.creds[rec.ID] = rec
	return rec.DBExecCredential, nil
}

func (r *stubDBExecCredRepo) UpdateCredentialWithAudit(_ context.Context, actorID, id uint64, in DBExecCredentialUpdateInput) (model.DBExecCredential, error) {
	r.lastUpdateIn = in
	cur, ok := r.creds[id]
	if !ok {
		return model.DBExecCredential{}, ErrDBExecCredentialNotFound
	}
	cur.Name = in.Name
	cur.BoundHost = in.BoundHost
	cur.BoundPort = in.BoundPort
	cur.AllowedDatabases = in.AllowedDatabases
	cur.AllowedModes = in.AllowedModes
	cur.MaxDMLRowsPerChange = in.MaxDMLRowsPerChange
	cur.Enabled = in.Enabled
	cur.Version++
	if in.PolicyChanged {
		cur.PolicyVersion++
	}
	if in.NewCiphertext != nil {
		cur.DSNCiphertext = *in.NewCiphertext
		cur.KeyID = *in.NewKeyID
	}
	cur.UpdatedByUserID = &actorID
	cur.UpdatedAt = in.Now
	r.creds[id] = cur
	return cur.DBExecCredential, nil
}

func (r *stubDBExecCredRepo) DeleteCredentialWithAudit(_ context.Context, _ uint64, id uint64) error {
	delete(r.creds, id)
	return nil
}

func (r *stubDBExecCredRepo) RecordCredentialTestAudit(_ context.Context, _, _, _ uint64, _, _ string, reachable bool) error {
	r.lastTestAudit = reachable
	r.testAuditCount++
	return nil
}

type stubSQLExecPlanRepo struct {
	parent    SQLExecPlanCompileParent
	savedIn   *SQLExecPlanSaveInput
	savedPlan model.ChangeSQLExecutionPlan
}

func (r *stubSQLExecPlanRepo) GetPlanCompileParent(context.Context, uint64, *uint64) (SQLExecPlanCompileParent, error) {
	return r.parent, nil
}

func (r *stubSQLExecPlanRepo) ValidatePlanTargetBinding(context.Context, SQLExecPlanCompileParent, uint64) error {
	return nil
}

func (r *stubSQLExecPlanRepo) ListExecutionPlans(context.Context, uint64, int, int) ([]model.ChangeSQLExecutionPlan, int, *string, error) {
	if r.savedPlan.ID == 0 {
		return []model.ChangeSQLExecutionPlan{}, 0, r.parent.EnvironmentTier, nil
	}
	return []model.ChangeSQLExecutionPlan{r.savedPlan}, 1, r.parent.EnvironmentTier, nil
}

func (r *stubSQLExecPlanRepo) SaveExecutionPlanWithAudit(_ context.Context, actor AuthenticatedUser, changeID uint64, in SQLExecPlanSaveInput) (model.ChangeSQLExecutionPlan, error) {
	cp := in
	r.savedIn = &cp
	preID := in.PrecheckID
	if preID == 0 {
		preID = 99
	}
	sha := sqlexec.ComputePlanSHA256(sqlexec.PlanHashInput{
		ChangeRequestID:             changeID,
		PrecheckID:                  preID,
		ChangeSpecSHA256:            in.ExpectedChangeSpecSHA256,
		OriginalSQLSHA256:           in.OriginalSQLSHA256,
		PhysicalEngine:              in.PhysicalEngine,
		ServerFlavor:                in.ServerFlavor,
		EngineVersionMajorMinor:     sqlexec.ExtractEngineVersionMajorMinor(in.EngineVersion),
		TargetResourceID:            in.TargetResourceID,
		TargetEnvironmentTier:       in.TargetEnvironmentTier,
		DatabaseName:                in.DatabaseName,
		SchemaName:                  in.SchemaName,
		ExecCredentialID:            in.ExecCredentialID,
		ExecCredentialPolicyVersion: in.ExecCredentialPolicyVersion,
		ExecutionMode:               in.ExecutionMode,
		RenderedSteps:               in.RenderedSteps,
		Bounds:                      in.Bounds,
	})
	plan := model.ChangeSQLExecutionPlan{
		ID:                          10,
		ChangeRequestID:             changeID,
		PrecheckID:                  preID,
		ChangeSpecSHA256:            in.ExpectedChangeSpecSHA256,
		OriginalSQLSHA256:           in.OriginalSQLSHA256,
		PlanSHA256:                  sha,
		PhysicalEngine:              in.PhysicalEngine,
		ServerFlavor:                in.ServerFlavor,
		EngineVersion:               in.EngineVersion,
		TargetResourceID:            in.TargetResourceID,
		TargetEnvironmentTier:       in.TargetEnvironmentTier,
		DatabaseName:                in.DatabaseName,
		SchemaName:                  in.SchemaName,
		ExecCredentialID:            in.ExecCredentialID,
		ExecCredentialPolicyVersion: in.ExecCredentialPolicyVersion,
		ExecutionMode:               in.ExecutionMode,
		RenderedSteps:               in.RenderedSteps,
		Bounds:                      in.Bounds,
		ExternalAudit:               in.ExternalAudit,
		CreatedByUserID:             actor.ID,
		CreatedAt:                   in.Now,
	}
	r.savedPlan = plan
	return plan, nil
}

type stubDeltaScopeAuditor struct {
	resp *model.SQLExecExternalAudit
}

func (a *stubDeltaScopeAuditor) Audit(context.Context, string, string, string, string) *model.SQLExecExternalAudit {
	return a.resp
}

type stubStepUpVerifier struct {
	proof    string
	err      error
	called   int
	lastCode string
}

func (v *stubStepUpVerifier) VerifyStepUpTOTP(_ context.Context, _ uint64, code string) (string, error) {
	v.called++
	v.lastCode = code
	if v.err != nil {
		return "", v.err
	}
	if code == "" {
		return "", ErrDBRemediationStepUpRequired
	}
	return v.proof, nil
}

func (v *stubStepUpVerifier) IsUserMFAEnabled(context.Context, uint64) (bool, error) {
	return true, nil
}

type stubSQLExecRepo struct {
	preflight         SQLExecAdmitPreflight
	admitProof        string
	reconcileProof    string
	claimed           *SQLExecClaimedRun
	dispatchCtx       *SQLExecDispatchContext
	loadDispatchFn    func(context.Context, uint64) (*SQLExecDispatchContext, error)
	renewFn           func(context.Context, uint64, string, uint64, time.Duration) (bool, error)
	finalized         *SQLExecFinalizeInput
	sweptCount        int
	controlReq        *model.ChangeSQLExecutionControlRequest
	rollbackCtx       *SQLExecRollbackContext
	rollbackBeginErr  error
	rollbackBeginCnt  int
	rollbackFin       *SQLExecRollbackFinalizeInput
	rollbackFinCtxErr error
	pollResult        SQLExecControlPollResult
}

func (r *stubSQLExecRepo) GetAdmitPreflight(context.Context, uint64) (SQLExecAdmitPreflight, error) {
	return r.preflight, nil
}

func (r *stubSQLExecRepo) GetExecutionByChangeID(context.Context, uint64) (model.ChangeSQLExecution, *string, string, error) {
	return model.ChangeSQLExecution{ID: 1, Status: model.SQLExecStatusQueued}, r.preflight.ParentEnvironmentTier, r.preflight.TargetEnvironmentTier, nil
}

func (r *stubSQLExecRepo) AdmitExecutionWithAudit(_ context.Context, _ AuthenticatedUser, changeID uint64, _ model.ChangeSQLExecutionAdmitRequest, proof string) (model.ChangeSQLExecution, error) {
	r.admitProof = proof
	return model.ChangeSQLExecution{ID: 1, ChangeRequestID: changeID, Status: model.SQLExecStatusQueued}, nil
}

func (r *stubSQLExecRepo) ReconcileUnknownExecutionWithAudit(_ context.Context, _ AuthenticatedUser, changeID uint64, finalOutcome, note, proof string) (model.ChangeSQLExecution, error) {
	r.reconcileProof = proof
	return model.ChangeSQLExecution{ID: 1, ChangeRequestID: changeID, Status: finalOutcome, ReconciliationNote: &note}, nil
}

func (r *stubSQLExecRepo) ClaimNextQueuedExecution(context.Context, string, time.Duration) (*SQLExecClaimedRun, error) {
	c := r.claimed
	r.claimed = nil
	return c, nil
}

func (r *stubSQLExecRepo) LoadDispatchContext(ctx context.Context, execID uint64) (*SQLExecDispatchContext, error) {
	if r.loadDispatchFn != nil {
		return r.loadDispatchFn(ctx, execID)
	}
	return r.dispatchCtx, nil
}

func (r *stubSQLExecRepo) RenewExecutionLease(ctx context.Context, execID uint64, token string, epoch uint64, ttl time.Duration) (bool, error) {
	if r.renewFn != nil {
		return r.renewFn(ctx, execID, token, epoch, ttl)
	}
	return true, nil
}

func (r *stubSQLExecRepo) FinalizeExecutionWithAudit(_ context.Context, in SQLExecFinalizeInput) error {
	cp := in
	r.finalized = &cp
	return nil
}

func (r *stubSQLExecRepo) SweepExpiredRunningExecutions(context.Context) (int, error) {
	return r.sweptCount, nil
}

func (r *stubSQLExecRepo) ControlExecutionWithAudit(_ context.Context, _ AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionControlRequest) (model.ChangeSQLExecution, error) {
	cp := req
	r.controlReq = &cp
	return model.ChangeSQLExecution{ID: 1, ChangeRequestID: changeID, Status: model.SQLExecStatusPaused, ControlSignal: req.Action, SignalSeq: 1}, nil
}

func (r *stubSQLExecRepo) GetRollbackContext(context.Context, uint64) (*SQLExecRollbackContext, error) {
	if r.rollbackCtx == nil {
		return nil, ErrSQLExecNotFound
	}
	return r.rollbackCtx, nil
}

func (r *stubSQLExecRepo) BeginRollbackWithAudit(_ context.Context, _ AuthenticatedUser, changeID uint64, _, _ string, _ time.Duration) (*SQLExecRollbackLock, error) {
	r.rollbackBeginCnt++
	if r.rollbackBeginErr != nil {
		return nil, r.rollbackBeginErr
	}
	if r.rollbackCtx == nil {
		return nil, ErrSQLExecNotFound
	}
	return &SQLExecRollbackLock{
		ExecutionID:     r.rollbackCtx.Execution.ID,
		ChangeRequestID: changeID,
		ExecutionKey:    r.rollbackCtx.Execution.ExecutionKey,
		PreviousStatus:  r.rollbackCtx.Execution.Status,
		LeaseToken:      "0123456789abcdef0123456789abcdef",
		AttemptEpoch:    r.rollbackCtx.Execution.AttemptEpoch + 1,
		StepOrdinal:     2,
		Plan:            r.rollbackCtx.Plan,
		Credential:      r.rollbackCtx.Credential,
		RecoveryCoords:  *r.rollbackCtx.Execution.RecoveryCoords,
	}, nil
}

func (r *stubSQLExecRepo) FinalizeRollbackWithAudit(ctx context.Context, _ AuthenticatedUser, in SQLExecRollbackFinalizeInput) (model.ChangeSQLExecution, error) {
	cp := in
	r.rollbackFin = &cp
	r.rollbackFinCtxErr = ctx.Err()
	st := model.SQLExecStatusRolledBack
	if in.Outcome == model.SQLExecStatusUnknown {
		st = model.SQLExecStatusUnknown
	} else if in.Outcome == model.SQLExecStatusFailed {
		st = in.PreviousStatus
	}
	return model.ChangeSQLExecution{ID: in.ExecutionID, ChangeRequestID: in.ChangeRequestID, Status: st}, nil
}

func (r *stubSQLExecRepo) ApproveCutoverWithAudit(_ context.Context, _ AuthenticatedUser, changeID uint64, _ string) (model.ChangeSQLExecution, error) {
	return model.ChangeSQLExecution{ID: 1, ChangeRequestID: changeID, Status: model.SQLExecStatusAwaitingCutover, ControlSignal: model.SQLExecSignalApproveCutover, SignalSeq: 1}, nil
}

func (r *stubSQLExecRepo) EnqueueFlashbackPlanWithAudit(_ context.Context, _ AuthenticatedUser, _ uint64) (model.ChangeSQLExecutionFlashbackPlanResponse, error) {
	return model.ChangeSQLExecutionFlashbackPlanResponse{ExecutionID: 1, ExecutionKey: "SQLEXEC-000001", Status: "queued"}, nil
}

func (r *stubSQLExecRepo) HasActiveRunnerForTarget(context.Context, uint64, uint64, string) (bool, error) {
	return true, nil
}

func (r *stubSQLExecRepo) BeginMySQLFlashbackRollbackWithAudit(_ context.Context, _ AuthenticatedUser, changeID uint64, _, _, _ string) (model.ChangeSQLExecution, error) {
	return model.ChangeSQLExecution{ID: 1, ChangeRequestID: changeID, Status: model.SQLExecStatusQueued, Engine: model.DBExecEngineMySQL}, nil
}

func (r *stubSQLExecRepo) PollExecutionControlAndFreeze(context.Context, uint64, string, uint64) (SQLExecControlPollResult, error) {
	return r.pollResult, nil
}

func (r *stubSQLExecRepo) UpdateExecutionProgress(context.Context, SQLExecProgressInput) error {
	return nil
}

func (r *stubSQLExecRepo) UpdateStepStatus(context.Context, SQLExecStepUpdateInput) error {
	return nil
}

func (r *stubSQLExecRepo) ListActiveGhostExecutionsForTarget(context.Context, uint64) ([]ActiveGhostExecutionRef, error) {
	return nil, nil
}

func TestDBExecCredentialServiceLifecycleAndPolicyVersion(t *testing.T) {
	kr := newTestExecKeyring(t)
	repo := &stubDBExecCredRepo{
		creds: make(map[uint64]model.DBExecCredentialRecord),
		liveRes: map[uint64]DBExecLiveResourceInfo{
			7: {
				ResourceID:      7,
				ResourceName:    "orders-db",
				ResourceType:    "database_instance",
				EnvironmentID:   1,
				EnvironmentTier: model.EnvironmentTierStaging,
				ProfileEngine:   "mysql",
				ProfileHost:     "10.10.0.5",
				ProfilePort:     3306,
			},
		},
	}
	cfg := config.SQLExecConfig{IsProduction: false, AllowPrivate: true}
	svc := NewDBExecCredentialService(repo, kr, cfg, nil).WithProbeFunc(func(context.Context, string, string, string, sqlexec.DSNPolicy, sqlexec.TargetPin) (sqlexec.CredentialProbeResult, error) {
		return sqlexec.CredentialProbeResult{Engine: "mysql", ServerFlavor: "mysql", EngineVersion: "8.0.40"}, nil
	})

	admin := AuthenticatedUser{
		ID:          1,
		Role:        "admin",
		AccessMode:  model.AccessModeGlobal,
		AccessScope: model.AccessScope{Unrestricted: true},
	}
	scopedAdmin := AuthenticatedUser{
		ID:         2,
		Role:       "admin",
		AccessMode: model.AccessModeScoped,
	}

	if _, err := svc.ListCredentials(context.Background(), scopedAdmin); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("scoped admin should be forbidden, got %v", err)
	}

	// Reject system DB in allowlist.
	if _, err := svc.CreateCredential(context.Background(), admin, model.DBExecCredentialCreateRequest{
		Name:             "bad-sys",
		ResourceID:       7,
		Engine:           "mysql",
		AllowedDatabases: []string{"mysql"},
		AllowedModes:     []string{model.SQLExecModeDMLSingleTX},
		DSN:              "app:pw@tcp(10.10.0.5:3306)/appdb",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("expected ErrValidationFailed for system db, got %v", err)
	}

	// Create valid credential.
	created, err := svc.CreateCredential(context.Background(), admin, model.DBExecCredentialCreateRequest{
		Name:             "orders-writer",
		ResourceID:       7,
		Engine:           "mysql",
		AllowedDatabases: []string{"appdb"},
		AllowedModes:     []string{model.SQLExecModeDMLSingleTX},
		DSN:              "app:pw@tcp(10.10.0.5:3306)/appdb",
	})
	if err != nil {
		t.Fatalf("create credential: %v", err)
	}
	if created.PolicyVersion != 1 || created.BoundHost != "10.10.0.5" || created.BoundPort != 3306 {
		t.Fatalf("unexpected created credential: %+v", created)
	}

	// Name-only edit does NOT bump policy_version.
	renamed := "orders-writer-v2"
	u1, err := svc.UpdateCredential(context.Background(), admin, created.ID, model.DBExecCredentialUpdateRequest{Name: &renamed})
	if err != nil {
		t.Fatalf("rename update: %v", err)
	}
	if u1.PolicyVersion != 1 || u1.Version != 2 {
		t.Fatalf("expected version=2 policy_version=1 on rename, got v=%d pv=%d", u1.Version, u1.PolicyVersion)
	}

	// Database allowlist edit DOES bump policy_version.
	newDBs := []string{"appdb", "billing"}
	u2, err := svc.UpdateCredential(context.Background(), admin, created.ID, model.DBExecCredentialUpdateRequest{AllowedDatabases: &newDBs})
	if err != nil {
		t.Fatalf("policy update: %v", err)
	}
	if u2.PolicyVersion != 2 || u2.Version != 3 {
		t.Fatalf("expected version=3 policy_version=2 on allowlist change, got v=%d pv=%d", u2.Version, u2.PolicyVersion)
	}

	// Test credential connectivity.
	res, err := svc.TestCredential(context.Background(), admin, created.ID)
	if err != nil || !res.Reachable || res.EngineVersion != "8.0.40" || repo.testAuditCount != 1 {
		t.Fatalf("unexpected test result: %+v err=%v audits=%d", res, err, repo.testAuditCount)
	}
}

func TestSQLExecPlanServiceCompileAndDeltaScopeGate(t *testing.T) {
	kr := newTestExecKeyring(t)
	secretRef := "0123456789abcdef0123456789abcdef"
	ct, kid, err := kr.EncryptContext(context.Background(), DBExecCredentialAAD(secretRef), "app:pw@tcp(10.10.0.5:3306)/appdb")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	credRepo := &stubDBExecCredRepo{
		creds: map[uint64]model.DBExecCredentialRecord{
			1: {
				DBExecCredential: model.DBExecCredential{
					ID:                  1,
					Name:                "orders-writer",
					ResourceID:          7,
					Engine:              "mysql",
					BoundHost:           "10.10.0.5",
					BoundPort:           3306,
					AllowedDatabases:    []string{"appdb"},
					AllowedModes:        []string{model.SQLExecModeDMLSingleTX},
					MaxDMLRowsPerChange: 500,
					KeyID:               kid,
					Enabled:             true,
					PolicyVersion:       2,
				},
				SecretRef:     secretRef,
				DSNCiphertext: ct,
			},
		},
		liveRes: map[uint64]DBExecLiveResourceInfo{
			7: {
				ResourceID:      7,
				ResourceType:    "database_instance",
				EnvironmentTier: model.EnvironmentTierStaging,
				ProfileEngine:   "mysql",
				ProfileHost:     "10.10.0.5",
				ProfilePort:     3306,
			},
		},
	}
	tier := model.EnvironmentTierStaging
	planRepo := &stubSQLExecPlanRepo{
		parent: SQLExecPlanCompileParent{
			ChangeID:         42,
			ChangeType:       model.ChangeTypeDatabaseDML,
			ChangeStatus:     model.ChangeStatusDraft,
			ChangeSpecSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			EnvironmentTier:  &tier,
		},
	}

	fakeMeta := sqlexec.TableSafetyMetadata{
		Engine:             "mysql",
		ServerFlavor:       "mysql",
		EngineVersion:      "8.0.40",
		DatabaseName:       "appdb",
		TableName:          "orders",
		Exists:             true,
		IsBaseTable:        true,
		StorageEngine:      "InnoDB",
		PrimaryKeyColumns:  []string{"id"},
		PrimaryKeyDataType: "int64",
		Columns: map[string]sqlexec.ColumnMeta{
			"id":     {Name: "id", DataType: "bigint"},
			"status": {Name: "status", DataType: "varchar"},
		},
	}

	actor := AuthenticatedUser{ID: 5, Role: "editor"}
	cfg := config.SQLExecConfig{IsProduction: false, AllowPrivate: true}

	// DeltaScope reject blocks plan compilation.
	rejectAud := &stubDeltaScopeAuditor{resp: &model.SQLExecExternalAudit{
		Provider: "deltascope",
		Status:   "audited",
		Verdict:  "reject",
		Summary:  &model.SQLExecExternalAuditSummary{Statements: 1, Blockers: 1},
	}}
	svcReject := NewSQLExecPlanService(planRepo, credRepo, kr, cfg, rejectAud, nil).WithTableInspector(
		func(context.Context, string, string, string, string, string, sqlexec.DSNPolicy, sqlexec.TargetPin) (sqlexec.TableSafetyMetadata, error) {
			return fakeMeta, nil
		},
	)
	if _, err := svcReject.CompileAndAttach(context.Background(), actor, 42, model.ChangeSQLExecutionPlanCreateRequest{
		SQL:              "UPDATE orders SET status = 'archived' WHERE id IN (1, 2)",
		ExecCredentialID: 1,
		DatabaseName:     "appdb",
	}); !errors.Is(err, ErrSQLExecPlanRejected) {
		t.Fatalf("expected ErrSQLExecPlanRejected on DeltaScope reject, got %v", err)
	}

	// DeltaScope pass attaches externalAudit and produces deterministic plan_sha256.
	passAud := &stubDeltaScopeAuditor{resp: &model.SQLExecExternalAudit{
		Provider: "deltascope",
		Status:   "audited",
		Verdict:  "pass",
		Summary:  &model.SQLExecExternalAuditSummary{Statements: 1},
	}}
	svcPass := NewSQLExecPlanService(planRepo, credRepo, kr, cfg, passAud, nil).WithTableInspector(
		func(context.Context, string, string, string, string, string, sqlexec.DSNPolicy, sqlexec.TargetPin) (sqlexec.TableSafetyMetadata, error) {
			return fakeMeta, nil
		},
	)
	plan, err := svcPass.CompileAndAttach(context.Background(), actor, 42, model.ChangeSQLExecutionPlanCreateRequest{
		SQL:              "UPDATE orders SET status = 'archived' WHERE id IN (1, 2)",
		ExecCredentialID: 1,
		DatabaseName:     "appdb",
	})
	if err != nil {
		t.Fatalf("compile plan: %v", err)
	}
	if plan.ExternalAudit == nil || plan.ExternalAudit.Verdict != "pass" || len(plan.RenderedSteps) != 1 || !model.IsValidLowerHex64(plan.PlanSHA256) {
		t.Fatalf("unexpected compiled plan: %+v", plan)
	}
	if planRepo.savedIn == nil || planRepo.savedIn.AutoPrecheck == nil {
		t.Fatalf("expected AutoPrecheck to be populated for inline SQL")
	}

	// Cap above credential limit is rejected.
	tooHigh := uint32(501)
	if _, err := svcPass.CompileAndAttach(context.Background(), actor, 42, model.ChangeSQLExecutionPlanCreateRequest{
		SQL:              "UPDATE orders SET status = 'archived' WHERE id = 1",
		ExecCredentialID: 1,
		DatabaseName:     "appdb",
		MaxAffectedRows:  &tooHigh,
	}); !errors.Is(err, ErrSQLExecPlanRejected) {
		t.Fatalf("expected ErrSQLExecPlanRejected for cap > cred limit, got %v", err)
	}
}

func TestSQLExecServiceStepUpAndReconcile(t *testing.T) {
	prodTier := model.EnvironmentTierProduction
	planID := uint64(10)
	planSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	repo := &stubSQLExecRepo{
		preflight: SQLExecAdmitPreflight{
			ChangeID:              42,
			ChangeStatus:          model.ChangeStatusApproved,
			ExecutionKind:         model.ChangeExecutionKindManagedSQL,
			ParentEnvironmentTier: &prodTier,
			ApprovedPlanID:        &planID,
			ApprovedPlanSHA256:    planSHA,
			TargetEnvironmentTier: prodTier,
		},
	}
	stepUp := &stubStepUpVerifier{proof: "totp:12345:0123456789abcdef"}
	svc := NewSQLExecService(repo, stepUp, nil)

	ctx := WithActorMFAState(context.Background(), true, true)
	editor := AuthenticatedUser{ID: 5, Role: "editor"}
	admin := AuthenticatedUser{ID: 1, Role: "admin"}

	// Stale plan hash rejected BEFORE consuming Step-Up TOTP.
	if _, err := svc.AdmitExecution(ctx, editor, 42, model.ChangeSQLExecutionAdmitRequest{
		ExpectedPlanSHA256: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
		TOTPCode:           "123456",
	}); !errors.Is(err, ErrSQLExecPlanMismatch) {
		t.Fatalf("expected ErrSQLExecPlanMismatch, got %v", err)
	}
	if stepUp.called != 0 {
		t.Fatalf("expected Step-Up TOTP not to be consumed on stale plan hash, called=%d", stepUp.called)
	}

	// Production admission without TOTP fails closed with ErrSQLExecStepUpRequired.
	if _, err := svc.AdmitExecution(ctx, editor, 42, model.ChangeSQLExecutionAdmitRequest{
		ExpectedPlanSHA256: planSHA,
	}); !errors.Is(err, ErrSQLExecStepUpRequired) {
		t.Fatalf("expected ErrSQLExecStepUpRequired, got %v", err)
	}

	// Production admission with TOTP succeeds and passes proof ref.
	if _, err := svc.AdmitExecution(ctx, editor, 42, model.ChangeSQLExecutionAdmitRequest{
		ExpectedPlanSHA256: planSHA,
		TOTPCode:           "654321",
	}); err != nil {
		t.Fatalf("expected prod admission with TOTP to succeed, got %v", err)
	}
	if repo.admitProof != stepUp.proof {
		t.Fatalf("expected proof %q, got %q", stepUp.proof, repo.admitProof)
	}

	// Reconcile requires admin and unknown status + valid note + prod TOTP.
	repo.preflight.ExecutionStatus = model.SQLExecStatusUnknown
	if _, err := svc.ReconcileExecution(ctx, editor, 42, model.ChangeSQLExecutionReconcileRequest{
		FinalOutcome: model.SQLExecStatusSucceeded,
		Note:         "Verified committed via binlog inspection",
		TOTPCode:     "654321",
	}); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("expected non-admin reconcile forbidden, got %v", err)
	}
	if _, err := svc.ReconcileExecution(ctx, admin, 42, model.ChangeSQLExecutionReconcileRequest{
		FinalOutcome: model.SQLExecStatusSucceeded,
		Note:         "short",
		TOTPCode:     "654321",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("expected short note validation error, got %v", err)
	}
	if _, err := svc.ReconcileExecution(ctx, admin, 42, model.ChangeSQLExecutionReconcileRequest{
		FinalOutcome: model.SQLExecStatusSucceeded,
		Note:         "Verified committed via binlog inspection",
		TOTPCode:     "654321",
	}); err != nil {
		t.Fatalf("expected admin reconcile to succeed, got %v", err)
	}
	if repo.reconcileProof != stepUp.proof {
		t.Fatalf("expected reconcile proof %q, got %q", stepUp.proof, repo.reconcileProof)
	}
}

func TestSQLExecWorkerPreDispatchDriftAndSweep(t *testing.T) {
	kr := newTestExecKeyring(t)
	repo := &stubSQLExecRepo{
		claimed: &SQLExecClaimedRun{
			ExecutionID:                 11,
			ExecutionKey:                "SQE-2026-000011",
			ChangeRequestID:             42,
			PlanID:                      10,
			TargetResourceID:            7,
			ExecCredentialID:            1,
			ExecCredentialPolicyVersion: 2,
			Engine:                      "mysql",
			ExecutionMode:               model.SQLExecModeDMLSingleTX,
			LeaseToken:                  "0123456789abcdef0123456789abcdef",
			AttemptEpoch:                1,
		},
		dispatchCtx: &SQLExecDispatchContext{
			Change:          model.ChangeRequest{ID: 42, Status: model.ChangeStatusExecuting},
			ChangeSpecValid: true,
			Plan: model.ChangeSQLExecutionPlan{
				ID:                    10,
				ExecutionMode:         model.SQLExecModeDMLSingleTX,
				TargetEnvironmentTier: model.EnvironmentTierStaging,
				RenderedSteps:         []model.SQLExecPlanStep{{Ordinal: 1, Kind: model.SQLExecModeDMLSingleTX}},
			},
			Credential: model.DBExecCredentialRecord{
				DBExecCredential: model.DBExecCredential{
					ID:            1,
					ResourceID:    7,
					Engine:        "mysql",
					BoundHost:     "10.10.0.5",
					BoundPort:     3306,
					Enabled:       true,
					PolicyVersion: 3, // drifted from 2!
				},
			},
			LiveResource: DBExecLiveResourceInfo{
				ResourceID:      7,
				ResourceType:    "database_instance",
				EnvironmentTier: model.EnvironmentTierStaging,
				ProfileHost:     "10.10.0.5",
				ProfilePort:     3306,
			},
		},
		sweptCount: 2,
	}

	worker := NewSQLExecWorker(repo, kr, config.SQLExecConfig{}, nil, SQLExecWorkerOptions{WorkerID: "w-test"})
	claimed, err := worker.RunOnce(context.Background())
	if err != nil || !claimed {
		t.Fatalf("expected claimed=true err=nil, got claimed=%v err=%v", claimed, err)
	}
	if repo.finalized == nil || repo.finalized.Outcome != model.SQLExecStatusFailed || repo.finalized.ErrorCode != model.SQLExecErrPlanMismatch {
		t.Fatalf("expected pre-dispatch drift failure, got %+v", repo.finalized)
	}

	swept, err := worker.SweepOnce(context.Background())
	if err != nil || swept != 2 {
		t.Fatalf("expected swept=2, got %d err=%v", swept, err)
	}
}

func TestSQLExecWorkerCancelsOnFailedLeaseRenewal(t *testing.T) {
	kr := newTestExecKeyring(t)

	for _, tc := range []struct {
		name    string
		renewFn func(context.Context, uint64, string, uint64, time.Duration) (bool, error)
	}{
		{
			name: "renewal DB error triggers safety-margin proactive cancel",
			renewFn: func(context.Context, uint64, string, uint64, time.Duration) (bool, error) {
				return false, errors.New("control-plane mysql unreachable")
			},
		},
		{
			name: "renewal returns false cancels immediately",
			renewFn: func(context.Context, uint64, string, uint64, time.Duration) (bool, error) {
				return false, nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ctxCanceled bool
			repo := &stubSQLExecRepo{
				claimed: &SQLExecClaimedRun{
					ExecutionID:                 21,
					ExecutionKey:                "SQLEXEC-000021",
					ChangeRequestID:             77,
					PlanID:                      10,
					TargetResourceID:            7,
					ExecCredentialID:            1,
					ExecCredentialPolicyVersion: 1,
					Engine:                      "mysql",
					ExecutionMode:               model.SQLExecModeDMLSingleTX,
					LeaseToken:                  "0123456789abcdef0123456789abcdef",
					AttemptEpoch:                1,
				},
				renewFn: tc.renewFn,
				loadDispatchFn: func(ctx context.Context, _ uint64) (*SQLExecDispatchContext, error) {
					select {
					case <-ctx.Done():
						ctxCanceled = true
						return nil, ctx.Err()
					case <-time.After(2 * time.Second):
						return nil, errors.New("runCtx was NOT canceled before lease expiry")
					}
				},
			}

			worker := NewSQLExecWorker(repo, kr, config.SQLExecConfig{}, nil, SQLExecWorkerOptions{
				WorkerID:          "w-lease-test",
				LeaseTTL:          240 * time.Millisecond,
				LeaseSafetyMargin: 80 * time.Millisecond,
			})
			start := time.Now()
			claimed, err := worker.RunOnce(context.Background())
			elapsed := time.Since(start)
			if err != nil || !claimed {
				t.Fatalf("expected claimed=true err=nil, got claimed=%v err=%v", claimed, err)
			}
			if !ctxCanceled {
				t.Fatalf("expected runCtx to be canceled proactively before lease expiry (elapsed=%v)", elapsed)
			}
			if elapsed >= 500*time.Millisecond {
				t.Fatalf("expected proactive cancellation well before timeout, took %v", elapsed)
			}
		})
	}
}

func TestSQLExecWorkerFreezeOverrideScope(t *testing.T) {
	win10 := uint64(10)
	baseClaim := SQLExecClaimedRun{
		ExecutionID:                 11,
		ChangeRequestID:             42,
		PlanID:                      10,
		TargetResourceID:            7,
		ExecCredentialID:            1,
		ExecCredentialPolicyVersion: 2,
		Engine:                      "mysql",
		ExecutionMode:               model.SQLExecModeDMLSingleTX,
	}
	baseDispatch := func(override bool, overrideWinID *uint64, freezes []model.GovernanceWindow) *SQLExecDispatchContext {
		return &SQLExecDispatchContext{
			Change: model.ChangeRequest{
				ID:                     42,
				Status:                 model.ChangeStatusExecuting,
				FreezeOverride:         override,
				FreezeOverrideWindowID: overrideWinID,
			},
			ChangeSpecValid: true,
			Plan: model.ChangeSQLExecutionPlan{
				ID:                    10,
				ExecutionMode:         model.SQLExecModeDMLSingleTX,
				TargetEnvironmentTier: model.EnvironmentTierStaging,
				RenderedSteps:         []model.SQLExecPlanStep{{Ordinal: 1, Kind: model.SQLExecModeDMLSingleTX}},
			},
			Credential: model.DBExecCredentialRecord{
				DBExecCredential: model.DBExecCredential{
					ID: 1, ResourceID: 7, Engine: "mysql", BoundHost: "10.10.0.5", BoundPort: 3306, Enabled: true, PolicyVersion: 2,
				},
			},
			LiveResource: DBExecLiveResourceInfo{
				ResourceID: 7, ResourceType: "database_instance", EnvironmentTier: model.EnvironmentTierStaging, ProfileHost: "10.10.0.5", ProfilePort: 3306,
			},
			BlockingFreezes: freezes,
		}
	}

	// Exact overridden emergency-overridable window passes.
	if code, _, ok := validateDispatchContext(baseClaim, baseDispatch(true, &win10, []model.GovernanceWindow{
		{ID: 10, AllowEmergencyOverride: true},
	})); !ok || code != "" {
		t.Fatalf("expected overridden window 10 to pass, got ok=%v code=%q", ok, code)
	}

	// Non-overridable window fails even if ID matches.
	if code, _, ok := validateDispatchContext(baseClaim, baseDispatch(true, &win10, []model.GovernanceWindow{
		{ID: 10, AllowEmergencyOverride: false},
	})); ok || code != model.SQLExecErrFreezeActive {
		t.Fatalf("expected non-overridable window to block, got ok=%v code=%q", ok, code)
	}

	// Newly active window 11 appearing between admission and dispatch MUST block!
	if code, _, ok := validateDispatchContext(baseClaim, baseDispatch(true, &win10, []model.GovernanceWindow{
		{ID: 10, AllowEmergencyOverride: true},
		{ID: 11, AllowEmergencyOverride: true},
	})); ok || code != model.SQLExecErrFreezeActive {
		t.Fatalf("expected newly active freeze window 11 to block dispatch, got ok=%v code=%q", ok, code)
	}

	// Override without recorded window ID MUST block!
	if code, _, ok := validateDispatchContext(baseClaim, baseDispatch(true, nil, []model.GovernanceWindow{
		{ID: 10, AllowEmergencyOverride: true},
	})); ok || code != model.SQLExecErrFreezeActive {
		t.Fatalf("expected override without window ID to block, got ok=%v code=%q", ok, code)
	}
}

type stubPrecheckRepoForManagedSQL struct {
	parent ChangePrecheckParent
}

func (r *stubPrecheckRepoForManagedSQL) GetChangeRequestPrecheckParent(context.Context, uint64) (ChangePrecheckParent, error) {
	return r.parent, nil
}
func (r *stubPrecheckRepoForManagedSQL) ValidatePrecheckTargetBinding(context.Context, ChangePrecheckParent, uint64) error {
	return nil
}
func (r *stubPrecheckRepoForManagedSQL) ListChangeSQLPrechecks(context.Context, uint64, int, int) ([]model.ChangeSQLPrecheck, int, error) {
	return nil, 0, nil
}
func (r *stubPrecheckRepoForManagedSQL) GetChangeSQLPrecheckByID(context.Context, uint64, uint64) (model.ChangeSQLPrecheck, *string, error) {
	return model.ChangeSQLPrecheck{}, nil, nil
}
func (r *stubPrecheckRepoForManagedSQL) AttachChangeSQLPrecheckWithAudit(context.Context, AuthenticatedUser, uint64, AttachSQLPrecheckInput) (model.ChangeSQLPrecheck, error) {
	return model.ChangeSQLPrecheck{}, nil
}

func TestSQLPrecheckServiceRejectsNonDraftManagedSQL(t *testing.T) {
	tier := model.EnvironmentTierStaging
	svc := NewSQLPrecheckService(&stubPrecheckRepoForManagedSQL{
		parent: ChangePrecheckParent{
			ID:              42,
			Status:          model.ChangeStatusPendingApproval,
			ExecutionKind:   model.ChangeExecutionKindManagedSQL,
			EnvironmentTier: &tier,
		},
	}, nil, nil)

	_, err := svc.Attach(context.Background(), AuthenticatedUser{ID: 5, Role: "editor"}, 42, model.ChangeSQLPrecheckCreateRequest{
		Engine: "mysql",
		SQL:    "UPDATE orders SET status = 'archived' WHERE id = 1",
	})
	if !errors.Is(err, ErrChangeInvalidTransition) {
		t.Fatalf("expected ErrChangeInvalidTransition when rechecking pending_approval managed_sql, got %v", err)
	}
}

func TestSQLExecPlanService_RejectsNonSQLChangeTypeBeforePersistence(t *testing.T) {
	kr := newTestExecKeyring(t)
	tier := model.EnvironmentTierStaging
	planRepo := &stubSQLExecPlanRepo{
		parent: SQLExecPlanCompileParent{
			ChangeID:         77,
			ChangeType:       model.ChangeTypeConfig,
			ChangeStatus:     model.ChangeStatusDraft,
			ChangeSpecSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			EnvironmentTier:  &tier,
		},
	}
	credRepo := &stubDBExecCredRepo{}
	svc := NewSQLExecPlanService(planRepo, credRepo, kr, config.SQLExecConfig{AllowPrivate: true}, nil, nil)

	maxRows := uint32(10)
	_, err := svc.CompileAndAttach(context.Background(), AuthenticatedUser{ID: 5, Role: "editor"}, 77, model.ChangeSQLExecutionPlanCreateRequest{
		ExecCredentialID: 1,
		DatabaseName:     "appdb",
		ExecutionMode:    model.SQLExecModeDMLSingleTX,
		SQL:              "UPDATE orders SET status = 'archived' WHERE id = 1",
		MaxAffectedRows:  &maxRows,
	})
	if !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("expected ErrValidationFailed for non-SQL changeType, got %v", err)
	}
	if planRepo.savedIn != nil {
		t.Fatalf("expected SaveExecutionPlanWithAudit not to be called for non-SQL changeType, got %+v", planRepo.savedIn)
	}
}

func TestSQLExecPlanService_InlineAutoPrecheckAppliesEnvironmentAuditPolicy(t *testing.T) {
	ctx := context.Background()
	kr := newTestExecKeyring(t)
	secretRef := "0123456789abcdef0123456789abcdef"
	ct, kid, err := kr.EncryptContext(ctx, DBExecCredentialAAD(secretRef), "app:pw@tcp(10.10.0.5:3306)/appdb")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	credRepo := &stubDBExecCredRepo{
		creds: map[uint64]model.DBExecCredentialRecord{
			1: {
				DBExecCredential: model.DBExecCredential{
					ID:                  1,
					Name:                "orders-writer",
					ResourceID:          7,
					Engine:              "mysql",
					BoundHost:           "10.10.0.5",
					BoundPort:           3306,
					AllowedDatabases:    []string{"appdb"},
					AllowedModes:        []string{model.SQLExecModeDMLSingleTX},
					MaxDMLRowsPerChange: 500,
					KeyID:               kid,
					Enabled:             true,
					PolicyVersion:       2,
				},
				SecretRef:     secretRef,
				DSNCiphertext: ct,
			},
		},
		liveRes: map[uint64]DBExecLiveResourceInfo{
			7: {
				ResourceID:      7,
				ResourceType:    "database_instance",
				EnvironmentTier: model.EnvironmentTierStaging,
				ProfileEngine:   "mysql",
				ProfileHost:     "10.10.0.5",
				ProfilePort:     3306,
			},
		},
	}

	fakeMeta := sqlexec.TableSafetyMetadata{
		Engine:             "mysql",
		ServerFlavor:       "mysql",
		EngineVersion:      "8.0.40",
		DatabaseName:       "appdb",
		TableName:          "orders",
		Exists:             true,
		IsBaseTable:        true,
		StorageEngine:      "InnoDB",
		PrimaryKeyColumns:  []string{"id"},
		PrimaryKeyDataType: "int64",
		Columns: map[string]sqlexec.ColumnMeta{
			"id":     {Name: "id", DataType: "bigint"},
			"status": {Name: "status", DataType: "varchar"},
		},
	}

	envID := uint64(2) // Staging in fakeSQLAuditRuleRepo
	tier := model.EnvironmentTierStaging
	ruleRepo := newFakeSQLAuditRuleRepo()
	ruleSvc := NewSQLAuditRuleService(ruleRepo)
	admin := AuthenticatedUser{ID: 1, Role: "admin"}
	editor := AuthenticatedUser{ID: 5, Role: "editor"}

	// Override DML_UNBOUNDED_BATCH to critical on env 2 (Staging).
	if _, err := ruleSvc.Update(ctx, admin, model.SQLAuditRulePolicyUpdateRequest{
		EnvironmentID: uint64PtrVal(envID),
		Rules: []model.SQLAuditRuleOverrideInput{
			{RuleCode: sqllint.RuleDMLUnboundedBatch, Enabled: boolPtr(true), Severity: sqllint.SeverityCritical},
		},
	}); err != nil {
		t.Fatalf("Update rule override: %v", err)
	}

	cfg := config.SQLExecConfig{IsProduction: false, AllowPrivate: true}
	req := model.ChangeSQLExecutionPlanCreateRequest{
		SQL:              "UPDATE orders SET status = 'archived' WHERE id IN (1, 2)",
		ExecCredentialID: 1,
		DatabaseName:     "appdb",
	}

	// 1. With SQLAuditRuleService wired, inline auto-precheck applies env 2 policy -> critical!
	planRepoWired := &stubSQLExecPlanRepo{
		parent: SQLExecPlanCompileParent{
			ChangeID:           42,
			ChangeType:         model.ChangeTypeDatabaseDML,
			ChangeStatus:       model.ChangeStatusDraft,
			ChangeSpecSHA256:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			ScopeEnvironmentID: &envID,
			EnvironmentTier:    &tier,
		},
	}
	svcWired := NewSQLExecPlanService(planRepoWired, credRepo, kr, cfg, nil, nil).
		WithTableInspector(func(context.Context, string, string, string, string, string, sqlexec.DSNPolicy, sqlexec.TargetPin) (sqlexec.TableSafetyMetadata, error) {
			return fakeMeta, nil
		}).
		WithSQLAuditRuleService(ruleSvc)
	if _, err := svcWired.CompileAndAttach(ctx, editor, 42, req); err != nil {
		t.Fatalf("CompileAndAttach wired: %v", err)
	}
	if planRepoWired.savedIn == nil || planRepoWired.savedIn.AutoPrecheck == nil {
		t.Fatal("expected AutoPrecheck to be populated when wired")
	}
	ap := planRepoWired.savedIn.AutoPrecheck
	if !ap.HasCriticalFindings || ap.RiskLevel != sqllint.SeverityCritical {
		t.Fatalf("wired inline AutoPrecheck expected critical risk, got risk=%s critical=%v findings=%s",
			ap.RiskLevel, ap.HasCriticalFindings, string(ap.FindingsJSON))
	}
	var wiredFindings []model.SQLPrecheckFinding
	if err := json.Unmarshal(ap.FindingsJSON, &wiredFindings); err != nil {
		t.Fatalf("unmarshal wired findings: %v", err)
	}
	if len(wiredFindings) != 1 || wiredFindings[0].RuleCode != sqllint.RuleDMLUnboundedBatch || wiredFindings[0].Severity != sqllint.SeverityCritical {
		t.Fatalf("wired inline findings = %+v, want 1 critical DML_UNBOUNDED_BATCH", wiredFindings)
	}

	// 2. When SQLAuditRuleService is nil, falls back to legacy sqllint.Lint -> medium!
	planRepoNil := &stubSQLExecPlanRepo{parent: planRepoWired.parent}
	svcNil := NewSQLExecPlanService(planRepoNil, credRepo, kr, cfg, nil, nil).
		WithTableInspector(func(context.Context, string, string, string, string, string, sqlexec.DSNPolicy, sqlexec.TargetPin) (sqlexec.TableSafetyMetadata, error) {
			return fakeMeta, nil
		})
	if _, err := svcNil.CompileAndAttach(ctx, editor, 42, req); err != nil {
		t.Fatalf("CompileAndAttach nil resolver: %v", err)
	}
	apNil := planRepoNil.savedIn.AutoPrecheck
	if apNil == nil || apNil.HasCriticalFindings || apNil.RiskLevel != sqllint.SeverityMedium {
		t.Fatalf("nil-resolver fallback expected medium/non-critical, got %+v", apNil)
	}
}
