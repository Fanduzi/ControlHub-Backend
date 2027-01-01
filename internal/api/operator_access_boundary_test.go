// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/testsupport/memoryuser"
	"github.com/fan/controlhub/internal/testsupport/operatoraccess"
)

// TestOperatorAccessBoundary proves the router-level operator authorization
// matrix against the shared operatoraccess policy: anonymous operators get 401
// on every protected operation; editors get 2xx on editor-readable and
// fresh-any-role operations and 403 on admin-gated ones; admins get 2xx on
// admin-gated operations. Conditional saved-statement mutations (38R) are
// exercised in a dedicated subtest because their outcome depends on statement
// scope and ownership — they must not be flattened into a uniform editor 2xx.
func TestOperatorAccessBoundary(t *testing.T) {
	server := NewTestServer()
	deps := server.deps
	deps.AuthService = service.NewAuthService(memoryuser.New(
		model.UserCredential{ID: 1, Email: "admin@example.com", RoleName: "admin", IsActive: true, AuthorizationVersion: 1, PasswordHash: "fcf730b6d95236ecd3c9fc2d92d7b6b2bb061514961aec041d6c7a7192f592e4"},
		model.UserCredential{ID: 7, RoleName: "editor", IsActive: true, AuthorizationVersion: 1},
		model.UserCredential{ID: 8, RoleName: "editor", IsActive: true, AuthorizationVersion: 1},
		model.UserCredential{ID: 42, RoleName: "admin", IsActive: true, AuthorizationVersion: 1},
		model.UserCredential{ID: 43, RoleName: "viewer", IsActive: true, AuthorizationVersion: 1},
	), "test-secret")
	// Wire the real 38R saved-statement service over an in-memory store so the
	// service-level scope/owner authorization is exercised through the router
	// instead of a permissive fake. The query target fixture pins a complete
	// mysql target at resource 22 (host+port) so the credential surface is
	// exercisable; the other seeded targets are irrelevant to the boundary.
	targetRepo := fakeQueryTargetRepo{targets: []fakeQueryTargetRow{{
		environmentID: 1,
		target: model.QueryTarget{
			ResourceID: 22, ResourceName: "boundary-mysql-prod", DisplayName: "Boundary MySQL Prod", ResourceType: model.ResourceTypeDatabaseInstance,
			ConnectionContext: model.QueryTargetConnectionContext{Environment: "Production", Owner: "DBA Team", Engine: "mysql", Host: "boundary-mysql.internal", Port: 3306},
		},
	}}}
	savedStore := &memorySavedStatementStore{statements: map[uint64]model.QuerySavedStatement{}, nextID: 1}
	deps.QuerySavedStatementService = service.NewQuerySavedStatementService(savedStore, savedStore, targetRepo, boundaryGuard{})
	deps.QueryCredentialService = service.NewQueryCredentialService(targetRepo, &fakeCredentialMetadataStore{}, service.NewEnvCredentialResolver())
	// Fresh-actor query surfaces use handler-level stubs: the boundary under
	// test is authorization, not SQL execution. The stubs return 2xx whenever
	// the actor passes the freshness gate.
	deps.MachinePrincipalService = &fakeMachinePrincipalAPI{}
	deps.UserAdminService = &stubUserAdminAPI{}
	deps.UserMFAService = &stubUserMFABoundaryAPI{}
	deps.TeamService = &stubTeamBoundaryAPI{}
	deps.SecurityPolicyService = &stubSecurityPolicyBoundaryAPI{}
	deps.WebhookService = &stubWebhookBoundaryAPI{}
	deps.AlertIntegrationService = &stubAlertIntegrationBoundaryAPI{}
	deps.AlertIntakeService = &stubAlertIntakeBoundaryAPI{}
	deps.IncidentService = &stubIncidentBoundaryAPI{}
	deps.IncidentForensicsService = &stubIncidentForensicsBoundaryAPI{}
	deps.PostmortemDraftService = &stubPostmortemDraftBoundaryAPI{}
	deps.OncallService = &stubOncallBoundaryAPI{}
	deps.EscalationPolicyService = &stubEscalationPolicyBoundaryAPI{}
	deps.BlastRadiusService = &stubBlastRadiusBoundaryAPI{}
	deps.ProbeConfigService = &stubProbeConfigBoundaryAPI{}
	deps.GovernanceWindowService = &stubGovernanceWindowBoundaryAPI{}
	deps.ChangeRequestService = &stubChangeRequestBoundaryAPI{}
	deps.ChangePreflightService = &stubChangePreflightBoundaryAPI{}
	deps.ApprovalWorkflowService = &stubApprovalWorkflowBoundaryAPI{}
	deps.RunbookTargetService = &stubRunbookTargetBoundaryAPI{}
	deps.RunbookService = &stubRunbookBoundaryAPI{}
	deps.RunbookExecutionService = &stubRunbookExecutionBoundaryAPI{}
	deps.DiscoveryRunService = &stubDiscoveryRunBoundaryAPI{}
	deps.SREMetricsService = &stubSREMetricsBoundaryAPI{}
	deps.ServiceSLOService = &stubServiceSLOBoundaryAPI{}
	deps.IMCallbackService = &stubIMCallbackBoundaryAPI{}
	deps.CIIntegrationService = &stubCIIntegrationBoundaryAPI{}
	deps.KMSSecurityService = &stubKMSSecurityBoundaryAPI{}
	deps.ComplianceService = &stubComplianceBoundaryAPI{}
	deps.ScheduledJobService = &stubScheduledJobBoundaryAPI{}
	deps.ExpiryRadarService = &stubExpiryRadarBoundaryAPI{}
	deps.DBHealthDigestService = &stubDBHealthDigestBoundaryAPI{}
	deps.StatusPageService = &stubStatusPageBoundaryAPI{}
	deps.SQLPrecheckService = &stubSQLPrecheckBoundaryAPI{}
	deps.SQLAuditRuleService = &stubSQLAuditRuleBoundaryAPI{}
	deps.DataDictionaryService = &stubDataDictionaryBoundaryAPI{}
	deps.TeamSQLSnippetService = &stubTeamSnippetBoundaryAPI{}
	deps.SchemaDiffService = &stubSchemaDiffBoundaryAPI{}
	deps.DisclosureDiscoveryService = &stubDisclosureDiscoveryBoundaryAPI{}
	deps.DBDiagnosticsService = &stubDBDiagnosticsBoundaryAPI{}
	deps.DBMaintenanceService = &stubDBMaintenanceBoundaryAPI{}
	deps.DBExecCredentialService = &stubDBExecCredentialBoundaryAPI{}
	deps.DBDDLRunnerService = &stubDBDDLRunnerBoundaryAPI{}
	deps.SQLExecPlanService = &stubSQLExecPlanBoundaryAPI{}
	deps.SQLExecService = &stubSQLExecBoundaryAPI{}
	deps.GitOpsSQLService = &stubGitOpsSQLBoundaryAPI{}
	deps.SQLRolloutService = &stubSQLRolloutBoundaryAPI{}
	deps.MCPGovernanceService = &stubMCPGovernanceBoundaryAPI{}
	deps.DataExportService = &stubDataExportBoundaryAPI{}
	deps.PresenceService = &stubPresenceBoundaryAPI{}
	deps.AIProxyService = &stubAIProxyBoundaryAPI{}
	deps.QueryCredentialSecretService = &stubQueryCredentialSecretBoundaryAPI{}
	deps.WorkbookEngineConfigService = &stubWorkbookEngineConfigBoundaryAPI{}
	deps.OnboardingSummaryService = &stubOnboardingSummaryBoundaryAPI{}
	deps.QueryExecutionService = &stubQueryExec{}
	deps.PersonalTableSchemaService = &stubQueryExec{}
	deps.QueryExplainService = &stubExplainAPI{}

	now := time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC)
	boundaryDeployments, boundarySaveBody, editorRunID, adminRunID, sharedRunID := newBoundaryDeploymentFixture(t, deps.TopologyService, now)
	deps.DeploymentService = boundaryDeployments
	accessStore := newAPITestAccessStore()
	accessSvc := service.NewQueryAccessRequestService(accessStore, nil, boundaryFixedClock{now: now})
	deps.QueryAccessRequestService = accessSvc
	router := NewRouter(deps)

	editorToken := mintToken(t, "test-secret", 7, "editor", now)
	editor2Token := mintToken(t, "test-secret", 8, "editor", now)
	adminToken := mintToken(t, "test-secret", 1, "admin", now)
	viewerToken := mintToken(t, "test-secret", 43, "viewer", now)

	seedPendingAccessReq := func(requesterID uint64, role string) uint64 {
		created, err := accessSvc.Submit(context.Background(), service.AuthenticatedUser{ID: requesterID, Role: role}, model.QueryAccessRequestCreateInput{
			Kind:                     model.QueryAccessRequestKindTargetAccess,
			TargetResourceID:         22,
			Reason:                   "boundary test access",
			RequestedDurationMinutes: 60,
		})
		if err != nil {
			t.Fatalf("seed pending access request: %v", err)
		}
		return created.ID
	}

	requestPathFor := func(op operatoraccess.Operation, userID uint64) string {
		switch op.Path {
		case "/query-access-requests/{id}":
			role := "editor"
			if userID == 1 {
				role = "admin"
			}
			return "/query-access-requests/" + strconv.FormatUint(seedPendingAccessReq(userID, role), 10)
		case "/query-access-requests/{id}/cancel":
			role := "editor"
			if userID == 1 {
				role = "admin"
			}
			return "/query-access-requests/" + strconv.FormatUint(seedPendingAccessReq(userID, role), 10) + "/cancel"
		case "/query-access-requests/{id}/approve":
			return "/query-access-requests/" + strconv.FormatUint(seedPendingAccessReq(7, "editor"), 10) + "/approve"
		case "/query-access-requests/{id}/reject":
			return "/query-access-requests/" + strconv.FormatUint(seedPendingAccessReq(7, "editor"), 10) + "/reject"
		case "/query-access-requests/{id}/revoke":
			id := seedPendingAccessReq(7, "editor")
			if _, err := accessSvc.Approve(context.Background(), service.AuthenticatedUser{ID: 1, Role: "admin"}, id, model.QueryAccessRequestApproveInput{}); err != nil {
				t.Fatalf("seed active grant for revoke: %v", err)
			}
			return "/query-access-requests/" + strconv.FormatUint(id, 10) + "/revoke"
		case "/me/investigations/{runId}":
			if userID == 1 {
				return "/me/investigations/" + strconv.FormatUint(adminRunID, 10)
			}
			return "/me/investigations/" + strconv.FormatUint(editorRunID, 10)
		case "/me/investigations/{runId}/rerun":
			if userID == 1 {
				return "/me/investigations/" + strconv.FormatUint(adminRunID, 10) + "/rerun"
			}
			return "/me/investigations/" + strconv.FormatUint(editorRunID, 10) + "/rerun"
		case "/investigations/{runId}":
			return "/investigations/" + strconv.FormatUint(sharedRunID, 10)
		case "/investigations/{runId}/rerun":
			return "/investigations/" + strconv.FormatUint(sharedRunID, 10) + "/rerun"
		default:
			return op.RequestPath
		}
	}
	requestBodyFor := func(op operatoraccess.Operation) string {
		if op.Method == http.MethodPost && op.Path == "/resources/{id}/investigations" {
			return boundarySaveBody
		}
		if op.Method == http.MethodPost && (op.Path == "/me/investigations/{runId}/rerun" || op.Path == "/investigations/{runId}/rerun") {
			return `{"conclusion":"boundary rerun"}`
		}
		return boundaryBody(op)
	}

	// Anonymous: every protected operation rejects with 401 before any role
	// consideration. Bodies are supplied where the route decodes one so the
	// request shape is realistic; the middleware rejects before body handling.
	for _, op := range operatoraccess.All() {
		op := op
		t.Run("anonymous "+op.Method+" "+op.Path, func(t *testing.T) {
			got, body := doBoundaryRequest(t, router, op.Method, requestPathFor(op, 7), requestBodyFor(op), "")
			if got != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401; body=%s", got, body)
			}
		})
	}

	// Editor: 2xx on editor-readable and fresh-any-role operations, 403 on
	// admin-gated operations. Conditional saved-statement mutations are handled
	// by the dedicated 38R subtest below.
	for _, op := range operatoraccess.All() {
		if op.Class == operatoraccess.ConditionalSavedStatementMutation {
			continue
		}
		op := op
		t.Run("editor "+op.Method+" "+op.Path, func(t *testing.T) {
			got, body := doBoundaryRequest(t, router, op.Method, requestPathFor(op, 7), requestBodyFor(op), editorToken)
			switch op.Class {
			case operatoraccess.RouterAdmin, operatoraccess.HandlerAdmin, operatoraccess.FreshTargetApproval, operatoraccess.ConditionalApprovalDecision:
				if got != http.StatusForbidden {
					t.Fatalf("status = %d, want 403; body=%s", got, body)
				}
			default:
				assertBoundary2xx(t, op, got, body)
			}
		})
	}

	// Admin: 2xx on admin-gated operations; the editor-readable surface stays
	// 2xx as well (admins retain editor capabilities).
	for _, op := range operatoraccess.All() {
		if op.Class == operatoraccess.ConditionalSavedStatementMutation {
			continue
		}
		op := op
		t.Run("admin "+op.Method+" "+op.Path, func(t *testing.T) {
			got, body := doBoundaryRequest(t, router, op.Method, requestPathFor(op, 1), requestBodyFor(op), adminToken)
			if op.Class == operatoraccess.FreshTargetApproval {
				if got != http.StatusForbidden {
					t.Fatalf("status = %d, want 403 without target approval; body=%s", got, body)
				}
				return
			}
			assertBoundary2xx(t, op, got, body)
		})
	}

	// 38R conditional saved-statement authorization (service-level, not a
	// router admin gate): editors create personal statements; only admins
	// create shared templates; personal update/delete are owner-only (a
	// non-owner — including an admin — gets 404); shared-template
	// update/delete are admin-only for non-admin actors.
	t.Run("saved-statement 38R conditional authorization", func(t *testing.T) {
		const listPath = "/query-targets/22/saved-statements"
		personal := `{"name":"personal-saved","statement":"select 1 as v","scope":"personal"}`
		shared := `{"name":"shared-saved","statement":"select 1 as v","scope":"shared_template"}`
		update := `{"name":"personal-saved","statement":"select 2 as v"}`

		if got, _ := doBoundaryRequest(t, router, http.MethodPost, listPath, personal, editorToken); got != http.StatusCreated {
			t.Fatalf("editor create personal = %d, want 201", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodPost, listPath, shared, editorToken); got != http.StatusForbidden {
			t.Fatalf("editor create shared_template = %d, want 403", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodPost, listPath, shared, adminToken); got != http.StatusCreated {
			t.Fatalf("admin create shared_template = %d, want 201", got)
		}

		if got, _ := doBoundaryRequest(t, router, http.MethodPut, listPath+"/1", update, editorToken); got != http.StatusNoContent {
			t.Fatalf("editor update own personal = %d, want 204", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodPut, listPath+"/2", update, editorToken); got != http.StatusForbidden {
			t.Fatalf("editor update shared_template = %d, want 403", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodPut, listPath+"/1", update, editor2Token); got != http.StatusNotFound {
			t.Fatalf("non-owner update personal = %d, want 404", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodPut, listPath+"/1", update, viewerToken); got != http.StatusForbidden {
			t.Fatalf("viewer update personal = %d, want 403", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodPut, listPath+"/1", update, adminToken); got != http.StatusNotFound {
			t.Fatalf("admin update non-owner personal = %d, want 404 (personal is owner-only)", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodPut, listPath+"/2", update, adminToken); got != http.StatusNoContent {
			t.Fatalf("admin update shared_template = %d, want 204", got)
		}

		if got, _ := doBoundaryRequest(t, router, http.MethodDelete, listPath+"/2", "", editorToken); got != http.StatusForbidden {
			t.Fatalf("editor delete shared_template = %d, want 403", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodDelete, listPath+"/2", "", adminToken); got != http.StatusNoContent {
			t.Fatalf("admin delete shared_template = %d, want 204", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodDelete, listPath+"/1", "", editorToken); got != http.StatusNoContent {
			t.Fatalf("editor delete own personal = %d, want 204", got)
		}
		// A fresh personal statement so a non-owner delete can be observed (the
		// earlier personal was already removed by its owner).
		if got, _ := doBoundaryRequest(t, router, http.MethodPost, listPath, personal, editorToken); got != http.StatusCreated {
			t.Fatalf("editor create second personal = %d, want 201", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodDelete, listPath+"/3", "", editor2Token); got != http.StatusNotFound {
			t.Fatalf("non-owner delete personal = %d, want 404", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodDelete, listPath+"/3", "", viewerToken); got != http.StatusForbidden {
			t.Fatalf("viewer delete personal = %d, want 403", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodDelete, listPath+"/3", "", editorToken); got != http.StatusNoContent {
			t.Fatalf("editor delete own personal = %d, want 204", got)
		}
		// Admin is also allowed to create personal statements (only the
		// shared_template scope is admin-gated); as owner, admin may update
		// and delete them like any other owner. The admin personal is the
		// fourth created statement, hence id 4.
		if got, _ := doBoundaryRequest(t, router, http.MethodPost, listPath, personal, adminToken); got != http.StatusCreated {
			t.Fatalf("admin create personal = %d, want 201", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodPut, listPath+"/4", update, adminToken); got != http.StatusNoContent {
			t.Fatalf("admin update own personal = %d, want 204", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodDelete, listPath+"/4", "", adminToken); got != http.StatusNoContent {
			t.Fatalf("admin delete own personal = %d, want 204", got)
		}
	})

	// P2-09 conditional approval decision boundary: verify BOTH non-eligible
	// editor denial (403) AND assigned stage-approver editor success (200) on
	// /query-access-requests/{id}/approve|reject and /data-exports/{id}/approve|reject.
	t.Run("conditional approval decision stage-approver vs non-eligible editor", func(t *testing.T) {
		stageOne := 1
		// Seed a pending query access request (owned by user 99) where editor (ID 7) IS assigned to stage 1.
		qarApproveID := uint64(9001)
		accessStore.requests[qarApproveID] = model.QueryAccessRequest{
			ID: qarApproveID, Kind: model.QueryAccessRequestKindTargetAccess, TargetResourceID: 22,
			RequesterUserID: 99, RequestedDurationMinutes: 60, Status: model.QueryAccessRequestStatusPending,
			CreatedAt: now, UpdatedAt: now,
			ApprovalWorkflow: &model.ApprovalWorkflowProgress{
				PolicyName: "Team Lead Stage", WorkflowRound: 1, TotalStages: 2, CurrentStageOrder: &stageOne,
				CanApproveCurrentStage: true,
				Steps:                  []model.ApprovalWorkflowStep{{ID: 1, WorkflowRound: 1, StageOrder: 1, StageLabel: "Lead", ApproverKind: model.ApprovalApproverKindTeamLead, Status: model.ApprovalStepStatusPending}},
			},
		}
		if got, body := doBoundaryRequest(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/approve", qarApproveID), `{"expectedStageOrder":1}`, editorToken); got != http.StatusOK {
			t.Fatalf("assigned editor approve QAR = %d, want 200; body=%s", got, body)
		}
		qarRejectID := uint64(9002)
		accessStore.requests[qarRejectID] = model.QueryAccessRequest{
			ID: qarRejectID, Kind: model.QueryAccessRequestKindTargetAccess, TargetResourceID: 22,
			RequesterUserID: 99, RequestedDurationMinutes: 60, Status: model.QueryAccessRequestStatusPending,
			CreatedAt: now, UpdatedAt: now,
			ApprovalWorkflow: &model.ApprovalWorkflowProgress{
				PolicyName: "Team Lead Stage", WorkflowRound: 1, TotalStages: 2, CurrentStageOrder: &stageOne,
				CanApproveCurrentStage: true,
				Steps:                  []model.ApprovalWorkflowStep{{ID: 2, WorkflowRound: 1, StageOrder: 1, StageLabel: "Lead", ApproverKind: model.ApprovalApproverKindTeamLead, Status: model.ApprovalStepStatusPending}},
			},
		}
		if got, body := doBoundaryRequest(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/reject", qarRejectID), `{"decisionNote":"stage 1 denied","expectedStageOrder":1}`, editorToken); got != http.StatusOK {
			t.Fatalf("assigned editor reject QAR = %d, want 200; body=%s", got, body)
		}
		// Non-eligible editor (CanApproveCurrentStage=false) is denied 403.
		qarDeniedID := uint64(9003)
		accessStore.requests[qarDeniedID] = model.QueryAccessRequest{
			ID: qarDeniedID, Kind: model.QueryAccessRequestKindTargetAccess, TargetResourceID: 22,
			RequesterUserID: 99, RequestedDurationMinutes: 60, Status: model.QueryAccessRequestStatusPending,
			CreatedAt: now, UpdatedAt: now,
			ApprovalWorkflow: &model.ApprovalWorkflowProgress{
				PolicyName: "Other Team Stage", WorkflowRound: 1, TotalStages: 2, CurrentStageOrder: &stageOne,
				CanApproveCurrentStage: false, CannotApproveReason: "not_stage_approver",
				Steps: []model.ApprovalWorkflowStep{{ID: 3, WorkflowRound: 1, StageOrder: 1, StageLabel: "Other", ApproverKind: model.ApprovalApproverKindTeamLead, Status: model.ApprovalStepStatusPending}},
			},
		}
		if got, body := doBoundaryRequest(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/approve", qarDeniedID), `{"expectedStageOrder":1}`, editorToken); got != http.StatusForbidden {
			t.Fatalf("non-eligible editor approve QAR = %d, want 403; body=%s", got, body)
		}
		if got, body := doBoundaryRequest(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/reject", qarDeniedID), `{"decisionNote":"denied","expectedStageOrder":1}`, editorToken); got != http.StatusForbidden {
			t.Fatalf("non-eligible editor reject QAR = %d, want 403; body=%s", got, body)
		}

		// Data export assigned editor (id 9010) -> 200 on approve & reject; non-eligible editor (id 1) -> 403.
		if got, body := doBoundaryRequest(t, router, http.MethodPost, "/data-exports/9010/approve", fmt.Sprintf(`{"expectedSpecSha256":"%s","expectedStageOrder":1}`, strings.Repeat("a", 64)), editorToken); got != http.StatusOK {
			t.Fatalf("assigned editor approve data export = %d, want 200; body=%s", got, body)
		}
		if got, body := doBoundaryRequest(t, router, http.MethodPost, "/data-exports/9010/reject", `{"note":"stage 1 denied","expectedStageOrder":1}`, editorToken); got != http.StatusOK {
			t.Fatalf("assigned editor reject data export = %d, want 200; body=%s", got, body)
		}
		if got, body := doBoundaryRequest(t, router, http.MethodPost, "/data-exports/1/approve", fmt.Sprintf(`{"expectedSpecSha256":"%s"}`, strings.Repeat("a", 64)), editorToken); got != http.StatusForbidden {
			t.Fatalf("non-eligible editor approve data export = %d, want 403; body=%s", got, body)
		}
		if got, body := doBoundaryRequest(t, router, http.MethodPost, "/data-exports/1/reject", `{"note":"denied"}`, editorToken); got != http.StatusForbidden {
			t.Fatalf("non-eligible editor reject data export = %d, want 403; body=%s", got, body)
		}
	})
}

// TestViewerReadOnlyBoundary proves the read-only viewer role may read
// inventory, topology, query-targets, saved statements, investigations, and
// named inventory views (plus execute governed read-only queries and submit
// access requests), while receiving 403 forbidden on personal/shared platform
// state mutations and all admin endpoints.
func TestViewerReadOnlyBoundary(t *testing.T) {
	server := NewTestServer()
	deps := server.deps
	deps.AuthService = newMiddlewareAuthService("test-secret")
	targetRepo := fakeQueryTargetRepo{targets: []fakeQueryTargetRow{{
		environmentID: 1,
		target: model.QueryTarget{
			ResourceID: 22, ResourceName: "boundary-mysql-prod", DisplayName: "Boundary MySQL Prod", ResourceType: model.ResourceTypeDatabaseInstance,
			ConnectionContext: model.QueryTargetConnectionContext{Environment: "Production", Owner: "DBA Team", Engine: "mysql", Host: "boundary-mysql.internal", Port: 3306},
		},
	}}}
	savedStore := &memorySavedStatementStore{statements: map[uint64]model.QuerySavedStatement{}, nextID: 1}
	deps.QuerySavedStatementService = service.NewQuerySavedStatementService(savedStore, savedStore, targetRepo, boundaryGuard{})
	deps.QueryCredentialService = service.NewQueryCredentialService(targetRepo, &fakeCredentialMetadataStore{}, service.NewEnvCredentialResolver())
	deps.MachinePrincipalService = &fakeMachinePrincipalAPI{}
	deps.UserAdminService = &stubUserAdminAPI{}
	deps.UserMFAService = &stubUserMFABoundaryAPI{}
	deps.TeamService = &stubTeamBoundaryAPI{}
	deps.SecurityPolicyService = &stubSecurityPolicyBoundaryAPI{}
	deps.WebhookService = &stubWebhookBoundaryAPI{}
	deps.AlertIntegrationService = &stubAlertIntegrationBoundaryAPI{}
	deps.AlertIntakeService = &stubAlertIntakeBoundaryAPI{}
	deps.IncidentService = &stubIncidentBoundaryAPI{}
	deps.IncidentForensicsService = &stubIncidentForensicsBoundaryAPI{}
	deps.PostmortemDraftService = &stubPostmortemDraftBoundaryAPI{}
	deps.OncallService = &stubOncallBoundaryAPI{}
	deps.EscalationPolicyService = &stubEscalationPolicyBoundaryAPI{}
	deps.BlastRadiusService = &stubBlastRadiusBoundaryAPI{}
	deps.ProbeConfigService = &stubProbeConfigBoundaryAPI{}
	deps.GovernanceWindowService = &stubGovernanceWindowBoundaryAPI{}
	deps.ChangeRequestService = &stubChangeRequestBoundaryAPI{}
	deps.ChangePreflightService = &stubChangePreflightBoundaryAPI{}
	deps.ApprovalWorkflowService = &stubApprovalWorkflowBoundaryAPI{}
	deps.RunbookTargetService = &stubRunbookTargetBoundaryAPI{}
	deps.RunbookService = &stubRunbookBoundaryAPI{}
	deps.RunbookExecutionService = &stubRunbookExecutionBoundaryAPI{}
	deps.DiscoveryRunService = &stubDiscoveryRunBoundaryAPI{}
	deps.SREMetricsService = &stubSREMetricsBoundaryAPI{}
	deps.ServiceSLOService = &stubServiceSLOBoundaryAPI{}
	deps.IMCallbackService = &stubIMCallbackBoundaryAPI{}
	deps.CIIntegrationService = &stubCIIntegrationBoundaryAPI{}
	deps.KMSSecurityService = &stubKMSSecurityBoundaryAPI{}
	deps.ComplianceService = &stubComplianceBoundaryAPI{}
	deps.ScheduledJobService = &stubScheduledJobBoundaryAPI{}
	deps.ExpiryRadarService = &stubExpiryRadarBoundaryAPI{}
	deps.DBHealthDigestService = &stubDBHealthDigestBoundaryAPI{}
	deps.StatusPageService = &stubStatusPageBoundaryAPI{}
	deps.SQLPrecheckService = &stubSQLPrecheckBoundaryAPI{}
	deps.SQLAuditRuleService = &stubSQLAuditRuleBoundaryAPI{}
	deps.DataDictionaryService = &stubDataDictionaryBoundaryAPI{}
	deps.TeamSQLSnippetService = &stubTeamSnippetBoundaryAPI{}
	deps.SchemaDiffService = &stubSchemaDiffBoundaryAPI{}
	deps.DisclosureDiscoveryService = &stubDisclosureDiscoveryBoundaryAPI{}
	deps.DBDiagnosticsService = &stubDBDiagnosticsBoundaryAPI{}
	deps.DBMaintenanceService = &stubDBMaintenanceBoundaryAPI{}
	deps.DBExecCredentialService = &stubDBExecCredentialBoundaryAPI{}
	deps.DBDDLRunnerService = &stubDBDDLRunnerBoundaryAPI{}
	deps.SQLExecPlanService = &stubSQLExecPlanBoundaryAPI{}
	deps.SQLExecService = &stubSQLExecBoundaryAPI{}
	deps.GitOpsSQLService = &stubGitOpsSQLBoundaryAPI{}
	deps.SQLRolloutService = &stubSQLRolloutBoundaryAPI{}
	deps.MCPGovernanceService = &stubMCPGovernanceBoundaryAPI{}
	deps.DataExportService = &stubDataExportBoundaryAPI{}
	deps.PresenceService = &stubPresenceBoundaryAPI{}
	deps.AIProxyService = &stubAIProxyBoundaryAPI{}
	deps.QueryCredentialSecretService = &stubQueryCredentialSecretBoundaryAPI{}
	deps.WorkbookEngineConfigService = &stubWorkbookEngineConfigBoundaryAPI{}
	deps.OnboardingSummaryService = &stubOnboardingSummaryBoundaryAPI{}
	deps.QueryExecutionService = &stubQueryExec{}
	deps.PersonalTableSchemaService = &stubQueryExec{}
	deps.QueryExplainService = &stubExplainAPI{}
	deps.NamedInventoryViewService = &stubViewerNamedViewAPI{}

	now := time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC)
	boundaryDeployments, boundarySaveBody, editorRunID, _, sharedRunID := newBoundaryDeploymentFixture(t, deps.TopologyService, now)
	deps.DeploymentService = boundaryDeployments
	deps.QueryAccessRequestService = service.NewQueryAccessRequestService(newAPITestAccessStore(), nil, boundaryFixedClock{now: now})
	router := NewRouter(deps)

	viewerToken := mintToken(t, "test-secret", 43, "viewer", now)

	allowedReads := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/overview/summary", ""},
		{http.MethodGet, "/resources", ""},
		{http.MethodGet, "/resources/1", ""},
		{http.MethodGet, "/resources/1/topology", ""},
		{http.MethodGet, "/environments/1/topology", ""},
		{http.MethodGet, "/roles", ""},
		{http.MethodGet, "/query-targets", ""},
		{http.MethodGet, "/query-targets/22/saved-statements", ""},
		{http.MethodGet, "/resources/5/service-investigation", ""},
		{http.MethodGet, "/resources/1/deployment-investigation", ""},
		{http.MethodGet, "/me/investigations", ""},
		{http.MethodGet, "/investigations", ""},
		{http.MethodGet, "/investigations/" + strconv.FormatUint(sharedRunID, 10), ""},
		{http.MethodGet, "/inventory/views", ""},
		{http.MethodGet, "/me/machine-principals", ""},
		{http.MethodGet, "/me/mfa/totp", ""},
		{http.MethodGet, "/alert-silences", ""},
		{http.MethodGet, "/incidents", ""},
		{http.MethodGet, "/incidents/1", ""},
		{http.MethodGet, "/incidents/1/forensics", ""},
		{http.MethodGet, "/oncall/schedules", ""},
		{http.MethodGet, "/oncall/schedules/1", ""},
		{http.MethodGet, "/oncall/schedules/1/current", ""},
		{http.MethodGet, "/oncall/schedules/1/timeline", ""},
		{http.MethodGet, "/escalation-policies", ""},
		{http.MethodGet, "/escalation-policies/1", ""},
		{http.MethodGet, "/resources/1/blast-radius", ""},
		{http.MethodGet, "/resource-probe-configs", ""},
		{http.MethodGet, "/resources/1/probe-config", ""},
		{http.MethodGet, "/governance-windows", ""},
		{http.MethodGet, "/governance-windows/1", ""},
		{http.MethodGet, "/changes", ""},
		{http.MethodGet, "/changes/1", ""},
		{http.MethodGet, "/changes/1/preflight", ""},
		{http.MethodGet, "/changes/1/preflight/history", ""},
		{http.MethodGet, "/sql-rollouts/1/stages/1/preflight", ""},
		{http.MethodGet, "/runbooks", ""},
		{http.MethodGet, "/runbooks/1", ""},
		{http.MethodPost, "/runbooks/1/dry-run", `{}`},
		{http.MethodGet, "/runbook-executions", ""},
		{http.MethodGet, "/runbook-executions/1", ""},
		{http.MethodGet, "/ops/discovery-runs", ""},
		{http.MethodGet, "/ops/metrics/sre", ""},
		{http.MethodGet, "/ops/metrics/sre/trends", ""},
		{http.MethodGet, "/ops/schedules", ""},
		{http.MethodGet, "/ops/schedules/1", ""},
		{http.MethodGet, "/ops/schedules/1/runs", ""},
		{http.MethodGet, "/ops/expiry-radar", ""},
		{http.MethodGet, "/ops/db-health-digest/preview", ""},
		{http.MethodGet, "/status/overview", ""},
		{http.MethodGet, "/incidents/1/status-updates", ""},
		{http.MethodGet, "/changes/1/sql-prechecks", ""},
		{http.MethodGet, "/changes/1/sql-prechecks/1", ""},
		{http.MethodGet, "/sql-audit-rules", ""},
		{http.MethodGet, "/schema-catalog/search?q=order_id", ""},
		{http.MethodGet, "/schema-catalog/notes", ""},
		{http.MethodGet, "/me/favorite-tables", ""},
		{http.MethodPut, "/me/favorite-tables", `{"resourceId":22,"database":"orders","table":"users"}`},
		{http.MethodDelete, "/me/favorite-tables?resourceId=22&database=orders&table=users", ""},
		{http.MethodGet, "/query-targets/22/er-graph?database=orders", ""},
		{http.MethodGet, "/changes/1/execution-plans", ""},
		{http.MethodGet, "/changes/1/execution", ""},
		{http.MethodGet, "/query/team-snippets", ""},
		{http.MethodGet, "/query/team-snippets/1", ""},
		{http.MethodGet, "/databases/22/diagnostics/overview", ""},
		{http.MethodGet, "/databases/22/diagnostics/history", ""},
		{http.MethodGet, "/databases/22/workload", ""},
		{http.MethodGet, "/databases/22/pg-maintenance-advisor", ""},
		{http.MethodGet, "/databases/22/maintenance-lock", ""},
		{http.MethodGet, "/databases/22/maintenance/ghost-orphans", ""},
		{http.MethodPost, "/query-targets/22/execute", `{"statement":"select 1 as value","maxRows":100}`},
		{http.MethodPost, "/query-access-requests", `{"kind":"target_access","targetResourceId":22,"reason":"viewer read access","requestedDurationMinutes":60}`},
		{http.MethodGet, "/gitops-sql-revisions", ""},
		{http.MethodGet, "/gitops-sql-revisions/1", ""},
		{http.MethodGet, "/sql-rollout-pipelines", ""},
		{http.MethodGet, "/sql-rollout-pipelines/1", ""},
		{http.MethodGet, "/sql-rollouts", ""},
		{http.MethodGet, "/sql-rollouts/1", ""},
		{http.MethodGet, "/me/profile", ""},
		{http.MethodPatch, "/me/profile", `{"displayName":"Viewer Display","avatarKey":"corgi"}`},
		{http.MethodPost, "/presence/heartbeat", `{"clientId":"tab-viewer-0001","osLabel":"macOS"}`},
		{http.MethodGet, "/presence", ""},
		{http.MethodGet, "/agent-bridge/install-info", ""},
		{http.MethodPost, "/ai-assistant/proxy/chat", `{"provider":"openai","baseUrl":"https://api.openai.com/v1","apiKey":"sk-test","model":"gpt-4o-mini","messages":[{"role":"user","content":"hello"}]}`},
	}
	for _, tc := range allowedReads {
		t.Run("viewer allows "+tc.method+" "+tc.path, func(t *testing.T) {
			got, body := doBoundaryRequest(t, router, tc.method, tc.path, tc.body, viewerToken)
			if got < 200 || got >= 300 {
				t.Fatalf("status = %d, want 2xx; body=%s", got, body)
			}
		})
	}

	blockedMutations := []struct {
		method, path, body string
	}{
		{http.MethodPost, "/me/machine-principals", `{"name":"viewer-token"}`},
		{http.MethodPost, "/inventory/views", `{"name":"viewer-view","scope":"personal","filters":{}}`},
		{http.MethodPut, "/inventory/views/1", `{"name":"updated","filters":{}}`},
		{http.MethodDelete, "/inventory/views/1", ""},
		{http.MethodPost, "/resources/5/investigations", boundarySaveBody},
		{http.MethodPost, "/me/investigations/" + strconv.FormatUint(editorRunID, 10) + "/rerun", `{"conclusion":"viewer rerun"}`},
		{http.MethodPost, "/investigations/" + strconv.FormatUint(sharedRunID, 10) + "/rerun", `{"conclusion":"viewer rerun"}`},
		{http.MethodPost, "/query-targets/22/saved-statements", `{"name":"viewer-saved","statement":"select 1 as v","scope":"personal"}`},
		{http.MethodPut, "/query-targets/22/saved-statements/1", `{"name":"viewer-updated","statement":"select 2 as v"}`},
		{http.MethodDelete, "/query-targets/22/saved-statements/1", ""},
		{http.MethodPost, "/alert-silences", `{"name":"viewer-silence","scopeEnvironmentId":1,"endsAt":"2026-06-23T08:00:00Z"}`},
		{http.MethodDelete, "/alert-silences/1", ""},
		{http.MethodPost, "/incidents", `{"title":"viewer incident","severity":"p2"}`},
		{http.MethodPost, "/incidents/1/acknowledge", `{"note":"ack"}`},
		{http.MethodPost, "/incidents/1/mitigate", `{"note":"mitigated"}`},
		{http.MethodPost, "/incidents/1/resolve", `{"note":"resolved"}`},
		{http.MethodPost, "/incidents/1/reopen", `{"note":"reopen"}`},
		{http.MethodPost, "/incidents/1/notes", `{"message":"viewer note"}`},
		{http.MethodPut, "/incidents/1/postmortem", `{"summary":"viewer summary"}`},
		{http.MethodPost, "/incidents/1/link-investigation", `{"investigationRunId":1}`},
		{http.MethodPost, "/incidents/1/forensics/capture", `{}`},
		{http.MethodPost, "/oncall/schedules", `{"teamId":1,"name":"Viewer Schedule","timezone":"UTC","rotationStartDate":"2026-06-01","handoffTime":"09:00","shiftLengthDays":7,"memberUserIds":[7]}`},
		{http.MethodPatch, "/oncall/schedules/1", `{"name":"Viewer Update"}`},
		{http.MethodDelete, "/oncall/schedules/1", ""},
		{http.MethodPost, "/oncall/schedules/1/overrides", `{"userId":7,"startsAt":"2026-06-22T09:00:00Z","endsAt":"2026-06-23T09:00:00Z"}`},
		{http.MethodDelete, "/oncall/schedules/1/overrides/1", ""},
		{http.MethodPost, "/escalation-policies", `{"teamId":1,"name":"Viewer Policy","steps":[{"stepOrder":1,"delayMinutes":0,"targetType":"team_webhook"}]}`},
		{http.MethodPatch, "/escalation-policies/1", `{"name":"Viewer Policy Update"}`},
		{http.MethodDelete, "/escalation-policies/1", ""},
		{http.MethodPost, "/governance-windows", `{"windowKind":"maintenance_window","name":"Viewer Maint","startsAt":"2026-06-22T09:00:00Z","endsAt":"2026-06-23T09:00:00Z"}`},
		{http.MethodPost, "/governance-windows/1/cancel", `{}`},
		{http.MethodPost, "/changes", `{"title":"Viewer Change","description":"desc","changeType":"deployment","riskLevel":"low"}`},
		{http.MethodPatch, "/changes/1", `{"title":"Viewer Change Patch"}`},
		{http.MethodPost, "/changes/1/submit", ""},
		{http.MethodPost, "/changes/1/withdraw", ""},
		{http.MethodPost, "/changes/1/approve", `{}`},
		{http.MethodPost, "/changes/1/reject", `{}`},
		{http.MethodPost, "/changes/1/start", `{}`},
		{http.MethodPost, "/changes/1/complete", `{"outcome":"completed"}`},
		{http.MethodPost, "/changes/1/cancel", `{}`},
		{http.MethodPost, "/runbooks", `{"slug":"viewer-sop","name":"Viewer SOP","actionKind":"sop_only","sopMarkdown":"# SOP"}`},
		{http.MethodPost, "/runbooks/1/versions", `{"sopMarkdown":"# SOP v2"}`},
		{http.MethodPost, "/runbooks/1/publish", `{}`},
		{http.MethodPost, "/runbooks/1/archive", ""},
		{http.MethodPost, "/runbooks/1/executions", `{}`},
		{http.MethodPost, "/runbook-executions/1/approve", `{}`},
		{http.MethodPost, "/runbook-executions/1/reject", `{}`},
		{http.MethodPost, "/runbook-executions/1/execute", `{}`},
		{http.MethodPost, "/runbook-executions/1/cancel", ""},
		{http.MethodPost, "/ops/schedules", `{"name":"Viewer Job","jobKind":"active_health_probe","cronExpr":"*/5 * * * *","timezone":"UTC","scopeEnvironmentId":1,"configJson":{}}`},
		{http.MethodPatch, "/ops/schedules/1", `{"version":1,"enabled":false}`},
		{http.MethodDelete, "/ops/schedules/1", ""},
		{http.MethodPost, "/ops/schedules/1/trigger", ""},
		{http.MethodPost, "/incidents/1/status-updates", `{"statusPhase":"investigating","impactLevel":"minor","headline":"Viewer Update","message":"Should be blocked"}`},
		{http.MethodPatch, "/incidents/1/status-updates/1", `{"isPublished":false}`},
		{http.MethodPost, "/changes/sql-lint", `{"engine":"mysql","sql":"SELECT 1"}`},
		{http.MethodPost, "/changes/1/sql-prechecks", `{"engine":"mysql","sql":"SELECT 1"}`},
		{http.MethodPost, "/changes/1/execution-plans", `{"sql":"UPDATE orders SET status='archived' WHERE id=1","execCredentialId":1,"databaseName":"appdb"}`},
		{http.MethodPost, "/changes/1/execution", `{"expectedPlanSha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`},
		{http.MethodPost, "/changes/1/execution/schedule", `{"scheduledExecuteAt":"2026-06-23T08:00:00Z","expectedPlanSha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`},
		{http.MethodPost, "/changes/1/execution/schedule/cancel", `{}`},
		{http.MethodPost, "/changes/1/preflight", `{}`},
		{http.MethodPost, "/query/team-snippets", `{"name":"Viewer Snippet","engineType":"mysql","statement":"SELECT 1","owningTeamId":1}`},
		{http.MethodPatch, "/query/team-snippets/1", `{"expectedVersion":1,"name":"Viewer Patch"}`},
		{http.MethodDelete, "/query/team-snippets/1", ""},
		{http.MethodPost, "/gitops-sql-revisions/1/adopt", `{"pipelineId":1,"changeType":"database_ddl"}`},
		{http.MethodPost, "/gitops-sql-revisions/1/reject", `{}`},
		{http.MethodPost, "/sql-rollout-pipelines", `{"name":"Viewer Pipe","owningTeamId":1,"stages":[{"stageOrdinal":1,"name":"dev","stageMode":"sequential","targets":[{"targetOrdinal":1,"targetResourceId":22,"databaseName":"appdb","execCredentialId":1,"executionMode":"mysql_inplace"}]}]}`},
		{http.MethodPut, "/sql-rollout-pipelines/1", `{"expectedVersion":1,"name":"Viewer Pipe","enabled":true,"stages":[{"stageOrdinal":1,"name":"dev","stageMode":"sequential","targets":[{"targetOrdinal":1,"targetResourceId":22,"databaseName":"appdb","execCredentialId":1,"executionMode":"mysql_inplace"}]}]}`},
		{http.MethodDelete, "/sql-rollout-pipelines/1", ""},
		{http.MethodPost, "/sql-rollouts", `{"pipelineId":1,"title":"Viewer Rollout","changeType":"database_ddl","sql":"ALTER TABLE orders ADD COLUMN note VARCHAR(32) NULL"}`},
		{http.MethodPost, "/sql-rollouts/1/stages/1/compile", `{}`},
		{http.MethodPost, "/sql-rollouts/1/stages/1/submit", `{}`},
		{http.MethodPost, "/sql-rollouts/1/stages/1/approve", `{"expectedStagePlansDigestSha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`},
		{http.MethodPost, "/sql-rollouts/1/stages/1/execute", `{"expectedStagePlansDigestSha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`},
		{http.MethodPost, "/sql-rollouts/1/pause", `{"reason":"viewer pause"}`},
		{http.MethodPost, "/sql-rollouts/1/resume", `{}`},
		{http.MethodPost, "/sql-rollouts/1/cancel", `{}`},
		{http.MethodPut, "/schema-catalog/notes", `{"resourceId":22,"database":"orders","table":"users","column":"status","businessNote":"viewer blocked","tags":["core"]}`},
		{http.MethodDelete, "/schema-catalog/notes/1", ""},
		{http.MethodPost, "/databases/22/maintenance/archive-estimate", `{"execCredentialId":1,"databaseName":"orders","tableName":"order_events","wherePredicate":"created_at < '2025-01-01'","archiveAction":"purge"}`},
	}
	for _, tc := range blockedMutations {
		t.Run("viewer blocks "+tc.method+" "+tc.path, func(t *testing.T) {
			got, body := doBoundaryRequest(t, router, tc.method, tc.path, tc.body, viewerToken)
			if got != http.StatusForbidden || !strings.Contains(body, `"error":"forbidden"`) {
				t.Fatalf("status = %d body=%s, want 403 forbidden", got, body)
			}
		})
	}

	// Viewer must also be rejected with 403 on every RouterAdmin, HandlerAdmin, FreshNonViewer, and ConditionalApprovalDecision operation.
	for _, op := range operatoraccess.All() {
		if op.Class != operatoraccess.RouterAdmin && op.Class != operatoraccess.HandlerAdmin && op.Class != operatoraccess.FreshNonViewer && op.Class != operatoraccess.ConditionalApprovalDecision {
			continue
		}
		op := op
		t.Run("viewer admin-denied "+op.Method+" "+op.Path, func(t *testing.T) {
			got, body := doBoundaryRequest(t, router, op.Method, op.RequestPath, boundaryBody(op), viewerToken)
			if got != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body=%s", got, body)
			}
		})
	}
}

type stubViewerNamedViewAPI struct{}

func (*stubViewerNamedViewAPI) List(context.Context, service.AuthenticatedUser) ([]model.NamedInventoryView, error) {
	return []model.NamedInventoryView{}, nil
}
func (*stubViewerNamedViewAPI) Create(context.Context, service.AuthenticatedUser, model.NamedInventoryViewCreateRequest) (model.NamedInventoryView, error) {
	return model.NamedInventoryView{}, nil
}
func (*stubViewerNamedViewAPI) Update(context.Context, service.AuthenticatedUser, uint64, model.NamedInventoryViewUpdateRequest) error {
	return nil
}
func (*stubViewerNamedViewAPI) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

// doBoundaryRequest issues one request against the boundary router and returns
// the recorded status and body. Token is empty for anonymous requests.
func doBoundaryRequest(t *testing.T, router http.Handler, method, path, body, token string) (int, string) {
	t.Helper()
	var req *http.Request
	if strings.HasPrefix(path, "/admin/ingestions/") {
		multipartBody, contentType := boundaryIngestionBody(t, path)
		req = httptest.NewRequest(method, path, multipartBody)
		req.Header.Set("Content-Type", contentType)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	if body != "" && !strings.HasPrefix(path, "/admin/ingestions/") {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func boundaryIngestionBody(t *testing.T, path string) (*bytes.Buffer, string) {
	t.Helper()
	const payload = `[{"environmentId":1,"ciType":"host","name":"boundary-ingestion"}]`
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("format", "json"); err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(path, "/confirm") {
		rows, err := service.ParseIngestion("json", []byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		if err := form.WriteField("fingerprint", service.PreviewIngestion(rows, nil).Fingerprint); err != nil {
			t.Fatal(err)
		}
	}
	file, err := form.CreateFormFile("file", "boundary.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	return &body, form.FormDataContentType()
}

// assertBoundary2xx asserts the operation succeeded as an authenticated actor.
// Success codes vary by endpoint (200/201/204), so the boundary assertion is
// the 2xx range; exact per-endpoint codes are pinned by handler tests.
func assertBoundary2xx(t *testing.T, op operatoraccess.Operation, got int, body string) {
	t.Helper()
	if got < 200 || got >= 300 {
		t.Fatalf("status = %d, want 2xx for %s %s; body=%s", got, op.Method, op.Path, body)
	}
}

// boundaryBody returns a valid request body for operations that decode one.
// Anonymous requests are rejected by the middleware before body handling, so
// the same body is used there for realistic request shapes.
func boundaryBody(op operatoraccess.Operation) string {
	if op.Method == "POST" && op.Path == "/me/machine-principals" {
		return `{"name":"boundary client"}`
	}
	switch op.Method + " " + op.Path {
	case "POST /resources":
		return `{"resourceType":"database_instance","resourceSubtype":"mysql","name":"operator-boundary-resource","displayName":"Operator Boundary Resource","environmentId":1,"ownerId":2,"lifecycleStatus":"running","healthStatus":"healthy","source":"manual","labels":{},"profile":{"engine":"mysql","host":"boundary.internal","port":3306}}`
	case "PATCH /resources/{id}":
		return `{"displayName":"Operator Boundary Updated"}`
	case "POST /resources/{id}/health-observations":
		return `{"status":"warning","observedAt":"2026-08-30T00:00:00Z","observer":"boundary-test"}`
	case "POST /resources/{id}/archive":
		return `{"reason":"boundary test"}`
	case "PUT /resources/{id}/profile", "PATCH /resources/{id}/profile":
		return `{"engine":"mysql","version":"8.0.36","host":"boundary.internal","port":3306,"role":"primary"}`
	case "POST /resources/{id}/relations":
		return `{"toResourceId":2,"relationType":"depends_on"}`
	case "POST /query-targets/{id}/execute":
		return `{"statement":"select 1 as value","maxRows":100}`
	case "POST /query-targets/{id}/explain":
		return `{"statement":"select 1 as value"}`
	case "POST /query-targets/{id}/related-records":
		return `{"source":{"database":"orders","object":"users","kind":"table","foreignKey":"order_id"},"localValues":["1"]}`
	case "POST /query-targets/{id}/saved-statements/{statementId}/execute":
		return `{"values":{"status":"paid"}}`
	case "PUT /query-targets/{id}/credential":
		return `{"credentialRef":"ORDER_MYSQL_RO","enabled":true,"environmentPolicy":"non_prod_only"}`
	case "POST /query-disclosure-policies", "PUT /query-disclosure-policies":
		return `{"targetResourceId":22,"databaseName":"orders","objectName":"users","columnName":"email","mode":"raw_copy_allowed"}`
	case "PUT /query-disclosure-policies/bulk":
		return `{"targetResourceId":22,"databaseName":"orders","items":[{"objectName":"users","columnName":"email","mode":"masked_no_copy"}]}`
	case "POST /query-targets/{id}/saved-statements":
		return `{"name":"boundary-saved","statement":"select 1 as v","scope":"personal"}`
	case "PUT /query-targets/{id}/saved-statements/{statementId}":
		return `{"name":"boundary-saved","statement":"select 2 as v"}`
	case "POST /query-access-requests":
		return `{"kind":"target_access","targetResourceId":22,"reason":"boundary test","requestedDurationMinutes":60}`
	case "POST /query-access-requests/{id}/reject":
		return `{"decisionNote":"boundary rejection"}`
	case "POST /admin/users":
		return `{"email":"boundary-new@example.com","displayName":"Boundary User","role":"editor","password":"boundary-password-1"}`
	case "PATCH /admin/users/{id}":
		return `{"displayName":"Updated Boundary User"}`
	case "POST /me/password":
		return `{"currentPassword":"old-password-1","newPassword":"new-password-2"}`
	case "PATCH /me/profile":
		return `{"displayName":"Boundary Display","avatarKey":"corgi"}`
	case "POST /presence/heartbeat":
		return `{"clientId":"tab-boundary-0001","osLabel":"macOS"}`
	case "POST /ai-assistant/proxy/chat":
		return `{"provider":"openai","baseUrl":"https://api.openai.com/v1","apiKey":"sk-boundary","model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`
	case "POST /me/sessions/revoke-all":
		return `{"currentPassword":"old-password-1"}`
	case "POST /me/mfa/totp/verify":
		return `{"code":"123456"}`
	case "POST /me/mfa/totp/recovery-codes/regenerate":
		return `{"currentPassword":"old-password-1","code":"123456"}`
	case "POST /me/mfa/totp/disable":
		return `{"currentPassword":"old-password-1","code":"123456"}`
	case "POST /admin/webhooks":
		return `{"name":"Boundary Hook","url":"https://hooks.example.com/controlhub","signingSecret":"whsec_boundary_secret_1234","eventTypes":["query_execution.killed"]}`
	case "PATCH /admin/webhooks/{id}":
		return `{"name":"Updated Boundary Hook"}`
	case "PUT /admin/query-credential-secrets/{credentialRef}":
		return `{"dsn":"ro:boundary-secret@tcp(127.0.0.1:3306)/orders"}`
	case "PUT /admin/workbook-engines/{resourceId}":
		return `{"engine":"redis","credentialRef":"REDIS_STG_RO","environmentPolicy":"non_prod_only","enabled":true,"config":{"address":"127.0.0.1:6379","user":"ro_reader","users":[1],"keys":{"order:1":"raw_copy_allowed"}}}`
	case "PUT /admin/security-policy":
		return `{"requireMfaForAdmins":false,"requireMfaForProductionAccess":false,"requireMfaForAllUsers":false}`
	case "POST /admin/teams":
		return `{"slug":"payments-platform","name":"Payments Platform","description":"Owns payments"}`
	case "PATCH /admin/teams/{id}":
		return `{"name":"Payments Platform Updated"}`
	case "PUT /admin/teams/{id}/members/{userId}":
		return `{"role":"member"}`
	case "PUT /admin/teams/{id}/scopes":
		return `{"scopes":[{"environmentId":1,"ownerId":1}]}`
	case "POST /admin/alert-integrations":
		return `{"name":"Boundary Alertmanager","provider":"alertmanager"}`
	case "PATCH /admin/alert-integrations/{id}":
		return `{"name":"Updated Alertmanager"}`
	case "POST /admin/im-callbacks":
		return `{"name":"Boundary Slack","provider":"slack","expectedTenantId":"T12345","signingSecret":"sec_boundary_123"}`
	case "PATCH /admin/im-callbacks/{id}":
		return `{"name":"Updated Slack"}`
	case "POST /admin/im-identities":
		return `{"userId":7,"provider":"slack","externalTenantId":"T12345","externalUserId":"U12345"}`
	case "POST /admin/ci-integrations":
		return `{"name":"Boundary GitHub CI","provider":"github_actions"}`
	case "PATCH /admin/ci-integrations/{id}":
		return `{"name":"Updated GitHub CI"}`
	case "POST /alert-silences":
		return `{"name":"Boundary Silence","scopeEnvironmentId":1,"endsAt":"2026-06-23T08:00:00Z"}`
	case "POST /incidents":
		return `{"title":"Boundary Incident","severity":"p2"}`
	case "POST /incidents/{id}/acknowledge", "POST /incidents/{id}/mitigate", "POST /incidents/{id}/resolve", "POST /incidents/{id}/reopen":
		return `{"note":"boundary transition"}`
	case "POST /incidents/{id}/notes":
		return `{"message":"boundary note"}`
	case "PUT /incidents/{id}/postmortem":
		return `{"summary":"boundary summary"}`
	case "PUT /incidents/{id}/postmortem-draft":
		return `{"summary":"boundary draft summary","rootCause":"boundary rca","actionItems":"boundary actions"}`
	case "POST /ops/slos":
		return `{"resourceId":1,"name":"Boundary Avail SLO","sliKind":"probe_availability","targetValue":99.9,"windowDays":30}`
	case "PATCH /ops/slos/{id}":
		return `{"name":"Boundary Avail SLO Updated","targetValue":99.5}`
	case "POST /ops/schedules":
		return `{"name":"Boundary Probe Schedule","jobKind":"active_health_probe","cronExpr":"*/5 * * * *","timezone":"UTC","scopeEnvironmentId":1,"configJson":{}}`
	case "PATCH /ops/schedules/{id}":
		return `{"version":1,"name":"Boundary Probe Schedule Updated"}`
	case "POST /incidents/{id}/link-investigation":
		return `{"investigationRunId":1}`
	case "POST /incidents/{id}/forensics/capture":
		return `{}`
	case "POST /oncall/schedules":
		return `{"teamId":1,"name":"Primary DBA","timezone":"UTC","rotationStartDate":"2026-06-01","handoffTime":"09:00","shiftLengthDays":7,"memberUserIds":[7]}`
	case "PATCH /oncall/schedules/{id}":
		return `{"name":"Primary DBA Updated"}`
	case "POST /oncall/schedules/{id}/overrides":
		return `{"userId":7,"startsAt":"2026-06-22T09:00:00Z","endsAt":"2026-06-23T09:00:00Z","reason":"boundary cover"}`
	case "POST /escalation-policies":
		return `{"teamId":1,"name":"Default Policy","steps":[{"stepOrder":1,"delayMinutes":0,"targetType":"team_webhook"}]}`
	case "PATCH /escalation-policies/{id}":
		return `{"name":"Default Policy Updated"}`
	case "PUT /resources/{id}/probe-config":
		return `{"protocol":"tcp","port":3306,"enabled":true}`
	case "POST /governance-windows":
		return `{"windowKind":"maintenance_window","name":"Boundary Maint","startsAt":"2026-06-22T09:00:00Z","endsAt":"2026-06-23T09:00:00Z"}`
	case "POST /governance-windows/{id}/cancel":
		return `{"reason":"done"}`
	case "POST /changes":
		return `{"title":"Boundary Change","description":"Boundary description","changeType":"deployment","riskLevel":"low"}`
	case "PATCH /changes/{id}":
		return `{"title":"Boundary Change Patched"}`
	case "POST /changes/{id}/approve", "POST /changes/{id}/reject", "POST /changes/{id}/start", "POST /changes/{id}/cancel":
		return `{}`
	case "POST /changes/{id}/complete":
		return `{"outcome":"completed","outcomeSummary":"ok"}`
	case "POST /admin/compliance/evidence-packs":
		return `{"artifacts":["posture_summary"]}`
	case "POST /admin/runbook-targets":
		return `{"name":"Boundary Webhook","targetType":"webhook","config":{"webhook":{"url":"https://example.com/hook"}}}`
	case "PATCH /admin/runbook-targets/{id}":
		return `{"description":"updated"}`
	case "POST /runbooks":
		return `{"slug":"boundary-sop","name":"Boundary SOP","actionKind":"sop_only","sopMarkdown":"# Boundary SOP"}`
	case "POST /runbooks/{id}/versions":
		return `{"sopMarkdown":"# Boundary SOP v2"}`
	case "POST /runbooks/{id}/publish", "POST /runbooks/{id}/dry-run", "POST /runbooks/{id}/executions":
		return `{}`
	case "POST /runbook-executions/{id}/approve", "POST /runbook-executions/{id}/reject", "POST /runbook-executions/{id}/execute":
		return `{}`
	case "POST /incidents/{id}/status-updates":
		return `{"statusPhase":"investigating","impactLevel":"minor","headline":"Boundary Status Update","message":"Investigating elevated latency."}`
	case "PATCH /incidents/{id}/status-updates/{updateId}":
		return `{"statusPhase":"monitoring","message":"Mitigation deployed."}`
	case "POST /admin/status-page/components":
		return `{"resourceId":1,"displayName":"Checkout API","componentGroup":"Core Services","description":"Customer checkout service"}`
	case "PATCH /admin/status-page/components/{id}":
		return `{"displayName":"Checkout API v2","isPublished":true}`
	case "POST /changes/sql-lint":
		return `{"engine":"mysql","sql":"SELECT 1"}`
	case "POST /changes/{id}/sql-prechecks":
		return `{"engine":"mysql","sql":"SELECT 1"}`
	case "PUT /admin/sql-audit-rules":
		return `{"environmentId":0,"rules":[{"ruleCode":"DDL_REQUIRE_PRIMARY_KEY","enabled":true,"severity":"high"}]}`
	case "POST /admin/sql-audit-rules/reset":
		return `{"environmentId":0,"preset":"default"}`
	case "PUT /schema-catalog/notes":
		return `{"resourceId":22,"database":"orders","schema":"","table":"users","column":"status","businessNote":"0=pending, 1=active","tags":["core"]}`
	case "PUT /me/favorite-tables":
		return `{"resourceId":22,"database":"orders","schema":"","table":"users"}`
	case "POST /query/team-snippets":
		return `{"name":"Boundary Snippet","engineType":"mysql","statement":"SELECT 1","owningTeamId":1}`
	case "PATCH /query/team-snippets/{id}":
		return `{"expectedVersion":1,"name":"Boundary Snippet v2"}`
	case "POST /query/schema-diff":
		return `{"sourceTargetId":22,"sourceDatabase":"orders_stg","targetTargetId":23,"targetDatabase":"orders_prod"}`
	case "POST /query/schema-diff/create-change":
		return `{"sourceTargetId":22,"sourceDatabase":"orders_stg","targetTargetId":23,"targetDatabase":"orders_prod","expectedDiffSha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","selectedStatementOrdinal":1}`
	case "POST /admin/query-disclosure-policies/discover":
		return `{"targetResourceId":22,"databaseName":"orders"}`
	case "POST /admin/query-disclosure-policies/apply-suggestions":
		return `{"targetResourceId":22,"databaseName":"orders","expectedScanSha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","items":[{"policyId":1,"objectName":"users","columnName":"email","action":"tighten_to_masked"}]}`
	case "POST /admin/db-diagnostic-credentials":
		return `{"name":"boundary-mysql-ro","engine":"mysql","credentialKind":"diagnostic_ro","dsn":"diag_ro:pw@tcp(10.0.0.10:3306)/?tls=true"}`
	case "PUT /admin/db-diagnostic-credentials/{id}":
		return `{"name":"boundary-mysql-ro-v2"}`
	case "POST /admin/db-diagnostic-credentials/{id}/test":
		return `{}`
	case "POST /admin/db-diagnostic-targets":
		return `{"resourceId":22,"engine":"mysql","diagCredentialId":1}`
	case "PUT /admin/db-diagnostic-targets/{id}":
		return `{"enabled":true}`
	case "PUT /admin/db-health-scoring-policies/{scopeKey}":
		return `{"weights":{"schemaDesign":20,"indexHygiene":20,"storageBloat":20,"capacityRunway":20,"runtimeStability":20},"thresholds":{"largeTableGib":50,"bloatPctWarn":20,"bloatPctCrit":40,"autoIncPctWarn":70,"autoIncPctCrit":85,"unusedIndexMinMib":10,"capacityTargetGib":100,"runwayDaysWarn":60,"runwayDaysCrit":14}}`
	case "POST /databases/{id}/remediations":
		return `{"actionKind":"mysql_kill_query","observationHandle":"opaque-handle","reason":"clear runaway reporting lock","idempotencyKey":"idem-boundary-1"}`
	case "POST /databases/{id}/slow-queries/draft-index-change":
		return `{"databaseName":"appdb","sql":"ALTER TABLE orders ADD INDEX idx_orders_status (status)"}`
	case "POST /databases/{id}/maintenance/archive-estimate":
		return `{"execCredentialId":1,"databaseName":"orders","tableName":"order_events","wherePredicate":"created_at < '2025-01-01'","archiveAction":"purge"}`
	case "POST /admin/db-execution-credentials":
		return `{"name":"boundary-orders-rw","resourceId":22,"engine":"mysql","allowedDatabases":["appdb"],"allowedModes":["dml_single_tx"],"dsn":"exec_rw:pw@tcp(10.0.0.10:3306)/appdb?tls=true"}`
	case "PUT /admin/db-execution-credentials/{id}":
		return `{"name":"boundary-orders-rw-v2"}`
	case "POST /admin/db-execution-credentials/{id}/test":
		return `{}`
	case "POST /admin/db-ddl-runners":
		return `{"name":"boundary-ghost-runner","allowedResourceIds":[22],"allowedModes":["mysql_ghost","binlogviz_flashback"]}`
	case "PUT /admin/db-ddl-runners/{id}":
		return `{"status":"draining"}`
	case "POST /admin/db-ddl-runners/{id}/rotate-token":
		return `{"graceMinutes":15}`
	case "POST /changes/{id}/execution-plans":
		return `{"sql":"UPDATE orders SET status='archived' WHERE id=1","execCredentialId":1,"databaseName":"appdb"}`
	case "POST /changes/{id}/execution":
		return `{"expectedPlanSha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`
	case "POST /changes/{id}/execution/schedule":
		return `{"scheduledExecuteAt":"2026-06-23T08:00:00Z","expectedPlanSha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`
	case "POST /changes/{id}/execution/schedule/cancel", "POST /changes/{id}/preflight":
		return `{}`
	case "POST /admin/approval-workflows", "PUT /admin/approval-workflows/{id}":
		return `{"name":"Boundary Two-Stage","ticketKind":"change_request","enabled":true,"priority":100,"stages":[{"stageOrder":1,"label":"Admin Review","approverKind":"admin","allowAdminFallback":true,"requireDistinctApprover":true}]}`
	case "POST /changes/{id}/execution/control":
		return `{"action":"pause"}`
	case "POST /changes/{id}/execution/cut-over":
		return `{}`
	case "POST /changes/{id}/execution/flashback-plan":
		return `{}`
	case "POST /changes/{id}/execution/rollback":
		return `{"reason":"Revert unintended backfill update"}`
	case "POST /changes/{id}/execution/reconcile":
		return `{"finalOutcome":"succeeded","note":"Verified committed on primary via binlog"}`
	case "POST /admin/gitops-sql-integrations":
		return `{"name":"Boundary GitOps","provider":"github_actions","repoFullName":"acme/orders","sqlPathPrefix":"migrations/","defaultTeamId":1}`
	case "POST /admin/gitops-sql/rewrap":
		return `{}`
	case "PATCH /admin/gitops-sql-integrations/{id}":
		return `{"expectedVersion":1,"name":"Boundary GitOps Updated"}`
	case "POST /admin/gitops-sql-integrations/{id}/rotate-secret":
		return `{"expectedVersion":1}`
	case "POST /gitops-sql-revisions/{id}/adopt":
		return `{"pipelineId":1,"changeType":"database_ddl"}`
	case "POST /gitops-sql-revisions/{id}/reject":
		return `{}`
	case "POST /sql-rollout-pipelines":
		return `{"name":"Boundary Pipe","owningTeamId":1,"stages":[{"stageOrdinal":1,"name":"dev","stageMode":"sequential","targets":[{"targetOrdinal":1,"targetResourceId":22,"databaseName":"appdb","execCredentialId":1,"executionMode":"mysql_inplace"}]}]}`
	case "PUT /sql-rollout-pipelines/{id}":
		return `{"expectedVersion":1,"name":"Boundary Pipe v2","enabled":true,"stages":[{"stageOrdinal":1,"name":"dev","stageMode":"sequential","targets":[{"targetOrdinal":1,"targetResourceId":22,"databaseName":"appdb","execCredentialId":1,"executionMode":"mysql_inplace"}]}]}`
	case "POST /sql-rollouts":
		return `{"pipelineId":1,"title":"Boundary Rollout","changeType":"database_ddl","sql":"ALTER TABLE orders ADD COLUMN note VARCHAR(32) NULL"}`
	case "POST /sql-rollouts/{id}/stages/{stageOrdinal}/compile":
		return `{}`
	case "POST /sql-rollouts/{id}/stages/{stageOrdinal}/submit":
		return `{}`
	case "POST /sql-rollouts/{id}/stages/{stageOrdinal}/approve":
		return `{"expectedStagePlansDigestSha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`
	case "POST /sql-rollouts/{id}/stages/{stageOrdinal}/execute":
		return `{"expectedStagePlansDigestSha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`
	case "POST /sql-rollouts/{id}/pause":
		return `{"reason":"boundary pause"}`
	case "POST /sql-rollouts/{id}/resume", "POST /sql-rollouts/{id}/cancel":
		return `{}`
	case "POST /changes/sql-draft":
		return `{"targetResourceId":22,"databaseName":"appdb","engine":"mysql","title":"Boundary SQL Draft","changeType":"database_ddl","sql":"ALTER TABLE orders ADD COLUMN note VARCHAR(32) NULL"}`
	case "POST /data-exports":
		return `{"targetResourceId":22,"databaseName":"appdb","statement":"SELECT id FROM users","format":"csv","reason":"boundary export request"}`
	case "POST /data-exports/{id}/approve":
		return `{"expectedSpecSha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","note":"approved"}`
	default:
		return ""
	}
}

// memorySavedStatementStore is an in-memory QuerySavedStatementReader/Writer
// used to exercise the real 38R service through the boundary router. It models
// the repository contract: personal statements are visible only to the owner,
// shared templates to everyone, and reads/writes are target-scoped.
type memorySavedStatementStore struct {
	statements map[uint64]model.QuerySavedStatement
	nextID     uint64
}

func (s *memorySavedStatementStore) ListVisible(_ context.Context, q model.QuerySavedStatementListQuery) (model.QuerySavedStatementListResponse, error) {
	items := make([]model.QuerySavedStatement, 0)
	for _, st := range s.statements {
		if st.TargetResourceID != q.TargetResourceID {
			continue
		}
		if st.Scope == model.QuerySavedStatementPersonal && st.OwnerUserID != q.OwnerUserID {
			continue
		}
		if q.Search != "" && !strings.Contains(st.Name, q.Search) {
			continue
		}
		items = append(items, st)
	}
	return model.QuerySavedStatementListResponse{Items: items, PageInfo: model.NewPageInfo(q.Page, q.PageSize, len(items))}, nil
}

func (s *memorySavedStatementStore) GetByID(_ context.Context, targetResourceID, id uint64) (model.QuerySavedStatement, error) {
	st, ok := s.statements[id]
	if !ok || st.TargetResourceID != targetResourceID {
		return model.QuerySavedStatement{}, sql.ErrNoRows
	}
	return st, nil
}

func (s *memorySavedStatementStore) CreateWithAudit(_ context.Context, ownerUserID, targetResourceID uint64, req model.QuerySavedStatementCreateRequest) (model.QuerySavedStatement, error) {
	st := model.QuerySavedStatement{
		ID:               s.nextID,
		TargetResourceID: targetResourceID,
		OwnerUserID:      ownerUserID,
		Name:             req.Name,
		Statement:        req.Statement,
		Parameters:       req.Parameters,
		Scope:            req.Scope,
		CreatedAt:        time.Now().UTC(),
		UpdatedAt:        time.Now().UTC(),
	}
	s.nextID++
	s.statements[st.ID] = st
	return st, nil
}

func (s *memorySavedStatementStore) UpdateWithAudit(_ context.Context, _, _, statementID uint64, req model.QuerySavedStatementUpdateRequest, _ bool) error {
	st, ok := s.statements[statementID]
	if !ok {
		return sql.ErrNoRows
	}
	st.Name = req.Name
	st.Statement = req.Statement
	st.Parameters = req.Parameters
	st.UpdatedAt = time.Now().UTC()
	s.statements[statementID] = st
	return nil
}

func (s *memorySavedStatementStore) DeleteWithAudit(_ context.Context, _, _, statementID uint64, _ bool) error {
	if _, ok := s.statements[statementID]; !ok {
		return sql.ErrNoRows
	}
	delete(s.statements, statementID)
	return nil
}

// boundaryGuard accepts any statement so the boundary test exercises
// authorization, not SQL guard validation (guard behavior has its own tests).
type boundaryGuard struct{}

func (boundaryGuard) GuardSavedStatement(statement string) (string, error) {
	return statement, nil
}

type boundaryFixedClock struct{ now time.Time }

func (c boundaryFixedClock) Now() time.Time { return c.now }

type stubUserAdminAPI struct{}

func (*stubUserAdminAPI) ListUsers(context.Context, model.ManagedUserListFilter) ([]model.ManagedUser, error) {
	return []model.ManagedUser{}, nil
}

func (*stubUserAdminAPI) CreateUser(_ context.Context, _ service.AuthenticatedUser, req model.CreateUserRequest) (model.ManagedUser, error) {
	return model.ManagedUser{ID: 99, Email: req.Email, DisplayName: req.DisplayName, Role: req.Role, IsActive: true, CreatedAt: time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC)}, nil
}

func (*stubUserAdminAPI) UpdateUser(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.UpdateUserRequest) (model.ManagedUser, error) {
	return model.ManagedUser{ID: id, Email: "editor@example.com", DisplayName: "Updated Boundary User", Role: "editor", IsActive: true, CreatedAt: time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC)}, nil
}

func (*stubUserAdminAPI) RevokeUserSessions(context.Context, service.AuthenticatedUser, uint64) (model.SessionMutationResponse, error) {
	return model.SessionMutationResponse{Status: "revoked", SessionsRevoked: true}, nil
}

func (*stubUserAdminAPI) ChangeOwnPassword(context.Context, service.AuthenticatedUser, model.ChangeOwnPasswordRequest) (model.SessionMutationResponse, error) {
	return model.SessionMutationResponse{Status: "password_changed", SessionsRevoked: true}, nil
}

func (*stubUserAdminAPI) RevokeOwnSessions(context.Context, service.AuthenticatedUser, model.RevokeOwnSessionsRequest) (model.SessionMutationResponse, error) {
	return model.SessionMutationResponse{Status: "revoked", SessionsRevoked: true}, nil
}

func (*stubUserAdminAPI) GetOwnProfile(_ context.Context, actor service.AuthenticatedUser) (model.UserProfileResponse, error) {
	return model.UserProfileResponse{
		UserID:      actor.ID,
		Email:       actor.Email,
		DisplayName: "Boundary User",
		AvatarKey:   "corgi",
		Role:        actor.Role,
		MFAEnabled:  actor.MFAEnrolled,
	}, nil
}

func (*stubUserAdminAPI) UpdateOwnProfile(_ context.Context, actor service.AuthenticatedUser, req model.UpdateOwnProfileRequest) (model.UserProfileResponse, error) {
	name := "Boundary User"
	if req.DisplayName != nil {
		name = *req.DisplayName
	}
	avatar := ""
	if req.AvatarKey != nil {
		avatar = *req.AvatarKey
	}
	return model.UserProfileResponse{
		UserID:      actor.ID,
		Email:       actor.Email,
		DisplayName: name,
		AvatarKey:   avatar,
		Role:        actor.Role,
		MFAEnabled:  actor.MFAEnrolled,
	}, nil
}

type stubTeamBoundaryAPI struct{}

func (*stubTeamBoundaryAPI) ListPublic(context.Context) ([]model.TeamSummary, error) {
	return []model.TeamSummary{}, nil
}

func (*stubTeamBoundaryAPI) ListAdmin(context.Context, bool) ([]model.AdminTeam, error) {
	return []model.AdminTeam{}, nil
}

func (*stubTeamBoundaryAPI) Create(_ context.Context, _ service.AuthenticatedUser, req model.CreateTeamRequest) (model.AdminTeam, error) {
	now := time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC)
	return model.AdminTeam{ID: 1, Slug: req.Slug, Name: req.Name, Description: req.Description, Version: 1, Scopes: []model.TeamScope{}, CreatedAt: now, UpdatedAt: now}, nil
}

func (*stubTeamBoundaryAPI) Update(_ context.Context, _ service.AuthenticatedUser, teamID uint64, _ model.UpdateTeamRequest) (model.AdminTeam, error) {
	now := time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC)
	return model.AdminTeam{ID: teamID, Slug: "payments-platform", Name: "Payments Platform Updated", Version: 2, Scopes: []model.TeamScope{}, CreatedAt: now, UpdatedAt: now}, nil
}

func (*stubTeamBoundaryAPI) Archive(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

func (*stubTeamBoundaryAPI) ListMembers(context.Context, uint64) ([]model.TeamMember, error) {
	return []model.TeamMember{}, nil
}

func (*stubTeamBoundaryAPI) UpsertMember(_ context.Context, _ service.AuthenticatedUser, teamID, userID uint64, req model.UpsertTeamMemberRequest) (model.TeamMember, error) {
	now := time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC)
	role := req.Role
	if role == "" {
		role = model.TeamRoleMember
	}
	return model.TeamMember{TeamID: teamID, UserID: userID, Email: "editor@example.com", DisplayName: "Editor", UserRole: "editor", Role: role, Source: model.TeamMemberSourceManual, CreatedAt: now}, nil
}

func (*stubTeamBoundaryAPI) RemoveMember(context.Context, service.AuthenticatedUser, uint64, uint64) error {
	return nil
}

func (*stubTeamBoundaryAPI) ReplaceScopes(_ context.Context, _ service.AuthenticatedUser, teamID uint64, req model.ReplaceTeamScopesRequest) (model.TeamScopeListResponse, error) {
	return model.TeamScopeListResponse{TeamID: teamID, Scopes: req.Scopes}, nil
}

type stubSecurityPolicyBoundaryAPI struct{}

func (*stubSecurityPolicyBoundaryAPI) Get(context.Context) (model.SecurityPolicy, error) {
	ts := time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC)
	return model.SecurityPolicy{AppliesToLocalPasswordLogins: true, UpdatedAt: &ts}, nil
}

func (*stubSecurityPolicyBoundaryAPI) GetForActor(context.Context, service.AuthenticatedUser) (model.SecurityPolicyMeResponse, error) {
	return model.SecurityPolicyMeResponse{AppliesToLocalPasswordLogins: true}, nil
}

func (*stubSecurityPolicyBoundaryAPI) Update(_ context.Context, actor service.AuthenticatedUser, req model.UpdateSecurityPolicyRequest) (model.SecurityPolicy, error) {
	uid := actor.ID
	ts := time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC)
	return model.SecurityPolicy{
		RequireMFAForAdmins:           req.RequireMFAForAdmins,
		RequireMFAForProductionAccess: req.RequireMFAForProductionAccess,
		RequireMFAForAllUsers:         req.RequireMFAForAllUsers,
		AppliesToLocalPasswordLogins:  true,
		UpdatedByUserID:               &uid,
		UpdatedAt:                     &ts,
	}, nil
}

type boundaryDeploymentRepo struct {
	receipt model.DeploymentReceipt
}

func (r *boundaryDeploymentRepo) RecordDeployment(_ context.Context, _ service.DeploymentActor, receipt model.DeploymentReceipt, _ time.Time) (model.DeploymentReceipt, error) {
	return receipt, nil
}

func (r *boundaryDeploymentRepo) IsDeploymentEnvironment(context.Context, uint64) (bool, error) {
	return true, nil
}

func (r *boundaryDeploymentRepo) DeploymentServiceEvidence(_ context.Context, ids []uint64) (map[uint64]model.DeploymentServiceEvidence, error) {
	out := make(map[uint64]model.DeploymentServiceEvidence, len(ids))
	for _, id := range ids {
		out[id] = model.DeploymentServiceEvidence{Owner: "Platform Team"}
	}
	return out, nil
}

func (r *boundaryDeploymentRepo) ListDeployments(_ context.Context, _ uint64, ids []uint64, from, through time.Time, _ int) ([]model.DeploymentReceipt, error) {
	for _, id := range ids {
		if id == r.receipt.ServiceID && !r.receipt.DeployedAt.Before(from) && !r.receipt.DeployedAt.After(through) {
			return []model.DeploymentReceipt{r.receipt}, nil
		}
	}
	return nil, nil
}

type memoryInvestigationRunRepo struct {
	runs             []model.SavedInvestigationRun
	owners           map[uint64]uint64
	auditMachines    map[uint64]uint64
	machineInsertErr error
	nextID           uint64
}

func (m *memoryInvestigationRunRepo) InsertInvestigationRun(_ context.Context, owner uint64, run model.SavedInvestigationRun, now time.Time) (model.SavedInvestigationRun, error) {
	m.nextID++
	run.ID, run.CapturedAt = m.nextID, now
	if m.owners == nil {
		m.owners = map[uint64]uint64{}
	}
	m.owners[run.ID] = owner
	m.runs = append(m.runs, run)
	return run, nil
}

func (m *memoryInvestigationRunRepo) InsertPersonalMachineInvestigationRun(ctx context.Context, owner, machinePrincipalID uint64, run model.SavedInvestigationRun, now time.Time) (model.SavedInvestigationRun, error) {
	if m.machineInsertErr != nil {
		return model.SavedInvestigationRun{}, m.machineInsertErr
	}
	saved, err := m.InsertInvestigationRun(ctx, owner, run, now)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	if m.auditMachines == nil {
		m.auditMachines = map[uint64]uint64{}
	}
	m.auditMachines[saved.ID] = machinePrincipalID
	return saved, nil
}

func (m *memoryInvestigationRunRepo) ListInvestigationRuns(_ context.Context, owner uint64, limit int) ([]model.SavedInvestigationRun, error) {
	out := make([]model.SavedInvestigationRun, 0)
	for i := len(m.runs) - 1; i >= 0 && len(out) < limit; i-- {
		if m.owners[m.runs[i].ID] == owner {
			r := m.runs[i]
			r.OwnedByCaller = true
			out = append(out, r)
		}
	}
	return out, nil
}

func (m *memoryInvestigationRunRepo) GetInvestigationRun(_ context.Context, owner, id uint64) (model.SavedInvestigationRun, error) {
	for _, r := range m.runs {
		if r.ID == id && m.owners[r.ID] == owner {
			r.OwnedByCaller = true
			return r, nil
		}
	}
	return model.SavedInvestigationRun{}, sql.ErrNoRows
}

func (m *memoryInvestigationRunRepo) ListVisibleInvestigationRuns(_ context.Context, caller uint64, scope string, limit int) ([]model.SavedInvestigationRun, error) {
	out := make([]model.SavedInvestigationRun, 0)
	for i := len(m.runs) - 1; i >= 0 && len(out) < limit; i-- {
		r := m.runs[i]
		owned := m.owners[r.ID] == caller
		switch scope {
		case model.InvestigationScopePersonal:
			if !owned {
				continue
			}
		case model.InvestigationScopeShared:
			if r.Visibility != model.InvestigationVisibilityShared {
				continue
			}
		default:
			if !owned && r.Visibility != model.InvestigationVisibilityShared {
				continue
			}
		}
		r.OwnedByCaller = owned
		out = append(out, r)
	}
	return out, nil
}

func (m *memoryInvestigationRunRepo) GetVisibleInvestigationRun(_ context.Context, caller, id uint64) (model.SavedInvestigationRun, error) {
	for _, r := range m.runs {
		if r.ID != id {
			continue
		}
		owned := m.owners[r.ID] == caller
		if !owned && r.Visibility != model.InvestigationVisibilityShared {
			return model.SavedInvestigationRun{}, sql.ErrNoRows
		}
		r.OwnedByCaller = owned
		return r, nil
	}
	return model.SavedInvestigationRun{}, sql.ErrNoRows
}

func newBoundaryDeploymentFixture(t *testing.T, topology *service.TopologyService, now time.Time) (*service.DeploymentService, string, uint64, uint64, uint64) {
	t.Helper()
	receipt := model.DeploymentReceipt{
		EventID:       "boundary-deploy-1",
		ServiceID:     5,
		EnvironmentID: 1,
		DeployedAt:    now.Add(-5 * time.Minute),
		SourceURL:     "https://github.com/Fanduzi/ControlHub-Backend/commit/" + strings.Repeat("a", 40),
	}
	runs := &memoryInvestigationRunRepo{}
	svc := service.NewDeploymentService(&boundaryDeploymentRepo{receipt: receipt}, topology, boundaryFixedClock{now: now}).
		WithInvestigationRuns(runs).
		WithCaptureKey([]byte("boundary-capture-key"))
	reviewed, err := svc.InvestigateService(context.Background(), 5, receipt.EventID)
	if err != nil {
		t.Fatalf("boundary InvestigateService: %v", err)
	}
	saveReq := model.SaveInvestigationRequest{
		Deployment:   receipt.EventID,
		Conclusion:   "boundary verification run",
		Visibility:   model.InvestigationVisibilityPersonal,
		Evidence:     &reviewed,
		CaptureToken: reviewed.CaptureToken,
	}
	raw, err := json.Marshal(saveReq)
	if err != nil {
		t.Fatalf("marshal boundary save request: %v", err)
	}
	sharedReq := saveReq
	sharedReq.Visibility = model.InvestigationVisibilityShared
	editorRun, err := svc.SaveInvestigation(context.Background(), 7, 5, sharedReq)
	if err != nil {
		t.Fatalf("seed editor run: %v", err)
	}
	adminRun, err := svc.SaveInvestigation(context.Background(), 1, 5, saveReq)
	if err != nil {
		t.Fatalf("seed admin run: %v", err)
	}
	return svc, string(raw), editorRun.ID, adminRun.ID, editorRun.ID
}

type stubAlertIntegrationBoundaryAPI struct{}

func (*stubAlertIntegrationBoundaryAPI) List(context.Context) ([]model.AlertIntegration, error) {
	return []model.AlertIntegration{}, nil
}
func (*stubAlertIntegrationBoundaryAPI) Create(_ context.Context, _ service.AuthenticatedUser, req model.AlertIntegrationCreateRequest) (model.AlertIntegrationWithSecret, error) {
	return model.AlertIntegrationWithSecret{
		Integration: model.AlertIntegration{ID: 1, IntegrationKey: strings.Repeat("a", 43), Name: req.Name, Provider: req.Provider, MaxPriority: "P1", IsActive: true, IntakePath: model.AlertIntakePath(strings.Repeat("a", 43))},
		Secret:      "chai_boundary_secret",
	}, nil
}
func (*stubAlertIntegrationBoundaryAPI) Update(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.AlertIntegrationUpdateRequest) (model.AlertIntegration, error) {
	return model.AlertIntegration{ID: id, IntegrationKey: strings.Repeat("a", 43), Name: "Updated", Provider: "alertmanager", MaxPriority: "P1", IsActive: true, IntakePath: model.AlertIntakePath(strings.Repeat("a", 43))}, nil
}
func (*stubAlertIntegrationBoundaryAPI) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*stubAlertIntegrationBoundaryAPI) RotateSecret(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.AlertIntegrationWithSecret, error) {
	return model.AlertIntegrationWithSecret{
		Integration: model.AlertIntegration{ID: id, IntegrationKey: strings.Repeat("a", 43), Name: "Rotated", Provider: "alertmanager", MaxPriority: "P1", IsActive: true, IntakePath: model.AlertIntakePath(strings.Repeat("a", 43))},
		Secret:      "chai_rotated_secret",
	}, nil
}

type stubAlertIntakeBoundaryAPI struct{}

func (*stubAlertIntakeBoundaryAPI) Ingest(context.Context, string, string, string, string, string, []byte) (model.AlertIngestResult, error) {
	return model.AlertIngestResult{Provider: "alertmanager", IncidentKeys: []string{}}, nil
}
func (*stubAlertIntakeBoundaryAPI) ListSilences(context.Context, bool) ([]model.AlertSilence, error) {
	return []model.AlertSilence{}, nil
}
func (*stubAlertIntakeBoundaryAPI) CreateSilence(_ context.Context, _ service.AuthenticatedUser, req model.AlertSilenceCreateRequest) (model.AlertSilence, error) {
	return model.AlertSilence{ID: 1, Kind: "silence", Name: req.Name, Matchers: map[string]string{}, EndsAt: req.EndsAt, Active: true}, nil
}
func (*stubAlertIntakeBoundaryAPI) ExpireSilence(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

type stubIncidentBoundaryAPI struct{}

func (*stubIncidentBoundaryAPI) List(context.Context, model.IncidentListQuery) (model.IncidentListResponse, error) {
	return model.IncidentListResponse{Items: []model.Incident{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}
func (*stubIncidentBoundaryAPI) GetDetail(_ context.Context, _ uint64, id uint64) (model.IncidentDetail, error) {
	return model.IncidentDetail{
		Incident:           model.Incident{ID: id, IncidentKey: "INC-000001", Title: "Boundary", Severity: "p2", Status: "triggered", Source: "manual"},
		Alerts:             []model.IncidentAlert{},
		Timeline:           []model.IncidentTimelineEvent{},
		DeploymentReceipts: []model.DeploymentReceipt{},
		LinkedResources:    []model.IncidentInvestigationSummary{},
		Links:              []model.IncidentLink{},
	}, nil
}
func (*stubIncidentBoundaryAPI) CreateManual(_ context.Context, _ service.AuthenticatedUser, req model.CreateIncidentRequest) (model.Incident, error) {
	return model.Incident{ID: 1, IncidentKey: "INC-000001", Title: req.Title, Severity: req.Severity, Status: "triggered", Source: "manual"}, nil
}
func (*stubIncidentBoundaryAPI) Transition(_ context.Context, _ service.AuthenticatedUser, id uint64, target string, _ model.IncidentTransitionRequest) (model.Incident, error) {
	return model.Incident{ID: id, IncidentKey: "INC-000001", Title: "Boundary", Severity: "p2", Status: target, Source: "manual"}, nil
}
func (*stubIncidentBoundaryAPI) AddNote(_ context.Context, _ service.AuthenticatedUser, id uint64, req model.IncidentNoteRequest) (model.IncidentTimelineEvent, error) {
	return model.IncidentTimelineEvent{ID: 1, IncidentID: id, EventType: "note", Message: req.Message}, nil
}
func (*stubIncidentBoundaryAPI) UpdatePostmortem(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.IncidentPostmortemRequest) (model.Incident, error) {
	return model.Incident{ID: id, IncidentKey: "INC-000001", Title: "Boundary", Severity: "p2", Status: "resolved", Source: "manual"}, nil
}
func (*stubIncidentBoundaryAPI) LinkInvestigation(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.IncidentLinkInvestigationRequest) (model.Incident, error) {
	return model.Incident{ID: id, IncidentKey: "INC-000001", Title: "Boundary", Severity: "p2", Status: "triggered", Source: "manual"}, nil
}

type stubOncallBoundaryAPI struct{}

func (*stubOncallBoundaryAPI) ListSchedules(context.Context, *uint64) ([]model.OncallSchedule, error) {
	return []model.OncallSchedule{}, nil
}
func (*stubOncallBoundaryAPI) GetSchedule(_ context.Context, id uint64) (model.OncallSchedule, error) {
	return model.OncallSchedule{ID: id, TeamID: 1, Name: "Primary", Timezone: "UTC", RotationStartDate: "2026-06-01", HandoffTime: "09:00", ShiftLengthDays: 7, Active: true, Members: []model.OncallRotationMember{}}, nil
}
func (*stubOncallBoundaryAPI) CreateSchedule(_ context.Context, _ service.AuthenticatedUser, req model.OncallScheduleCreateRequest) (model.OncallSchedule, error) {
	return model.OncallSchedule{ID: 1, TeamID: req.TeamID, Name: req.Name, Timezone: req.Timezone, RotationStartDate: req.RotationStartDate, HandoffTime: req.HandoffTime, ShiftLengthDays: req.ShiftLengthDays, Active: true, Members: []model.OncallRotationMember{}}, nil
}
func (*stubOncallBoundaryAPI) UpdateSchedule(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.OncallScheduleUpdateRequest) (model.OncallSchedule, error) {
	return model.OncallSchedule{ID: id, TeamID: 1, Name: "Updated", Timezone: "UTC", RotationStartDate: "2026-06-01", HandoffTime: "09:00", ShiftLengthDays: 7, Active: true, Members: []model.OncallRotationMember{}}, nil
}
func (*stubOncallBoundaryAPI) DeleteSchedule(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*stubOncallBoundaryAPI) GetCurrent(_ context.Context, id uint64, _ *time.Time) (model.OncallCurrentResponse, error) {
	return model.OncallCurrentResponse{ScheduleID: id, Timezone: "UTC", EvaluatedAt: time.Now().UTC()}, nil
}
func (*stubOncallBoundaryAPI) GetTimeline(_ context.Context, id uint64, _, _ *time.Time) (model.OncallTimelineResponse, error) {
	now := time.Now().UTC()
	return model.OncallTimelineResponse{ScheduleID: id, Timezone: "UTC", From: now, To: now.Add(24 * time.Hour), Segments: []model.OncallTimelineSegment{}}, nil
}
func (*stubOncallBoundaryAPI) CreateOverride(_ context.Context, _ service.AuthenticatedUser, scheduleID uint64, req model.OncallOverrideCreateRequest) (model.OncallOverride, error) {
	return model.OncallOverride{ID: 1, ScheduleID: scheduleID, UserID: req.UserID, StartsAt: req.StartsAt, EndsAt: req.EndsAt, Reason: req.Reason}, nil
}
func (*stubOncallBoundaryAPI) DeleteOverride(context.Context, service.AuthenticatedUser, uint64, uint64) error {
	return nil
}

type stubEscalationPolicyBoundaryAPI struct{}

func (*stubEscalationPolicyBoundaryAPI) ListPolicies(context.Context, *uint64) ([]model.EscalationPolicy, error) {
	return []model.EscalationPolicy{}, nil
}
func (*stubEscalationPolicyBoundaryAPI) GetPolicy(_ context.Context, id uint64) (model.EscalationPolicy, error) {
	return model.EscalationPolicy{ID: id, TeamID: 1, Name: "Default", Active: true, Steps: []model.EscalationStep{}}, nil
}
func (*stubEscalationPolicyBoundaryAPI) CreatePolicy(_ context.Context, _ service.AuthenticatedUser, req model.EscalationPolicyCreateRequest) (model.EscalationPolicy, error) {
	return model.EscalationPolicy{ID: 1, TeamID: req.TeamID, Name: req.Name, Active: true, Steps: []model.EscalationStep{}}, nil
}
func (*stubEscalationPolicyBoundaryAPI) UpdatePolicy(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.EscalationPolicyUpdateRequest) (model.EscalationPolicy, error) {
	return model.EscalationPolicy{ID: id, TeamID: 1, Name: "Updated", Active: true, Steps: []model.EscalationStep{}}, nil
}
func (*stubEscalationPolicyBoundaryAPI) DeletePolicy(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

type stubBlastRadiusBoundaryAPI struct{}

func (*stubBlastRadiusBoundaryAPI) Analyze(_ context.Context, rootID uint64, _ int) (*model.BlastRadiusResponse, error) {
	return &model.BlastRadiusResponse{
		RootResourceID:   rootID,
		Depth:            4,
		ImpactedServices: []model.BlastRadiusImpactedService{},
		ImpactedTeams:    []model.BlastRadiusImpactedTeam{},
		Nodes:            []model.BlastRadiusNode{},
		Edges:            []model.BlastRadiusEdge{},
	}, nil
}

type stubProbeConfigBoundaryAPI struct{}

func (*stubProbeConfigBoundaryAPI) List(context.Context, *uint64, bool) ([]model.ResourceProbeConfig, error) {
	return []model.ResourceProbeConfig{}, nil
}
func (*stubProbeConfigBoundaryAPI) Get(_ context.Context, resourceID uint64) (model.ResourceProbeConfig, error) {
	return model.ResourceProbeConfig{ResourceID: resourceID, Protocol: model.ProbeProtocolTCP, Enabled: true}, nil
}
func (*stubProbeConfigBoundaryAPI) Upsert(_ context.Context, _ service.AuthenticatedUser, resourceID uint64, req model.ResourceProbeConfigUpsertRequest) (model.ResourceProbeConfig, error) {
	return model.ResourceProbeConfig{ResourceID: resourceID, Protocol: req.Protocol, Port: req.Port, Enabled: true}, nil
}
func (*stubProbeConfigBoundaryAPI) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

type stubGovernanceWindowBoundaryAPI struct{}

func (*stubGovernanceWindowBoundaryAPI) List(context.Context, model.GovernanceWindowListQuery) ([]model.GovernanceWindow, error) {
	return []model.GovernanceWindow{}, nil
}
func (*stubGovernanceWindowBoundaryAPI) Get(_ context.Context, id uint64) (model.GovernanceWindow, error) {
	return model.GovernanceWindow{ID: id, WindowKind: model.GovernanceWindowKindMaintenance, Name: "Boundary"}, nil
}
func (*stubGovernanceWindowBoundaryAPI) Create(_ context.Context, _ service.AuthenticatedUser, req model.GovernanceWindowCreateRequest) (model.GovernanceWindow, error) {
	return model.GovernanceWindow{ID: 1, WindowKind: req.WindowKind, Name: req.Name, StartsAt: req.StartsAt, EndsAt: req.EndsAt}, nil
}
func (*stubGovernanceWindowBoundaryAPI) Cancel(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.GovernanceWindowCancelRequest) (model.GovernanceWindow, error) {
	return model.GovernanceWindow{ID: id, WindowKind: model.GovernanceWindowKindMaintenance, Name: "Boundary"}, nil
}

type stubChangeRequestBoundaryAPI struct{}

func (*stubChangeRequestBoundaryAPI) List(context.Context, model.ChangeRequestListQuery) (model.ChangeRequestListResponse, error) {
	return model.ChangeRequestListResponse{Items: []model.ChangeRequest{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}
func (*stubChangeRequestBoundaryAPI) Get(_ context.Context, id uint64) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Title: "Boundary", Status: model.ChangeStatusDraft}, nil
}
func (*stubChangeRequestBoundaryAPI) Create(_ context.Context, _ service.AuthenticatedUser, req model.ChangeRequestCreateRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: 1, ChangeKey: "CHG-000001", Title: req.Title, Status: model.ChangeStatusDraft}, nil
}
func (*stubChangeRequestBoundaryAPI) Patch(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.ChangeRequestPatchRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Title: "Updated", Status: model.ChangeStatusDraft}, nil
}
func (*stubChangeRequestBoundaryAPI) Submit(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: model.ChangeStatusPendingApproval}, nil
}
func (*stubChangeRequestBoundaryAPI) Withdraw(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: model.ChangeStatusDraft}, nil
}
func (*stubChangeRequestBoundaryAPI) Approve(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.ChangeRequestApproveRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: model.ChangeStatusApproved}, nil
}
func (*stubChangeRequestBoundaryAPI) Reject(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.ChangeRequestRejectRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: model.ChangeStatusRejected}, nil
}
func (*stubChangeRequestBoundaryAPI) Start(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.ChangeRequestStartRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: model.ChangeStatusExecuting}, nil
}
func (*stubChangeRequestBoundaryAPI) Complete(_ context.Context, _ service.AuthenticatedUser, id uint64, req model.ChangeRequestCompleteRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: req.Outcome}, nil
}
func (*stubChangeRequestBoundaryAPI) Cancel(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.ChangeRequestCancelRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: model.ChangeStatusCancelled}, nil
}

type stubRunbookTargetBoundaryAPI struct{}

func (*stubRunbookTargetBoundaryAPI) List(context.Context, service.AuthenticatedUser) ([]model.RunbookTarget, error) {
	return []model.RunbookTarget{}, nil
}
func (*stubRunbookTargetBoundaryAPI) Get(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.RunbookTarget, error) {
	return model.RunbookTarget{ID: id, Name: "Boundary", TargetType: model.RunbookTargetTypeWebhook, Enabled: true, Version: 1}, nil
}
func (*stubRunbookTargetBoundaryAPI) Create(_ context.Context, _ service.AuthenticatedUser, req model.RunbookTargetCreateRequest) (model.RunbookTarget, error) {
	return model.RunbookTarget{ID: 1, Name: req.Name, TargetType: req.TargetType, Enabled: true, Version: 1}, nil
}
func (*stubRunbookTargetBoundaryAPI) Update(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.RunbookTargetUpdateRequest) (model.RunbookTarget, error) {
	return model.RunbookTarget{ID: id, Name: "Updated", TargetType: model.RunbookTargetTypeWebhook, Enabled: true, Version: 2}, nil
}
func (*stubRunbookTargetBoundaryAPI) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*stubRunbookTargetBoundaryAPI) RewrapAll(context.Context, service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{PrimaryKeyID: "primary-v1"}, nil
}

type stubRunbookBoundaryAPI struct{}

func (*stubRunbookBoundaryAPI) List(context.Context, model.RunbookListQuery) (model.RunbookListResponse, error) {
	return model.RunbookListResponse{Items: []model.Runbook{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}
func (*stubRunbookBoundaryAPI) GetDetail(_ context.Context, id uint64) (model.RunbookDetail, error) {
	return model.RunbookDetail{Runbook: model.Runbook{ID: id, Slug: "boundary", Name: "Boundary", ActionKind: model.RunbookActionSOPOnly, Status: model.RunbookStatusPublished}, Versions: []model.RunbookVersion{}}, nil
}
func (*stubRunbookBoundaryAPI) Create(_ context.Context, _ service.AuthenticatedUser, req model.RunbookCreateRequest) (model.RunbookDetail, error) {
	return model.RunbookDetail{Runbook: model.Runbook{ID: 1, Slug: req.Slug, Name: req.Name, ActionKind: req.ActionKind, Status: model.RunbookStatusDraft}, Versions: []model.RunbookVersion{}}, nil
}
func (*stubRunbookBoundaryAPI) CreateVersion(_ context.Context, _ service.AuthenticatedUser, runbookID uint64, _ model.RunbookVersionCreateRequest) (model.RunbookVersion, error) {
	return model.RunbookVersion{ID: 2, RunbookID: runbookID, Version: 2, ActionKind: model.RunbookActionSOPOnly, ParametersSchema: []model.RunbookParamSchema{}}, nil
}
func (*stubRunbookBoundaryAPI) Publish(_ context.Context, _ service.AuthenticatedUser, runbookID uint64, _ model.RunbookPublishRequest) (model.Runbook, error) {
	return model.Runbook{ID: runbookID, Slug: "boundary", Status: model.RunbookStatusPublished}, nil
}
func (*stubRunbookBoundaryAPI) Archive(_ context.Context, _ service.AuthenticatedUser, runbookID uint64) (model.Runbook, error) {
	return model.Runbook{ID: runbookID, Slug: "boundary", Status: model.RunbookStatusArchived}, nil
}
func (*stubRunbookBoundaryAPI) DryRun(_ context.Context, runbookID uint64, _ model.RunbookDryRunRequest) (model.RunbookDryRunResponse, error) {
	return model.RunbookDryRunResponse{
		RunbookID:             runbookID,
		RunbookSlug:           "boundary",
		RunbookVersion:        1,
		ActionKind:            model.RunbookActionSOPOnly,
		ValidatedParams:       map[string]any{},
		ActiveBlockingFreezes: []model.GovernanceWindowSummary{},
		ActionPreview:         map[string]any{},
	}, nil
}

type stubRunbookExecutionBoundaryAPI struct{}

func (*stubRunbookExecutionBoundaryAPI) List(context.Context, model.RunbookExecutionListQuery) (model.RunbookExecutionListResponse, error) {
	return model.RunbookExecutionListResponse{Items: []model.RunbookExecution{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}
func (*stubRunbookExecutionBoundaryAPI) Get(_ context.Context, id uint64) (model.RunbookExecution, error) {
	return model.RunbookExecution{ID: id, ExecutionKey: "RBX-000001", RunbookID: 1, RunbookVersion: 1, Params: map[string]any{}, Status: model.RunbookExecStatusPendingApproval}, nil
}
func (*stubRunbookExecutionBoundaryAPI) Create(_ context.Context, _ service.AuthenticatedUser, runbookID uint64, _ model.RunbookExecutionCreateRequest) (model.RunbookExecution, error) {
	return model.RunbookExecution{ID: 1, ExecutionKey: "RBX-000001", RunbookID: runbookID, RunbookVersion: 1, Params: map[string]any{}, Status: model.RunbookExecStatusPendingApproval}, nil
}
func (*stubRunbookExecutionBoundaryAPI) Approve(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.RunbookExecutionApproveRequest) (model.RunbookExecution, error) {
	return model.RunbookExecution{ID: id, ExecutionKey: "RBX-000001", Params: map[string]any{}, Status: model.RunbookExecStatusApproved}, nil
}
func (*stubRunbookExecutionBoundaryAPI) Reject(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.RunbookExecutionRejectRequest) (model.RunbookExecution, error) {
	return model.RunbookExecution{ID: id, ExecutionKey: "RBX-000001", Params: map[string]any{}, Status: model.RunbookExecStatusRejected}, nil
}
func (*stubRunbookExecutionBoundaryAPI) Execute(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.RunbookExecutionExecuteRequest) (model.RunbookExecution, error) {
	return model.RunbookExecution{ID: id, ExecutionKey: "RBX-000001", Params: map[string]any{}, Status: model.RunbookExecStatusSucceeded}, nil
}
func (*stubRunbookExecutionBoundaryAPI) Cancel(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.RunbookExecution, error) {
	return model.RunbookExecution{ID: id, ExecutionKey: "RBX-000001", Params: map[string]any{}, Status: model.RunbookExecStatusCancelled}, nil
}

type stubDiscoveryRunBoundaryAPI struct{}

func (*stubDiscoveryRunBoundaryAPI) List(context.Context, model.DiscoveryRunListQuery) (model.DiscoveryRunListResponse, error) {
	return model.DiscoveryRunListResponse{Items: []model.DiscoveryRun{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}

type stubSREMetricsBoundaryAPI struct{}

func (*stubSREMetricsBoundaryAPI) GetSummary(context.Context, model.SREMetricsQuery) (model.SREMetricsResponse, error) {
	return model.SREMetricsResponse{Window: model.SREWindow30d}, nil
}
func (*stubSREMetricsBoundaryAPI) GetTrends(context.Context, model.SREMetricsQuery) (model.SRETrendsResponse, error) {
	return model.SRETrendsResponse{Window: model.SREWindow30d, Points: []model.SRETrendPoint{}}, nil
}

type stubPostmortemDraftBoundaryAPI struct{}

func (*stubPostmortemDraftBoundaryAPI) Get(_ context.Context, ownerID, incidentID uint64) (model.PostmortemDraft, error) {
	return model.PostmortemDraft{ID: 1, IncidentID: incidentID, OwnerUserID: ownerID, Summary: "draft", Status: model.PostmortemDraftStatusDraft}, nil
}
func (*stubPostmortemDraftBoundaryAPI) Upsert(_ context.Context, ownerID uint64, _ *uint64, incidentID uint64, _ model.PostmortemDraftUpsertRequest) (model.PostmortemDraft, error) {
	return model.PostmortemDraft{ID: 1, IncidentID: incidentID, OwnerUserID: ownerID, Summary: "draft", Status: model.PostmortemDraftStatusDraft}, nil
}
func (*stubPostmortemDraftBoundaryAPI) Delete(context.Context, uint64, *uint64, uint64) error {
	return nil
}
func (*stubPostmortemDraftBoundaryAPI) Promote(_ context.Context, actor service.AuthenticatedUser, incidentID uint64) (model.PostmortemDraftPromoteResponse, error) {
	return model.PostmortemDraftPromoteResponse{
		Incident: model.Incident{ID: incidentID, IncidentKey: "INC-000001", Title: "Boundary", Severity: "p2", Status: "resolved", Source: "manual"},
		Draft:    model.PostmortemDraft{ID: 1, IncidentID: incidentID, OwnerUserID: actor.ID, Summary: "draft", Status: model.PostmortemDraftStatusPromoted},
	}, nil
}

type stubServiceSLOBoundaryAPI struct{}

func (*stubServiceSLOBoundaryAPI) List(context.Context, model.ServiceSLOListQuery) (model.ServiceSLOListResponse, error) {
	return model.ServiceSLOListResponse{Items: []model.ServiceSLOWithEvaluation{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}
func (*stubServiceSLOBoundaryAPI) Get(_ context.Context, id uint64) (model.ServiceSLOWithEvaluation, error) {
	return model.ServiceSLOWithEvaluation{
		ServiceSLO: model.ServiceSLO{ID: id, ResourceID: 1, Name: "Boundary SLO", SLIKind: model.SLIKindProbeAvailability, TargetValue: 99.9, WindowDays: 30, IsActive: true, Version: 1},
		Evaluation: model.ServiceSLOEvaluation{DataStatus: model.SLODataStatusInsufficientData, BudgetStatus: model.SLOBudgetStatusInsufficientData},
	}, nil
}
func (*stubServiceSLOBoundaryAPI) Create(_ context.Context, actor service.AuthenticatedUser, req model.ServiceSLOCreateRequest) (model.ServiceSLOWithEvaluation, error) {
	return model.ServiceSLOWithEvaluation{
		ServiceSLO: model.ServiceSLO{ID: 1, ResourceID: req.ResourceID, Name: req.Name, SLIKind: req.SLIKind, TargetValue: req.TargetValue, WindowDays: req.WindowDays, IsActive: true, Version: 1, CreatedByUserID: actor.ID, UpdatedByUserID: actor.ID},
		Evaluation: model.ServiceSLOEvaluation{DataStatus: model.SLODataStatusInsufficientData, BudgetStatus: model.SLOBudgetStatusInsufficientData},
	}, nil
}
func (*stubServiceSLOBoundaryAPI) Update(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.ServiceSLOPatchRequest) (model.ServiceSLOWithEvaluation, error) {
	return model.ServiceSLOWithEvaluation{
		ServiceSLO: model.ServiceSLO{ID: id, ResourceID: 1, Name: "Updated SLO", SLIKind: model.SLIKindProbeAvailability, TargetValue: 99.5, WindowDays: 30, IsActive: true, Version: 2, UpdatedByUserID: actor.ID},
		Evaluation: model.ServiceSLOEvaluation{DataStatus: model.SLODataStatusInsufficientData, BudgetStatus: model.SLOBudgetStatusInsufficientData},
	}, nil
}
func (*stubServiceSLOBoundaryAPI) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

type stubIMCallbackBoundaryAPI struct{}

func (*stubIMCallbackBoundaryAPI) ListConfigs(context.Context, service.AuthenticatedUser) ([]model.IMCallbackConfig, error) {
	return []model.IMCallbackConfig{}, nil
}
func (*stubIMCallbackBoundaryAPI) GetConfig(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.IMCallbackConfig, error) {
	return model.IMCallbackConfig{ID: id, CallbackKey: "cb_boundary_key_0123456789abcdef", Name: "Boundary Slack", Provider: model.IMProviderSlack, ExpectedTenantID: "T12345", HasSigningSecret: true, IsActive: true, Version: 1}, nil
}
func (*stubIMCallbackBoundaryAPI) CreateConfig(_ context.Context, actor service.AuthenticatedUser, req model.IMCallbackConfigCreateRequest) (model.IMCallbackConfig, error) {
	return model.IMCallbackConfig{ID: 1, CallbackKey: "cb_boundary_key_0123456789abcdef", Name: req.Name, Provider: req.Provider, ExpectedTenantID: req.ExpectedTenantID, HasSigningSecret: true, IsActive: true, Version: 1, CreatedByUserID: actor.ID}, nil
}
func (*stubIMCallbackBoundaryAPI) UpdateConfig(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.IMCallbackConfigUpdateRequest) (model.IMCallbackConfig, error) {
	return model.IMCallbackConfig{ID: id, CallbackKey: "cb_boundary_key_0123456789abcdef", Name: "Updated Slack", Provider: model.IMProviderSlack, ExpectedTenantID: "T12345", HasSigningSecret: true, IsActive: true, Version: 2}, nil
}
func (*stubIMCallbackBoundaryAPI) DeleteConfig(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*stubIMCallbackBoundaryAPI) RewrapAll(context.Context, service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{PrimaryKeyID: "k1"}, nil
}
func (*stubIMCallbackBoundaryAPI) ListIdentities(context.Context, service.AuthenticatedUser, *uint64, string) ([]model.UserIMIdentity, error) {
	return []model.UserIMIdentity{}, nil
}
func (*stubIMCallbackBoundaryAPI) CreateIdentity(_ context.Context, actor service.AuthenticatedUser, req model.UserIMIdentityCreateRequest) (model.UserIMIdentity, error) {
	return model.UserIMIdentity{ID: 1, UserID: req.UserID, Provider: req.Provider, ExternalTenantID: req.ExternalTenantID, ExternalUserID: req.ExternalUserID, VerifiedByUserID: actor.ID}, nil
}
func (*stubIMCallbackBoundaryAPI) DeleteIdentity(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*stubIMCallbackBoundaryAPI) ProcessCallback(context.Context, string, string, service.IMCallbackHeaders, []byte) (model.IMCallbackActionResult, error) {
	return model.IMCallbackActionResult{Status: "processed"}, nil
}

type stubCIIntegrationBoundaryAPI struct{}

func (*stubCIIntegrationBoundaryAPI) List(context.Context, service.AuthenticatedUser) ([]model.CIIntegration, error) {
	return []model.CIIntegration{}, nil
}
func (*stubCIIntegrationBoundaryAPI) Get(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.CIIntegration, error) {
	return model.CIIntegration{ID: id, IntegrationKey: "ci_boundary_key_0123456789abcdef", Name: "Boundary CI", Provider: model.CIProviderGitHubActions, IsActive: true, Version: 1}, nil
}
func (*stubCIIntegrationBoundaryAPI) Create(_ context.Context, actor service.AuthenticatedUser, req model.CIIntegrationCreateRequest) (model.CIIntegrationWithSecret, error) {
	return model.CIIntegrationWithSecret{
		Integration: model.CIIntegration{ID: 1, IntegrationKey: "ci_boundary_key_0123456789abcdef", Name: req.Name, Provider: req.Provider, IsActive: true, Version: 1, CreatedByUserID: actor.ID},
		Secret:      "chci_boundary_secret",
	}, nil
}
func (*stubCIIntegrationBoundaryAPI) Update(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.CIIntegrationUpdateRequest) (model.CIIntegration, error) {
	return model.CIIntegration{ID: id, IntegrationKey: "ci_boundary_key_0123456789abcdef", Name: "Updated CI", Provider: model.CIProviderGitHubActions, IsActive: true, Version: 2}, nil
}
func (*stubCIIntegrationBoundaryAPI) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*stubCIIntegrationBoundaryAPI) RewrapAll(context.Context, service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{PrimaryKeyID: "k1"}, nil
}
func (*stubCIIntegrationBoundaryAPI) ProcessWebhook(context.Context, string, string, service.CIWebhookHeaders, []byte) (model.CIWebhookReceiptResult, error) {
	return model.CIWebhookReceiptResult{EventID: "ev-1", Provider: model.CIProviderGitHubActions, Status: model.CIStatusCompleted}, nil
}

type stubKMSSecurityBoundaryAPI struct{}

func (*stubKMSSecurityBoundaryAPI) Status(context.Context, service.AuthenticatedUser) (model.KMSStatusResponse, error) {
	return model.KMSStatusResponse{
		Provider:              "env",
		ActiveEnvelopeVersion: "cv1",
		PrimaryKeyID:          "k1",
		Healthy:               true,
		HealthMessage:         "ok",
		CheckedAt:             time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC),
		Tables:                []model.VaultTableSecretInventory{},
	}, nil
}
func (*stubKMSSecurityBoundaryAPI) SelfTest(context.Context, service.AuthenticatedUser) (model.KMSSelfTestResponse, error) {
	return model.KMSSelfTestResponse{
		Provider: "env",
		KeyID:    "k1",
		Passed:   true,
		Message:  "ok",
		TestedAt: time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC),
	}, nil
}
func (*stubKMSSecurityBoundaryAPI) RewrapAll(context.Context, service.AuthenticatedUser) (model.UnifiedVaultRewrapResult, error) {
	return model.UnifiedVaultRewrapResult{
		Provider:              "env",
		ActiveEnvelopeVersion: "cv1",
		PrimaryKeyID:          "k1",
		Tables:                []model.VaultTableRewrapResult{},
	}, nil
}

type stubComplianceBoundaryAPI struct{}

func (*stubComplianceBoundaryAPI) GetPosture(context.Context, service.AuthenticatedUser, string) (model.CompliancePostureResponse, error) {
	now := time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC)
	return model.CompliancePostureResponse{
		Window:          model.ComplianceWindow30d,
		WindowFrom:      now.AddDate(0, 0, -30),
		WindowTo:        now,
		GeneratedAt:     now,
		AttestationNote: model.ComplianceAttestationNote,
		Controls:        []model.ComplianceControlResult{},
	}, nil
}
func (*stubComplianceBoundaryAPI) ListExports(context.Context, service.AuthenticatedUser, int, int) (model.ComplianceEvidenceExportListResponse, error) {
	return model.ComplianceEvidenceExportListResponse{
		Items:    []model.ComplianceEvidenceExportRecord{},
		PageInfo: model.NewPageInfo(1, 20, 0),
	}, nil
}
func (*stubComplianceBoundaryAPI) ExportEvidencePack(context.Context, service.AuthenticatedUser, model.ComplianceEvidencePackRequest) (model.ComplianceEvidencePackOutput, error) {
	return model.ComplianceEvidencePackOutput{
		Record: model.ComplianceEvidenceExportRecord{
			ExportKey:      "CEP-20260622-000000000001",
			ArchiveSHA256:  strings.Repeat("a", 64),
			ManifestSHA256: strings.Repeat("b", 64),
		},
		ZipBytes: []byte("PK\x05\x06" + strings.Repeat("\x00", 18)),
	}, nil
}

type stubScheduledJobBoundaryAPI struct{}

func (*stubScheduledJobBoundaryAPI) List(context.Context, service.AuthenticatedUser, model.ScheduledJobListQuery) (model.ScheduledJobListResponse, error) {
	return model.ScheduledJobListResponse{Items: []model.ScheduledJob{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}
func (*stubScheduledJobBoundaryAPI) Get(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.ScheduledJob, error) {
	return model.ScheduledJob{ID: id, Name: "Boundary Job", JobKind: model.ScheduledJobKindActiveHealthProbe, CronExpr: "*/5 * * * *", Timezone: "UTC", Enabled: true, Status: model.ScheduledJobStatusIdle, ConfigJSON: json.RawMessage("{}"), Version: 1}, nil
}
func (*stubScheduledJobBoundaryAPI) ListRuns(context.Context, service.AuthenticatedUser, uint64, model.ScheduledJobRunListQuery) (model.ScheduledJobRunListResponse, error) {
	return model.ScheduledJobRunListResponse{Items: []model.ScheduledJobRun{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}
func (*stubScheduledJobBoundaryAPI) Create(_ context.Context, actor service.AuthenticatedUser, req model.ScheduledJobCreateRequest) (model.ScheduledJob, error) {
	return model.ScheduledJob{ID: 1, Name: req.Name, JobKind: req.JobKind, CronExpr: req.CronExpr, Timezone: "UTC", Enabled: true, Status: model.ScheduledJobStatusIdle, ConfigJSON: json.RawMessage("{}"), Version: 1, CreatedByUserID: actor.ID}, nil
}
func (*stubScheduledJobBoundaryAPI) Update(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.ScheduledJobPatchRequest) (model.ScheduledJob, error) {
	u := actor.ID
	return model.ScheduledJob{ID: id, Name: "Updated Job", JobKind: model.ScheduledJobKindActiveHealthProbe, CronExpr: "*/5 * * * *", Timezone: "UTC", Enabled: true, Status: model.ScheduledJobStatusIdle, ConfigJSON: json.RawMessage("{}"), Version: 2, UpdatedByUserID: &u}, nil
}
func (*stubScheduledJobBoundaryAPI) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*stubScheduledJobBoundaryAPI) Trigger(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.ScheduledJobTriggerResponse, error) {
	return model.ScheduledJobTriggerResponse{JobID: id, Queued: true, ClaimableAt: time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC)}, nil
}

type stubExpiryRadarBoundaryAPI struct{}

func (*stubExpiryRadarBoundaryAPI) List(context.Context, service.AuthenticatedUser, model.ExpiryRadarListQuery) (model.ExpiryRadarListResponse, error) {
	return model.ExpiryRadarListResponse{Items: []model.ExpiryRadarItem{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}

type stubDBHealthDigestBoundaryAPI struct{}

func (*stubDBHealthDigestBoundaryAPI) Preview(_ context.Context, _ service.AuthenticatedUser, lookbackHours int) (model.DBHealthDigestSummary, error) {
	return model.DBHealthDigestSummary{
		GeneratedAt:        time.Now().UTC(),
		LookbackHours:      lookbackHours,
		TopDegradedTargets: []model.DBHealthDigestDegradedTarget{},
		TopSlowQueries:     []model.DBHealthDigestSlowQuery{},
		MarkdownPreview:    "### ControlHub Daily Database Health Digest",
	}, nil
}

type stubStatusPageBoundaryAPI struct{}

func (*stubStatusPageBoundaryAPI) ListComponents(context.Context, service.AuthenticatedUser) (model.StatusPageComponentListResponse, error) {
	return model.StatusPageComponentListResponse{Items: []model.StatusPageComponent{}}, nil
}
func (*stubStatusPageBoundaryAPI) CreateComponent(_ context.Context, actor service.AuthenticatedUser, req model.StatusPageComponentCreateRequest) (model.StatusPageComponent, error) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	return model.StatusPageComponent{ID: 1, ResourceID: req.ResourceID, ResourceName: "svc-boundary", EnvironmentSlug: "prod", EnvironmentTier: "production", DisplayName: req.DisplayName, ComponentGroup: model.DefaultStatusComponentGroup, IsPublished: true, CreatedByUserID: actor.ID, CreatedAt: now, UpdatedAt: now}, nil
}
func (*stubStatusPageBoundaryAPI) UpdateComponent(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.StatusPageComponentPatchRequest) (model.StatusPageComponent, error) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	u := actor.ID
	return model.StatusPageComponent{ID: id, ResourceID: 1, ResourceName: "svc-boundary", EnvironmentSlug: "prod", EnvironmentTier: "production", DisplayName: "Updated", ComponentGroup: model.DefaultStatusComponentGroup, IsPublished: true, CreatedByUserID: 1, UpdatedByUserID: &u, CreatedAt: now, UpdatedAt: now}, nil
}
func (*stubStatusPageBoundaryAPI) DeleteComponent(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*stubStatusPageBoundaryAPI) ListIncidentUpdates(context.Context, service.AuthenticatedUser, uint64) (model.IncidentStatusUpdateListResponse, error) {
	return model.IncidentStatusUpdateListResponse{Items: []model.IncidentStatusUpdate{}}, nil
}
func (*stubStatusPageBoundaryAPI) CreateIncidentUpdate(_ context.Context, actor service.AuthenticatedUser, incidentID uint64, req model.IncidentStatusUpdateCreateRequest) (model.IncidentStatusUpdate, error) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	return model.IncidentStatusUpdate{ID: 1, IncidentID: incidentID, StatusPhase: req.StatusPhase, ImpactLevel: req.ImpactLevel, Headline: req.Headline, Message: req.Message, IsPublished: true, AuthorUserID: actor.ID, CreatedAt: now, UpdatedAt: now}, nil
}
func (*stubStatusPageBoundaryAPI) UpdateIncidentUpdate(_ context.Context, actor service.AuthenticatedUser, incidentID, updateID uint64, _ model.IncidentStatusUpdatePatchRequest) (model.IncidentStatusUpdate, error) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	u := actor.ID
	return model.IncidentStatusUpdate{ID: updateID, IncidentID: incidentID, StatusPhase: model.StatusUpdatePhaseMonitoring, ImpactLevel: model.StatusUpdateImpactMinor, Headline: "Updated", Message: "Updated", IsPublished: true, AuthorUserID: 1, UpdatedByUserID: &u, CreatedAt: now, UpdatedAt: now}, nil
}
func (*stubStatusPageBoundaryAPI) GetOverview(context.Context, service.AuthenticatedUser) (model.StatusOverviewResponse, error) {
	return model.StatusOverviewResponse{
		OverallStatus:      model.StatusPageStatusOperational,
		GeneratedAt:        time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC),
		Groups:             []model.StatusOverviewComponentGroup{},
		ActiveIncidents:    []model.StatusOverviewIncident{},
		RecentIncidents:    []model.StatusOverviewIncident{},
		MaintenanceWindows: []model.StatusOverviewMaintenanceWindow{},
	}, nil
}

type stubSQLPrecheckBoundaryAPI struct{}

func (*stubSQLPrecheckBoundaryAPI) LintPreview(_ context.Context, _ service.AuthenticatedUser, req model.SQLLintRequest) (model.SQLLintResponse, error) {
	return model.SQLLintResponse{
		Engine:         req.Engine,
		SQLSHA256:      strings.Repeat("a", 64),
		StatementCount: 1,
		RiskLevel:      "low",
		Findings:       []model.SQLPrecheckFinding{},
	}, nil
}
func (*stubSQLPrecheckBoundaryAPI) List(_ context.Context, _ uint64, page, pageSize int) (model.ChangeSQLPrecheckListResponse, error) {
	p, ps := model.NormalizePagination(page, pageSize)
	return model.ChangeSQLPrecheckListResponse{Items: []model.ChangeSQLPrecheck{}, PageInfo: model.NewPageInfo(p, ps, 0)}, nil
}
func (*stubSQLPrecheckBoundaryAPI) Get(_ context.Context, changeID, precheckID uint64) (model.ChangeSQLPrecheck, error) {
	return model.ChangeSQLPrecheck{
		ID:               precheckID,
		ChangeRequestID:  changeID,
		ChangeSpecSHA256: strings.Repeat("b", 64),
		Engine:           "mysql",
		SQLText:          "SELECT 1",
		SQLSHA256:        strings.Repeat("a", 64),
		StatementCount:   1,
		RiskLevel:        "low",
		Findings:         []model.SQLPrecheckFinding{},
		LiveCheckStatus:  model.LiveCheckStatusNotRequested,
		CreatedByUserID:  1,
		CreatedAt:        time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC),
	}, nil
}
func (*stubSQLPrecheckBoundaryAPI) Attach(_ context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLPrecheckCreateRequest) (model.ChangeSQLPrecheck, error) {
	return model.ChangeSQLPrecheck{
		ID:               1,
		ChangeRequestID:  changeID,
		ChangeSpecSHA256: strings.Repeat("b", 64),
		Engine:           req.Engine,
		SQLText:          req.SQL,
		SQLSHA256:        strings.Repeat("a", 64),
		StatementCount:   1,
		RiskLevel:        "low",
		Findings:         []model.SQLPrecheckFinding{},
		LiveCheckStatus:  model.LiveCheckStatusNotRequested,
		CreatedByUserID:  actor.ID,
		CreatedAt:        time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC),
	}, nil
}

type stubTeamSnippetBoundaryAPI struct{}

func (*stubTeamSnippetBoundaryAPI) List(_ context.Context, q model.TeamSQLSnippetListQuery) (model.TeamSQLSnippetListResponse, error) {
	p, ps := model.NormalizePagination(q.Page, q.PageSize)
	return model.TeamSQLSnippetListResponse{Items: []model.TeamSQLSnippet{}, PageInfo: model.NewPageInfo(p, ps, 0)}, nil
}
func (*stubTeamSnippetBoundaryAPI) Get(_ context.Context, id uint64) (model.TeamSQLSnippet, error) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	teamID := uint64(1)
	return model.TeamSQLSnippet{ID: id, Name: "Boundary Snippet", EngineType: model.SnippetEngineMySQL, Statement: "SELECT 1", Tags: []string{}, OwningTeamID: &teamID, Version: 1, CreatedByUserID: 1, CreatedAt: now, UpdatedAt: now}, nil
}
func (*stubTeamSnippetBoundaryAPI) Create(_ context.Context, actor service.AuthenticatedUser, req model.TeamSQLSnippetCreateRequest) (model.TeamSQLSnippet, error) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	return model.TeamSQLSnippet{ID: 1, Name: req.Name, EngineType: req.EngineType, Statement: req.Statement, Tags: []string{}, IsGlobal: req.IsGlobal, OwningTeamID: req.OwningTeamID, Version: 1, CreatedByUserID: actor.ID, CreatedAt: now, UpdatedAt: now}, nil
}
func (*stubTeamSnippetBoundaryAPI) Update(_ context.Context, actor service.AuthenticatedUser, id uint64, req model.TeamSQLSnippetPatchRequest) (model.TeamSQLSnippet, error) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	teamID := uint64(1)
	u := actor.ID
	return model.TeamSQLSnippet{ID: id, Name: "Boundary Snippet v2", EngineType: model.SnippetEngineMySQL, Statement: "SELECT 1", Tags: []string{}, OwningTeamID: &teamID, Version: req.ExpectedVersion + 1, CreatedByUserID: 1, UpdatedByUserID: &u, CreatedAt: now, UpdatedAt: now}, nil
}
func (*stubTeamSnippetBoundaryAPI) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

type stubDBDiagnosticsBoundaryAPI struct{}

func (*stubDBDiagnosticsBoundaryAPI) ListCredentials(context.Context, service.AuthenticatedUser) (model.DBDiagCredentialListResponse, error) {
	return model.DBDiagCredentialListResponse{Items: []model.DBDiagCredential{}}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) CreateCredential(_ context.Context, actor service.AuthenticatedUser, req model.DBDiagCredentialCreateRequest) (model.DBDiagCredential, error) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	return model.DBDiagCredential{ID: 1, Name: req.Name, Engine: req.Engine, CredentialKind: req.CredentialKind, KeyID: "k1", Version: 1, CreatedByUserID: actor.ID, RotatedAt: now, CreatedAt: now, UpdatedAt: now}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) UpdateCredential(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DBDiagCredentialUpdateRequest) (model.DBDiagCredential, error) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	u := actor.ID
	return model.DBDiagCredential{ID: id, Name: "boundary-mysql-ro-v2", Engine: model.DBDiagEngineMySQL, CredentialKind: model.DBDiagCredKindDiagnosticRO, KeyID: "k1", Version: 2, CreatedByUserID: 1, UpdatedByUserID: &u, RotatedAt: now, CreatedAt: now, UpdatedAt: now}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) DeleteCredential(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*stubDBDiagnosticsBoundaryAPI) TestCredential(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.DBDiagCredentialTestResult, error) {
	return model.DBDiagCredentialTestResult{CredentialID: id, Reachable: true, Flavor: model.DBDiagFlavorMySQL80, Version: "8.0.40", Capabilities: model.UnknownDBDiagCapabilities(), Warnings: []string{}, TestedAt: time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) ListTargets(context.Context, service.AuthenticatedUser) (model.DBDiagTargetListResponse, error) {
	return model.DBDiagTargetListResponse{Items: []model.DBDiagTarget{}}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) CreateTarget(_ context.Context, actor service.AuthenticatedUser, req model.DBDiagTargetCreateRequest) (model.DBDiagTarget, error) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	return model.DBDiagTarget{ID: 1, ResourceID: req.ResourceID, ResourceName: "orders-mysql", EnvironmentID: 1, EnvironmentName: "prod", EnvironmentTier: model.EnvironmentTierProduction, TargetGeneration: 1, Engine: req.Engine, BoundHost: "10.0.0.10", BoundPort: 3306, DiagCredentialID: req.DiagCredentialID, DiagCredentialName: "boundary-mysql-ro", MonitoredReplicaResourceIDs: []uint64{}, Thresholds: model.DefaultDBDiagThresholds(), Enabled: true, Version: 1, CreatedByUserID: actor.ID, CreatedAt: now, UpdatedAt: now}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) UpdateTarget(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DBDiagTargetUpdateRequest) (model.DBDiagTarget, error) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	u := actor.ID
	return model.DBDiagTarget{ID: id, ResourceID: 22, ResourceName: "orders-mysql", EnvironmentID: 1, EnvironmentName: "prod", EnvironmentTier: model.EnvironmentTierProduction, TargetGeneration: 1, Engine: model.DBDiagEngineMySQL, BoundHost: "10.0.0.10", BoundPort: 3306, DiagCredentialID: 1, DiagCredentialName: "boundary-mysql-ro", MonitoredReplicaResourceIDs: []uint64{}, Thresholds: model.DefaultDBDiagThresholds(), Enabled: true, Version: 2, CreatedByUserID: 1, UpdatedByUserID: &u, CreatedAt: now, UpdatedAt: now}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) DeleteTarget(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*stubDBDiagnosticsBoundaryAPI) GetOverview(_ context.Context, _ service.AuthenticatedUser, resourceID uint64) (model.DBDiagOverviewResponse, error) {
	return model.DBDiagOverviewResponse{
		ResourceID: resourceID, ResourceName: "orders-mysql", TargetGeneration: 1, Engine: model.DBDiagEngineMySQL,
		ServerFlavor: model.DBDiagFlavorMySQL80, ServerVersion: "8.0.40", Status: model.DBDiagStatusHealthy,
		CapturedAt: time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC), Capabilities: model.UnknownDBDiagCapabilities(),
		Locks:       model.DBDiagLockSummary{Status: model.DBDiagCapAvailable, Sessions: []model.DBDiagSessionItem{}, BlockingWaits: []model.DBDiagLockWaitEdge{}, MetadataLockWaits: []model.DBDiagMetadataLockItem{}},
		Replication: model.DBDiagReplicationSummary{Status: model.DBDiagCapAvailable, Role: model.DBDiagRoleStandalone, Channels: []model.DBDiagReplicaChannel{}, GroupMembers: []model.DBDiagGroupReplicationMember{}},
		Deadlocks:   model.DBDiagDeadlocksSummary{Status: model.DBDiagCapAvailable},
		SlowDigests: model.DBDiagSlowDigestsSummary{Status: model.DBDiagCapAvailable, Items: []model.DBDiagSlowDigestItem{}},
	}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) GetHistory(_ context.Context, _ service.AuthenticatedUser, resourceID uint64, page, pageSize int) (model.DBDiagHistoryResponse, error) {
	p, ps := model.NormalizePagination(page, pageSize)
	return model.DBDiagHistoryResponse{ResourceID: resourceID, TargetGeneration: 1, Items: []model.DBDiagSnapshotRecord{}, PageInfo: model.NewPageInfo(p, ps, 0)}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) GetWorkloadAttribution(_ context.Context, _ *service.AuthenticatedUser, resourceID uint64, q model.DBWorkloadQuery) (model.DBWorkloadAttributionResponse, error) {
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	return model.DBWorkloadAttributionResponse{
		ResourceID: resourceID, ResourceName: "orders-mysql", Engine: model.DBDiagEngineMySQL, TargetGeneration: 1,
		Window: model.DBWorkloadWindow1h, From: now.Add(-time.Hour), To: now, Op: model.DBWorkloadOpAll, Metric: model.DBWorkloadMetricRowsAffected,
		CapabilityStatus:  model.DBWorkloadCapAvailable,
		BinlogIntegration: model.DBWorkloadBinlogIntegration{Configured: false, RecommendedFrom: now.Add(-time.Hour), RecommendedTo: now},
		Series:            []model.DBWorkloadTableSeries{}, ReplicationLagSeries: []model.DBWorkloadReplicationLagPoint{},
		TimelineMarkers: []model.DBWorkloadTimelineMarker{}, Tables: []model.DBWorkloadTableSummary{}, ReplicationLagCulprits: []model.DBWorkloadLagCulprit{},
	}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) GetFleetHealthSummary(_ context.Context, _ *service.AuthenticatedUser, _ *uint64, _ string) (model.DBFleetHealthSummaryResponse, error) {
	return model.DBFleetHealthSummaryResponse{
		GeneratedAt: time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC),
		Items:       []model.DBFleetHealthSummaryItem{},
	}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) GetHealthProfile(_ context.Context, _ *service.AuthenticatedUser, resourceID uint64, _ bool) (model.DBHealthProfileResponse, error) {
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	score := 88
	resp := model.DBHealthProfileResponse{
		ResourceID: resourceID, ResourceName: "orders-mysql", Engine: model.DBDiagEngineMySQL, TargetGeneration: 1,
		CapturedAt: &now, CapabilityStatus: model.DBHealthCapAvailable, OverallScore: &score, Grade: model.DBHealthGradeB,
		PolicyScopeKey: model.DBHealthPolicyScopeDefault, PolicyVersion: 1,
		CapacityForecast: model.DBHealthCapacityForecast{Status: model.DBHealthCheckUnavailable},
		WorkloadProfile:  model.DBHealthWorkloadProfile{Status: model.DBHealthCheckUnavailable},
	}
	model.NormalizeDBHealthProfileResponse(&resp)
	return resp, nil
}
func (*stubDBDiagnosticsBoundaryAPI) GetTableLifecycle(_ context.Context, _ *service.AuthenticatedUser, resourceID uint64, q model.DBTableLifecycleQuery) (model.DBTableLifecycleResponse, error) {
	resp := model.DBTableLifecycleResponse{
		ResourceID: resourceID, ResourceName: "orders-mysql", Engine: model.DBDiagEngineMySQL, TargetGeneration: 1,
		DatabaseName: q.Database, TableName: q.Table, Days: q.Days, CapabilityStatus: model.DBHealthCapAvailable,
	}
	model.NormalizeDBTableLifecycleResponse(&resp)
	return resp, nil
}
func (*stubDBDiagnosticsBoundaryAPI) ListHealthScoringPolicies(_ context.Context, _ service.AuthenticatedUser) (model.DBHealthScoringPolicyListResponse, error) {
	return model.DBHealthScoringPolicyListResponse{
		Items: []model.DBHealthScoringPolicy{},
		BuiltInDefault: model.DBHealthScoringPolicyTemplate{
			ScopeKey:   model.DBHealthPolicyScopeDefault,
			Weights:    model.DefaultDBHealthScoringWeights(),
			Thresholds: model.DefaultDBHealthScoringThresholds(),
		},
	}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) UpsertHealthScoringPolicy(_ context.Context, actor service.AuthenticatedUser, scopeKey string, req model.DBHealthScoringPolicyUpsertRequest) (model.DBHealthScoringPolicy, error) {
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	uid := actor.ID
	return model.DBHealthScoringPolicy{
		ID: 1, ScopeKey: scopeKey, Weights: req.Weights, Thresholds: req.Thresholds,
		UpdatedByUserID: &uid, Version: 1, CreatedAt: now, UpdatedAt: now,
	}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) DeleteHealthScoringPolicy(_ context.Context, _ service.AuthenticatedUser, _ string) error {
	return nil
}

type stubIncidentForensicsBoundaryAPI struct{}

func (*stubIncidentForensicsBoundaryAPI) GetIncidentForensics(_ context.Context, _ *service.AuthenticatedUser, incidentID uint64, _ *uint64) (model.IncidentForensicsResponse, error) {
	return model.IncidentForensicsResponse{
		IncidentID: incidentID,
		History:    []model.IncidentForensicsHistoryItem{},
	}, nil
}
func (*stubIncidentForensicsBoundaryAPI) CaptureManual(_ context.Context, _ service.AuthenticatedUser, incidentID uint64) (model.IncidentForensicsCaptureResponse, error) {
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	return model.IncidentForensicsCaptureResponse{
		Snapshot: model.IncidentForensicsSnapshot{
			ID: 101, IncidentID: incidentID, Engine: model.DBDiagEngineMySQL,
			TriggerSource: model.ForensicsTriggerManual, CaptureStatus: model.ForensicsStatusSucceeded,
			CapturedAt: now, RCAConclusions: []model.ForensicsRCAConclusion{},
			Snapshot: model.ForensicsSnapshotPayload{
				OverviewStatus: model.DBDiagStatusHealthy,
				SessionStates:  []model.ForensicsSessionStateItem{}, RootBlockers: []model.ForensicsRootBlocker{},
				LongTransactions: []model.ForensicsLongTransaction{}, WriteStormTables: []model.ForensicsWriteStormTable{},
				CorrelatedChanges: []model.ForensicsCorrelatedChange{},
			},
		},
		ReusedExisting:       false,
		CooldownRemainingSec: 90,
	}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) GetSlowQueriesTop(_ context.Context, _ service.AuthenticatedUser, resourceID uint64, sortBy, schemaFilter string, limit int, _ bool) (model.DBSlowQueryTopResponse, error) {
	if sortBy == "" {
		sortBy = model.DBSlowQuerySortTotalLatency
	}
	return model.DBSlowQueryTopResponse{
		ResourceID: resourceID, ResourceName: "orders-mysql", TargetGeneration: 1,
		Engine: model.DBDiagEngineMySQL, ServerFlavor: model.DBDiagFlavorMySQL80, ServerVersion: "8.0.40",
		CapturedAt: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC), CapabilityStatus: model.DBDiagCapAvailable,
		SortBy: sortBy, SchemaFilter: schemaFilter, Limit: limit, Items: []model.DBSlowQueryTopItem{},
	}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) GetSlowQueriesTrends(_ context.Context, _ service.AuthenticatedUser, resourceID uint64, hours int, digestFilter, schemaFilter string) (model.DBSlowQueryTrendsResponse, error) {
	return model.DBSlowQueryTrendsResponse{
		ResourceID: resourceID, TargetGeneration: 1, Engine: model.DBDiagEngineMySQL,
		Hours: hours, DigestFilter: digestFilter, SchemaFilter: schemaFilter, Points: []model.DBSlowQueryTrendPoint{},
	}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) GetPGMaintenanceAdvisor(_ context.Context, _ service.AuthenticatedUser, resourceID uint64) (model.PGMaintenanceAdvisorResponse, error) {
	return model.PGMaintenanceAdvisorResponse{
		DatabaseID:      resourceID,
		DatabaseName:    "orders_pg",
		Engine:          model.DBDiagEnginePostgreSQL,
		CollectedAt:     time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC),
		Tables:          []model.PGTableMaintenanceItem{},
		UnusedIndexes:   []model.PGUnusedIndexItem{},
		SeqScanHotspots: []model.PGSeqScanHotspotItem{},
	}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) CreateSlowQueryIndexDraft(_ context.Context, actor service.AuthenticatedUser, resourceID uint64, req model.DBSlowQueryDraftIndexRequest) (model.DBSlowQueryDraftIndexResponse, error) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	resID := resourceID
	return model.DBSlowQueryDraftIndexResponse{
		Change: model.ChangeRequest{
			ID: 501, ChangeKey: "CHG-000501", Title: "Slow query index optimization", Description: "draft",
			ChangeType: model.ChangeTypeDatabaseDDL, ExecutionKind: model.ChangeExecutionKindManagedSQL,
			RiskLevel: model.ChangeRiskMedium, Status: model.ChangeStatusDraft, ResourceID: &resID,
			RequesterUserID: actor.ID, SpecSHA256: strings.Repeat("a", 64), Version: 1, CreatedAt: now, UpdatedAt: now,
		},
		Precheck: model.ChangeSQLPrecheck{
			ID: 701, ChangeRequestID: 501, ChangeSpecSHA256: strings.Repeat("a", 64),
			Engine: model.DBDiagEngineMySQL, TargetResourceID: &resID, DatabaseName: req.DatabaseName,
			SQLText: req.SQL, SQLSHA256: strings.Repeat("b", 64), StatementCount: 1,
			RiskLevel: model.ChangeRiskLow, Findings: []model.SQLPrecheckFinding{},
			LiveCheckStatus: model.LiveCheckStatusNotRequested, CreatedByUserID: actor.ID, CreatedAt: now,
		},
		ReviewPath: "/changes/501", SuggestedExecutionMode: model.SQLExecModeMySQLInplace,
	}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) ExecuteRemediation(_ context.Context, actor service.AuthenticatedUser, resourceID uint64, req model.DBRemediationCreateRequest) (model.DBRemediationAction, error) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	oc := "delivered"
	return model.DBRemediationAction{
		ID: 1, ActionKey: "REM-000001", IdempotencyKey: req.IdempotencyKey, ResourceID: resourceID,
		TargetGeneration: 1, Engine: model.DBDiagEngineMySQL, ActionKind: req.ActionKind,
		TargetSessionRef: "42", FingerprintJSON: json.RawMessage(`{"sessionId":"42"}`), Reason: req.Reason,
		ActorUserID: actor.ID, StepUpProofRef: "totp:1:0123456789abcdef", Status: model.DBRemStatusDelivered,
		OutcomeCode: &oc, OutcomeSummary: "delivered", CreatedAt: now, UpdatedAt: now,
	}, nil
}
func (*stubDBDiagnosticsBoundaryAPI) ListRemediations(_ context.Context, _ service.AuthenticatedUser, resourceID uint64, page, pageSize int) (model.DBRemediationListResponse, error) {
	p, ps := model.NormalizePagination(page, pageSize)
	return model.DBRemediationListResponse{ResourceID: resourceID, TargetGeneration: 1, Items: []model.DBRemediationAction{}, PageInfo: model.NewPageInfo(p, ps, 0)}, nil
}

type stubDBExecCredentialBoundaryAPI struct{}

func (*stubDBExecCredentialBoundaryAPI) ListCredentials(context.Context, service.AuthenticatedUser) (model.DBExecCredentialListResponse, error) {
	return model.DBExecCredentialListResponse{Items: []model.DBExecCredential{}}, nil
}
func (*stubDBExecCredentialBoundaryAPI) ListScopedCredentials(context.Context, service.AuthenticatedUser, *uint64) (model.DBExecCredentialSummaryListResponse, error) {
	return model.DBExecCredentialSummaryListResponse{Items: []model.DBExecCredentialSummary{}}, nil
}
func (*stubDBExecCredentialBoundaryAPI) CreateCredential(_ context.Context, actor service.AuthenticatedUser, req model.DBExecCredentialCreateRequest) (model.DBExecCredential, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.DBExecCredential{ID: 1, Name: req.Name, ResourceID: req.ResourceID, Engine: req.Engine, BoundHost: "10.0.0.10", BoundPort: 3306, AllowedDatabases: req.AllowedDatabases, AllowedModes: req.AllowedModes, MaxDMLRowsPerChange: 50000, KeyID: "k1", Enabled: true, Version: 1, PolicyVersion: 1, CreatedByUserID: actor.ID, RotatedAt: now, CreatedAt: now, UpdatedAt: now}, nil
}
func (*stubDBExecCredentialBoundaryAPI) UpdateCredential(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DBExecCredentialUpdateRequest) (model.DBExecCredential, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	u := actor.ID
	return model.DBExecCredential{ID: id, Name: "boundary-orders-rw-v2", ResourceID: 22, Engine: model.DBExecEngineMySQL, BoundHost: "10.0.0.10", BoundPort: 3306, AllowedDatabases: []string{"appdb"}, AllowedModes: []string{model.SQLExecModeDMLSingleTX}, MaxDMLRowsPerChange: 50000, KeyID: "k1", Enabled: true, Version: 2, PolicyVersion: 1, CreatedByUserID: 1, UpdatedByUserID: &u, RotatedAt: now, CreatedAt: now, UpdatedAt: now}, nil
}
func (*stubDBExecCredentialBoundaryAPI) DeleteCredential(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*stubDBExecCredentialBoundaryAPI) TestCredential(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.DBExecCredentialTestResult, error) {
	return model.DBExecCredentialTestResult{CredentialID: id, Reachable: true, Engine: model.DBExecEngineMySQL, ServerFlavor: "mysql", EngineVersion: "8.0.40", BoundHost: "10.0.0.10", BoundPort: 3306, TestedAt: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)}, nil
}

type stubSQLExecPlanBoundaryAPI struct{}

func (*stubSQLExecPlanBoundaryAPI) List(_ context.Context, _ uint64, page, pageSize int) (model.ChangeSQLExecutionPlanListResponse, error) {
	p, ps := model.NormalizePagination(page, pageSize)
	return model.ChangeSQLExecutionPlanListResponse{Items: []model.ChangeSQLExecutionPlan{}, PageInfo: model.NewPageInfo(p, ps, 0)}, nil
}
func (*stubSQLExecPlanBoundaryAPI) CompileAndAttach(_ context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionPlanCreateRequest) (model.ChangeSQLExecutionPlan, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.ChangeSQLExecutionPlan{
		ID: 1, ChangeRequestID: changeID, PrecheckID: 1,
		ChangeSpecSHA256: strings.Repeat("b", 64), OriginalSQLSHA256: strings.Repeat("c", 64), PlanSHA256: strings.Repeat("a", 64),
		PhysicalEngine: model.DBExecEngineMySQL, ServerFlavor: "mysql", EngineVersion: "8.0.40",
		TargetResourceID: 22, TargetEnvironmentTier: model.EnvironmentTierStaging, DatabaseName: req.DatabaseName,
		ExecCredentialID: req.ExecCredentialID, ExecCredentialPolicyVersion: 1, ExecutionMode: model.SQLExecModeDMLSingleTX,
		RenderedSteps:   []model.SQLExecPlanStep{{Ordinal: 1, Kind: model.SQLExecModeDMLSingleTX, DMLKind: "update", DatabaseName: req.DatabaseName, TableName: "orders", PKColumn: "id", PKType: "int64", LockSelectSQL: "SELECT `id` FROM `orders` WHERE `id` = 1 ORDER BY `id` ASC LIMIT 1001 FOR UPDATE", ApplySQLTemplate: "UPDATE `orders` SET `status` = 'archived' WHERE `id` IN ({{LOCKED_PK_LIST}}) AND (`id` = 1)", RenderedSQL: "UPDATE `orders` SET `status` = 'archived' WHERE `id` = 1"}},
		Bounds:          model.SQLExecPlanBounds{MaxAffectedRows: 1000, StatementTimeoutSec: 30},
		CreatedByUserID: actor.ID, CreatedAt: now,
	}, nil
}

type stubSQLExecBoundaryAPI struct{}

func (*stubSQLExecBoundaryAPI) GetExecution(_ context.Context, changeID uint64) (model.ChangeSQLExecution, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.ChangeSQLExecution{
		ID: 1, ExecutionKey: "SQE-2026-000001", ChangeRequestID: changeID, PlanID: 1, PrecheckID: 1,
		TargetResourceID: 22, CanonicalDBKey: "appdb", Status: model.SQLExecStatusQueued,
		ExecCredentialID: 1, ExecCredentialPolicyVersion: 1, Engine: model.DBExecEngineMySQL, ExecutionMode: model.SQLExecModeDMLSingleTX,
		InitiatedByUserID: 7, ControlSignal: model.SQLExecSignalNone, Version: 1, CreatedAt: now, UpdatedAt: now, Steps: []model.ChangeSQLExecutionStep{},
	}, nil
}
func (*stubSQLExecBoundaryAPI) AdmitExecution(_ context.Context, actor service.AuthenticatedUser, changeID uint64, _ model.ChangeSQLExecutionAdmitRequest) (model.ChangeSQLExecution, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.ChangeSQLExecution{
		ID: 1, ExecutionKey: "SQE-2026-000001", ChangeRequestID: changeID, PlanID: 1, PrecheckID: 1,
		TargetResourceID: 22, CanonicalDBKey: "appdb", Status: model.SQLExecStatusQueued,
		ExecCredentialID: 1, ExecCredentialPolicyVersion: 1, Engine: model.DBExecEngineMySQL, ExecutionMode: model.SQLExecModeDMLSingleTX,
		InitiatedByUserID: actor.ID, ControlSignal: model.SQLExecSignalNone, Version: 1, CreatedAt: now, UpdatedAt: now, Steps: []model.ChangeSQLExecutionStep{},
	}, nil
}
func (*stubSQLExecBoundaryAPI) ScheduleExecution(_ context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionScheduleRequest) (model.ChangeRequest, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	schedAt := req.ScheduledExecuteAt
	if schedAt.IsZero() {
		schedAt = now.Add(time.Hour)
	}
	return model.ChangeRequest{
		ID: changeID, ChangeKey: "CHG-000001", Title: "Boundary Change", Status: model.ChangeStatusApproved,
		ExecutionKind: model.ChangeExecutionKindManagedSQL, RequesterUserID: actor.ID, Version: 2, CreatedAt: now, UpdatedAt: now,
		ScheduledExecution: &model.ChangeScheduledExecutionSummary{Status: model.ChangeScheduleStatusArmed, ScheduledExecuteAt: &schedAt, ScheduledByUserID: &actor.ID},
	}, nil
}
func (*stubSQLExecBoundaryAPI) CancelScheduledExecution(_ context.Context, actor service.AuthenticatedUser, changeID uint64, _ model.ChangeSQLExecutionScheduleCancelRequest) (model.ChangeRequest, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.ChangeRequest{
		ID: changeID, ChangeKey: "CHG-000001", Title: "Boundary Change", Status: model.ChangeStatusApproved,
		ExecutionKind: model.ChangeExecutionKindManagedSQL, RequesterUserID: actor.ID, Version: 3, CreatedAt: now, UpdatedAt: now,
		ScheduledExecution: &model.ChangeScheduledExecutionSummary{Status: model.ChangeScheduleStatusCancelled},
	}, nil
}
func (*stubSQLExecBoundaryAPI) ReconcileExecution(_ context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionReconcileRequest) (model.ChangeSQLExecution, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	note := req.Note
	recBy := actor.ID
	return model.ChangeSQLExecution{
		ID: 1, ExecutionKey: "SQE-2026-000001", ChangeRequestID: changeID, PlanID: 1, PrecheckID: 1,
		TargetResourceID: 22, CanonicalDBKey: "appdb", Status: req.FinalOutcome,
		ExecCredentialID: 1, ExecCredentialPolicyVersion: 1, Engine: model.DBExecEngineMySQL, ExecutionMode: model.SQLExecModeDMLSingleTX,
		InitiatedByUserID: 7, ControlSignal: model.SQLExecSignalNone, ReconciledByUserID: &recBy, ReconciledAt: &now, ReconciliationNote: &note,
		Version: 2, CreatedAt: now, UpdatedAt: now, Steps: []model.ChangeSQLExecutionStep{},
	}, nil
}
func (*stubSQLExecBoundaryAPI) ControlExecution(_ context.Context, _ service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionControlRequest) (model.ChangeSQLExecution, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.ChangeSQLExecution{
		ID: 1, ExecutionKey: "SQE-2026-000001", ChangeRequestID: changeID, PlanID: 1, PrecheckID: 1,
		TargetResourceID: 22, CanonicalDBKey: "appdb", Status: model.SQLExecStatusPaused,
		ExecCredentialID: 1, ExecCredentialPolicyVersion: 1, Engine: model.DBExecEngineMySQL, ExecutionMode: model.SQLExecModeDMLBatched,
		InitiatedByUserID: 7, ControlSignal: req.Action, SignalSeq: 1, Version: 2, CreatedAt: now, UpdatedAt: now, Steps: []model.ChangeSQLExecutionStep{},
	}, nil
}
func (*stubSQLExecBoundaryAPI) RollbackExecution(_ context.Context, _ service.AuthenticatedUser, changeID uint64, _ model.ChangeSQLExecutionRollbackRequest) (model.ChangeSQLExecutionRollbackResponse, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.ChangeSQLExecutionRollbackResponse{
		Execution: model.ChangeSQLExecution{
			ID: 1, ExecutionKey: "SQE-2026-000001", ChangeRequestID: changeID, PlanID: 1, PrecheckID: 1,
			TargetResourceID: 22, CanonicalDBKey: "appdb", Status: model.SQLExecStatusRolledBack,
			ExecCredentialID: 1, ExecCredentialPolicyVersion: 1, Engine: model.DBExecEnginePostgreSQL, ExecutionMode: model.SQLExecModeDMLBatched,
			InitiatedByUserID: 7, ControlSignal: model.SQLExecSignalNone, Version: 2, CreatedAt: now, UpdatedAt: now, Steps: []model.ChangeSQLExecutionStep{},
		},
		Rollback: model.SQLExecRollbackTelemetry{RestoredRows: 10, SkippedDriftedRows: 1, FailedRows: 0, RollbackTable: "rb_sqlexec_000001", RolledBackAtUTC: now.Format(time.RFC3339Nano)},
	}, nil
}
func (*stubSQLExecBoundaryAPI) ApproveCutover(_ context.Context, _ service.AuthenticatedUser, changeID uint64, _ model.ChangeSQLExecutionCutoverRequest) (model.ChangeSQLExecution, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.ChangeSQLExecution{
		ID: 1, ExecutionKey: "SQE-2026-000001", ChangeRequestID: changeID, PlanID: 1, PrecheckID: 1,
		TargetResourceID: 22, CanonicalDBKey: "appdb", Status: model.SQLExecStatusAwaitingCutover,
		ExecCredentialID: 1, ExecCredentialPolicyVersion: 1, Engine: model.DBExecEngineMySQL, ExecutionMode: model.SQLExecModeMySQLGhost,
		InitiatedByUserID: 7, ControlSignal: model.SQLExecSignalApproveCutover, SignalSeq: 1, Version: 2, CreatedAt: now, UpdatedAt: now, Steps: []model.ChangeSQLExecutionStep{},
	}, nil
}
func (*stubSQLExecBoundaryAPI) RequestFlashbackPlan(_ context.Context, _ service.AuthenticatedUser, _ uint64) (model.ChangeSQLExecutionFlashbackPlanResponse, error) {
	return model.ChangeSQLExecutionFlashbackPlanResponse{ExecutionID: 1, ExecutionKey: "SQE-2026-000001", Status: "queued"}, nil
}

type stubDBDDLRunnerBoundaryAPI struct{}

func (*stubDBDDLRunnerBoundaryAPI) ListRunners(context.Context, service.AuthenticatedUser) (model.DBDDLRunnerListResponse, error) {
	return model.DBDDLRunnerListResponse{Items: []model.DBDDLRunner{}}, nil
}
func (*stubDBDDLRunnerBoundaryAPI) CreateRunner(_ context.Context, actor service.AuthenticatedUser, req model.DBDDLRunnerCreateRequest) (model.DBDDLRunnerIssueResponse, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.DBDDLRunnerIssueResponse{
		Runner: model.DBDDLRunner{ID: 1, Name: req.Name, RunnerKey: "DDLRUN-000001", AllowedResourceIDs: req.AllowedResourceIDs, AllowedModes: req.AllowedModes, Status: model.DDLRunnerStatusActive, Version: 1, CreatedByUserID: actor.ID, CreatedAt: now, UpdatedAt: now},
		Token:  "chdr_" + strings.Repeat("a", 64),
	}, nil
}
func (*stubDBDDLRunnerBoundaryAPI) UpdateRunner(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DBDDLRunnerUpdateRequest) (model.DBDDLRunner, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	u := actor.ID
	return model.DBDDLRunner{ID: id, Name: "boundary-ghost-runner", RunnerKey: "DDLRUN-000001", AllowedResourceIDs: []uint64{22}, AllowedModes: []string{model.DDLRunnerModeMySQLGhost}, Status: model.DDLRunnerStatusDraining, Version: 2, CreatedByUserID: 1, UpdatedByUserID: &u, CreatedAt: now, UpdatedAt: now}, nil
}
func (*stubDBDDLRunnerBoundaryAPI) RotateToken(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.DBDDLRunnerRotateTokenRequest) (model.DBDDLRunnerIssueResponse, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	exp := now.Add(15 * time.Minute)
	return model.DBDDLRunnerIssueResponse{
		Runner:                 model.DBDDLRunner{ID: id, Name: "boundary-ghost-runner", RunnerKey: "DDLRUN-000001", AllowedResourceIDs: []uint64{22}, AllowedModes: []string{model.DDLRunnerModeMySQLGhost}, Status: model.DDLRunnerStatusActive, Version: 2, CreatedByUserID: 1, CreatedAt: now, UpdatedAt: now},
		Token:                  "chdr_" + strings.Repeat("b", 64),
		PreviousTokenExpiresAt: &exp,
	}, nil
}
func (*stubDBDDLRunnerBoundaryAPI) DeleteRunner(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*stubDBDDLRunnerBoundaryAPI) AuthenticateRunner(context.Context, string, string) (model.DBDDLRunner, error) {
	return model.DBDDLRunner{}, service.ErrDDLRunnerUnauthorized
}
func (*stubDBDDLRunnerBoundaryAPI) RecordHeartbeat(_ context.Context, r model.DBDDLRunner, _ model.DDLRunnerHeartbeatRequest) (model.DDLRunnerHeartbeatResponse, error) {
	return model.DDLRunnerHeartbeatResponse{RunnerID: r.ID, RunnerKey: r.RunnerKey, Status: r.Status, LastHeartbeatAt: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)}, nil
}
func (*stubDBDDLRunnerBoundaryAPI) ClaimJob(context.Context, model.DBDDLRunner) (model.DDLRunnerClaimedJob, error) {
	return model.DDLRunnerClaimedJob{Claimed: false}, nil
}
func (*stubDBDDLRunnerBoundaryAPI) RenewLease(context.Context, model.DBDDLRunner, uint64, model.DDLRunnerLeaseRequest) (model.DDLRunnerLeaseResponse, error) {
	return model.DDLRunnerLeaseResponse{Renewed: true, LeaseExpiresAt: time.Date(2026, 12, 14, 0, 1, 30, 0, time.UTC), ControlSignal: model.SQLExecSignalNone}, nil
}
func (*stubDBDDLRunnerBoundaryAPI) CompleteJob(_ context.Context, _ model.DBDDLRunner, execID uint64, req model.DDLRunnerCompleteRequest) (model.DDLRunnerCompleteResponse, error) {
	return model.DDLRunnerCompleteResponse{ExecutionID: execID, Status: req.Outcome}, nil
}

type stubSchemaDiffBoundaryAPI struct{}

func (*stubSchemaDiffBoundaryAPI) Compare(_ context.Context, _ service.AuthenticatedUser, req model.SchemaDiffRequest) (model.SchemaDiffResponse, error) {
	return model.SchemaDiffResponse{
		ContractVersion: "v1",
		EngineFamily:    "mysql",
		Source:          model.SchemaDiffEndpointSummary{TargetResourceID: req.SourceTargetID, Engine: "mysql", Database: req.SourceDatabase},
		Target:          model.SchemaDiffEndpointSummary{TargetResourceID: req.TargetTargetID, Engine: "mysql", Database: req.TargetDatabase},
		DiffSHA256:      strings.Repeat("a", 64),
	}, nil
}

func (*stubSchemaDiffBoundaryAPI) CreateManagedChange(_ context.Context, actor service.AuthenticatedUser, req model.SchemaDiffCreateChangeRequest) (model.SchemaDiffCreateChangeResponse, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	resID := req.TargetTargetID
	return model.SchemaDiffCreateChangeResponse{
		Change: model.ChangeRequest{
			ID: 1, ChangeKey: "CHG-000001", Title: "Schema sync", ChangeType: model.ChangeTypeDatabaseDDL,
			ExecutionKind: model.ChangeExecutionKindManagedSQL, RiskLevel: model.ChangeRiskLow, Status: model.ChangeStatusDraft,
			ResourceID: &resID, RequesterUserID: actor.ID, Version: 1, CreatedAt: now, UpdatedAt: now,
		},
		Precheck:               model.ChangeSQLPrecheck{ID: 1, ChangeRequestID: 1, Engine: "mysql", SQLText: "ALTER TABLE orders ADD COLUMN note VARCHAR(64) NULL", SQLSHA256: strings.Repeat("b", 64), StatementCount: 1, RiskLevel: "low", LiveCheckStatus: model.LiveCheckStatusNotRequested, CreatedByUserID: actor.ID, CreatedAt: now},
		SuggestedExecutionMode: model.SQLExecModeMySQLInplace,
		DiffSHA256:             req.ExpectedDiffSHA256,
	}, nil
}

type stubDisclosureDiscoveryBoundaryAPI struct{}

func (*stubDisclosureDiscoveryBoundaryAPI) Discover(_ context.Context, _ service.AuthenticatedUser, req model.DisclosureDiscoveryRequest) (model.DisclosureDiscoveryResponse, error) {
	return model.DisclosureDiscoveryResponse{
		RuleVersion: "v1", TargetResourceID: req.TargetResourceID, Engine: "mysql",
		DatabaseName: req.DatabaseName, SchemaName: req.SchemaName,
		ScanSHA256: strings.Repeat("a", 64), Items: []model.DisclosureDiscoveryItem{},
	}, nil
}

func (*stubDisclosureDiscoveryBoundaryAPI) ApplySuggestions(_ context.Context, _ service.AuthenticatedUser, _ model.DisclosureDiscoveryApplyRequest) (model.DisclosureDiscoveryApplyResponse, error) {
	return model.DisclosureDiscoveryApplyResponse{UpdatedToMaskedCount: 1, TotalTightenedCount: 1}, nil
}

type stubGitOpsSQLBoundaryAPI struct{}

func (*stubGitOpsSQLBoundaryAPI) ListIntegrations(context.Context, service.AuthenticatedUser) (model.GitOpsSQLIntegrationListResponse, error) {
	return model.GitOpsSQLIntegrationListResponse{Items: []model.GitOpsSQLIntegration{}}, nil
}
func (*stubGitOpsSQLBoundaryAPI) CreateIntegration(_ context.Context, actor service.AuthenticatedUser, req model.GitOpsSQLIntegrationCreateRequest) (model.GitOpsSQLIntegrationIssueResponse, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.GitOpsSQLIntegrationIssueResponse{
		Integration: model.GitOpsSQLIntegration{
			ID: 1, Name: req.Name, IntegrationKey: "chgo_boundary", WebhookPath: "/api/v1/gitops-sql-webhooks/chgo_boundary",
			Provider: req.Provider, RepoFullName: req.RepoFullName, SQLPathPrefix: "migrations/", DefaultTeamID: req.DefaultTeamID,
			SecretKeyID: "k1", Enabled: true, Version: 1, CreatedByUserID: actor.ID, RotatedAt: now, CreatedAt: now, UpdatedAt: now,
		},
		WebhookSecret: "chgo_sec_" + strings.Repeat("a", 32),
	}, nil
}
func (*stubGitOpsSQLBoundaryAPI) UpdateIntegration(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.GitOpsSQLIntegrationUpdateRequest) (model.GitOpsSQLIntegration, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.GitOpsSQLIntegration{
		ID: id, Name: "Boundary GitOps Updated", IntegrationKey: "chgo_boundary", WebhookPath: "/api/v1/gitops-sql-webhooks/chgo_boundary",
		Provider: model.GitOpsSQLProviderGitHubActions, RepoFullName: "acme/orders", SQLPathPrefix: "migrations/", DefaultTeamID: 1,
		SecretKeyID: "k1", Enabled: true, Version: 2, CreatedByUserID: 1, RotatedAt: now, CreatedAt: now, UpdatedAt: now,
	}, nil
}
func (*stubGitOpsSQLBoundaryAPI) RotateSecret(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.GitOpsSQLRotateSecretRequest) (model.GitOpsSQLIntegrationIssueResponse, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.GitOpsSQLIntegrationIssueResponse{
		Integration: model.GitOpsSQLIntegration{
			ID: id, Name: "Boundary GitOps", IntegrationKey: "chgo_boundary", WebhookPath: "/api/v1/gitops-sql-webhooks/chgo_boundary",
			Provider: model.GitOpsSQLProviderGitHubActions, RepoFullName: "acme/orders", SQLPathPrefix: "migrations/", DefaultTeamID: 1,
			SecretKeyID: "k1", Enabled: true, Version: 2, CreatedByUserID: 1, RotatedAt: now, CreatedAt: now, UpdatedAt: now,
		},
		WebhookSecret: "chgo_sec_" + strings.Repeat("b", 32),
	}, nil
}
func (*stubGitOpsSQLBoundaryAPI) DeleteIntegration(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*stubGitOpsSQLBoundaryAPI) RewrapAll(context.Context, service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{PrimaryKeyID: "k1", TotalCount: 1, RewrappedCount: 1}, nil
}
func (*stubGitOpsSQLBoundaryAPI) ProcessWebhook(context.Context, string, string, service.GitOpsSQLWebhookHeaders, []byte) (model.GitOpsSQLWebhookReceiptResponse, error) {
	return model.GitOpsSQLWebhookReceiptResponse{RevisionID: 1, RevisionKey: "GSR-000001", SQLSHA256: strings.Repeat("a", 64), StatusWritebackState: model.GitOpsStatusWritebackSkipped}, nil
}
func (*stubGitOpsSQLBoundaryAPI) ListRevisions(context.Context, service.AuthenticatedUser, string, uint64, int) (model.GitOpsSQLRevisionListResponse, error) {
	return model.GitOpsSQLRevisionListResponse{Items: []model.GitOpsSQLRevision{}}, nil
}
func (*stubGitOpsSQLBoundaryAPI) GetRevision(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.GitOpsSQLRevision, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.GitOpsSQLRevision{
		ID: id, RevisionKey: "GSR-000001", IntegrationID: 1, OwningTeamID: 1, Status: model.GitOpsSQLRevisionPendingAdoption,
		GitRepo: "acme/orders", GitBranch: "main", GitCommitSHA: strings.Repeat("a", 40), GitFilePath: "migrations/001.sql",
		SQLDialect: "mysql", SQLSHA256: strings.Repeat("b", 64), StatusWritebackState: model.GitOpsStatusWritebackSkipped,
		Version: 1, CreatedAt: now, UpdatedAt: now,
	}, nil
}
func (*stubGitOpsSQLBoundaryAPI) RejectRevision(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.GitOpsSQLRevision, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.GitOpsSQLRevision{
		ID: id, RevisionKey: "GSR-000001", IntegrationID: 1, OwningTeamID: 1, Status: model.GitOpsSQLRevisionRejected,
		GitRepo: "acme/orders", GitBranch: "main", GitCommitSHA: strings.Repeat("a", 40), GitFilePath: "migrations/001.sql",
		SQLDialect: "mysql", SQLSHA256: strings.Repeat("b", 64), StatusWritebackState: model.GitOpsStatusWritebackSkipped,
		Version: 2, CreatedAt: now, UpdatedAt: now,
	}, nil
}
func (*stubGitOpsSQLBoundaryAPI) AdoptRevision(_ context.Context, actor service.AuthenticatedUser, id uint64, req model.GitOpsSQLAdoptRequest) (model.SQLRolloutRun, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	revID := id
	return model.SQLRolloutRun{
		ID: 1, RunKey: "ROL-000001", PipelineID: 1, OwningTeamID: 1, Title: "Adopted", ChangeType: req.ChangeType,
		RiskLevel: model.ChangeRiskMedium, SQLSHA256: strings.Repeat("b", 64), SourceKind: model.SQLRolloutSourceGitOpsPR,
		GitOpsRevisionID: &revID, Status: model.SQLRolloutStatusDraft, CurrentStageOrdinal: 1, StageCount: 1,
		CreatedByUserID: actor.ID, Version: 1, CreatedAt: now, UpdatedAt: now, Stages: []model.SQLRolloutStageView{},
	}, nil
}

type stubSQLRolloutBoundaryAPI struct{}

func (*stubSQLRolloutBoundaryAPI) ListPipelines(context.Context, service.AuthenticatedUser, uint64) (model.SQLRolloutPipelineListResponse, error) {
	return model.SQLRolloutPipelineListResponse{Items: []model.SQLRolloutPipeline{}}, nil
}
func (*stubSQLRolloutBoundaryAPI) GetPipeline(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.SQLRolloutPipeline, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.SQLRolloutPipeline{ID: id, Name: "Boundary Pipe", OwningTeamID: 1, Enabled: true, Version: 1, CreatedByUserID: 7, CreatedAt: now, UpdatedAt: now, Stages: []model.SQLRolloutPipelineStage{}}, nil
}
func (*stubSQLRolloutBoundaryAPI) CreatePipeline(_ context.Context, actor service.AuthenticatedUser, req model.SQLRolloutPipelineCreateRequest) (model.SQLRolloutPipeline, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.SQLRolloutPipeline{ID: 1, Name: req.Name, OwningTeamID: req.OwningTeamID, Enabled: true, Version: 1, CreatedByUserID: actor.ID, CreatedAt: now, UpdatedAt: now, Stages: req.Stages}, nil
}
func (*stubSQLRolloutBoundaryAPI) UpdatePipeline(_ context.Context, actor service.AuthenticatedUser, id uint64, req model.SQLRolloutPipelineUpdateRequest) (model.SQLRolloutPipeline, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	u := actor.ID
	return model.SQLRolloutPipeline{ID: id, Name: req.Name, OwningTeamID: 1, Enabled: req.Enabled, Version: req.ExpectedVersion + 1, CreatedByUserID: 7, UpdatedByUserID: &u, CreatedAt: now, UpdatedAt: now, Stages: req.Stages}, nil
}
func (*stubSQLRolloutBoundaryAPI) DeletePipeline(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*stubSQLRolloutBoundaryAPI) ListRuns(context.Context, service.AuthenticatedUser, string, uint64, int) (model.SQLRolloutRunListResponse, error) {
	return model.SQLRolloutRunListResponse{Items: []model.SQLRolloutRun{}}, nil
}
func (*stubSQLRolloutBoundaryAPI) GetRun(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.SQLRolloutRun, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.SQLRolloutRun{ID: id, RunKey: "ROL-000001", PipelineID: 1, OwningTeamID: 1, Title: "Boundary Rollout", ChangeType: "database_ddl", RiskLevel: model.ChangeRiskMedium, SQLSHA256: strings.Repeat("a", 64), SourceKind: model.SQLRolloutSourceManual, Status: model.SQLRolloutStatusDraft, CurrentStageOrdinal: 1, StageCount: 1, CreatedByUserID: 7, Version: 1, CreatedAt: now, UpdatedAt: now, Stages: []model.SQLRolloutStageView{}}, nil
}
func (*stubSQLRolloutBoundaryAPI) CreateRun(_ context.Context, actor service.AuthenticatedUser, req model.SQLRolloutCreateRequest) (model.SQLRolloutRun, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.SQLRolloutRun{ID: 1, RunKey: "ROL-000001", PipelineID: req.PipelineID, OwningTeamID: 1, Title: req.Title, ChangeType: req.ChangeType, RiskLevel: model.ChangeRiskMedium, SQLSHA256: strings.Repeat("a", 64), SourceKind: model.SQLRolloutSourceManual, Status: model.SQLRolloutStatusDraft, CurrentStageOrdinal: 1, StageCount: 1, CreatedByUserID: actor.ID, Version: 1, CreatedAt: now, UpdatedAt: now, Stages: []model.SQLRolloutStageView{}}, nil
}
func (s *stubSQLRolloutBoundaryAPI) CompileStage(ctx context.Context, actor service.AuthenticatedUser, runID uint64, _ uint32, _ model.SQLRolloutStageCompileRequest) (model.SQLRolloutRun, error) {
	return s.GetRun(ctx, actor, runID)
}
func (s *stubSQLRolloutBoundaryAPI) SubmitStage(ctx context.Context, actor service.AuthenticatedUser, runID uint64, _ uint32) (model.SQLRolloutRun, error) {
	return s.GetRun(ctx, actor, runID)
}
func (s *stubSQLRolloutBoundaryAPI) ApproveStage(ctx context.Context, actor service.AuthenticatedUser, runID uint64, _ uint32, _ model.SQLRolloutStageApproveRequest) (model.SQLRolloutRun, error) {
	return s.GetRun(ctx, actor, runID)
}
func (s *stubSQLRolloutBoundaryAPI) ExecuteStage(ctx context.Context, actor service.AuthenticatedUser, runID uint64, stageOrdinal uint32, _ model.SQLRolloutStageExecuteRequest) (model.SQLRolloutStageExecuteResponse, error) {
	run, _ := s.GetRun(ctx, actor, runID)
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.SQLRolloutStageExecuteResponse{
		RolloutRun: run, StageOrdinal: stageOrdinal, TargetOrdinal: 1, ChangeRequestID: 1,
		Execution: model.ChangeSQLExecution{ID: 1, ExecutionKey: "SQE-2026-000001", ChangeRequestID: 1, PlanID: 1, TargetResourceID: 22, CanonicalDBKey: "appdb", Status: model.SQLExecStatusQueued, ExecCredentialID: 1, ExecCredentialPolicyVersion: 1, Engine: model.DBExecEngineMySQL, ExecutionMode: model.SQLExecModeMySQLInplace, InitiatedByUserID: actor.ID, Version: 1, CreatedAt: now, UpdatedAt: now, Steps: []model.ChangeSQLExecutionStep{}},
	}, nil
}
func (s *stubSQLRolloutBoundaryAPI) PauseRun(ctx context.Context, actor service.AuthenticatedUser, runID uint64, _ model.SQLRolloutPauseRequest) (model.SQLRolloutRun, error) {
	return s.GetRun(ctx, actor, runID)
}
func (s *stubSQLRolloutBoundaryAPI) ResumeRun(ctx context.Context, actor service.AuthenticatedUser, runID uint64) (model.SQLRolloutRun, error) {
	return s.GetRun(ctx, actor, runID)
}
func (s *stubSQLRolloutBoundaryAPI) CancelRun(ctx context.Context, actor service.AuthenticatedUser, runID uint64) (model.SQLRolloutRun, error) {
	return s.GetRun(ctx, actor, runID)
}

type stubMCPGovernanceBoundaryAPI struct{}

func (*stubMCPGovernanceBoundaryAPI) CreateSQLDraft(_ context.Context, actor service.AuthenticatedUser, req model.ChangeSQLDraftCreateRequest) (model.ChangeSQLDraftCreateResponse, error) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return model.ChangeSQLDraftCreateResponse{
		Change: model.ChangeRequest{
			ID: 1, ChangeKey: "CHG-2026-000001", Title: req.Title, ChangeType: req.ChangeType,
			RiskLevel: model.ChangeRiskMedium, Status: model.ChangeStatusDraft,
			ExecutionKind: model.ChangeExecutionKindManagedSQL, RequesterUserID: actor.ID,
			Version: 1, CreatedAt: now, UpdatedAt: now,
		},
		Precheck: model.ChangeSQLPrecheck{
			ID: 1, ChangeRequestID: 1, Engine: req.Engine, DatabaseName: req.DatabaseName,
			SQLText: req.SQL, SQLSHA256: strings.Repeat("a", 64), StatementCount: 1,
			RiskLevel: model.ChangeRiskMedium, LiveCheckStatus: model.LiveCheckStatusNotRequested,
			Findings: []model.SQLPrecheckFinding{}, CreatedByUserID: actor.ID, CreatedAt: now,
		},
		ReviewPath: "/changes/1",
	}, nil
}

func (*stubMCPGovernanceBoundaryAPI) ExplainDisclosure(_ context.Context, _ service.AuthenticatedUser, targetResourceID uint64, databaseName, schemaName, tableName string) (model.DisclosureExplainResponse, error) {
	return model.DisclosureExplainResponse{
		TargetResourceID: targetResourceID, Engine: "mysql", DatabaseName: databaseName,
		SchemaName: schemaName, TableName: tableName,
		VisibilityScope: model.DisclosureExplainVisibilityShareableOnly,
		DefaultPolicy:   model.DisclosureExplainDefaultPolicyBlocked,
		Columns:         []model.DisclosureExplainColumn{},
	}, nil
}

type stubDataExportBoundaryAPI struct{}

func stubBoundaryDataExportTicket(actor service.AuthenticatedUser, id uint64, status string) model.DataExportTicket {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	return model.DataExportTicket{
		ID: id, TargetResourceID: 22, TargetDisplayName: "Orders MySQL", TargetEnvironment: "staging", TargetTier: "staging",
		Engine: model.DataExportEngineMySQL, DatabaseName: "appdb",
		Statement: "SELECT id FROM users", StatementSHA256: strings.Repeat("b", 64), StatementPreview: "SELECT id FROM users",
		SpecSHA256: strings.Repeat("a", 64), Format: model.DataExportFormatCSV, MaxRows: 1000,
		MaskingMode: model.DataExportMaskingModeRedactMasked, TTLHours: 24, MaxDownloads: 1,
		Reason: "boundary test export", Status: status,
		ProjectedColumns: []string{"id"}, MaskedColumns: []string{},
		RequesterUserID: actor.ID, Version: 1, CreatedAt: now, UpdatedAt: now,
	}
}

func (*stubDataExportBoundaryAPI) Submit(_ context.Context, actor service.AuthenticatedUser, _ model.DataExportCreateRequest) (model.DataExportTicket, error) {
	return stubBoundaryDataExportTicket(actor, 1, model.DataExportStatusPendingApproval), nil
}
func (*stubDataExportBoundaryAPI) List(_ context.Context, actor service.AuthenticatedUser, q model.DataExportListQuery) (model.DataExportListResponse, error) {
	return model.DataExportListResponse{
		Items:      []model.DataExportTicket{stubBoundaryDataExportTicket(actor, 1, model.DataExportStatusPendingApproval)},
		Pagination: model.NewPageInfo(q.Page, q.PageSize, 1),
	}, nil
}
func (*stubDataExportBoundaryAPI) GetByID(_ context.Context, actor service.AuthenticatedUser, id uint64) (model.DataExportTicket, error) {
	return stubBoundaryDataExportTicket(actor, id, model.DataExportStatusPendingApproval), nil
}
func (*stubDataExportBoundaryAPI) Approve(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DataExportApproveRequest) (model.DataExportTicket, error) {
	if actor.Role != "admin" && !(actor.Role == "editor" && id == 9010) {
		return model.DataExportTicket{}, service.ErrQueryCredentialForbidden
	}
	return stubBoundaryDataExportTicket(actor, id, model.DataExportStatusApproved), nil
}
func (*stubDataExportBoundaryAPI) Reject(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DataExportDecisionRequest) (model.DataExportTicket, error) {
	if actor.Role != "admin" && !(actor.Role == "editor" && id == 9010) {
		return model.DataExportTicket{}, service.ErrQueryCredentialForbidden
	}
	return stubBoundaryDataExportTicket(actor, id, model.DataExportStatusRejected), nil
}
func (*stubDataExportBoundaryAPI) Cancel(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DataExportDecisionRequest) (model.DataExportTicket, error) {
	return stubBoundaryDataExportTicket(actor, id, model.DataExportStatusCancelled), nil
}
func (*stubDataExportBoundaryAPI) Revoke(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DataExportDecisionRequest) (model.DataExportTicket, error) {
	return stubBoundaryDataExportTicket(actor, id, model.DataExportStatusRevoked), nil
}
func (*stubDataExportBoundaryAPI) Download(_ context.Context, actor service.AuthenticatedUser, id uint64) (model.DataExportDownloadPayload, error) {
	t := stubBoundaryDataExportTicket(actor, id, model.DataExportStatusConsumed)
	t.ArtifactSHA256 = strings.Repeat("c", 64)
	return model.DataExportDownloadPayload{
		Ticket: t, Filename: "controlhub-export-1.zip", ZipBytes: []byte("PK\x05\x06\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"),
	}, nil
}

type stubPresenceBoundaryAPI struct{}

func (*stubPresenceBoundaryAPI) Heartbeat(_ context.Context, _ service.AuthenticatedUser, _ model.PresenceHeartbeatRequest) (model.PresenceHeartbeatResponse, error) {
	return model.PresenceHeartbeatResponse{
		OK:           true,
		OnlineCount:  1,
		TodayMinutes: 5,
		ServerTime:   time.Date(2026, 12, 17, 2, 15, 0, 0, time.UTC),
	}, nil
}

func (*stubPresenceBoundaryAPI) GetPresence(_ context.Context, actor service.AuthenticatedUser, rangeParam string) (model.TeamPresenceResponse, error) {
	if rangeParam == "" {
		rangeParam = model.PresenceRangeToday
	}
	return model.TeamPresenceResponse{
		Range:               rangeParam,
		OnlineWindowSeconds: model.PresenceOnlineWindowSeconds,
		OnlineCount:         1,
		OnlineUsers: []model.OnlineUserPresence{{
			UserID:        actor.ID,
			DisplayName:   "Boundary User",
			AvatarKey:     "corgi",
			Role:          actor.Role,
			OSLabel:       "macOS",
			LastSeenAt:    time.Date(2026, 12, 17, 2, 15, 0, 0, time.UTC),
			TodayMinutes:  5,
			IsCurrentUser: true,
		}},
		DurationSummary: model.PresenceDurationSummary{
			Range:           rangeParam,
			ActiveUserCount: 1,
			TotalMinutes:    5,
			Items: []model.UserDurationStat{{
				UserID:        actor.ID,
				DisplayName:   "Boundary User",
				AvatarKey:     "corgi",
				Role:          actor.Role,
				Minutes:       5,
				IsOnline:      true,
				IsCurrentUser: true,
			}},
		},
	}, nil
}

type stubAIProxyBoundaryAPI struct{}

func (*stubAIProxyBoundaryAPI) Chat(_ context.Context, req model.AIProxyChatRequest) (model.AIProxyChatResponse, error) {
	return model.AIProxyChatResponse{
		Content: "boundary ok",
		Model:   req.Model,
		Usage:   &model.AIProxyUsage{PromptTokens: 10, CompletionTokens: 5},
	}, nil
}

type stubSQLAuditRuleBoundaryAPI struct{}

func (*stubSQLAuditRuleBoundaryAPI) GetPolicy(_ context.Context, environmentID uint64) (model.SQLAuditRulePolicyResponse, error) {
	return model.SQLAuditRulePolicyResponse{
		EnvironmentID:   environmentID,
		EnvironmentName: "Global Default",
		IsGlobalDefault: environmentID == 0,
		Rules:           []model.SQLAuditRulePolicyItem{},
	}, nil
}

func (*stubSQLAuditRuleBoundaryAPI) Update(_ context.Context, _ service.AuthenticatedUser, req model.SQLAuditRulePolicyUpdateRequest) (model.SQLAuditRulePolicyResponse, error) {
	var envID uint64
	if req.EnvironmentID != nil {
		envID = *req.EnvironmentID
	}
	return model.SQLAuditRulePolicyResponse{
		EnvironmentID:   envID,
		EnvironmentName: "Global Default",
		IsGlobalDefault: envID == 0,
		Rules:           []model.SQLAuditRulePolicyItem{},
	}, nil
}

func (*stubSQLAuditRuleBoundaryAPI) Reset(_ context.Context, _ service.AuthenticatedUser, req model.SQLAuditRulePolicyResetRequest) (model.SQLAuditRulePolicyResponse, error) {
	var envID uint64
	if req.EnvironmentID != nil {
		envID = *req.EnvironmentID
	}
	return model.SQLAuditRulePolicyResponse{
		EnvironmentID:   envID,
		EnvironmentName: "Global Default",
		IsGlobalDefault: envID == 0,
		Rules:           []model.SQLAuditRulePolicyItem{},
	}, nil
}

type stubDataDictionaryBoundaryAPI struct{}

func (*stubDataDictionaryBoundaryAPI) ListNotes(_ context.Context, _ model.SchemaCatalogNoteFilter) (model.SchemaCatalogNoteListResponse, error) {
	return model.SchemaCatalogNoteListResponse{Items: []model.SchemaCatalogNote{}}, nil
}

func (*stubDataDictionaryBoundaryAPI) UpsertNote(_ context.Context, _ service.AuthenticatedUser, req model.SchemaCatalogNoteUpsertRequest) (model.SchemaCatalogNote, error) {
	tags := req.Tags
	if tags == nil {
		tags = []string{}
	}
	return model.SchemaCatalogNote{
		ID:           1,
		ResourceID:   req.ResourceID,
		Database:     req.Database,
		Schema:       req.Schema,
		Table:        req.Table,
		Column:       req.Column,
		BusinessNote: req.BusinessNote,
		Tags:         tags,
		CreatedAt:    time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC),
		UpdatedAt:    time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC),
	}, nil
}

func (*stubDataDictionaryBoundaryAPI) DeleteNote(_ context.Context, _ service.AuthenticatedUser, _ uint64) error {
	return nil
}

func (*stubDataDictionaryBoundaryAPI) ListFavorites(_ context.Context, _ service.AuthenticatedUser) (model.FavoriteTableListResponse, error) {
	return model.FavoriteTableListResponse{Items: []model.FavoriteTable{}}, nil
}

func (*stubDataDictionaryBoundaryAPI) UpsertFavorite(_ context.Context, _ service.AuthenticatedUser, req model.FavoriteTableUpsertRequest) (model.FavoriteTable, error) {
	return model.FavoriteTable{
		ResourceID:          req.ResourceID,
		ResourceDisplayName: "Boundary MySQL",
		Engine:              "mysql",
		Environment:         "Staging",
		Database:            req.Database,
		Schema:              req.Schema,
		Table:               req.Table,
		CreatedAt:           time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC),
	}, nil
}

func (*stubDataDictionaryBoundaryAPI) DeleteFavorite(_ context.Context, _ service.AuthenticatedUser, _ model.FavoriteTableDeleteKey) error {
	return nil
}

func (*stubDataDictionaryBoundaryAPI) GetERGraph(_ context.Context, _ service.AuthenticatedUser, targetID uint64, database, schema string, _ int) (model.ERGraphResponse, error) {
	return model.ERGraphResponse{
		TargetID:    targetID,
		Engine:      "mysql",
		Database:    database,
		Schema:      schema,
		Truncated:   false,
		TotalTables: 0,
		Nodes:       []model.ERGraphNode{},
		Edges:       []model.ERGraphEdge{},
	}, nil
}

type stubChangePreflightBoundaryAPI struct{}

func (*stubChangePreflightBoundaryAPI) Evaluate(_ context.Context, changeID uint64) (model.ChangePreflightResult, error) {
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	return model.ChangePreflightResult{
		ChangeRequestID: changeID, ChangeKey: "CHG-000001", ChangeSpecSHA256: strings.Repeat("a", 64),
		Verdict: model.PreflightStatusGreen, EvaluatedAt: now,
		Checks: []model.ChangePreflightCheckItem{}, AffectedOwners: []model.ChangePreflightAffectedOwner{},
	}, nil
}
func (s *stubChangePreflightBoundaryAPI) EvaluateAndPersist(ctx context.Context, _ service.AuthenticatedUser, changeID uint64) (model.ChangePreflightResult, error) {
	res, err := s.Evaluate(ctx, changeID)
	id := uint64(1)
	res.ReportID = &id
	return res, err
}
func (*stubChangePreflightBoundaryAPI) History(context.Context, uint64, int) (model.ChangePreflightHistoryResponse, error) {
	return model.ChangePreflightHistoryResponse{Items: []model.ChangePreflightResult{}}, nil
}
func (*stubChangePreflightBoundaryAPI) EvaluateRolloutStage(_ context.Context, rolloutID uint64, stageOrdinal uint32) (model.SQLRolloutStagePreflightResponse, error) {
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	return model.SQLRolloutStagePreflightResponse{
		RolloutRunID: rolloutID, StageOrdinal: stageOrdinal, Verdict: model.PreflightStatusGreen,
		EvaluatedAt: now, Targets: []model.SQLRolloutStagePreflightTargetItem{},
	}, nil
}

type stubApprovalWorkflowBoundaryAPI struct{}

func (*stubApprovalWorkflowBoundaryAPI) List(context.Context, service.AuthenticatedUser, string) (model.ApprovalWorkflowPolicyListResponse, error) {
	return model.ApprovalWorkflowPolicyListResponse{Items: []model.ApprovalWorkflowPolicy{}}, nil
}
func (*stubApprovalWorkflowBoundaryAPI) Create(_ context.Context, actor service.AuthenticatedUser, req model.ApprovalWorkflowPolicyUpsertRequest) (model.ApprovalWorkflowPolicy, error) {
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	return model.ApprovalWorkflowPolicy{
		ID: 1, Name: req.Name, TicketKind: req.TicketKind, Enabled: true, Priority: 100,
		Stages: req.Stages, Version: 1, CreatedByUserID: &actor.ID, CreatedAt: now, UpdatedAt: now,
	}, nil
}
func (*stubApprovalWorkflowBoundaryAPI) Update(_ context.Context, actor service.AuthenticatedUser, id uint64, req model.ApprovalWorkflowPolicyUpsertRequest) (model.ApprovalWorkflowPolicy, error) {
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	return model.ApprovalWorkflowPolicy{
		ID: id, Name: req.Name, TicketKind: req.TicketKind, Enabled: true, Priority: 100,
		Stages: req.Stages, Version: 2, UpdatedByUserID: &actor.ID, CreatedAt: now, UpdatedAt: now,
	}, nil
}
func (*stubApprovalWorkflowBoundaryAPI) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

type stubDBMaintenanceBoundaryAPI struct{}

func (*stubDBMaintenanceBoundaryAPI) GetMaintenanceLockStatus(_ context.Context, resourceID uint64) (model.DBClusterMaintenanceLockResponse, error) {
	return model.DBClusterMaintenanceLockResponse{
		ResourceID:        resourceID,
		ClusterLockKey:    fmt.Sprintf("instance:%d", resourceID),
		ClusterKeySource:  model.ClusterKeySourceStandaloneInstance,
		MemberResourceIDs: []uint64{resourceID},
		Locked:            false,
	}, nil
}

func (*stubDBMaintenanceBoundaryAPI) EstimateArchive(_ context.Context, _ service.AuthenticatedUser, resourceID uint64, req model.DBArchiveEstimateRequest) (model.DBArchiveEstimateResponse, error) {
	return model.DBArchiveEstimateResponse{
		ResourceID:           resourceID,
		Engine:               model.DBDiagEngineMySQL,
		DatabaseName:         req.DatabaseName,
		TableName:            req.TableName,
		PKColumn:             "id",
		PKType:               "bigint",
		ArchiveAction:        req.ArchiveAction,
		Safe:                 true,
		IndexUsed:            "idx_created_at",
		AccessType:           "range",
		EstimatedRows:        120,
		RecommendedBatchSize: 500,
		RecommendedSleepMs:   100,
		RejectionReasons:     []string{},
		Warnings:             []string{},
	}, nil
}

func (*stubDBMaintenanceBoundaryAPI) ScanGhostOrphans(_ context.Context, _ service.AuthenticatedUser, resourceID uint64, cooldownHours int) (model.DBGhostOrphanScanResponse, error) {
	return model.DBGhostOrphanScanResponse{
		ResourceID:       resourceID,
		Engine:           model.DBDiagEngineMySQL,
		ClusterLockKey:   fmt.Sprintf("instance:%d", resourceID),
		MinCooldownHours: cooldownHours,
		ScannedAt:        time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC),
		Items:            []model.DBGhostOrphanItem{},
	}, nil
}
