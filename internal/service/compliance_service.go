package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

// CompliancePostureFacts holds raw factual SQL metrics across all 10 SOC2 /
// ISO27001 technical controls (zero secrets, ciphertexts, or raw SQL).
type CompliancePostureFacts struct {
	// 1. MFA policy & enrollment
	RequireMFAForAdmins           bool
	RequireMFAForProductionAccess bool
	RequireMFAForAllUsers         bool
	ActiveUsers                   int64
	ActiveAdmins                  int64
	EnrolledActiveUsers           int64
	EnrolledActiveAdmins          int64

	// 2. Password hash hygiene
	LegacyPasswordHashUsers int64

	// 3. RBAC & machine hygiene
	ActiveEditors              int64
	ActiveViewers              int64
	GlobalAccessUsers          int64
	ScopedAccessUsers          int64
	ActiveTeams                int64
	TeamScopeBindings          int64
	ActiveMachineCredentials   int64
	ExpiringMachineCredentials int64
	NoExpiryMachineCredentials int64

	// 4. Vault encryption hygiene
	VaultTables                 []model.VaultTableSecretInventory
	WebhooksMissingURLEncrypted int64

	// 5. Governed query access
	ProductionQueryTargets    int64
	DisclosurePolicyCount     int64
	QueryAccessRequestsWindow int64
	QueryAccessApprovedWindow int64
	QueryAccessSelfApproved   int64

	// 6. Audit durability
	AuditEventsWindow  int64
	OldestAuditEventAt *time.Time
	NewestAuditEventAt *time.Time
	LatestExportKey    string
	LatestExportAt     *time.Time

	// 7. Incident response governance
	IncidentsWindow            int64
	OpenIncidentsWindow        int64
	ResolvedIncidentsWindow    int64
	ResolvedP1P2Window         int64
	ResolvedP1P2WithPostmortem int64
	ActiveOncallSchedules      int64
	ActiveEscalationPolicies   int64

	// 8. Service SLO coverage
	ActiveProductionServices       int64
	CoveredProductionServicesBySLO int64

	// 9. Change & runbook governance
	ChangesWindow            int64
	ApprovedChangesWindow    int64
	SelfApprovedChanges      int64
	FreezeOverrideChanges    int64
	ActiveChangeFreezeCount  int64
	RunbookExecutionsWindow  int64
	ApprovedRunbooksWindow   int64
	UnknownRunbookExecutions int64

	// 10. External integration hardening
	ActiveAlertIntegrations   int64
	HMACAlertIntegrations     int64
	ActiveIMCallbacks         int64
	TenantBoundIMCallbacks    int64
	ActiveCIIntegrations      int64
	EnvBoundCIIntegrations    int64
	PrefixBoundCIIntegrations int64
	ActiveWebhooks            int64
	EncryptedURLWebhooks      int64
}

// ComplianceTabularArtifact holds redacted CSV columns and deterministic rows.
type ComplianceTabularArtifact struct {
	Header       []string
	Rows         [][]string
	TotalMatched int64
}

// ComplianceRepository defines MySQL queries and fail-closed ledger persistence
// for the SOC2 / ISO27001 Compliance Audit Center.
type ComplianceRepository interface {
	CollectPostureFacts(ctx context.Context, windowFrom, windowTo time.Time, envelopeVersion, primaryKeyID string) (CompliancePostureFacts, error)
	ListEvidenceExports(ctx context.Context, page, pageSize int) ([]model.ComplianceEvidenceExportRecord, int, error)
	RecordEvidenceExportWithAudit(ctx context.Context, rec model.ComplianceEvidenceExportRecord) (model.ComplianceEvidenceExportRecord, error)
	ExportTabularArtifact(ctx context.Context, artifact string, windowFrom, windowTo time.Time, maxRows int) (ComplianceTabularArtifact, error)
}

// ComplianceService computes honest SOC2/ISO27001 technical posture and builds
// bounded, deterministic, SHA-256 verifiable evidence pack ZIP archives.
type ComplianceService struct {
	repo                 ComplianceRepository
	keyring              *credvault.Keyring
	authAuditFailCount   func() int64
	queryEvidenceFailCnt func() int64
	clock                Clock
	maxArchiveBytes      int
	exportKeyGen         func(time.Time) string
	onExport             func(result string)
}

// WithMetricsObserver attaches a low-cardinality metric hook for compliance export outcomes.
func (s *ComplianceService) WithMetricsObserver(fn func(result string)) *ComplianceService {
	if s != nil {
		s.onExport = fn
	}
	return s
}

// NewComplianceService constructs a ComplianceService.
func NewComplianceService(
	repo ComplianceRepository,
	keyring *credvault.Keyring,
	authAuditFailCount func() int64,
	queryEvidenceFailCount func() int64,
	clock Clock,
) *ComplianceService {
	if clock == nil {
		clock = wallClock{}
	}
	return &ComplianceService{
		repo:                 repo,
		keyring:              keyring,
		authAuditFailCount:   authAuditFailCount,
		queryEvidenceFailCnt: queryEvidenceFailCount,
		clock:                clock,
		maxArchiveBytes:      model.MaxComplianceExportArchiveBytes,
	}
}

// WithMaxArchiveBytes overrides the ZIP byte cap (used in unit/integration tests for 413 coverage).
func (s *ComplianceService) WithMaxArchiveBytes(limit int) *ComplianceService {
	if s != nil && limit > 0 {
		s.maxArchiveBytes = limit
	}
	return s
}

// GetPosture computes all 10 deterministic SOC2/ISO27001 controls from live SQL
// facts without fabricated percentage scores (ADR-1 / C-W1-P0-7).
func (s *ComplianceService) GetPosture(ctx context.Context, actor AuthenticatedUser, rawWindow string) (model.CompliancePostureResponse, error) {
	if err := requireGlobalAdminActor(actor); err != nil {
		return model.CompliancePostureResponse{}, err
	}
	window, days, err := model.ParseComplianceWindow(rawWindow)
	if err != nil {
		return model.CompliancePostureResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	now := s.now().UTC().Truncate(time.Microsecond)
	windowFrom := now.AddDate(0, 0, -days)
	return s.evaluatePostureRange(ctx, window, windowFrom, now, now)
}

func (s *ComplianceService) evaluatePostureRange(
	ctx context.Context,
	windowLabel string,
	windowFrom, windowTo, generatedAt time.Time,
) (model.CompliancePostureResponse, error) {
	envVer := credvault.EnvelopeVersion
	primaryKeyID := credvault.DerivedKeyID
	providerName := credvault.ProviderNameEnv
	derivedFallback := true
	if s.keyring != nil {
		envVer = s.keyring.ActiveEnvelopeVersion()
		primaryKeyID = s.keyring.PrimaryKeyID()
		providerName = s.keyring.ProviderName()
		derivedFallback = s.keyring.IsDerivedFallback()
	}

	facts, err := s.repo.CollectPostureFacts(ctx, windowFrom, windowTo, envVer, primaryKeyID)
	if err != nil {
		return model.CompliancePostureResponse{}, err
	}

	var authAuditFails, queryEvFails int64
	if s.authAuditFailCount != nil {
		authAuditFails = s.authAuditFailCount()
	}
	if s.queryEvidenceFailCnt != nil {
		queryEvFails = s.queryEvidenceFailCnt()
	}

	controls := buildComplianceControls(facts, providerName, envVer, primaryKeyID, derivedFallback, authAuditFails, queryEvFails)
	summary := model.CompliancePostureSummary{Total: len(controls)}
	for _, c := range controls {
		switch c.Status {
		case model.ComplianceControlPass:
			summary.Passed++
		case model.ComplianceControlWarn:
			summary.Warned++
		case model.ComplianceControlFail:
			summary.Failed++
		default:
			summary.InsufficientData++
		}
	}

	return model.CompliancePostureResponse{
		Window:          windowLabel,
		WindowFrom:      windowFrom.UTC(),
		WindowTo:        windowTo.UTC(),
		GeneratedAt:     generatedAt.UTC(),
		AttestationNote: model.ComplianceAttestationNote,
		Summary:         summary,
		Controls:        controls,
	}, nil
}

// ListExports returns paginated immutable compliance evidence pack export records.
func (s *ComplianceService) ListExports(
	ctx context.Context,
	actor AuthenticatedUser,
	page, pageSize int,
) (model.ComplianceEvidenceExportListResponse, error) {
	if err := requireGlobalAdminActor(actor); err != nil {
		return model.ComplianceEvidenceExportListResponse{}, err
	}
	if page < 1 {
		page = model.DefaultPage
	}
	if pageSize <= 0 {
		pageSize = model.DefaultPageSize
	}
	if pageSize > model.MaxPageSize {
		pageSize = model.MaxPageSize
	}
	items, total, err := s.repo.ListEvidenceExports(ctx, page, pageSize)
	if err != nil {
		return model.ComplianceEvidenceExportListResponse{}, err
	}
	if items == nil {
		items = []model.ComplianceEvidenceExportRecord{}
	}
	return model.ComplianceEvidenceExportListResponse{
		Items:    items,
		PageInfo: model.NewPageInfo(page, pageSize, total),
	}, nil
}

// ExportEvidencePack validates bounds, gathers redacted artifacts, builds a
// deterministic SHA-256 verifiable ZIP archive (<= 12 MiB), and fail-closed
// persists the ledger row + compliance.evidence_pack_exported audit event
// BEFORE returning the archive bytes (ADR-2 / C-W1-P0-8).
func (s *ComplianceService) ExportEvidencePack(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.ComplianceEvidencePackRequest,
) (out model.ComplianceEvidencePackOutput, retErr error) {
	if err := requireGlobalAdminActor(actor); err != nil {
		return model.ComplianceEvidencePackOutput{}, err
	}
	now := s.now().UTC().Truncate(time.Microsecond)

	windowTo := now
	if req.To != nil {
		windowTo = req.To.UTC().Truncate(time.Microsecond)
	}
	windowFrom := windowTo.AddDate(0, 0, -model.DefaultComplianceExportWindowDays)
	if req.From != nil {
		windowFrom = req.From.UTC().Truncate(time.Microsecond)
	}
	if !windowFrom.Before(windowTo) {
		return model.ComplianceEvidencePackOutput{}, fmt.Errorf("%w: from must be strictly before to", ErrValidationFailed)
	}
	if windowTo.After(now.Add(5 * time.Minute)) {
		return model.ComplianceEvidencePackOutput{}, fmt.Errorf("%w: to cannot exceed current UTC time by more than 5 minutes", ErrValidationFailed)
	}
	if windowTo.Sub(windowFrom) > time.Duration(model.MaxComplianceExportWindowDays)*24*time.Hour {
		return model.ComplianceEvidencePackOutput{}, fmt.Errorf("%w: export date range cannot exceed %d days", ErrValidationFailed, model.MaxComplianceExportWindowDays)
	}

	artifacts, err := model.NormalizeComplianceArtifacts(req.Artifacts)
	if err != nil {
		return model.ComplianceEvidencePackOutput{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	maxRows := req.MaxRowsPerArtifact
	if maxRows == 0 {
		maxRows = model.DefaultComplianceExportMaxRows
	}
	if maxRows < 1 || maxRows > model.MaxComplianceExportMaxRows {
		return model.ComplianceEvidencePackOutput{}, fmt.Errorf("%w: maxRowsPerArtifact must be between 1 and %d", ErrValidationFailed, model.MaxComplianceExportMaxRows)
	}

	// Arm export telemetry strictly after client-side 400 validation so operator
	// typos never trigger ControlHubComplianceExportFailures; server/DB/413
	// failures below still record result="failed".
	defer func() {
		if s == nil || s.onExport == nil {
			return
		}
		if retErr != nil {
			s.onExport("failed")
			return
		}
		if out.Record.Truncated {
			s.onExport("truncated")
			return
		}
		s.onExport("succeeded")
	}()

	payloads := make([]ComplianceArtifactPayload, 0, len(artifacts))
	var totalRows uint64
	anyTruncated := false

	for _, name := range artifacts {
		if name == model.ComplianceArtifactPostureSummary {
			posture, pErr := s.evaluatePostureRange(ctx, "custom", windowFrom, windowTo, now)
			if pErr != nil {
				return model.ComplianceEvidencePackOutput{}, pErr
			}
			rawJSON, mErr := json.MarshalIndent(posture, "", "  ")
			if mErr != nil {
				return model.ComplianceEvidencePackOutput{}, fmt.Errorf("marshal posture summary artifact: %w", mErr)
			}
			rawJSON = append(rawJSON, '\n')
			payloads = append(payloads, ComplianceArtifactPayload{
				Path:         artifactArchivePath(name),
				Content:      rawJSON,
				RowCount:     len(posture.Controls),
				TotalMatched: int64(len(posture.Controls)),
				Truncated:    false,
			})
			totalRows += uint64(len(posture.Controls))
			continue
		}

		tab, tErr := s.repo.ExportTabularArtifact(ctx, name, windowFrom, windowTo, maxRows)
		if tErr != nil {
			return model.ComplianceEvidencePackOutput{}, tErr
		}
		csvBytes, cErr := RenderComplianceCSV(tab.Header, tab.Rows)
		if cErr != nil {
			return model.ComplianceEvidencePackOutput{}, cErr
		}
		truncated := tab.TotalMatched > int64(len(tab.Rows))
		if truncated {
			anyTruncated = true
		}
		totalRows += uint64(len(tab.Rows))
		payloads = append(payloads, ComplianceArtifactPayload{
			Path:         artifactArchivePath(name),
			Content:      csvBytes,
			RowCount:     len(tab.Rows),
			TotalMatched: tab.TotalMatched,
			Truncated:    truncated,
		})
	}

	exportKey := s.generateExportKey(now)
	kmsProvider := credvault.ProviderNameEnv
	if s.keyring != nil {
		kmsProvider = s.keyring.ProviderName()
	}

	zipBytes, manifest, manifestSHA, archiveSHA, err := BuildComplianceEvidencePackZIP(
		exportKey, now, windowFrom, windowTo, actor.ID, kmsProvider, payloads, s.maxArchiveBytes,
	)
	if err != nil {
		return model.ComplianceEvidencePackOutput{}, err
	}

	ledgerRec := model.ComplianceEvidenceExportRecord{
		ExportKey:          exportKey,
		ExportedByUserID:   actor.ID,
		WindowFrom:         windowFrom,
		WindowTo:           windowTo,
		Artifacts:          artifacts,
		MaxRowsPerArtifact: maxRows,
		TotalRows:          totalRows,
		Truncated:          anyTruncated,
		ArchiveBytes:       uint64(len(zipBytes)),
		ManifestSHA256:     manifestSHA,
		ArchiveSHA256:      archiveSHA,
		CreatedAt:          now,
	}
	// Fail-closed: ledger + self-audit MUST succeed before returning ZIP bytes.
	saved, err := s.repo.RecordEvidenceExportWithAudit(ctx, ledgerRec)
	if err != nil {
		return model.ComplianceEvidencePackOutput{}, fmt.Errorf("record compliance evidence export: %w", err)
	}

	return model.ComplianceEvidencePackOutput{
		Record:   saved,
		Manifest: manifest,
		ZipBytes: zipBytes,
	}, nil
}

func (s *ComplianceService) generateExportKey(now time.Time) string {
	if s.exportKeyGen != nil {
		return s.exportKeyGen(now)
	}
	var raw [6]byte
	_, _ = io.ReadFull(rand.Reader, raw[:])
	return fmt.Sprintf("CEP-%s-%s", now.UTC().Format("20060102"), hex.EncodeToString(raw[:]))
}

func (s *ComplianceService) now() time.Time {
	if s.clock != nil {
		return s.clock.Now()
	}
	return time.Now()
}

func artifactArchivePath(name string) string {
	switch name {
	case model.ComplianceArtifactPostureSummary:
		return "artifacts/01_posture_summary.json"
	case model.ComplianceArtifactAuditEvents:
		return "artifacts/02_audit_events.csv"
	case model.ComplianceArtifactUsersAndRBAC:
		return "artifacts/03_users_and_rbac.csv"
	case model.ComplianceArtifactQueryAccessRequests:
		return "artifacts/04_query_access_requests.csv"
	case model.ComplianceArtifactQueryExecutions:
		return "artifacts/05_query_executions.csv"
	case model.ComplianceArtifactChangeRequests:
		return "artifacts/06_change_requests.csv"
	case model.ComplianceArtifactGovernanceWindows:
		return "artifacts/07_governance_windows.csv"
	case model.ComplianceArtifactRunbookExecutions:
		return "artifacts/08_runbook_executions.csv"
	case model.ComplianceArtifactIncidents:
		return "artifacts/09_incidents.csv"
	case model.ComplianceArtifactServiceSLOs:
		return "artifacts/10_service_slos.csv"
	case model.ComplianceArtifactIntegrationInventory:
		return "artifacts/11_integration_inventory.csv"
	default:
		return "artifacts/99_" + name + ".csv"
	}
}

func buildComplianceControls(
	f CompliancePostureFacts,
	kmsProvider, envVer, primaryKeyID string,
	derivedFallback bool,
	authAuditFails, queryEvFails int64,
) []model.ComplianceControlResult {
	var totalSecrets, totalLegacy int64
	for _, tbl := range f.VaultTables {
		totalSecrets += tbl.TotalCount
		totalLegacy += tbl.LegacyCount
	}

	// 1. mfa_policy_and_enrollment
	mfaStatus := model.ComplianceControlPass
	mfaSummary := "Admin MFA policy is enforced and all active administrators are enrolled"
	switch {
	case f.ActiveAdmins == 0:
		mfaStatus = model.ComplianceControlInsufficientData
		mfaSummary = "No active administrator accounts found to evaluate MFA coverage"
	case f.EnrolledActiveAdmins == 0 || (f.RequireMFAForAdmins && f.EnrolledActiveAdmins < f.ActiveAdmins):
		mfaStatus = model.ComplianceControlFail
		mfaSummary = fmt.Sprintf("%d/%d active admins enrolled in TOTP MFA (requireMfaForAdmins=%t)", f.EnrolledActiveAdmins, f.ActiveAdmins, f.RequireMFAForAdmins)
	case !f.RequireMFAForAdmins || f.EnrolledActiveAdmins < f.ActiveAdmins || (f.RequireMFAForAllUsers && f.EnrolledActiveUsers < f.ActiveUsers):
		mfaStatus = model.ComplianceControlWarn
		mfaSummary = fmt.Sprintf("TOTP MFA partially enforced (%d/%d active admins, %d/%d active users enrolled; requireMfaForAdmins=%t)", f.EnrolledActiveAdmins, f.ActiveAdmins, f.EnrolledActiveUsers, f.ActiveUsers, f.RequireMFAForAdmins)
	}

	// 2. password_hash_hygiene
	pwStatus := model.ComplianceControlPass
	pwSummary := "All active operator accounts use Argon2id password hashing"
	switch {
	case f.ActiveUsers == 0:
		pwStatus = model.ComplianceControlInsufficientData
		pwSummary = "No active operator accounts found"
	case f.LegacyPasswordHashUsers > 0:
		pwStatus = model.ComplianceControlFail
		pwSummary = fmt.Sprintf("%d active operator account(s) still use legacy non-Argon2id hashes", f.LegacyPasswordHashUsers)
	}

	// 3. rbac_and_machine_hygiene
	rbacStatus := model.ComplianceControlPass
	rbacSummary := "RBAC role distribution and machine credential expiration bounds are healthy"
	switch {
	case f.ActiveUsers == 0:
		rbacStatus = model.ComplianceControlInsufficientData
		rbacSummary = "No active operator accounts found"
	case f.NoExpiryMachineCredentials > 0:
		rbacStatus = model.ComplianceControlFail
		rbacSummary = fmt.Sprintf("%d active machine credential(s) lack an expiration timestamp", f.NoExpiryMachineCredentials)
	case f.ExpiringMachineCredentials > 0:
		rbacStatus = model.ComplianceControlWarn
		rbacSummary = fmt.Sprintf("%d active machine credential(s) expire within 14 days", f.ExpiringMachineCredentials)
	case f.ActiveUsers > 1 && f.ActiveAdmins == f.ActiveUsers && f.ScopedAccessUsers == 0:
		rbacStatus = model.ComplianceControlWarn
		rbacSummary = "All active operator accounts hold unrestricted global admin access; consider least-privilege roles and scoped teams"
	}

	// 4. vault_encryption_hygiene
	vaultStatus := model.ComplianceControlPass
	vaultSummary := fmt.Sprintf("Vault active under provider=%s (%s) with zero legacy-keyed secrets across 7 tables", kmsProvider, envVer)
	switch {
	case f.WebhooksMissingURLEncrypted > 0:
		vaultStatus = model.ComplianceControlFail
		vaultSummary = fmt.Sprintf("%d governance webhook(s) still have unencrypted legacy URL rows; run vault rewrap", f.WebhooksMissingURLEncrypted)
	case derivedFallback || totalLegacy > 0:
		vaultStatus = model.ComplianceControlWarn
		vaultSummary = fmt.Sprintf("provider=%s derivedFallback=%t legacySecrets=%d/%d across 7 secret tables", kmsProvider, derivedFallback, totalLegacy, totalSecrets)
	}

	// 5. governed_query_access
	queryStatus := model.ComplianceControlPass
	querySummary := "Production query governance, disclosure policies, and two-person access reviews verified"
	switch {
	case f.QueryAccessSelfApproved > 0:
		queryStatus = model.ComplianceControlFail
		querySummary = fmt.Sprintf("Detected %d self-approved query access request(s)", f.QueryAccessSelfApproved)
	case f.ProductionQueryTargets == 0 && f.QueryAccessRequestsWindow == 0:
		queryStatus = model.ComplianceControlInsufficientData
		querySummary = "No active production query targets or query access requests in the selected window"
	case f.ProductionQueryTargets > 0 && f.DisclosurePolicyCount == 0:
		queryStatus = model.ComplianceControlWarn
		querySummary = fmt.Sprintf("%d active production query target(s) configured with 0 column disclosure policies", f.ProductionQueryTargets)
	}

	// 6. audit_durability
	auditStatus := model.ComplianceControlPass
	auditSummary := fmt.Sprintf("%d audit event(s) persisted in window with zero persistence failures", f.AuditEventsWindow)
	switch {
	case authAuditFails > 0 || queryEvFails > 0:
		auditStatus = model.ComplianceControlFail
		auditSummary = fmt.Sprintf("In-process evidence persistence failures observed (authAudit=%d, queryEvidence=%d)", authAuditFails, queryEvFails)
	case f.AuditEventsWindow == 0:
		auditStatus = model.ComplianceControlInsufficientData
		auditSummary = "No audit events recorded in the selected time window"
	}

	// 7. incident_response_governance
	incStatus := model.ComplianceControlPass
	incSummary := "Incident response schedules, escalation policies, and P1/P2 postmortem coverage verified"
	switch {
	case f.IncidentsWindow == 0 && f.ActiveOncallSchedules == 0 && f.ActiveEscalationPolicies == 0:
		incStatus = model.ComplianceControlInsufficientData
		incSummary = "No incidents, on-call schedules, or escalation policies present to evaluate"
	case f.ResolvedP1P2Window > 0 && f.ResolvedP1P2WithPostmortem < f.ResolvedP1P2Window:
		incStatus = model.ComplianceControlWarn
		incSummary = fmt.Sprintf("%d/%d resolved P1/P2 incident(s) in window have a shared postmortem", f.ResolvedP1P2WithPostmortem, f.ResolvedP1P2Window)
	case f.ActiveOncallSchedules == 0 || f.ActiveEscalationPolicies == 0:
		incStatus = model.ComplianceControlWarn
		incSummary = fmt.Sprintf("Active on-call schedules=%d, escalation policies=%d", f.ActiveOncallSchedules, f.ActiveEscalationPolicies)
	}

	// 8. service_slo_coverage
	sloStatus := model.ComplianceControlPass
	sloSummary := fmt.Sprintf("All %d active production service(s) are covered by active SLO definitions", f.ActiveProductionServices)
	switch {
	case f.ActiveProductionServices == 0:
		sloStatus = model.ComplianceControlInsufficientData
		sloSummary = "No active production service CIs found to evaluate SLO coverage"
	case f.CoveredProductionServicesBySLO == 0:
		sloStatus = model.ComplianceControlFail
		sloSummary = fmt.Sprintf("0/%d active production service(s) have an active SLO", f.ActiveProductionServices)
	case f.CoveredProductionServicesBySLO < f.ActiveProductionServices:
		sloStatus = model.ComplianceControlWarn
		sloSummary = fmt.Sprintf("%d/%d active production service(s) covered by active SLOs", f.CoveredProductionServicesBySLO, f.ActiveProductionServices)
	}

	// 9. change_and_runbook_governance
	chgStatus := model.ComplianceControlPass
	chgSummary := "Change approvals and governed runbook executions show zero integrity violations or stale leases"
	switch {
	case f.SelfApprovedChanges > 0:
		chgStatus = model.ComplianceControlFail
		chgSummary = fmt.Sprintf("Detected %d self-approved change request(s)", f.SelfApprovedChanges)
	case f.ChangesWindow == 0 && f.RunbookExecutionsWindow == 0:
		chgStatus = model.ComplianceControlInsufficientData
		chgSummary = "No change requests or runbook executions occurred in the selected window"
	case f.UnknownRunbookExecutions > 0 || f.FreezeOverrideChanges > 0:
		chgStatus = model.ComplianceControlWarn
		chgSummary = fmt.Sprintf("%d stale unknown runbook lease(s) and %d emergency freeze override(s) in window", f.UnknownRunbookExecutions, f.FreezeOverrideChanges)
	}

	// 10. external_integration_hardening
	intTotal := f.ActiveAlertIntegrations + f.ActiveIMCallbacks + f.ActiveCIIntegrations + f.ActiveWebhooks
	intStatus := model.ComplianceControlPass
	intSummary := fmt.Sprintf("All %d active external integration(s) meet cryptographic and scope-binding hardening controls", intTotal)
	switch {
	case intTotal == 0:
		intStatus = model.ComplianceControlInsufficientData
		intSummary = "No active external alert, IM callback, CI/CD, or governance webhook integrations configured"
	case f.ActiveWebhooks > f.EncryptedURLWebhooks || f.ActiveIMCallbacks > f.TenantBoundIMCallbacks:
		intStatus = model.ComplianceControlFail
		intSummary = "One or more active webhooks lack URL encryption or IM callbacks lack tenant binding"
	case f.ActiveAlertIntegrations > f.HMACAlertIntegrations || f.ActiveCIIntegrations > f.EnvBoundCIIntegrations:
		intStatus = model.ComplianceControlWarn
		intSummary = fmt.Sprintf("HMAC alerts=%d/%d, env-scoped CI=%d/%d, prefix-scoped CI=%d/%d",
			f.HMACAlertIntegrations, f.ActiveAlertIntegrations,
			f.EnvBoundCIIntegrations, f.ActiveCIIntegrations,
			f.PrefixBoundCIIntegrations, f.ActiveCIIntegrations)
	}

	auditEv := map[string]any{
		"auditEventsInWindow":            f.AuditEventsWindow,
		"authAuditPersistenceFailures":   authAuditFails,
		"queryEvidencePersistenceFailed": queryEvFails,
	}
	if f.OldestAuditEventAt != nil {
		auditEv["oldestAuditEventAt"] = f.OldestAuditEventAt.UTC().Format(time.RFC3339)
	}
	if f.NewestAuditEventAt != nil {
		auditEv["newestAuditEventAt"] = f.NewestAuditEventAt.UTC().Format(time.RFC3339)
	}
	if f.LatestExportKey != "" {
		auditEv["latestExportKey"] = f.LatestExportKey
	}
	if f.LatestExportAt != nil {
		auditEv["latestExportAt"] = f.LatestExportAt.UTC().Format(time.RFC3339)
	}

	return []model.ComplianceControlResult{
		{
			ID:            "mfa_policy_and_enrollment",
			Title:         "MFA Policy & Administrator Enrollment",
			FrameworkRefs: []string{"SOC2 CC6.1", "ISO27001 A.5.17"},
			Status:        mfaStatus,
			Summary:       mfaSummary,
			Evidence: map[string]any{
				"requireMfaForAdmins":           f.RequireMFAForAdmins,
				"requireMfaForProductionAccess": f.RequireMFAForProductionAccess,
				"requireMfaForAllUsers":         f.RequireMFAForAllUsers,
				"activeUsers":                   f.ActiveUsers,
				"activeAdmins":                  f.ActiveAdmins,
				"enrolledActiveUsers":           f.EnrolledActiveUsers,
				"enrolledActiveAdmins":          f.EnrolledActiveAdmins,
			},
		},
		{
			ID:            "password_hash_hygiene",
			Title:         "Password Hash Hygiene (Argon2id)",
			FrameworkRefs: []string{"SOC2 CC6.1", "ISO27001 A.8.5"},
			Status:        pwStatus,
			Summary:       pwSummary,
			Evidence: map[string]any{
				"activeUsers":             f.ActiveUsers,
				"legacyPasswordHashUsers": f.LegacyPasswordHashUsers,
			},
		},
		{
			ID:            "rbac_and_machine_hygiene",
			Title:         "RBAC Scope & Machine Credential Hygiene",
			FrameworkRefs: []string{"SOC2 CC6.2", "ISO27001 A.5.15"},
			Status:        rbacStatus,
			Summary:       rbacSummary,
			Evidence: map[string]any{
				"activeAdmins":               f.ActiveAdmins,
				"activeEditors":              f.ActiveEditors,
				"activeViewers":              f.ActiveViewers,
				"globalAccessUsers":          f.GlobalAccessUsers,
				"scopedAccessUsers":          f.ScopedAccessUsers,
				"activeTeams":                f.ActiveTeams,
				"teamScopeBindings":          f.TeamScopeBindings,
				"activeMachineCredentials":   f.ActiveMachineCredentials,
				"expiringMachineCredentials": f.ExpiringMachineCredentials,
				"noExpiryMachineCredentials": f.NoExpiryMachineCredentials,
			},
		},
		{
			ID:            "vault_encryption_hygiene",
			Title:         "Vault & External KMS Encryption Hygiene",
			FrameworkRefs: []string{"SOC2 CC6.7", "ISO27001 A.8.24"},
			Status:        vaultStatus,
			Summary:       vaultSummary,
			Evidence: map[string]any{
				"kmsProvider":                 kmsProvider,
				"activeEnvelopeVersion":       envVer,
				"primaryKeyId":                primaryKeyID,
				"derivedFallback":             derivedFallback,
				"totalSecrets":                totalSecrets,
				"totalLegacySecrets":          totalLegacy,
				"webhooksMissingUrlEncrypted": f.WebhooksMissingURLEncrypted,
				"tables":                      f.VaultTables,
			},
		},
		{
			ID:            "governed_query_access",
			Title:         "Governed Production Query Access & Disclosure",
			FrameworkRefs: []string{"SOC2 CC6.3", "ISO27001 A.8.12"},
			Status:        queryStatus,
			Summary:       querySummary,
			Evidence: map[string]any{
				"productionQueryTargets":    f.ProductionQueryTargets,
				"disclosurePolicyCount":     f.DisclosurePolicyCount,
				"queryAccessRequestsWindow": f.QueryAccessRequestsWindow,
				"queryAccessApprovedWindow": f.QueryAccessApprovedWindow,
				"queryAccessSelfApproved":   f.QueryAccessSelfApproved,
			},
		},
		{
			ID:            "audit_durability",
			Title:         "Audit Log Durability & Export Integrity",
			FrameworkRefs: []string{"SOC2 CC7.2", "ISO27001 A.8.15"},
			Status:        auditStatus,
			Summary:       auditSummary,
			Evidence:      auditEv,
		},
		{
			ID:            "incident_response_governance",
			Title:         "Incident Response & Postmortem Governance",
			FrameworkRefs: []string{"SOC2 CC7.3", "ISO27001 A.5.24"},
			Status:        incStatus,
			Summary:       incSummary,
			Evidence: map[string]any{
				"incidentsInWindow":          f.IncidentsWindow,
				"openIncidentsInWindow":      f.OpenIncidentsWindow,
				"resolvedIncidentsInWindow":  f.ResolvedIncidentsWindow,
				"resolvedP1P2InWindow":       f.ResolvedP1P2Window,
				"resolvedP1P2WithPostmortem": f.ResolvedP1P2WithPostmortem,
				"activeOncallSchedules":      f.ActiveOncallSchedules,
				"activeEscalationPolicies":   f.ActiveEscalationPolicies,
			},
		},
		{
			ID:            "service_slo_coverage",
			Title:         "Production Service SLO Coverage",
			FrameworkRefs: []string{"SOC2 CC7.4", "ISO27001 A.8.16"},
			Status:        sloStatus,
			Summary:       sloSummary,
			Evidence: map[string]any{
				"activeProductionServices":       f.ActiveProductionServices,
				"coveredProductionServicesBySlo": f.CoveredProductionServicesBySLO,
			},
		},
		{
			ID:            "change_and_runbook_governance",
			Title:         "Change Approval, Freeze & Runbook Governance",
			FrameworkRefs: []string{"SOC2 CC8.1", "ISO27001 A.8.32"},
			Status:        chgStatus,
			Summary:       chgSummary,
			Evidence: map[string]any{
				"changesInWindow":          f.ChangesWindow,
				"approvedChangesInWindow":  f.ApprovedChangesWindow,
				"selfApprovedChanges":      f.SelfApprovedChanges,
				"freezeOverrideChanges":    f.FreezeOverrideChanges,
				"activeChangeFreezeCount":  f.ActiveChangeFreezeCount,
				"runbookExecutionsWindow":  f.RunbookExecutionsWindow,
				"approvedRunbooksWindow":   f.ApprovedRunbooksWindow,
				"unknownRunbookExecutions": f.UnknownRunbookExecutions,
			},
		},
		{
			ID:            "external_integration_hardening",
			Title:         "External Integration Cryptographic & Scope Hardening",
			FrameworkRefs: []string{"SOC2 CC6.6", "ISO27001 A.8.20"},
			Status:        intStatus,
			Summary:       intSummary,
			Evidence: map[string]any{
				"activeAlertIntegrations":   f.ActiveAlertIntegrations,
				"hmacAlertIntegrations":     f.HMACAlertIntegrations,
				"activeImCallbacks":         f.ActiveIMCallbacks,
				"tenantBoundImCallbacks":    f.TenantBoundIMCallbacks,
				"activeCiIntegrations":      f.ActiveCIIntegrations,
				"envBoundCiIntegrations":    f.EnvBoundCIIntegrations,
				"prefixBoundCiIntegrations": f.PrefixBoundCIIntegrations,
				"activeWebhooks":            f.ActiveWebhooks,
				"encryptedUrlWebhooks":      f.EncryptedURLWebhooks,
			},
		},
	}
}
