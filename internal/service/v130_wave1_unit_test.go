package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

func TestPagingGateChangeFreezeNeverSuppressesMaintenanceWindowSuppresses(t *testing.T) {
	u := func(v uint64) *uint64 { return &v }
	gate := DefaultPagingGate{}
	ctx := context.Background()

	// 1. A change_freeze MUST NEVER suppress alerts even if passed in ActiveMaintenanceWindows
	// or disguised in ActiveSilences ([W1-P0-1]).
	freezeDec, err := gate.Decide(ctx, PagingDecisionInput{
		ScopeEnvironmentID: u(1),
		ScopeOwnerID:       u(10),
		OwningTeamID:       u(5),
		AlertSeverity:      model.AlertSeverityCritical,
		Labels:             map[string]string{"alertname": "ProdDown"},
		ActiveSilences: []model.AlertSilence{
			{ID: 77, Kind: model.SuppressionKindChangeFreeze, Name: "Disguised Freeze", ScopeEnvironmentID: u(1)},
		},
		ActiveMaintenanceWindows: []model.GovernanceWindow{
			{ID: 88, WindowKind: model.GovernanceWindowKindChangeFreeze, Name: "Prod Freeze", SuppressAlerts: true, ScopeEnvironmentID: u(1)},
		},
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if !freezeDec.Page {
		t.Fatalf("change_freeze must NEVER suppress alert paging; got decision=%+v", freezeDec)
	}

	// 2. maintenance_window with suppressAlerts=false must NOT suppress alerts.
	noSuppDec, err := gate.Decide(ctx, PagingDecisionInput{
		ScopeEnvironmentID: u(1),
		AlertSeverity:      model.AlertSeverityCritical,
		ActiveMaintenanceWindows: []model.GovernanceWindow{
			{ID: 90, WindowKind: model.GovernanceWindowKindMaintenance, Name: "Advisory Maint", SuppressAlerts: false, ScopeEnvironmentID: u(1)},
		},
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if !noSuppDec.Page {
		t.Fatalf("maintenance_window(suppressAlerts=false) must NOT suppress paging; got %+v", noSuppDec)
	}

	// 3. maintenance_window with suppressAlerts=true DOES suppress matching scope with kind=maintenance_window.
	suppDec, err := gate.Decide(ctx, PagingDecisionInput{
		ScopeEnvironmentID: u(1),
		AlertSeverity:      model.AlertSeverityCritical,
		ActiveMaintenanceWindows: []model.GovernanceWindow{
			{ID: 91, WindowKind: model.GovernanceWindowKindMaintenance, Name: "Planned Patching", SuppressAlerts: true, ScopeEnvironmentID: u(1)},
		},
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if suppDec.Page || suppDec.SuppressionKind != model.SuppressionKindMaintenanceWindow || suppDec.SuppressedByID == nil || *suppDec.SuppressedByID != 91 {
		t.Fatalf("expected suppression by maintenance_window 91, got %+v", suppDec)
	}
}

type noopAlertIntakeRepo struct{}

func (noopAlertIntakeRepo) CorrelateAlertBatch(context.Context, model.AlertIntegrationRecord, []NormalizedAlert) ([]AlertCorrelation, error) {
	return nil, nil
}
func (noopAlertIntakeRepo) ListActiveSilencesAt(context.Context, time.Time) ([]model.AlertSilence, error) {
	return nil, nil
}
func (noopAlertIntakeRepo) IngestAlertTx(context.Context, IngestAlertTxInput) (IngestAlertTxOutcome, error) {
	return IngestAlertTxOutcome{}, nil
}
func (noopAlertIntakeRepo) ListAlertSilences(context.Context, bool, time.Time) ([]model.AlertSilence, error) {
	return nil, nil
}
func (noopAlertIntakeRepo) CreateAlertSilenceWithAudit(context.Context, uint64, model.AlertSilenceCreateRequest, time.Time) (model.AlertSilence, error) {
	return model.AlertSilence{ID: 1}, nil
}
func (noopAlertIntakeRepo) ExpireAlertSilenceWithAudit(context.Context, uint64, uint64, time.Time) error {
	return nil
}

func TestAlertSilenceBlocksTeamIdPlusOutOfScopeEnvInjection(t *testing.T) {
	u := func(v uint64) *uint64 { return &v }
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	svc := NewAlertIntakeService(nil, noopAlertIntakeRepo{}, nil, fixedClock{now: now})

	// Scoped user belongs to Team 10, scoped strictly to (env=staging(2), owner=100).
	scope := model.ScopedAccessScope([]model.AccessScopeRule{
		{EnvironmentID: u(2), OwnerID: u(100)},
	}).WithTeamIDs([]uint64{10})
	ctx := model.WithAccessScope(context.Background(), scope)
	actor := AuthenticatedUser{ID: 7, Role: "editor", AccessScope: scope}

	// Attempt to inject prod environment (env=1) alongside own teamId=10 ([W1-P0-3]).
	_, err := svc.CreateSilence(ctx, actor, model.AlertSilenceCreateRequest{
		Name:               "Scope Injection Attempt",
		TeamID:             u(10),
		ScopeEnvironmentID: u(1),
		EndsAt:             now.Add(2 * time.Hour),
	})
	if !errors.Is(err, ErrAlertSilenceNotFound) {
		t.Fatalf("CreateSilence(teamId=own, env=prod) err = %v, want ErrAlertSilenceNotFound (404)", err)
	}
}

func TestRunbookParamValidationAndCanonicalization(t *testing.T) {
	minR, maxR := 0, 10
	schema := []model.RunbookParamSchema{
		{Name: "namespace", Format: model.RunbookParamFormatK8sDNSLabel, Required: true},
		{Name: "replicas", Format: model.RunbookParamFormatIntRange, Required: true, MinInt: &minR, MaxInt: &maxR},
		{Name: "ref", Format: model.RunbookParamFormatGitRef, Default: "main"},
		{Name: "mode", Format: model.RunbookParamFormatEnum, EnumValues: []string{"safe", "fast"}, Default: "safe"},
		{Name: "drain", Format: model.RunbookParamFormatBool, Default: true},
	}
	if _, err := ValidateRunbookParametersSchema(schema); err != nil {
		t.Fatalf("ValidateRunbookParametersSchema: %v", err)
	}

	out, raw, sum, err := ValidateAndCanonicalizeRunbookParams(schema, map[string]any{
		"namespace": "payments-prod",
		"replicas":  float64(3),
	})
	if err != nil {
		t.Fatalf("ValidateAndCanonicalizeRunbookParams valid: %v", err)
	}
	if out["ref"] != "main" || out["mode"] != "safe" || out["drain"] != true || out["replicas"] != 3 {
		t.Fatalf("unexpected normalized params: %#v", out)
	}
	if len(raw) == 0 || sum == ([32]byte{}) {
		t.Fatalf("expected non-empty canonical bytes and sha256")
	}

	// Unknown parameter rejected fail-closed.
	if _, _, _, err := ValidateAndCanonicalizeRunbookParams(schema, map[string]any{
		"namespace": "payments-prod",
		"replicas":  2,
		"injected":  "evil",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("unknown param err = %v, want ErrValidationFailed", err)
	}

	// Path traversal in DNS label rejected.
	if _, _, _, err := ValidateAndCanonicalizeRunbookParams(schema, map[string]any{
		"namespace": "../kube-system",
		"replicas":  2,
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("traversal namespace err = %v, want ErrValidationFailed", err)
	}

	// Out-of-range integer rejected.
	if _, _, _, err := ValidateAndCanonicalizeRunbookParams(schema, map[string]any{
		"namespace": "payments-prod",
		"replicas":  99,
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("out-of-range replicas err = %v, want ErrValidationFailed", err)
	}

	// Git ref traversal rejected.
	if _, _, _, err := ValidateAndCanonicalizeRunbookParams(schema, map[string]any{
		"namespace": "payments-prod",
		"replicas":  2,
		"ref":       "main..evil",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("traversal git ref err = %v, want ErrValidationFailed", err)
	}
}

func TestK8sAndCIActionBuildersAndSecretScrubber(t *testing.T) {
	k8sCfg := &model.K8sAPITargetConfig{
		ServerURL:         "https://10.96.0.1:6443",
		AllowedNamespaces: []string{"payments"},
	}
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	// Disallowed namespace blocked.
	if _, _, _, err := buildK8sPatchRequest(model.RunbookActionK8sRolloutRestart, model.RunbookActionConfig{}, k8sCfg, map[string]any{
		"namespace":  "kube-system",
		"deployment": "coredns",
	}, now); err == nil {
		t.Fatal("expected kube-system namespace to be rejected")
	}

	// Path traversal in deployment blocked.
	if _, _, _, err := buildK8sPatchRequest(model.RunbookActionK8sRolloutRestart, model.RunbookActionConfig{}, k8sCfg, map[string]any{
		"namespace":  "payments",
		"deployment": "../secrets",
	}, now); err == nil {
		t.Fatal("expected ../secrets deployment traversal to be rejected")
	}

	// Scale > 100 blocked.
	if _, _, _, err := buildK8sPatchRequest(model.RunbookActionK8sScaleDeployment, model.RunbookActionConfig{}, k8sCfg, map[string]any{
		"namespace":  "payments",
		"deployment": "api",
		"replicas":   101,
	}, now); err == nil {
		t.Fatal("expected replicas=101 to be rejected")
	}

	// Valid rollout restart & scale & cordon.
	path, ct, body, err := buildK8sPatchRequest(model.RunbookActionK8sRolloutRestart, model.RunbookActionConfig{}, k8sCfg, map[string]any{
		"namespace":  "payments",
		"deployment": "checkout-api",
	}, now)
	if err != nil || path != "/apis/apps/v1/namespaces/payments/deployments/checkout-api" || ct != "application/strategic-merge-patch+json" || !strings.Contains(string(body), "controlhub.io/restartedAt") {
		t.Fatalf("unexpected restart request: path=%q ct=%q body=%s err=%v", path, ct, string(body), err)
	}
	path, _, body, err = buildK8sPatchRequest(model.RunbookActionK8sCordonNode, model.RunbookActionConfig{}, k8sCfg, map[string]any{"node": "worker-01.prod.internal"}, now)
	if err != nil || path != "/api/v1/nodes/worker-01.prod.internal" || !strings.Contains(string(body), `"unschedulable":true`) {
		t.Fatalf("unexpected cordon request: path=%q body=%s err=%v", path, string(body), err)
	}

	// CI dispatch: auth strictly in headers, NEVER in URL query string.
	ghCfg := &model.CIPipelineTargetConfig{
		Provider:         model.RunbookCIProviderGitHubActions,
		BaseURL:          "https://api.github.com",
		Owner:            "Fanduzi",
		Repo:             "ControlHub",
		AllowedWorkflows: []string{"rollback.yml"},
		AllowedRefs:      []string{"main"},
	}
	u, _, hdrs, err := buildCIDispatchRequest(ghCfg, model.RunbookActionConfig{}, map[string]any{
		"workflowId": "rollback.yml",
		"ref":        "main",
	}, "ghp_supersecret123456")
	if err != nil {
		t.Fatalf("buildCIDispatchRequest github: %v", err)
	}
	if strings.Contains(u, "?") || strings.Contains(u, "ghp_") {
		t.Fatalf("CI URL must never contain query auth or token: %q", u)
	}
	if hdrs["Authorization"] != "Bearer ghp_supersecret123456" {
		t.Fatalf("expected Bearer auth header, got %#v", hdrs)
	}

	// Secret scrubbing & 4 KiB truncation.
	rawLeak := []byte("ok Bearer abc.def.ghi ghp_1234567890abcd glpat-abcdef12345 chmp_1234567890 \"password\":\"s3cr3t\" " +
		"-----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY----- " + strings.Repeat("x", 5000))
	scrubbed := ScrubAndTruncateRunbookOutput(rawLeak, "custom-secret-val")
	if len(scrubbed) > model.MaxRunbookOutputSummaryBytes {
		t.Fatalf("scrubbed len = %d > %d", len(scrubbed), model.MaxRunbookOutputSummaryBytes)
	}
	for _, needle := range []string{"abc.def.ghi", "ghp_1234567890abcd", "glpat-abcdef12345", "chmp_1234567890", "s3cr3t", "MIIE"} {
		if strings.Contains(scrubbed, needle) {
			t.Fatalf("scrubbed output leaked %q: %s", needle, scrubbed[:200])
		}
	}
}

func TestRunbookExecutorWebhookHMACRedirectBlockAndK8sCAPinning(t *testing.T) {
	kr, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x42}, 32), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	secretRef := "0123456789abcdef0123456789abcdef"
	secretPlain := "webhook-hmac-secret-999"
	ct, keyID, err := kr.Encrypt(runbookTargetSecretAADPrefix+secretRef, secretPlain)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	fixedNow := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	exec := NewRunbookExecutor(kr, true, fixedClock{now: fixedNow})

	// 1. Webhook HMAC-SHA256 + response secret scrubbing.
	var gotSig, gotTS string
	var gotBody []byte
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get("X-ControlHub-Signature-256")
		gotTS = r.Header.Get("X-ControlHub-Timestamp")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("X-Sensitive-Header", "must-drop")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("restarted ok; echo " + secretPlain + " Bearer leakedtoken123"))
	}))
	defer whSrv.Close()

	claimedWH := &ClaimedRunbookExecution{
		Execution: model.RunbookExecution{
			ID: 1, ExecutionKey: "RBX-000001", RunbookSlug: "restart-svc", RunbookVersion: 1,
			Params: map[string]any{"service": "orders"},
		},
		RunbookVersion: model.RunbookVersion{ActionKind: model.RunbookActionWebhookCall},
		Target: &model.RunbookTargetRecord{
			RunbookTarget: model.RunbookTarget{
				ID: 1, TargetType: model.RunbookTargetTypeWebhook,
				Config: model.RunbookTargetConfig{Webhook: &model.WebhookTargetConfig{
					URL: whSrv.URL, Method: "POST", AuthMode: model.RunbookWebhookAuthHMACSHA256, TimeoutSeconds: 5,
				}},
			},
			SecretRef: secretRef, SecretCiphertext: ct, SecretKeyID: keyID,
		},
	}
	out := exec.Execute(context.Background(), claimedWH)
	if out.FinalStatus != model.RunbookExecStatusSucceeded {
		t.Fatalf("webhook Execute = %+v, want succeeded", out)
	}
	mac := hmac.New(sha256.New, []byte(secretPlain))
	mac.Write([]byte(gotTS + "."))
	mac.Write(gotBody)
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if gotSig != wantSig {
		t.Fatalf("HMAC signature = %q, want %q", gotSig, wantSig)
	}
	if strings.Contains(out.OutputSummary, secretPlain) || strings.Contains(out.OutputSummary, "leakedtoken123") {
		t.Fatalf("response output leaked secret: %q", out.OutputSummary)
	}

	// 2. Redirect MUST be blocked (zero redirects!).
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer redirSrv.Close()
	claimedWH.Target.Config.Webhook.URL = redirSrv.URL
	redirOut := exec.Execute(context.Background(), claimedWH)
	if redirOut.FinalStatus != model.RunbookExecStatusFailed || redirOut.ErrorCode != "target_redirect_blocked" {
		t.Fatalf("redirect outcome = %+v, want failed/target_redirect_blocked", redirOut)
	}

	// 3. K8s API CA-pinned TLS 1.2+ execution.
	var k8sGotMethod, k8sGotPath, k8sGotAuth string
	k8sSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k8sGotMethod = r.Method
		k8sGotPath = r.URL.Path
		k8sGotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"scaled"}`))
	}))
	defer k8sSrv.Close()
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: k8sSrv.Certificate().Raw}))

	k8sClaimed := &ClaimedRunbookExecution{
		Execution: model.RunbookExecution{
			ID: 2, ExecutionKey: "RBX-000002", RunbookSlug: "scale-api", RunbookVersion: 1,
			Params: map[string]any{"namespace": "payments", "deployment": "api", "replicas": 4},
		},
		RunbookVersion: model.RunbookVersion{ActionKind: model.RunbookActionK8sScaleDeployment},
		Target: &model.RunbookTargetRecord{
			RunbookTarget: model.RunbookTarget{
				ID: 2, TargetType: model.RunbookTargetTypeK8sAPI,
				Config: model.RunbookTargetConfig{K8sAPI: &model.K8sAPITargetConfig{
					ServerURL: k8sSrv.URL, CACertPEM: caPEM, AllowedNamespaces: []string{"payments"}, TimeoutSeconds: 5,
				}},
			},
			SecretRef: secretRef, SecretCiphertext: ct, SecretKeyID: keyID,
		},
	}
	k8sOut := exec.Execute(context.Background(), k8sClaimed)
	if k8sOut.FinalStatus != model.RunbookExecStatusSucceeded {
		t.Fatalf("k8s Execute = %+v, want succeeded", k8sOut)
	}
	if k8sGotMethod != http.MethodPatch || k8sGotPath != "/apis/apps/v1/namespaces/payments/deployments/api/scale" || k8sGotAuth != "Bearer "+secretPlain {
		t.Fatalf("unexpected k8s request: method=%q path=%q auth=%q", k8sGotMethod, k8sGotPath, k8sGotAuth)
	}
}

type fakeVersionedOncallRepo struct {
	snap       *OncallScheduleSnapshot
	gotCutover *time.Time
}

func (f *fakeVersionedOncallRepo) ListOncallSchedules(context.Context, *uint64, time.Time) ([]model.OncallSchedule, error) {
	return nil, nil
}
func (f *fakeVersionedOncallRepo) GetOncallScheduleSnapshot(context.Context, uint64) (*OncallScheduleSnapshot, error) {
	return f.snap, nil
}
func (f *fakeVersionedOncallRepo) CreateOncallScheduleWithAudit(context.Context, uint64, model.OncallScheduleCreateRequest, time.Time, time.Time) (model.OncallSchedule, error) {
	return model.OncallSchedule{}, nil
}
func (f *fakeVersionedOncallRepo) UpdateOncallScheduleWithAudit(_ context.Context, _, _ uint64, _ model.OncallScheduleUpdateRequest, cutoverAt *time.Time, _ time.Time) (model.OncallSchedule, error) {
	f.gotCutover = cutoverAt
	return f.snap.Schedule, nil
}
func (f *fakeVersionedOncallRepo) DeleteOncallScheduleWithAudit(context.Context, uint64, uint64) error {
	return nil
}
func (f *fakeVersionedOncallRepo) CreateOncallOverrideWithAudit(context.Context, uint64, uint64, model.OncallOverrideCreateRequest, time.Time) (model.OncallOverride, error) {
	return model.OncallOverride{}, nil
}
func (f *fakeVersionedOncallRepo) DeleteOncallOverrideWithAudit(context.Context, uint64, uint64, uint64) error {
	return nil
}

func TestVersionedOncallScheduleSpecEditsPreserveHistoryAndCutoverOnCurrentSpec(t *testing.T) {
	// Current spec: UTC, daily handoff at 09:00, shiftLength=7 days, starting 2026-12-07 (Mon 09:00Z).
	// At 2026-12-09 12:00Z (Wed), current shift runs [2026-12-07 09:00Z, 2026-12-14 09:00Z).
	// Editing handoffTime to 17:00 MUST compute cutover using the CURRENT pre-edit spec
	// (= 2026-12-14 09:00Z), NOT 2026-12-14 17:00Z ([W1-P0-12])!
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	epoch := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	repo := &fakeVersionedOncallRepo{
		snap: &OncallScheduleSnapshot{
			Schedule: model.OncallSchedule{
				ID: 1, TeamID: 1, Name: "Primary", Timezone: "UTC",
				RotationStartDate: "2026-12-07", HandoffTime: "09:00", ShiftLengthDays: 7, Active: true,
			},
			SpecVersions: []model.OncallScheduleSpecVersion{
				{ID: 1, ScheduleID: 1, Timezone: "UTC", RotationStartDate: "2026-12-07", HandoffTime: "09:00", ShiftLengthDays: 7, EffectiveFrom: epoch},
			},
			AllMembers: []model.OncallRotationMember{
				{ID: 1, ScheduleID: 1, Position: 0, UserID: 101, EffectiveFrom: epoch},
				{ID: 2, ScheduleID: 1, Position: 1, UserID: 102, EffectiveFrom: epoch},
			},
		},
	}
	svc := NewOncallService(repo, fixedClock{now: now})
	newHandoff := "17:00"
	if _, err := svc.UpdateSchedule(context.Background(), AuthenticatedUser{ID: 1, Role: "admin"}, 1, model.OncallScheduleUpdateRequest{
		HandoffTime: &newHandoff,
	}); err != nil {
		t.Fatalf("UpdateSchedule: %v", err)
	}
	wantCutover := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	if repo.gotCutover == nil || !repo.gotCutover.Equal(wantCutover) {
		t.Fatalf("cutoverAt = %v, want pre-edit next handoff %v", repo.gotCutover, wantCutover)
	}

	// Verify BuildVersionedScheduleTimeline preserves historical shift end at 09:00Z
	// before cutover and applies new 17:00Z handoff only after cutover.
	specVersions := []model.OncallScheduleSpecVersion{
		{ID: 1, ScheduleID: 1, Timezone: "UTC", RotationStartDate: "2026-12-07", HandoffTime: "09:00", ShiftLengthDays: 7, EffectiveFrom: epoch, EffectiveTo: &wantCutover},
		{ID: 2, ScheduleID: 1, Timezone: "UTC", RotationStartDate: "2026-12-14", HandoffTime: "17:00", ShiftLengthDays: 1, EffectiveFrom: wantCutover, EffectiveTo: nil},
	}
	fallback, _ := ParseOncallRotationSpec("UTC", "2026-12-14", "17:00", 1)
	segs, err := BuildVersionedScheduleTimeline(
		specVersions, fallback, repo.snap.AllMembers, nil,
		time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 16, 17, 0, 0, 0, time.UTC),
	)
	if err != nil {
		t.Fatalf("BuildVersionedScheduleTimeline: %v", err)
	}
	if len(segs) < 2 {
		t.Fatalf("expected >= 2 segments across cutover, got %+v", segs)
	}
	if segs[0].UserID != 101 || !segs[0].EndsAt.Equal(wantCutover) {
		t.Fatalf("historical segment rewritten! got %+v, want user 101 ending at %v", segs[0], wantCutover)
	}
}

type stubRunbookRepoForVersionCheck struct {
	detail model.RunbookDetail
	called bool
}

func (s *stubRunbookRepoForVersionCheck) ListRunbooks(context.Context, model.RunbookListQuery) ([]model.Runbook, int, error) {
	return nil, 0, nil
}
func (s *stubRunbookRepoForVersionCheck) GetRunbookDetail(context.Context, uint64) (*model.RunbookDetail, error) {
	d := s.detail
	return &d, nil
}
func (s *stubRunbookRepoForVersionCheck) GetRunbookVersion(context.Context, uint64, uint32) (*model.RunbookVersion, error) {
	return nil, nil
}
func (s *stubRunbookRepoForVersionCheck) CreateRunbookWithAudit(context.Context, AuthenticatedUser, model.RunbookCreateRequest, bool, time.Time) (model.RunbookDetail, error) {
	return model.RunbookDetail{}, nil
}
func (s *stubRunbookRepoForVersionCheck) CreateRunbookVersionWithAudit(context.Context, AuthenticatedUser, uint64, model.RunbookVersionCreateRequest, time.Time) (model.RunbookVersion, error) {
	s.called = true
	return model.RunbookVersion{}, nil
}
func (s *stubRunbookRepoForVersionCheck) PublishRunbookWithAudit(context.Context, AuthenticatedUser, uint64, *uint32, time.Time) (model.Runbook, error) {
	return model.Runbook{}, nil
}
func (s *stubRunbookRepoForVersionCheck) ArchiveRunbookWithAudit(context.Context, AuthenticatedUser, uint64, time.Time) (model.Runbook, error) {
	return model.Runbook{}, nil
}
func (s *stubRunbookRepoForVersionCheck) ListSuggestedRunbooksForIncident(context.Context, *string, string, int) ([]model.SuggestedRunbookSummary, error) {
	return nil, nil
}

func TestV130Wave1P1HardeningUnitRegressions(t *testing.T) {
	// P1-1: CreateVersion MUST validate ActionConfig even when ActionKind is omitted (nil).
	rbRepo := &stubRunbookRepoForVersionCheck{
		detail: model.RunbookDetail{
			Runbook: model.Runbook{ID: 7, ActionKind: model.RunbookActionK8sScaleDeployment},
		},
	}
	rbSvc := NewRunbookService(rbRepo, nil, nil, nil, nil, nil)
	if _, err := rbSvc.CreateVersion(context.Background(), AuthenticatedUser{ID: 1, Role: "admin"}, 7, model.RunbookVersionCreateRequest{
		SOPMarkdown:  "# v2",
		ActionConfig: model.RunbookActionConfig{DefaultNamespace: "../kube-system"},
	}); !errors.Is(err, ErrValidationFailed) || rbRepo.called {
		t.Fatalf("CreateVersion with nil ActionKind & invalid ActionConfig: err=%v called=%t, want ErrValidationFailed & called=false", err, rbRepo.called)
	}

	// P1-4: asStrictInt MUST reject float64 overflow (1e30) and >2^53 precision loss.
	for _, bad := range []any{float64(1e30), float64(-1e30), float64(1 << 53), float64(-(1 << 53)), int64(1 << 53)} {
		if _, ok := asStrictInt(bad); ok {
			t.Fatalf("asStrictInt(%v) = ok, want false", bad)
		}
	}
	maxVal := 100
	if _, _, _, err := ValidateAndCanonicalizeRunbookParams(
		[]model.RunbookParamSchema{{Name: "replicas", Format: model.RunbookParamFormatIntRange, Required: true, MaxInt: &maxVal}},
		map[string]any{"replicas": float64(1e30)},
	); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("ValidateAndCanonicalizeRunbookParams(1e30) = %v, want ErrValidationFailed", err)
	}

	// P1-5: Truncated PEM private key (cut mid-block by 16 KiB limit, no -----END footer) MUST be scrubbed.
	truncPEM := []byte("response body before key -----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEAsupersecretkeybytes")
	scrubbed := ScrubAndTruncateRunbookOutput(truncPEM, "")
	if strings.Contains(scrubbed, "MIIEpAIBAAKCAQEA") || !strings.Contains(scrubbed, "[REDACTED_PRIVATE_KEY]") {
		t.Fatalf("truncated PEM key was not scrubbed: %q", scrubbed)
	}

	// [BLOCK-P0-3]: buildSafeActionPreview MUST redact webhook query secrets & token paths.
	preview, err := buildSafeActionPreview(
		model.RunbookActionWebhookCall,
		model.RunbookActionConfig{},
		&model.RunbookTargetRecord{
			RunbookTarget: model.RunbookTarget{
				TargetType: model.RunbookTargetTypeWebhook,
				Config: model.RunbookTargetConfig{
					Webhook: &model.WebhookTargetConfig{
						URL:    "https://oapi.dingtalk.com/robot/send?access_token=topsecret987654",
						Method: "POST",
					},
				},
			},
		},
		map[string]any{},
	)
	if err != nil {
		t.Fatalf("buildSafeActionPreview: %v", err)
	}
	if u, _ := preview["url"].(string); strings.Contains(u, "topsecret987654") || !strings.Contains(u, "****") {
		t.Fatalf("buildSafeActionPreview leaked raw webhook token: %q", u)
	}
}
