//go:build integration

// Package integration provides real-MySQL coverage for the operator access boundary.
package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/testsupport/operatoraccess"
	"github.com/fan/controlhub/internal/version"
)

// TestOperatorAccessBoundary proves the operator authorization matrix against
// real MySQL state, driven by the shared operatoraccess policy: anonymous
// operators get 401 on every protected operation; editors get 2xx on
// editor-readable and fresh-any-role operations and 403 on admin-gated ones;
// admins get 2xx on admin-gated operations. Conditional saved-statement
// mutations are exercised against the real service and repository so the 38R
// scope/owner policy is proven end to end.
func TestOperatorAccessBoundary(t *testing.T) {
	db := setupTestDB(t)
	resourceRepo := mysql.NewResourceRepository(db)
	profileService := service.NewProfileService(resourceRepo, resourceRepo)
	relationRepo := mysql.NewRelationRepository(db)
	dictRepo := mysql.NewDictionaryRepository(db)
	authService := service.NewAuthService(mysql.NewUserRepository(db), authzIntegrationSecret)
	qtRepo := mysql.NewQueryTargetRepository(db)
	queryAccessRepo := mysql.NewQueryAccessRequestRepository(db)
	queryAccessSvc := service.NewQueryAccessRequestService(queryAccessRepo, queryAccessRepo, wallClock{})
	machines := service.NewMachinePrincipalService(mysql.NewMachinePrincipalRepository(db)).WithPersonalQueries()
	topologySvc := service.NewTopologyService(relationRepo)
	deploymentsSvc := service.NewDeploymentService(mysql.NewDeploymentRepository(db), topologySvc, wallClock{}).
		WithInvestigationRuns(mysql.NewInvestigationRunRepository(db)).
		WithCaptureKey([]byte(authzIntegrationSecret))
	router := api.NewRouter(api.Dependencies{
		ResourceService:              service.NewResourceService(resourceRepo, relationRepo),
		ProfileService:               profileService,
		RelationService:              service.NewRelationService(relationRepo),
		TopologyService:              topologySvc,
		DeploymentService:            deploymentsSvc,
		AuditService:                 service.NewAuditService(mysql.NewAuditRepository(db)),
		MachinePrincipalService:      machines,
		MachineCredentialService:     machines,
		AuthService:                  authService,
		UserAdminService:             &boundaryUserAdminStub{},
		UserMFAService:               &boundaryUserMFAStub{},
		TeamService:                  &boundaryTeamStub{},
		SecurityPolicyService:        &boundarySecurityPolicyStub{},
		WebhookService:               &boundaryWebhookStub{},
		AlertIntegrationService:      &boundaryAlertIntegrationStub{},
		AlertIntakeService:           &boundaryAlertIntakeStub{},
		IncidentService:              &boundaryIncidentStub{},
		PostmortemDraftService:       &boundaryPostmortemDraftStub{},
		OncallService:                &boundaryOncallStub{},
		EscalationPolicyService:      &boundaryEscalationPolicyStub{},
		BlastRadiusService:           &boundaryBlastRadiusStub{},
		ProbeConfigService:           &boundaryProbeConfigStub{},
		GovernanceWindowService:      &boundaryGovernanceWindowStub{},
		ChangeRequestService:         &boundaryChangeRequestStub{},
		ChangePreflightService:       &boundaryChangePreflightStub{},
		ApprovalWorkflowService:      &boundaryApprovalWorkflowStub{},
		RunbookTargetService:         &boundaryRunbookTargetStub{},
		RunbookService:               &boundaryRunbookStub{},
		RunbookExecutionService:      &boundaryRunbookExecutionStub{},
		DiscoveryRunService:          &boundaryDiscoveryRunStub{},
		SREMetricsService:            &boundarySREMetricsStub{},
		ServiceSLOService:            &boundaryServiceSLOStub{},
		IMCallbackService:            &boundaryIMCallbackStub{},
		CIIntegrationService:         &boundaryCIIntegrationStub{},
		KMSSecurityService:           &boundaryKMSSecurityStub{},
		ComplianceService:            &boundaryComplianceStub{},
		ScheduledJobService:          &boundaryScheduledJobStub{},
		ExpiryRadarService:           &boundaryExpiryRadarStub{},
		DBHealthDigestService:        &boundaryDBHealthDigestStub{},
		StatusPageService:            &boundaryStatusPageStub{},
		SQLPrecheckService:           &boundarySQLPrecheckStub{},
		SQLAuditRuleService:          &boundarySQLAuditRuleStub{},
		DataDictionaryService:        &boundaryDataDictionaryStub{},
		TeamSQLSnippetService:        &boundaryTeamSnippetStub{},
		DBDiagnosticsService:         &boundaryDBDiagnosticsStub{},
		DBMaintenanceService:         &boundaryDBMaintenanceStub{},
		IncidentForensicsService:     &boundaryIncidentForensicsStub{},
		DBExecCredentialService:      &boundaryDBExecCredentialStub{},
		DBDDLRunnerService:           &boundaryDBDDLRunnerStub{},
		SQLExecPlanService:           &boundarySQLExecPlanStub{},
		SQLExecService:               &boundarySQLExecStub{},
		SchemaDiffService:            &boundarySchemaDiffStub{},
		DisclosureDiscoveryService:   &boundaryDisclosureDiscoveryStub{},
		GitOpsSQLService:             &boundaryGitOpsSQLStub{},
		SQLRolloutService:            &boundarySQLRolloutStub{},
		MCPGovernanceService:         &boundaryMCPGovernanceStub{},
		DataExportService:            &boundaryDataExportStub{},
		PresenceService:              &boundaryPresenceStub{},
		AIProxyService:               &boundaryAIProxyStub{},
		QueryCredentialSecretService: &boundaryQueryCredentialSecretStub{},
		WorkbookEngineConfigService:  &boundaryWorkbookEngineConfigStub{},
		OnboardingSummaryService:     &boundaryOnboardingSummaryStub{},
		EnvironmentService:           service.NewEnvironmentService(dictRepo),
		OwnerService:                 service.NewOwnerService(dictRepo),
		RoleService:                  service.NewRoleService(dictRepo),
		ResourceTypeService:          service.NewResourceTypeService(dictRepo),
		RelationTypeService:          service.NewRelationTypeService(dictRepo),
		LifecycleStatusService:       service.NewLifecycleStatusService(dictRepo),
		HealthStatusService:          service.NewHealthStatusService(dictRepo),
		ResourceSubtypeService:       service.NewResourceSubtypeService(),
		QueryTargetService:           service.NewQueryTargetService(qtRepo),
		QueryExecutionService:        &boundaryExecStub{},
		PersonalTableSchemaService:   &boundaryExecStub{},
		QueryExplainService:          &boundaryExplainStub{},
		QuerySchemaService:           &boundarySchemaStub{},
		QueryCredentialService:       &authzCredStub{},
		QueryDisclosureService:       &boundaryDisclosureStub{},
		QuerySavedStatementService: service.NewQuerySavedStatementService(
			mysql.NewQuerySavedStatementRepository(db),
			mysql.NewQuerySavedStatementRepository(db),
			qtRepo,
			service.NewQueryGuard(service.QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}),
		),
		QueryAccessRequestService: queryAccessSvc,
		QueryExecutionAuth: api.QueryExecutionAuthConfig{
			Clock: time.Now,
		},
	})

	// Self-contained fixture target (complete mysql profile) so the boundary
	// does not depend on fuzz-mutable seed profiles.
	targetID := createBoundaryQueryTarget(t, resourceRepo)
	stagingDBID, stagingServiceID := createBoundaryInvestigationResources(t, resourceRepo)

	// The boundary provisions its own admin/editor actors: the 0002 seed
	// users are disabled by the seed-credential remediation migration and
	// must not be assumed active by any test.
	adminID := insertAuthzTestUser(t, db, "authz-boundary-admin@example.com", "admin")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, adminID) })
	adminToken := mustLogin(t, router, "authz-boundary-admin@example.com", "secret123")
	editorID := insertAuthzTestUser(t, db, "authz-boundary-editor@example.com", "editor")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, editorID) })
	editorToken := mustLogin(t, router, "authz-boundary-editor@example.com", "secret123")
	// A second editor provides the personal non-owner actor for 38R cases.
	editor2ID := insertAuthzTestUser(t, db, "authz-boundary-editor2@example.com", "editor")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, editor2ID) })
	editor2Token := mustLogin(t, router, "authz-boundary-editor2@example.com", "secret123")

	invSaveBody, editorRunID, adminRunID, sharedRunID := seedBoundaryInvestigations(t, deploymentsSvc, stagingServiceID, editorID, adminID)

	// The sample personal-revoke, investigation, and access-request paths must
	// name real resources and rows owned by the appropriate actor.
	seedPendingAccessReq := func(requesterID uint64, role string) uint64 {
		created, err := queryAccessSvc.Submit(context.Background(), service.AuthenticatedUser{ID: requesterID, Role: role}, model.QueryAccessRequestCreateInput{
			Kind:                     model.QueryAccessRequestKindTargetAccess,
			TargetResourceID:         targetID,
			Reason:                   "boundary access request",
			RequestedDurationMinutes: 60,
		})
		if err != nil {
			t.Fatalf("seed pending access request: %v", err)
		}
		return created.ID
	}
	pathForActor := func(op operatoraccess.Operation, userID uint64) string {
		switch op.Path {
		case "/query-access-requests/{id}":
			role := "editor"
			if userID == adminID {
				role = "admin"
			}
			return fmt.Sprintf("/query-access-requests/%d", seedPendingAccessReq(userID, role))
		case "/query-access-requests/{id}/cancel":
			role := "editor"
			if userID == adminID {
				role = "admin"
			}
			return fmt.Sprintf("/query-access-requests/%d/cancel", seedPendingAccessReq(userID, role))
		case "/query-access-requests/{id}/approve":
			return fmt.Sprintf("/query-access-requests/%d/approve", seedPendingAccessReq(editorID, "editor"))
		case "/query-access-requests/{id}/reject":
			return fmt.Sprintf("/query-access-requests/%d/reject", seedPendingAccessReq(editorID, "editor"))
		case "/query-access-requests/{id}/revoke":
			id := seedPendingAccessReq(editorID, "editor")
			if _, err := queryAccessSvc.Approve(context.Background(), service.AuthenticatedUser{ID: adminID, Role: "admin"}, id, model.QueryAccessRequestApproveInput{}); err != nil {
				t.Fatalf("seed active access grant: %v", err)
			}
			return fmt.Sprintf("/query-access-requests/%d/revoke", id)
		case "/me/machine-credentials/{credentialId}/revoke":
			issued, err := machines.CreateOwn(t.Context(), service.AuthenticatedUser{ID: userID}, model.PersonalMachinePrincipalCreateRequest{Name: "boundary revoke"})
			if err != nil {
				t.Fatal(err)
			}
			return fmt.Sprintf("/me/machine-credentials/%d/revoke", issued.Credential.ID)
		case "/resources/{id}/deployment-investigation":
			return fmt.Sprintf("/resources/%d/deployment-investigation", stagingDBID)
		case "/resources/{id}/service-investigation":
			return fmt.Sprintf("/resources/%d/service-investigation", stagingServiceID)
		case "/resources/{id}/investigations":
			return fmt.Sprintf("/resources/%d/investigations", stagingServiceID)
		case "/me/investigations/{runId}":
			if userID == adminID {
				return fmt.Sprintf("/me/investigations/%d", adminRunID)
			}
			return fmt.Sprintf("/me/investigations/%d", editorRunID)
		case "/me/investigations/{runId}/rerun":
			if userID == adminID {
				return fmt.Sprintf("/me/investigations/%d/rerun", adminRunID)
			}
			return fmt.Sprintf("/me/investigations/%d/rerun", editorRunID)
		case "/investigations/{runId}":
			return fmt.Sprintf("/investigations/%d", sharedRunID)
		case "/investigations/{runId}/rerun":
			return fmt.Sprintf("/investigations/%d/rerun", sharedRunID)
		default:
			return boundaryRequestPath(op, targetID)
		}
	}
	bodyForOp := func(op operatoraccess.Operation) string {
		if op.Method == http.MethodPost && op.Path == "/resources/{id}/investigations" {
			return invSaveBody
		}
		if op.Method == http.MethodPost && (op.Path == "/me/investigations/{runId}/rerun" || op.Path == "/investigations/{runId}/rerun") {
			return `{"conclusion":"boundary rerun"}`
		}
		if op.Method == http.MethodPost && op.Path == "/query-access-requests" {
			return fmt.Sprintf(`{"kind":"target_access","targetResourceId":%d,"reason":"boundary test","requestedDurationMinutes":60}`, targetID)
		}
		if op.Method == http.MethodPost && op.Path == "/query-access-requests/{id}/reject" {
			return `{"decisionNote":"boundary rejection"}`
		}
		if op.Method == http.MethodPost && op.Path == "/data-exports" {
			return fmt.Sprintf(`{"targetResourceId":%d,"databaseName":"orders","statement":"SELECT id FROM users","format":"csv","reason":"boundary export request"}`, targetID)
		}
		if op.Method == http.MethodPost && op.Path == "/data-exports/{id}/approve" {
			return fmt.Sprintf(`{"expectedSpecSha256":"%s","note":"approved"}`, strings.Repeat("a", 64))
		}
		return boundaryBody(op)
	}

	// Anonymous: every protected operation rejects with 401.
	for _, op := range operatoraccess.All() {
		op := op
		t.Run("anonymous "+op.Method+" "+op.Path, func(t *testing.T) {
			got, body := doBoundaryRequest(t, router, op.Method, boundaryRequestPath(op, targetID), bodyForOp(op), "")
			if got != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401; body=%s", got, body)
			}
		})
	}

	// Editor: 2xx on editor-readable and fresh-any-role operations, 403 on
	// admin-gated operations. Conditional saved-statement mutations are
	// handled by the dedicated 38R subtest below.
	for _, op := range operatoraccess.All() {
		if op.Class == operatoraccess.ConditionalSavedStatementMutation {
			continue
		}
		op := op
		t.Run("editor "+op.Method+" "+op.Path, func(t *testing.T) {
			got, body := doBoundaryRequest(t, router, op.Method, pathForActor(op, editorID), bodyForOp(op), editorToken)
			switch op.Class {
			case operatoraccess.RouterAdmin, operatoraccess.HandlerAdmin, operatoraccess.FreshTargetApproval, operatoraccess.ConditionalApprovalDecision:
				if got != http.StatusForbidden {
					t.Fatalf("status = %d, want 403; body=%s", got, body)
				}
			default:
				if got < 200 || got >= 300 {
					t.Fatalf("status = %d, want 2xx for %s %s; body=%s", got, op.Method, op.Path, body)
				}
			}
		})
	}

	// Admin: 2xx on admin-gated operations; editor-readable stays 2xx too.
	for _, op := range operatoraccess.All() {
		if op.Class == operatoraccess.ConditionalSavedStatementMutation {
			continue
		}
		op := op
		t.Run("admin "+op.Method+" "+op.Path, func(t *testing.T) {
			got, body := doBoundaryRequest(t, router, op.Method, pathForActor(op, adminID), bodyForOp(op), adminToken)
			if op.Class == operatoraccess.FreshTargetApproval {
				if got != http.StatusForbidden {
					t.Fatalf("status = %d, want 403 without target approval; body=%s", got, body)
				}
				return
			}
			if got < 200 || got >= 300 {
				t.Fatalf("status = %d, want 2xx for %s %s; body=%s", got, op.Method, op.Path, body)
			}
		})
	}

	// 38R conditional saved-statement authorization against the real service
	// and repository: editors create personal statements; only admins create
	// shared templates; personal update/delete are owner-only (any non-owner
	// gets 404, including an admin); shared-template update/delete are
	// admin-only for non-admin actors.
	t.Run("saved-statement 38R conditional authorization", func(t *testing.T) {
		listPath := fmt.Sprintf("/query-targets/%d/saved-statements", targetID)
		personal := fmt.Sprintf(`{"name":"int-personal-%d","statement":"select 1 as v","scope":"personal"}`, time.Now().UnixNano())
		shared := fmt.Sprintf(`{"name":"int-shared-%d","statement":"select 1 as v","scope":"shared_template"}`, time.Now().UnixNano())
		update := `{"name":"int-updated","statement":"select 2 as v"}`

		personalID := boundaryCreateSavedStatement(t, router, listPath, personal, editorToken, http.StatusCreated)
		if got, _ := doBoundaryRequest(t, router, http.MethodPost, listPath, shared, editorToken); got != http.StatusForbidden {
			t.Fatalf("editor create shared_template = %d, want 403", got)
		}
		sharedID := boundaryCreateSavedStatement(t, router, listPath, shared, adminToken, http.StatusCreated)

		if got, _ := doBoundaryRequest(t, router, http.MethodPut, fmt.Sprintf("%s/%d", listPath, personalID), update, editorToken); got != http.StatusNoContent {
			t.Fatalf("editor update own personal = %d, want 204", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodPut, fmt.Sprintf("%s/%d", listPath, sharedID), update, editorToken); got != http.StatusForbidden {
			t.Fatalf("editor update shared_template = %d, want 403", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodPut, fmt.Sprintf("%s/%d", listPath, personalID), update, editor2Token); got != http.StatusNotFound {
			t.Fatalf("non-owner update personal = %d, want 404", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodPut, fmt.Sprintf("%s/%d", listPath, personalID), update, adminToken); got != http.StatusNotFound {
			t.Fatalf("admin update non-owner personal = %d, want 404 (personal is owner-only)", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodPut, fmt.Sprintf("%s/%d", listPath, sharedID), update, adminToken); got != http.StatusNoContent {
			t.Fatalf("admin update shared_template = %d, want 204", got)
		}

		if got, _ := doBoundaryRequest(t, router, http.MethodDelete, fmt.Sprintf("%s/%d", listPath, sharedID), "", editorToken); got != http.StatusForbidden {
			t.Fatalf("editor delete shared_template = %d, want 403", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodDelete, fmt.Sprintf("%s/%d", listPath, sharedID), "", adminToken); got != http.StatusNoContent {
			t.Fatalf("admin delete shared_template = %d, want 204", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodDelete, fmt.Sprintf("%s/%d", listPath, personalID), "", editorToken); got != http.StatusNoContent {
			t.Fatalf("editor delete own personal = %d, want 204", got)
		}
		// A fresh personal statement so a non-owner delete can be observed
		// (the earlier personal was already removed by its owner).
		personalID = boundaryCreateSavedStatement(t, router, listPath, personal, editorToken, http.StatusCreated)
		if got, _ := doBoundaryRequest(t, router, http.MethodDelete, fmt.Sprintf("%s/%d", listPath, personalID), "", editor2Token); got != http.StatusNotFound {
			t.Fatalf("non-owner delete personal = %d, want 404", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodDelete, fmt.Sprintf("%s/%d", listPath, personalID), "", editorToken); got != http.StatusNoContent {
			t.Fatalf("editor delete own personal = %d, want 204", got)
		}
		// Admin is also allowed to create personal statements (only the
		// shared_template scope is admin-gated); as owner, admin may update
		// and delete them like any other owner.
		adminPersonalID := boundaryCreateSavedStatement(t, router, listPath, personal, adminToken, http.StatusCreated)
		if got, _ := doBoundaryRequest(t, router, http.MethodPut, fmt.Sprintf("%s/%d", listPath, adminPersonalID), update, adminToken); got != http.StatusNoContent {
			t.Fatalf("admin update own personal = %d, want 204", got)
		}
		if got, _ := doBoundaryRequest(t, router, http.MethodDelete, fmt.Sprintf("%s/%d", listPath, adminPersonalID), "", adminToken); got != http.StatusNoContent {
			t.Fatalf("admin delete own personal = %d, want 204", got)
		}
	})

	// P2-09 conditional approval decision authorization against real MySQL:
	// an assigned non-admin stage-approver editor succeeds (200) while a
	// non-eligible editor receives 403 forbidden.
	t.Run("conditional approval decision stage-approver vs non-eligible editor", func(t *testing.T) {
		nowUTC := time.Now().UTC().Truncate(time.Microsecond)
		teamRes, err := db.Exec(`INSERT INTO teams (slug, name, description, created_at, updated_at) VALUES (?, 'Boundary Approver Team', '', ?, ?)`,
			fmt.Sprintf("boundary-appr-%d", time.Now().UnixNano()), nowUTC, nowUTC)
		if err != nil {
			t.Fatalf("seed boundary team: %v", err)
		}
		teamID64, _ := teamRes.LastInsertId()
		teamID := uint64(teamID64)
		t.Cleanup(func() {
			_, _ = db.Exec(`DELETE FROM approval_workflow_steps WHERE policy_id IN (SELECT id FROM approval_workflow_policies WHERE name LIKE 'Boundary QAR Stage%')`)
			_, _ = db.Exec(`DELETE FROM approval_workflow_policies WHERE name LIKE 'Boundary QAR Stage%'`)
			_, _ = db.Exec(`DELETE FROM team_members WHERE team_id = ?`, teamID)
			_, _ = db.Exec(`DELETE FROM teams WHERE id = ?`, teamID)
		})
		if _, err := db.Exec(`INSERT INTO team_members (team_id, user_id, role, created_at) VALUES (?, ?, 'lead', ?)`, teamID, editorID, nowUTC); err != nil {
			t.Fatalf("seed boundary team lead: %v", err)
		}
		stagesJSON := fmt.Sprintf(`[{"stageOrder":1,"label":"Team Lead","approverKind":"team_lead","approverTeamId":%d,"allowAdminFallback":true,"requireDistinctApprover":true},{"stageOrder":2,"label":"Admin","approverKind":"admin","allowAdminFallback":true,"requireDistinctApprover":true}]`, teamID)
		if _, err := db.Exec(`
			INSERT INTO approval_workflow_policies (
				name, description, ticket_kind, enabled, priority, environment_tier,
				auto_approve, stages_json, version, created_by_user_id, created_at, updated_at
			) VALUES (?, '', 'query_access', 1, 1, 'staging', 0, ?, 1, ?, ?, ?)
		`, fmt.Sprintf("Boundary QAR Stage %d", time.Now().UnixNano()), stagesJSON, adminID, nowUTC, nowUTC); err != nil {
			t.Fatalf("seed boundary QAR workflow policy: %v", err)
		}

		// Admin submits two staging query access requests so editor (team lead) is non-self.
		seedStgQAR := func() uint64 {
			created, err := queryAccessSvc.Submit(context.Background(), service.AuthenticatedUser{ID: adminID, Role: "admin"}, model.QueryAccessRequestCreateInput{
				Kind: model.QueryAccessRequestKindTargetAccess, TargetResourceID: stagingDBID,
				Reason: "boundary conditional approval", RequestedDurationMinutes: 60,
			})
			if err != nil {
				t.Fatalf("submit staging QAR: %v", err)
			}
			return created.ID
		}
		qarApproveID := seedStgQAR()
		qarRejectID := seedStgQAR()

		// Non-eligible editor2 (not in team) -> 403 forbidden on both approve and reject.
		if got, body := doBoundaryRequest(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/approve", qarApproveID), `{"expectedStageOrder":1}`, editor2Token); got != http.StatusForbidden {
			t.Fatalf("non-eligible editor2 approve QAR = %d, want 403; body=%s", got, body)
		}
		if got, body := doBoundaryRequest(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/reject", qarRejectID), `{"decisionNote":"not allowed","expectedStageOrder":1}`, editor2Token); got != http.StatusForbidden {
			t.Fatalf("non-eligible editor2 reject QAR = %d, want 403; body=%s", got, body)
		}

		// Assigned team-lead editor -> 200 OK on stage 1 approve (stays pending) and reject!
		if got, body := doBoundaryRequest(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/approve", qarApproveID), `{"expectedStageOrder":1,"decisionNote":"lead ok"}`, editorToken); got != http.StatusOK || !strings.Contains(body, `"status":"pending"`) {
			t.Fatalf("assigned editor approve QAR stage 1 = %d, want 200 pending; body=%s", got, body)
		}
		if got, body := doBoundaryRequest(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/reject", qarRejectID), `{"decisionNote":"lead reject","expectedStageOrder":1}`, editorToken); got != http.StatusOK || !strings.Contains(body, `"status":"rejected"`) {
			t.Fatalf("assigned editor reject QAR stage 1 = %d, want 200 rejected; body=%s", got, body)
		}
	})
}

// createBoundaryQueryTarget creates a self-contained database_instance with a
// complete profile so the boundary fixture never depends on fuzz-mutable seed
// data.
func createBoundaryQueryTarget(t *testing.T, resourceRepo *mysql.ResourceRepository) uint64 {
	t.Helper()
	created, err := resourceRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType:    model.ResourceTypeDatabaseInstance,
		ResourceSubtype: "mysql",
		Name:            fmt.Sprintf("boundary-target-%d", time.Now().UnixNano()),
		DisplayName:     "Operator Boundary Target",
		EnvironmentID:   envProd,
		OwnerID:         ownerDBA,
		LifecycleStatus: model.LifecycleStatusRunning,
		HealthStatus:    model.HealthStatusHealthy,
		Source:          "manual",
		Labels:          map[string]string{},
	})
	if err != nil {
		t.Fatalf("create boundary target: %v", err)
	}
	if err := resourceRepo.UpsertDatabaseInstanceProfile(context.Background(), created.ID, "mysql", "8.0.36", "boundary-mysql.internal", 3306, "primary"); err != nil {
		t.Fatalf("upsert boundary target profile: %v", err)
	}
	return created.ID
}

func createBoundaryInvestigationResources(t *testing.T, resourceRepo *mysql.ResourceRepository) (uint64, uint64) {
	t.Helper()
	suffix := time.Now().UnixNano()
	dbRes, err := resourceRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType:    model.ResourceTypeDatabaseInstance,
		ResourceSubtype: "mysql",
		Name:            fmt.Sprintf("boundary-inv-db-%d", suffix),
		DisplayName:     "Boundary Investigation DB",
		EnvironmentID:   envStaging,
		OwnerID:         ownerDBA,
		LifecycleStatus: model.LifecycleStatusRunning,
		HealthStatus:    model.HealthStatusHealthy,
		Source:          "manual",
		Labels:          map[string]string{},
	})
	if err != nil {
		t.Fatalf("create boundary investigation db: %v", err)
	}
	svcRes, err := resourceRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType:    model.ResourceTypeService,
		ResourceSubtype: "api",
		Name:            fmt.Sprintf("boundary-inv-svc-%d", suffix),
		DisplayName:     "Boundary Investigation Service",
		EnvironmentID:   envStaging,
		OwnerID:         ownerDBA,
		LifecycleStatus: model.LifecycleStatusRunning,
		HealthStatus:    model.HealthStatusHealthy,
		Source:          "manual",
		Labels:          map[string]string{},
	})
	if err != nil {
		t.Fatalf("create boundary investigation service: %v", err)
	}
	return dbRes.ID, svcRes.ID
}

func seedBoundaryInvestigations(t *testing.T, deployments *service.DeploymentService, serviceID, editorID, adminID uint64) (string, uint64, uint64, uint64) {
	t.Helper()
	eventID := fmt.Sprintf("boundary-deploy-%d", time.Now().UnixNano())
	if _, err := deployments.Record(context.Background(), service.DeploymentActor{UserID: adminID}, model.DeploymentReceipt{
		EventID:       eventID,
		ServiceID:     serviceID,
		EnvironmentID: envStaging,
		DeployedAt:    time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond),
		SourceURL:     "https://github.com/Fanduzi/ControlHub-Backend/commit/" + strings.Repeat("a", 40),
	}); err != nil {
		t.Fatalf("record boundary deployment: %v", err)
	}
	reviewed, err := deployments.InvestigateService(context.Background(), serviceID, eventID)
	if err != nil {
		t.Fatalf("boundary InvestigateService: %v", err)
	}
	saveReq := model.SaveInvestigationRequest{
		Deployment:   eventID,
		Conclusion:   "boundary test run",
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
	editorRun, err := deployments.SaveInvestigation(context.Background(), editorID, serviceID, sharedReq)
	if err != nil {
		t.Fatalf("seed editor investigation run: %v", err)
	}
	adminRun, err := deployments.SaveInvestigation(context.Background(), adminID, serviceID, saveReq)
	if err != nil {
		t.Fatalf("seed admin investigation run: %v", err)
	}
	return string(raw), editorRun.ID, adminRun.ID, editorRun.ID
}

// boundaryCreateSavedStatement creates a saved statement and asserts the
// expected status, returning the created statement id when it succeeded.
func boundaryCreateSavedStatement(t *testing.T, router http.Handler, path, body, token string, wantStatus int) uint64 {
	t.Helper()
	got, respBody := doBoundaryRequest(t, router, http.MethodPost, path, body, token)
	if got != wantStatus {
		t.Fatalf("create saved statement = %d, want %d; body=%s", got, wantStatus, respBody)
	}
	var created struct {
		ID uint64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(respBody), &created); err != nil {
		t.Fatalf("decode created saved statement: %v body=%s", err, respBody)
	}
	if created.ID == 0 {
		t.Fatalf("created saved statement id = 0; body=%s", respBody)
	}
	return created.ID
}

// boundaryRequestPath binds the policy's example concrete paths to the
// self-contained fixture: query-target paths bind to the fixture target id,
// and resource paths requiring a concrete resource bind to the fixture
// resource id (a database_instance whose profile schema matches the boundary
// bodies), so the matrix never depends on mutable canonical seed IDs.
func boundaryRequestPath(op operatoraccess.Operation, targetID uint64) string {
	path := strings.Replace(op.RequestPath, "/query-targets/22", fmt.Sprintf("/query-targets/%d", targetID), 1)
	return strings.Replace(path, "/resources/1", fmt.Sprintf("/resources/%d", targetID), 1)
}

// boundaryBody returns a valid request body for operations that decode one.
func boundaryBody(op operatoraccess.Operation) string {
	if op.Method == "POST" && op.Path == "/me/machine-principals" {
		return `{"name":"boundary client"}`
	}
	switch op.Method + " " + op.Path {
	case "POST /resources":
		return fmt.Sprintf(`{"resourceType":"host","resourceSubtype":"vm","name":"operator-boundary-%d","displayName":"Operator Boundary","environmentId":1,"ownerId":1,"lifecycleStatus":"running","healthStatus":"healthy","source":"manual","labels":{},"profile":{"hostname":"boundary.internal","ipAddress":"10.0.0.8"}}`, time.Now().UnixNano())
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
	case "POST /query/schema-diff":
		return `{"sourceTargetId":10,"sourceDatabase":"orders_stg","targetTargetId":20,"targetDatabase":"orders_prod"}`
	case "POST /query/schema-diff/create-change":
		return `{"sourceTargetId":10,"sourceDatabase":"orders_stg","targetTargetId":20,"targetDatabase":"orders_prod","expectedDiffSha256":"` + strings.Repeat("a", 64) + `","selectedStatementOrdinal":1}`
	case "POST /admin/query-disclosure-policies/discover":
		return `{"targetResourceId":22,"databaseName":"orders"}`
	case "POST /admin/query-disclosure-policies/apply-suggestions":
		return `{"targetResourceId":22,"databaseName":"orders","expectedScanSha256":"` + strings.Repeat("a", 64) + `","items":[{"policyId":1,"objectName":"users","columnName":"email","action":"tighten_to_masked"}]}`
	case "POST /query-targets/{id}/saved-statements":
		return `{"name":"boundary-saved","statement":"select 1 as v","scope":"personal"}`
	case "PUT /query-targets/{id}/saved-statements/{statementId}":
		return `{"name":"boundary-saved","statement":"select 2 as v"}`
	case "POST /admin/users":
		return `{"email":"boundary-user@example.com","displayName":"Boundary User","role":"editor","password":"boundary-password-1"}`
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
		return `{"engine":"redis","credentialRef":"REDIS_BOUNDARY_RO","environmentPolicy":"non_prod_only","enabled":true,"config":{"address":"127.0.0.1:6379","user":"ro_reader","users":[1],"keys":{"order:1":"raw_copy_allowed"}}}`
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
	case "POST /admin/im-callbacks":
		return `{"name":"Boundary Slack","provider":"slack","expectedTenantId":"TBOUNDARY1","signingSecret":"slack_boundary_secret_1234"}`
	case "PATCH /admin/im-callbacks/{id}":
		return `{"name":"Boundary Slack Updated"}`
	case "POST /admin/im-identities":
		return `{"userId":1,"provider":"slack","externalTenantId":"TBOUNDARY1","externalUserId":"UBOUNDARY1","displayHandle":"@boundary"}`
	case "POST /admin/ci-integrations":
		return `{"name":"Boundary GitHub CI","provider":"github_actions"}`
	case "PATCH /admin/ci-integrations/{id}":
		return `{"name":"Boundary GitHub CI Updated"}`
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
		return `{"databaseName":"orders","sql":"ALTER TABLE orders ADD INDEX idx_boundary (customer_id)"}`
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
	default:
		return ""
	}
}

// doBoundaryRequest issues one request against the boundary router and returns
// the recorded status and body. Token is empty for anonymous requests.
func doBoundaryRequest(t *testing.T, router http.Handler, method, path, body, token string) (int, string) {
	t.Helper()
	if strings.HasPrefix(path, "/admin/ingestions/") {
		const payload = `[{"environmentId":1,"ciType":"host","name":"boundary-ingestion"}]`
		fields := map[string]string{"format": "json"}
		if strings.HasSuffix(path, "/confirm") {
			rows, err := service.ParseIngestion("json", []byte(payload))
			if err != nil {
				t.Fatal(err)
			}
			fields["fingerprint"] = service.PreviewIngestion(rows, nil).Fingerprint
		}
		rec := collectorIngestionMultipart(t, router, path, token, payload, fields)
		return rec.Code, rec.Body.String()
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

type boundaryUserAdminStub struct{}

func (*boundaryUserAdminStub) ListUsers(context.Context, model.ManagedUserListFilter) ([]model.ManagedUser, error) {
	return []model.ManagedUser{}, nil
}

func (*boundaryUserAdminStub) CreateUser(_ context.Context, _ service.AuthenticatedUser, req model.CreateUserRequest) (model.ManagedUser, error) {
	return model.ManagedUser{ID: 99, Email: req.Email, DisplayName: req.DisplayName, Role: req.Role, IsActive: true, CreatedAt: time.Now().UTC()}, nil
}

func (*boundaryUserAdminStub) UpdateUser(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.UpdateUserRequest) (model.ManagedUser, error) {
	return model.ManagedUser{ID: id, Email: "editor@example.com", DisplayName: "Updated Boundary User", Role: "editor", IsActive: true, CreatedAt: time.Now().UTC()}, nil
}

func (*boundaryUserAdminStub) RevokeUserSessions(context.Context, service.AuthenticatedUser, uint64) (model.SessionMutationResponse, error) {
	return model.SessionMutationResponse{Status: "revoked", SessionsRevoked: true}, nil
}

func (*boundaryUserAdminStub) ChangeOwnPassword(context.Context, service.AuthenticatedUser, model.ChangeOwnPasswordRequest) (model.SessionMutationResponse, error) {
	return model.SessionMutationResponse{Status: "password_changed", SessionsRevoked: true}, nil
}

func (*boundaryUserAdminStub) RevokeOwnSessions(context.Context, service.AuthenticatedUser, model.RevokeOwnSessionsRequest) (model.SessionMutationResponse, error) {
	return model.SessionMutationResponse{Status: "revoked", SessionsRevoked: true}, nil
}

func (*boundaryUserAdminStub) GetOwnProfile(_ context.Context, actor service.AuthenticatedUser) (model.UserProfileResponse, error) {
	return model.UserProfileResponse{
		UserID:      actor.ID,
		Email:       actor.Email,
		DisplayName: "Boundary User",
		AvatarKey:   "corgi",
		Role:        actor.Role,
		MFAEnabled:  actor.MFAEnrolled,
	}, nil
}

func (*boundaryUserAdminStub) UpdateOwnProfile(_ context.Context, actor service.AuthenticatedUser, req model.UpdateOwnProfileRequest) (model.UserProfileResponse, error) {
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

type boundaryUserMFAStub struct{}

func (*boundaryUserMFAStub) Status(context.Context, service.AuthenticatedUser) (model.UserMFATOTPStatusResponse, error) {
	return model.UserMFATOTPStatusResponse{Enabled: false}, nil
}

func (*boundaryUserMFAStub) Enroll(_ context.Context, actor service.AuthenticatedUser) (model.UserMFATOTPEnrollResponse, error) {
	return model.UserMFATOTPEnrollResponse{
		Secret:     "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP",
		OTPAuthURL: "otpauth://totp/ControlHub:" + actor.Email + "?algorithm=SHA1&digits=6&issuer=ControlHub&period=30&secret=JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP",
		Issuer:     "ControlHub",
		Account:    actor.Email,
		EnrolledAt: time.Now().UTC(),
	}, nil
}

func (*boundaryUserMFAStub) VerifyAndEnable(context.Context, service.AuthenticatedUser, model.UserMFATOTPVerifyRequest) (model.UserMFATOTPVerifyResponse, error) {
	now := time.Now().UTC()
	return model.UserMFATOTPVerifyResponse{
		Enabled:                true,
		EnrolledAt:             &now,
		VerifiedAt:             &now,
		RecoveryCodesRemaining: 8,
		RecoveryCodes: []string{
			"ABCDE-FGHJK", "LMNPQ-RSTUV", "WXYZ2-34567", "89ABC-DEFGH",
			"JKLMN-PQRST", "UVWXY-Z2345", "6789A-BCDEF", "GHJKL-MNPQR",
		},
	}, nil
}

func (*boundaryUserMFAStub) RegenerateRecoveryCodes(context.Context, service.AuthenticatedUser, model.UserMFATOTPRecoveryCodesRegenerateRequest) (model.UserMFATOTPRecoveryCodesRegenerateResponse, error) {
	return model.UserMFATOTPRecoveryCodesRegenerateResponse{
		RecoveryCodes: []string{
			"ABCDE-FGHJK", "LMNPQ-RSTUV", "WXYZ2-34567", "89ABC-DEFGH",
			"JKLMN-PQRST", "UVWXY-Z2345", "6789A-BCDEF", "GHJKL-MNPQR",
		},
		RecoveryCodesRemaining: 8,
	}, nil
}

func (*boundaryUserMFAStub) Disable(context.Context, service.AuthenticatedUser, model.UserMFATOTPDisableRequest) (model.UserMFATOTPStatusResponse, error) {
	return model.UserMFATOTPStatusResponse{Enabled: false}, nil
}

func (*boundaryUserMFAStub) AdminResetMFA(context.Context, service.AuthenticatedUser, uint64) (model.SessionMutationResponse, error) {
	return model.SessionMutationResponse{Status: "mfa_reset", SessionsRevoked: true}, nil
}

type boundaryWebhookStub struct{}

func (*boundaryWebhookStub) List(context.Context) ([]model.GovernanceWebhook, error) {
	return []model.GovernanceWebhook{}, nil
}

func (*boundaryWebhookStub) Create(_ context.Context, actor service.AuthenticatedUser, input model.GovernanceWebhookCreateInput) (model.GovernanceWebhook, error) {
	now := time.Now().UTC()
	pf := model.WebhookPayloadFormatControlHub
	if input.PayloadFormat != nil && *input.PayloadFormat != "" {
		pf = *input.PayloadFormat
	}
	return model.GovernanceWebhook{
		ID:               1,
		Name:             input.Name,
		URL:              input.URL,
		HasSigningSecret: true,
		EventTypes:       input.EventTypes,
		PayloadFormat:    pf,
		IsActive:         true,
		CreatedByUserID:  actor.ID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}, nil
}

func (*boundaryWebhookStub) Update(_ context.Context, _ service.AuthenticatedUser, id uint64, input model.GovernanceWebhookUpdateInput) (model.GovernanceWebhook, error) {
	now := time.Now().UTC()
	name := "Boundary Hook"
	if input.Name != nil {
		name = *input.Name
	}
	pf := model.WebhookPayloadFormatControlHub
	if input.PayloadFormat != nil && *input.PayloadFormat != "" {
		pf = *input.PayloadFormat
	}
	return model.GovernanceWebhook{
		ID:               id,
		Name:             name,
		URL:              "https://hooks.example.com/controlhub",
		HasSigningSecret: true,
		EventTypes:       []string{model.WebhookEventQueryKilled},
		PayloadFormat:    pf,
		IsActive:         true,
		CreatedByUserID:  1,
		CreatedAt:        now,
		UpdatedAt:        now,
	}, nil
}

func (*boundaryWebhookStub) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

func (*boundaryWebhookStub) RewrapAll(context.Context, service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{
		PrimaryKeyID:   "k1",
		TotalCount:     1,
		RewrappedCount: 0,
		SkippedCount:   1,
	}, nil
}

func (*boundaryWebhookStub) TestPing(context.Context, service.AuthenticatedUser, uint64, string) (model.GovernanceWebhookTestResult, error) {
	code := http.StatusOK
	return model.GovernanceWebhookTestResult{
		Delivered:  true,
		HTTPStatus: &code,
		LatencyMs:  5,
		DeliveryID: "whd_boundary",
	}, nil
}

func (*boundaryWebhookStub) ListDeliveries(context.Context, uint64, int) ([]model.GovernanceWebhookDelivery, error) {
	return []model.GovernanceWebhookDelivery{}, nil
}

func (*boundaryWebhookStub) ReplayDelivery(_ context.Context, _ service.AuthenticatedUser, webhookID, deliveryID uint64) (model.GovernanceWebhookDelivery, error) {
	now := time.Now().UTC()
	code := http.StatusOK
	replayedFrom := deliveryID
	return model.GovernanceWebhookDelivery{
		ID:             deliveryID + 1,
		WebhookID:      webhookID,
		DeliveryUUID:   "whd_boundary_replay",
		EventType:      model.WebhookEventQueryKilled,
		PayloadFormat:  model.WebhookPayloadFormatControlHub,
		Status:         "succeeded",
		HTTPStatus:     &code,
		Attempts:       1,
		ErrorSummary:   "",
		PayloadJSON:    `{"eventType":"query_execution.killed"}`,
		ReplayedFromID: &replayedFrom,
		CreatedAt:      now,
		CompletedAt:    now,
	}, nil
}

type boundaryQueryCredentialSecretStub struct{}

func (*boundaryQueryCredentialSecretStub) List(context.Context) ([]model.QueryCredentialSecretSummary, error) {
	return []model.QueryCredentialSecretSummary{}, nil
}

func (*boundaryQueryCredentialSecretStub) Upsert(_ context.Context, actor service.AuthenticatedUser, credentialRef string, _ model.QueryCredentialSecretUpsertInput) (model.QueryCredentialSecretSummary, bool, error) {
	now := time.Now().UTC()
	return model.QueryCredentialSecretSummary{
		CredentialRef:   credentialRef,
		KeyID:           "derived-v1",
		UpdatedByUserID: actor.ID,
		RotatedAt:       now,
		CreatedAt:       now,
		UpdatedAt:       now,
		HasEnvFallback:  false,
	}, true, nil
}

func (*boundaryQueryCredentialSecretStub) Delete(context.Context, service.AuthenticatedUser, string) error {
	return nil
}

func (*boundaryQueryCredentialSecretStub) RewrapAll(context.Context, service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{
		PrimaryKeyID:   "derived-v1",
		TotalCount:     0,
		RewrappedCount: 0,
		SkippedCount:   0,
	}, nil
}

type boundaryWorkbookEngineConfigStub struct{}

func (*boundaryWorkbookEngineConfigStub) List(context.Context) ([]model.WorkbookEngineConfigSummary, error) {
	return []model.WorkbookEngineConfigSummary{}, nil
}

func (*boundaryWorkbookEngineConfigStub) Get(_ context.Context, resourceID uint64) (model.WorkbookEngineConfigSummary, error) {
	now := time.Now().UTC()
	uid := uint64(1)
	return model.WorkbookEngineConfigSummary{
		ResourceID:        resourceID,
		ResourceName:      "redis-boundary-01",
		EnvironmentSlug:   "staging",
		Engine:            model.WorkbookEngineTypeRedis,
		CredentialRef:     "REDIS_BOUNDARY_RO",
		EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
		Enabled:           true,
		Version:           1,
		SecretSource:      model.QueryCredentialSecretSourceManaged,
		Config:            json.RawMessage(`{"address":"127.0.0.1:6379","user":"ro_reader","users":[1],"keys":{"order:1":"raw_copy_allowed"}}`),
		UpdatedByUserID:   &uid,
		CreatedAt:         now,
		UpdatedAt:         now,
	}, nil
}

func (*boundaryWorkbookEngineConfigStub) Upsert(_ context.Context, actor service.AuthenticatedUser, resourceID uint64, input model.WorkbookEngineConfigUpsertInput) (model.WorkbookEngineConfigSummary, bool, error) {
	now := time.Now().UTC()
	uid := actor.ID
	return model.WorkbookEngineConfigSummary{
		ResourceID:        resourceID,
		ResourceName:      "redis-boundary-01",
		EnvironmentSlug:   "staging",
		Engine:            input.Engine,
		CredentialRef:     input.CredentialRef,
		EnvironmentPolicy: input.EnvironmentPolicy,
		Enabled:           input.Enabled,
		Version:           1,
		SecretSource:      model.QueryCredentialSecretSourceManaged,
		Config:            input.Config,
		UpdatedByUserID:   &uid,
		CreatedAt:         now,
		UpdatedAt:         now,
	}, true, nil
}

func (*boundaryWorkbookEngineConfigStub) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

type boundaryOnboardingSummaryStub struct{}

func (*boundaryOnboardingSummaryStub) GetSummary(context.Context) (model.OnboardingSummaryResponse, error) {
	return model.OnboardingSummaryResponse{
		ServerVersion:   version.Tag(),
		EnvironmentMode: model.EnvironmentModeProduction,
	}, nil
}

type boundaryTeamStub struct{}

func (*boundaryTeamStub) ListPublic(context.Context) ([]model.TeamSummary, error) {
	return []model.TeamSummary{}, nil
}

func (*boundaryTeamStub) ListAdmin(context.Context, bool) ([]model.AdminTeam, error) {
	return []model.AdminTeam{}, nil
}

func (*boundaryTeamStub) Create(_ context.Context, _ service.AuthenticatedUser, req model.CreateTeamRequest) (model.AdminTeam, error) {
	now := time.Now().UTC()
	return model.AdminTeam{ID: 1, Slug: req.Slug, Name: req.Name, Description: req.Description, Version: 1, Scopes: []model.TeamScope{}, CreatedAt: now, UpdatedAt: now}, nil
}

func (*boundaryTeamStub) Update(_ context.Context, _ service.AuthenticatedUser, teamID uint64, _ model.UpdateTeamRequest) (model.AdminTeam, error) {
	now := time.Now().UTC()
	return model.AdminTeam{ID: teamID, Slug: "payments-platform", Name: "Payments Platform Updated", Version: 2, Scopes: []model.TeamScope{}, CreatedAt: now, UpdatedAt: now}, nil
}

func (*boundaryTeamStub) Archive(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

func (*boundaryTeamStub) ListMembers(context.Context, uint64) ([]model.TeamMember, error) {
	return []model.TeamMember{}, nil
}

func (*boundaryTeamStub) UpsertMember(_ context.Context, _ service.AuthenticatedUser, teamID, userID uint64, req model.UpsertTeamMemberRequest) (model.TeamMember, error) {
	now := time.Now().UTC()
	role := req.Role
	if role == "" {
		role = model.TeamRoleMember
	}
	return model.TeamMember{TeamID: teamID, UserID: userID, Email: "editor@example.com", DisplayName: "Editor", UserRole: "editor", Role: role, Source: model.TeamMemberSourceManual, CreatedAt: now}, nil
}

func (*boundaryTeamStub) RemoveMember(context.Context, service.AuthenticatedUser, uint64, uint64) error {
	return nil
}

func (*boundaryTeamStub) ReplaceScopes(_ context.Context, _ service.AuthenticatedUser, teamID uint64, req model.ReplaceTeamScopesRequest) (model.TeamScopeListResponse, error) {
	return model.TeamScopeListResponse{TeamID: teamID, Scopes: req.Scopes}, nil
}

type boundarySecurityPolicyStub struct{}

func (*boundarySecurityPolicyStub) Get(context.Context) (model.SecurityPolicy, error) {
	now := time.Now().UTC()
	return model.SecurityPolicy{AppliesToLocalPasswordLogins: true, UpdatedAt: &now}, nil
}

func (*boundarySecurityPolicyStub) GetForActor(context.Context, service.AuthenticatedUser) (model.SecurityPolicyMeResponse, error) {
	return model.SecurityPolicyMeResponse{AppliesToLocalPasswordLogins: true}, nil
}

func (*boundarySecurityPolicyStub) Update(_ context.Context, actor service.AuthenticatedUser, req model.UpdateSecurityPolicyRequest) (model.SecurityPolicy, error) {
	uid := actor.ID
	now := time.Now().UTC()
	return model.SecurityPolicy{
		RequireMFAForAdmins:           req.RequireMFAForAdmins,
		RequireMFAForProductionAccess: req.RequireMFAForProductionAccess,
		RequireMFAForAllUsers:         req.RequireMFAForAllUsers,
		AppliesToLocalPasswordLogins:  true,
		UpdatedByUserID:               &uid,
		UpdatedAt:                     &now,
	}, nil
}

type boundaryAlertIntegrationStub struct{}

func (*boundaryAlertIntegrationStub) List(context.Context) ([]model.AlertIntegration, error) {
	return []model.AlertIntegration{}, nil
}
func (*boundaryAlertIntegrationStub) Create(_ context.Context, _ service.AuthenticatedUser, req model.AlertIntegrationCreateRequest) (model.AlertIntegrationWithSecret, error) {
	return model.AlertIntegrationWithSecret{
		Integration: model.AlertIntegration{ID: 1, IntegrationKey: strings.Repeat("a", 43), Name: req.Name, Provider: req.Provider, MaxPriority: "P1", IsActive: true, IntakePath: model.AlertIntakePath(strings.Repeat("a", 43))},
		Secret:      "chai_boundary_secret",
	}, nil
}
func (*boundaryAlertIntegrationStub) Update(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.AlertIntegrationUpdateRequest) (model.AlertIntegration, error) {
	return model.AlertIntegration{ID: id, IntegrationKey: strings.Repeat("a", 43), Name: "Updated", Provider: "alertmanager", MaxPriority: "P1", IsActive: true, IntakePath: model.AlertIntakePath(strings.Repeat("a", 43))}, nil
}
func (*boundaryAlertIntegrationStub) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*boundaryAlertIntegrationStub) RotateSecret(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.AlertIntegrationWithSecret, error) {
	return model.AlertIntegrationWithSecret{
		Integration: model.AlertIntegration{ID: id, IntegrationKey: strings.Repeat("a", 43), Name: "Rotated", Provider: "alertmanager", MaxPriority: "P1", IsActive: true, IntakePath: model.AlertIntakePath(strings.Repeat("a", 43))},
		Secret:      "chai_rotated_secret",
	}, nil
}

type boundaryAlertIntakeStub struct{}

func (*boundaryAlertIntakeStub) Ingest(context.Context, string, string, string, string, string, []byte) (model.AlertIngestResult, error) {
	return model.AlertIngestResult{Provider: "alertmanager", IncidentKeys: []string{}}, nil
}
func (*boundaryAlertIntakeStub) ListSilences(context.Context, bool) ([]model.AlertSilence, error) {
	return []model.AlertSilence{}, nil
}
func (*boundaryAlertIntakeStub) CreateSilence(_ context.Context, _ service.AuthenticatedUser, req model.AlertSilenceCreateRequest) (model.AlertSilence, error) {
	return model.AlertSilence{ID: 1, Kind: "silence", Name: req.Name, Matchers: map[string]string{}, EndsAt: req.EndsAt, Active: true}, nil
}
func (*boundaryAlertIntakeStub) ExpireSilence(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

type boundaryIncidentStub struct{}

func (*boundaryIncidentStub) List(context.Context, model.IncidentListQuery) (model.IncidentListResponse, error) {
	return model.IncidentListResponse{Items: []model.Incident{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}
func (*boundaryIncidentStub) GetDetail(_ context.Context, _ uint64, id uint64) (model.IncidentDetail, error) {
	return model.IncidentDetail{
		Incident:           model.Incident{ID: id, IncidentKey: "INC-000001", Title: "Boundary", Severity: "p2", Status: "triggered", Source: "manual"},
		Alerts:             []model.IncidentAlert{},
		Timeline:           []model.IncidentTimelineEvent{},
		DeploymentReceipts: []model.DeploymentReceipt{},
		LinkedResources:    []model.IncidentInvestigationSummary{},
		Links:              []model.IncidentLink{},
	}, nil
}
func (*boundaryIncidentStub) CreateManual(_ context.Context, _ service.AuthenticatedUser, req model.CreateIncidentRequest) (model.Incident, error) {
	return model.Incident{ID: 1, IncidentKey: "INC-000001", Title: req.Title, Severity: req.Severity, Status: "triggered", Source: "manual"}, nil
}
func (*boundaryIncidentStub) Transition(_ context.Context, _ service.AuthenticatedUser, id uint64, target string, _ model.IncidentTransitionRequest) (model.Incident, error) {
	return model.Incident{ID: id, IncidentKey: "INC-000001", Title: "Boundary", Severity: "p2", Status: target, Source: "manual"}, nil
}
func (*boundaryIncidentStub) AddNote(_ context.Context, _ service.AuthenticatedUser, id uint64, req model.IncidentNoteRequest) (model.IncidentTimelineEvent, error) {
	return model.IncidentTimelineEvent{ID: 1, IncidentID: id, EventType: "note", Message: req.Message}, nil
}
func (*boundaryIncidentStub) UpdatePostmortem(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.IncidentPostmortemRequest) (model.Incident, error) {
	return model.Incident{ID: id, IncidentKey: "INC-000001", Title: "Boundary", Severity: "p2", Status: "resolved", Source: "manual"}, nil
}
func (*boundaryIncidentStub) LinkInvestigation(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.IncidentLinkInvestigationRequest) (model.Incident, error) {
	return model.Incident{ID: id, IncidentKey: "INC-000001", Title: "Boundary", Severity: "p2", Status: "triggered", Source: "manual"}, nil
}

type boundaryOncallStub struct{}

func (*boundaryOncallStub) ListSchedules(context.Context, *uint64) ([]model.OncallSchedule, error) {
	return []model.OncallSchedule{}, nil
}
func (*boundaryOncallStub) GetSchedule(_ context.Context, id uint64) (model.OncallSchedule, error) {
	return model.OncallSchedule{ID: id, TeamID: 1, Name: "Primary", Timezone: "UTC", RotationStartDate: "2026-06-01", HandoffTime: "09:00", ShiftLengthDays: 7, Active: true, Members: []model.OncallRotationMember{}}, nil
}
func (*boundaryOncallStub) CreateSchedule(_ context.Context, _ service.AuthenticatedUser, req model.OncallScheduleCreateRequest) (model.OncallSchedule, error) {
	return model.OncallSchedule{ID: 1, TeamID: req.TeamID, Name: req.Name, Timezone: req.Timezone, RotationStartDate: req.RotationStartDate, HandoffTime: req.HandoffTime, ShiftLengthDays: req.ShiftLengthDays, Active: true, Members: []model.OncallRotationMember{}}, nil
}
func (*boundaryOncallStub) UpdateSchedule(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.OncallScheduleUpdateRequest) (model.OncallSchedule, error) {
	return model.OncallSchedule{ID: id, TeamID: 1, Name: "Updated", Timezone: "UTC", RotationStartDate: "2026-06-01", HandoffTime: "09:00", ShiftLengthDays: 7, Active: true, Members: []model.OncallRotationMember{}}, nil
}
func (*boundaryOncallStub) DeleteSchedule(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*boundaryOncallStub) GetCurrent(_ context.Context, id uint64, _ *time.Time) (model.OncallCurrentResponse, error) {
	return model.OncallCurrentResponse{ScheduleID: id, Timezone: "UTC", EvaluatedAt: time.Now().UTC()}, nil
}
func (*boundaryOncallStub) GetTimeline(_ context.Context, id uint64, _, _ *time.Time) (model.OncallTimelineResponse, error) {
	now := time.Now().UTC()
	return model.OncallTimelineResponse{ScheduleID: id, Timezone: "UTC", From: now, To: now.Add(24 * time.Hour), Segments: []model.OncallTimelineSegment{}}, nil
}
func (*boundaryOncallStub) CreateOverride(_ context.Context, _ service.AuthenticatedUser, scheduleID uint64, req model.OncallOverrideCreateRequest) (model.OncallOverride, error) {
	return model.OncallOverride{ID: 1, ScheduleID: scheduleID, UserID: req.UserID, StartsAt: req.StartsAt, EndsAt: req.EndsAt, Reason: req.Reason}, nil
}
func (*boundaryOncallStub) DeleteOverride(context.Context, service.AuthenticatedUser, uint64, uint64) error {
	return nil
}

type boundaryEscalationPolicyStub struct{}

func (*boundaryEscalationPolicyStub) ListPolicies(context.Context, *uint64) ([]model.EscalationPolicy, error) {
	return []model.EscalationPolicy{}, nil
}
func (*boundaryEscalationPolicyStub) GetPolicy(_ context.Context, id uint64) (model.EscalationPolicy, error) {
	return model.EscalationPolicy{ID: id, TeamID: 1, Name: "Default", Active: true, Steps: []model.EscalationStep{}}, nil
}
func (*boundaryEscalationPolicyStub) CreatePolicy(_ context.Context, _ service.AuthenticatedUser, req model.EscalationPolicyCreateRequest) (model.EscalationPolicy, error) {
	return model.EscalationPolicy{ID: 1, TeamID: req.TeamID, Name: req.Name, Active: true, Steps: []model.EscalationStep{}}, nil
}
func (*boundaryEscalationPolicyStub) UpdatePolicy(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.EscalationPolicyUpdateRequest) (model.EscalationPolicy, error) {
	return model.EscalationPolicy{ID: id, TeamID: 1, Name: "Updated", Active: true, Steps: []model.EscalationStep{}}, nil
}
func (*boundaryEscalationPolicyStub) DeletePolicy(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

type boundaryBlastRadiusStub struct{}

func (*boundaryBlastRadiusStub) Analyze(_ context.Context, rootID uint64, _ int) (*model.BlastRadiusResponse, error) {
	return &model.BlastRadiusResponse{
		RootResourceID:   rootID,
		Depth:            4,
		ImpactedServices: []model.BlastRadiusImpactedService{},
		ImpactedTeams:    []model.BlastRadiusImpactedTeam{},
		Nodes:            []model.BlastRadiusNode{},
		Edges:            []model.BlastRadiusEdge{},
	}, nil
}

type boundaryProbeConfigStub struct{}

func (*boundaryProbeConfigStub) List(context.Context, *uint64, bool) ([]model.ResourceProbeConfig, error) {
	return []model.ResourceProbeConfig{}, nil
}
func (*boundaryProbeConfigStub) Get(_ context.Context, resourceID uint64) (model.ResourceProbeConfig, error) {
	return model.ResourceProbeConfig{ResourceID: resourceID, Protocol: model.ProbeProtocolTCP, Enabled: true}, nil
}
func (*boundaryProbeConfigStub) Upsert(_ context.Context, _ service.AuthenticatedUser, resourceID uint64, req model.ResourceProbeConfigUpsertRequest) (model.ResourceProbeConfig, error) {
	return model.ResourceProbeConfig{ResourceID: resourceID, Protocol: req.Protocol, Port: req.Port, Enabled: true}, nil
}
func (*boundaryProbeConfigStub) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

type boundaryGovernanceWindowStub struct{}

func (*boundaryGovernanceWindowStub) List(context.Context, model.GovernanceWindowListQuery) ([]model.GovernanceWindow, error) {
	return []model.GovernanceWindow{}, nil
}
func (*boundaryGovernanceWindowStub) Get(_ context.Context, id uint64) (model.GovernanceWindow, error) {
	return model.GovernanceWindow{ID: id, WindowKind: model.GovernanceWindowKindMaintenance, Name: "Boundary"}, nil
}
func (*boundaryGovernanceWindowStub) Create(_ context.Context, _ service.AuthenticatedUser, req model.GovernanceWindowCreateRequest) (model.GovernanceWindow, error) {
	return model.GovernanceWindow{ID: 1, WindowKind: req.WindowKind, Name: req.Name, StartsAt: req.StartsAt, EndsAt: req.EndsAt}, nil
}
func (*boundaryGovernanceWindowStub) Cancel(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.GovernanceWindowCancelRequest) (model.GovernanceWindow, error) {
	return model.GovernanceWindow{ID: id, WindowKind: model.GovernanceWindowKindMaintenance, Name: "Boundary"}, nil
}

type boundaryChangeRequestStub struct{}

func (*boundaryChangeRequestStub) List(context.Context, model.ChangeRequestListQuery) (model.ChangeRequestListResponse, error) {
	return model.ChangeRequestListResponse{Items: []model.ChangeRequest{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}
func (*boundaryChangeRequestStub) Get(_ context.Context, id uint64) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Title: "Boundary", Status: model.ChangeStatusDraft}, nil
}
func (*boundaryChangeRequestStub) Create(_ context.Context, _ service.AuthenticatedUser, req model.ChangeRequestCreateRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: 1, ChangeKey: "CHG-000001", Title: req.Title, Status: model.ChangeStatusDraft}, nil
}
func (*boundaryChangeRequestStub) Patch(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.ChangeRequestPatchRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Title: "Updated", Status: model.ChangeStatusDraft}, nil
}
func (*boundaryChangeRequestStub) Submit(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: model.ChangeStatusPendingApproval}, nil
}
func (*boundaryChangeRequestStub) Withdraw(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: model.ChangeStatusDraft}, nil
}
func (*boundaryChangeRequestStub) Approve(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.ChangeRequestApproveRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: model.ChangeStatusApproved}, nil
}
func (*boundaryChangeRequestStub) Reject(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.ChangeRequestRejectRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: model.ChangeStatusRejected}, nil
}
func (*boundaryChangeRequestStub) Start(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.ChangeRequestStartRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: model.ChangeStatusExecuting}, nil
}
func (*boundaryChangeRequestStub) Complete(_ context.Context, _ service.AuthenticatedUser, id uint64, req model.ChangeRequestCompleteRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: req.Outcome}, nil
}
func (*boundaryChangeRequestStub) Cancel(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.ChangeRequestCancelRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: model.ChangeStatusCancelled}, nil
}

type boundaryRunbookTargetStub struct{}

func (*boundaryRunbookTargetStub) List(context.Context, service.AuthenticatedUser) ([]model.RunbookTarget, error) {
	return []model.RunbookTarget{}, nil
}
func (*boundaryRunbookTargetStub) Get(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.RunbookTarget, error) {
	return model.RunbookTarget{ID: id, Name: "Boundary", TargetType: model.RunbookTargetTypeWebhook, Enabled: true, Version: 1}, nil
}
func (*boundaryRunbookTargetStub) Create(_ context.Context, _ service.AuthenticatedUser, req model.RunbookTargetCreateRequest) (model.RunbookTarget, error) {
	return model.RunbookTarget{ID: 1, Name: req.Name, TargetType: req.TargetType, Enabled: true, Version: 1}, nil
}
func (*boundaryRunbookTargetStub) Update(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.RunbookTargetUpdateRequest) (model.RunbookTarget, error) {
	return model.RunbookTarget{ID: id, Name: "Updated", TargetType: model.RunbookTargetTypeWebhook, Enabled: true, Version: 2}, nil
}
func (*boundaryRunbookTargetStub) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*boundaryRunbookTargetStub) RewrapAll(context.Context, service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{PrimaryKeyID: "primary-v1"}, nil
}

type boundaryRunbookStub struct{}

func (*boundaryRunbookStub) List(context.Context, model.RunbookListQuery) (model.RunbookListResponse, error) {
	return model.RunbookListResponse{Items: []model.Runbook{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}
func (*boundaryRunbookStub) GetDetail(_ context.Context, id uint64) (model.RunbookDetail, error) {
	return model.RunbookDetail{Runbook: model.Runbook{ID: id, Slug: "boundary", Name: "Boundary", ActionKind: model.RunbookActionSOPOnly, Status: model.RunbookStatusPublished}, Versions: []model.RunbookVersion{}}, nil
}
func (*boundaryRunbookStub) Create(_ context.Context, _ service.AuthenticatedUser, req model.RunbookCreateRequest) (model.RunbookDetail, error) {
	return model.RunbookDetail{Runbook: model.Runbook{ID: 1, Slug: req.Slug, Name: req.Name, ActionKind: req.ActionKind, Status: model.RunbookStatusDraft}, Versions: []model.RunbookVersion{}}, nil
}
func (*boundaryRunbookStub) CreateVersion(_ context.Context, _ service.AuthenticatedUser, runbookID uint64, _ model.RunbookVersionCreateRequest) (model.RunbookVersion, error) {
	return model.RunbookVersion{ID: 2, RunbookID: runbookID, Version: 2, ActionKind: model.RunbookActionSOPOnly, ParametersSchema: []model.RunbookParamSchema{}}, nil
}
func (*boundaryRunbookStub) Publish(_ context.Context, _ service.AuthenticatedUser, runbookID uint64, _ model.RunbookPublishRequest) (model.Runbook, error) {
	return model.Runbook{ID: runbookID, Slug: "boundary", Status: model.RunbookStatusPublished}, nil
}
func (*boundaryRunbookStub) Archive(_ context.Context, _ service.AuthenticatedUser, runbookID uint64) (model.Runbook, error) {
	return model.Runbook{ID: runbookID, Slug: "boundary", Status: model.RunbookStatusArchived}, nil
}
func (*boundaryRunbookStub) DryRun(_ context.Context, runbookID uint64, _ model.RunbookDryRunRequest) (model.RunbookDryRunResponse, error) {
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

type boundaryRunbookExecutionStub struct{}

func (*boundaryRunbookExecutionStub) List(context.Context, model.RunbookExecutionListQuery) (model.RunbookExecutionListResponse, error) {
	return model.RunbookExecutionListResponse{Items: []model.RunbookExecution{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}
func (*boundaryRunbookExecutionStub) Get(_ context.Context, id uint64) (model.RunbookExecution, error) {
	return model.RunbookExecution{ID: id, ExecutionKey: "RBX-000001", RunbookID: 1, RunbookVersion: 1, Params: map[string]any{}, Status: model.RunbookExecStatusPendingApproval}, nil
}
func (*boundaryRunbookExecutionStub) Create(_ context.Context, _ service.AuthenticatedUser, runbookID uint64, _ model.RunbookExecutionCreateRequest) (model.RunbookExecution, error) {
	return model.RunbookExecution{ID: 1, ExecutionKey: "RBX-000001", RunbookID: runbookID, RunbookVersion: 1, Params: map[string]any{}, Status: model.RunbookExecStatusPendingApproval}, nil
}
func (*boundaryRunbookExecutionStub) Approve(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.RunbookExecutionApproveRequest) (model.RunbookExecution, error) {
	return model.RunbookExecution{ID: id, ExecutionKey: "RBX-000001", Params: map[string]any{}, Status: model.RunbookExecStatusApproved}, nil
}
func (*boundaryRunbookExecutionStub) Reject(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.RunbookExecutionRejectRequest) (model.RunbookExecution, error) {
	return model.RunbookExecution{ID: id, ExecutionKey: "RBX-000001", Params: map[string]any{}, Status: model.RunbookExecStatusRejected}, nil
}
func (*boundaryRunbookExecutionStub) Execute(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.RunbookExecutionExecuteRequest) (model.RunbookExecution, error) {
	return model.RunbookExecution{ID: id, ExecutionKey: "RBX-000001", Params: map[string]any{}, Status: model.RunbookExecStatusSucceeded}, nil
}
func (*boundaryRunbookExecutionStub) Cancel(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.RunbookExecution, error) {
	return model.RunbookExecution{ID: id, ExecutionKey: "RBX-000001", Params: map[string]any{}, Status: model.RunbookExecStatusCancelled}, nil
}

type boundaryDiscoveryRunStub struct{}

func (*boundaryDiscoveryRunStub) List(context.Context, model.DiscoveryRunListQuery) (model.DiscoveryRunListResponse, error) {
	return model.DiscoveryRunListResponse{Items: []model.DiscoveryRun{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}

type boundarySREMetricsStub struct{}

func (*boundarySREMetricsStub) GetSummary(context.Context, model.SREMetricsQuery) (model.SREMetricsResponse, error) {
	return model.SREMetricsResponse{Window: model.SREWindow30d}, nil
}
func (*boundarySREMetricsStub) GetTrends(context.Context, model.SREMetricsQuery) (model.SRETrendsResponse, error) {
	return model.SRETrendsResponse{Window: model.SREWindow30d, Points: []model.SRETrendPoint{}}, nil
}

type boundaryPostmortemDraftStub struct{}

func (*boundaryPostmortemDraftStub) Get(_ context.Context, ownerID, incidentID uint64) (model.PostmortemDraft, error) {
	return model.PostmortemDraft{ID: 1, IncidentID: incidentID, OwnerUserID: ownerID, Summary: "draft", Status: model.PostmortemDraftStatusDraft}, nil
}
func (*boundaryPostmortemDraftStub) Upsert(_ context.Context, ownerID uint64, _ *uint64, incidentID uint64, _ model.PostmortemDraftUpsertRequest) (model.PostmortemDraft, error) {
	return model.PostmortemDraft{ID: 1, IncidentID: incidentID, OwnerUserID: ownerID, Summary: "draft", Status: model.PostmortemDraftStatusDraft}, nil
}
func (*boundaryPostmortemDraftStub) Delete(context.Context, uint64, *uint64, uint64) error {
	return nil
}
func (*boundaryPostmortemDraftStub) Promote(_ context.Context, actor service.AuthenticatedUser, incidentID uint64) (model.PostmortemDraftPromoteResponse, error) {
	return model.PostmortemDraftPromoteResponse{
		Incident: model.Incident{ID: incidentID, IncidentKey: "INC-000001", Title: "Boundary", Severity: "p2", Status: "resolved", Source: "manual"},
		Draft:    model.PostmortemDraft{ID: 1, IncidentID: incidentID, OwnerUserID: actor.ID, Summary: "draft", Status: model.PostmortemDraftStatusPromoted},
	}, nil
}

type boundaryServiceSLOStub struct{}

func (*boundaryServiceSLOStub) List(context.Context, model.ServiceSLOListQuery) (model.ServiceSLOListResponse, error) {
	return model.ServiceSLOListResponse{Items: []model.ServiceSLOWithEvaluation{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}
func (*boundaryServiceSLOStub) Get(_ context.Context, id uint64) (model.ServiceSLOWithEvaluation, error) {
	return model.ServiceSLOWithEvaluation{
		ServiceSLO: model.ServiceSLO{ID: id, ResourceID: 1, Name: "Boundary SLO", SLIKind: model.SLIKindProbeAvailability, TargetValue: 99.9, WindowDays: 30, IsActive: true, Version: 1},
		Evaluation: model.ServiceSLOEvaluation{DataStatus: model.SLODataStatusInsufficientData, BudgetStatus: model.SLOBudgetStatusInsufficientData},
	}, nil
}
func (*boundaryServiceSLOStub) Create(_ context.Context, actor service.AuthenticatedUser, req model.ServiceSLOCreateRequest) (model.ServiceSLOWithEvaluation, error) {
	return model.ServiceSLOWithEvaluation{
		ServiceSLO: model.ServiceSLO{ID: 1, ResourceID: req.ResourceID, Name: req.Name, SLIKind: req.SLIKind, TargetValue: req.TargetValue, WindowDays: req.WindowDays, IsActive: true, Version: 1, CreatedByUserID: actor.ID, UpdatedByUserID: actor.ID},
		Evaluation: model.ServiceSLOEvaluation{DataStatus: model.SLODataStatusInsufficientData, BudgetStatus: model.SLOBudgetStatusInsufficientData},
	}, nil
}
func (*boundaryServiceSLOStub) Update(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.ServiceSLOPatchRequest) (model.ServiceSLOWithEvaluation, error) {
	return model.ServiceSLOWithEvaluation{
		ServiceSLO: model.ServiceSLO{ID: id, ResourceID: 1, Name: "Updated SLO", SLIKind: model.SLIKindProbeAvailability, TargetValue: 99.5, WindowDays: 30, IsActive: true, Version: 2, UpdatedByUserID: actor.ID},
		Evaluation: model.ServiceSLOEvaluation{DataStatus: model.SLODataStatusInsufficientData, BudgetStatus: model.SLOBudgetStatusInsufficientData},
	}, nil
}
func (*boundaryServiceSLOStub) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

type boundaryIMCallbackStub struct{}

func (*boundaryIMCallbackStub) ListConfigs(context.Context, service.AuthenticatedUser) ([]model.IMCallbackConfig, error) {
	return []model.IMCallbackConfig{}, nil
}
func (*boundaryIMCallbackStub) GetConfig(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.IMCallbackConfig, error) {
	return model.IMCallbackConfig{ID: id, CallbackKey: "imc_boundary", Name: "Boundary Slack", Provider: model.IMProviderSlack, ExpectedTenantID: "TBOUNDARY1", IsActive: true, Version: 1}, nil
}
func (*boundaryIMCallbackStub) CreateConfig(_ context.Context, _ service.AuthenticatedUser, req model.IMCallbackConfigCreateRequest) (model.IMCallbackConfig, error) {
	return model.IMCallbackConfig{ID: 1, CallbackKey: "imc_boundary", Name: req.Name, Provider: req.Provider, ExpectedTenantID: req.ExpectedTenantID, IsActive: true, Version: 1}, nil
}
func (*boundaryIMCallbackStub) UpdateConfig(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.IMCallbackConfigUpdateRequest) (model.IMCallbackConfig, error) {
	return model.IMCallbackConfig{ID: id, CallbackKey: "imc_boundary", Name: "Boundary Slack Updated", Provider: model.IMProviderSlack, ExpectedTenantID: "TBOUNDARY1", IsActive: true, Version: 2}, nil
}
func (*boundaryIMCallbackStub) DeleteConfig(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*boundaryIMCallbackStub) RewrapAll(context.Context, service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{PrimaryKeyID: "primary-v1"}, nil
}
func (*boundaryIMCallbackStub) ListIdentities(context.Context, service.AuthenticatedUser, *uint64, string) ([]model.UserIMIdentity, error) {
	return []model.UserIMIdentity{}, nil
}
func (*boundaryIMCallbackStub) CreateIdentity(_ context.Context, _ service.AuthenticatedUser, req model.UserIMIdentityCreateRequest) (model.UserIMIdentity, error) {
	return model.UserIMIdentity{ID: 1, UserID: req.UserID, Provider: req.Provider, ExternalTenantID: req.ExternalTenantID, ExternalUserID: req.ExternalUserID}, nil
}
func (*boundaryIMCallbackStub) DeleteIdentity(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*boundaryIMCallbackStub) ProcessCallback(context.Context, string, string, service.IMCallbackHeaders, []byte) (model.IMCallbackActionResult, error) {
	return model.IMCallbackActionResult{Status: "processed"}, nil
}

type boundaryCIIntegrationStub struct{}

func (*boundaryCIIntegrationStub) List(context.Context, service.AuthenticatedUser) ([]model.CIIntegration, error) {
	return []model.CIIntegration{}, nil
}
func (*boundaryCIIntegrationStub) Get(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.CIIntegration, error) {
	return model.CIIntegration{ID: id, IntegrationKey: "cii_boundary", Name: "Boundary CI", Provider: model.CIProviderGitHubActions, IsActive: true, Version: 1}, nil
}
func (*boundaryCIIntegrationStub) Create(_ context.Context, _ service.AuthenticatedUser, req model.CIIntegrationCreateRequest) (model.CIIntegrationWithSecret, error) {
	return model.CIIntegrationWithSecret{
		Integration: model.CIIntegration{ID: 1, IntegrationKey: "cii_boundary", Name: req.Name, Provider: req.Provider, IsActive: true, Version: 1},
		Secret:      "chci_boundary_secret_1234",
	}, nil
}
func (*boundaryCIIntegrationStub) Update(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.CIIntegrationUpdateRequest) (model.CIIntegration, error) {
	return model.CIIntegration{ID: id, IntegrationKey: "cii_boundary", Name: "Boundary CI Updated", Provider: model.CIProviderGitHubActions, IsActive: true, Version: 2}, nil
}
func (*boundaryCIIntegrationStub) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*boundaryCIIntegrationStub) RewrapAll(context.Context, service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{PrimaryKeyID: "primary-v1"}, nil
}
func (*boundaryCIIntegrationStub) ProcessWebhook(context.Context, string, string, service.CIWebhookHeaders, []byte) (model.CIWebhookReceiptResult, error) {
	return model.CIWebhookReceiptResult{Status: "recorded"}, nil
}

type boundaryKMSSecurityStub struct{}

func (*boundaryKMSSecurityStub) Status(context.Context, service.AuthenticatedUser) (model.KMSStatusResponse, error) {
	return model.KMSStatusResponse{Provider: "env", ActiveEnvelopeVersion: "cv1", PrimaryKeyID: "primary-v1", Healthy: true, Tables: []model.VaultTableSecretInventory{}}, nil
}
func (*boundaryKMSSecurityStub) SelfTest(context.Context, service.AuthenticatedUser) (model.KMSSelfTestResponse, error) {
	return model.KMSSelfTestResponse{Provider: "env", KeyID: "primary-v1", Passed: true, Message: "ok"}, nil
}
func (*boundaryKMSSecurityStub) RewrapAll(context.Context, service.AuthenticatedUser) (model.UnifiedVaultRewrapResult, error) {
	return model.UnifiedVaultRewrapResult{Provider: "env", ActiveEnvelopeVersion: "cv1", PrimaryKeyID: "primary-v1", Tables: []model.VaultTableRewrapResult{}}, nil
}

type boundaryComplianceStub struct{}

func (*boundaryComplianceStub) GetPosture(context.Context, service.AuthenticatedUser, string) (model.CompliancePostureResponse, error) {
	return model.CompliancePostureResponse{Window: "30d", AttestationNote: model.ComplianceAttestationNote, Controls: []model.ComplianceControlResult{}}, nil
}
func (*boundaryComplianceStub) ListExports(context.Context, service.AuthenticatedUser, int, int) (model.ComplianceEvidenceExportListResponse, error) {
	return model.ComplianceEvidenceExportListResponse{Items: []model.ComplianceEvidenceExportRecord{}, PageInfo: model.PageInfo{Page: 1, PageSize: 20}}, nil
}
func (*boundaryComplianceStub) ExportEvidencePack(context.Context, service.AuthenticatedUser, model.ComplianceEvidencePackRequest) (model.ComplianceEvidencePackOutput, error) {
	return model.ComplianceEvidencePackOutput{
		Record:   model.ComplianceEvidenceExportRecord{ID: 1, ExportKey: "exp-boundary", ArchiveSHA256: strings.Repeat("a", 64), ManifestSHA256: strings.Repeat("b", 64)},
		ZipBytes: []byte("PK\x05\x06\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"),
	}, nil
}

type boundaryScheduledJobStub struct{}

func (*boundaryScheduledJobStub) List(context.Context, service.AuthenticatedUser, model.ScheduledJobListQuery) (model.ScheduledJobListResponse, error) {
	return model.ScheduledJobListResponse{Items: []model.ScheduledJob{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}
func (*boundaryScheduledJobStub) Get(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.ScheduledJob, error) {
	return model.ScheduledJob{ID: id, Name: "Boundary Job", JobKind: model.ScheduledJobKindActiveHealthProbe, CronExpr: "*/5 * * * *", Timezone: "UTC", Enabled: true, Status: model.ScheduledJobStatusIdle, ConfigJSON: json.RawMessage("{}"), Version: 1}, nil
}
func (*boundaryScheduledJobStub) ListRuns(context.Context, service.AuthenticatedUser, uint64, model.ScheduledJobRunListQuery) (model.ScheduledJobRunListResponse, error) {
	return model.ScheduledJobRunListResponse{Items: []model.ScheduledJobRun{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}
func (*boundaryScheduledJobStub) Create(_ context.Context, actor service.AuthenticatedUser, req model.ScheduledJobCreateRequest) (model.ScheduledJob, error) {
	return model.ScheduledJob{ID: 1, Name: req.Name, JobKind: req.JobKind, CronExpr: req.CronExpr, Timezone: "UTC", Enabled: true, Status: model.ScheduledJobStatusIdle, ConfigJSON: json.RawMessage("{}"), Version: 1, CreatedByUserID: actor.ID}, nil
}
func (*boundaryScheduledJobStub) Update(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.ScheduledJobPatchRequest) (model.ScheduledJob, error) {
	u := actor.ID
	return model.ScheduledJob{ID: id, Name: "Updated Job", JobKind: model.ScheduledJobKindActiveHealthProbe, CronExpr: "*/5 * * * *", Timezone: "UTC", Enabled: true, Status: model.ScheduledJobStatusIdle, ConfigJSON: json.RawMessage("{}"), Version: 2, UpdatedByUserID: &u}, nil
}
func (*boundaryScheduledJobStub) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*boundaryScheduledJobStub) Trigger(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.ScheduledJobTriggerResponse, error) {
	return model.ScheduledJobTriggerResponse{JobID: id, Queued: true, ClaimableAt: time.Now().UTC()}, nil
}

type boundaryExpiryRadarStub struct{}

func (*boundaryExpiryRadarStub) List(context.Context, service.AuthenticatedUser, model.ExpiryRadarListQuery) (model.ExpiryRadarListResponse, error) {
	return model.ExpiryRadarListResponse{Items: []model.ExpiryRadarItem{}, PageInfo: model.NewPageInfo(1, 20, 0)}, nil
}

type boundaryDBHealthDigestStub struct{}

func (*boundaryDBHealthDigestStub) Preview(_ context.Context, _ service.AuthenticatedUser, lookbackHours int) (model.DBHealthDigestSummary, error) {
	return model.DBHealthDigestSummary{
		GeneratedAt:        time.Now().UTC(),
		LookbackHours:      lookbackHours,
		TopDegradedTargets: []model.DBHealthDigestDegradedTarget{},
		TopSlowQueries:     []model.DBHealthDigestSlowQuery{},
		MarkdownPreview:    "### ControlHub Daily Database Health Digest",
	}, nil
}

type boundaryStatusPageStub struct{}

func (*boundaryStatusPageStub) ListComponents(context.Context, service.AuthenticatedUser) (model.StatusPageComponentListResponse, error) {
	return model.StatusPageComponentListResponse{Items: []model.StatusPageComponent{}}, nil
}
func (*boundaryStatusPageStub) CreateComponent(_ context.Context, actor service.AuthenticatedUser, req model.StatusPageComponentCreateRequest) (model.StatusPageComponent, error) {
	now := time.Now().UTC()
	return model.StatusPageComponent{ID: 1, ResourceID: req.ResourceID, ResourceName: "svc-boundary", EnvironmentSlug: "prod", EnvironmentTier: "production", DisplayName: req.DisplayName, ComponentGroup: model.DefaultStatusComponentGroup, IsPublished: true, CreatedByUserID: actor.ID, CreatedAt: now, UpdatedAt: now}, nil
}
func (*boundaryStatusPageStub) UpdateComponent(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.StatusPageComponentPatchRequest) (model.StatusPageComponent, error) {
	now := time.Now().UTC()
	u := actor.ID
	return model.StatusPageComponent{ID: id, ResourceID: 1, ResourceName: "svc-boundary", EnvironmentSlug: "prod", EnvironmentTier: "production", DisplayName: "Updated", ComponentGroup: model.DefaultStatusComponentGroup, IsPublished: true, CreatedByUserID: 1, UpdatedByUserID: &u, CreatedAt: now, UpdatedAt: now}, nil
}
func (*boundaryStatusPageStub) DeleteComponent(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*boundaryStatusPageStub) ListIncidentUpdates(context.Context, service.AuthenticatedUser, uint64) (model.IncidentStatusUpdateListResponse, error) {
	return model.IncidentStatusUpdateListResponse{Items: []model.IncidentStatusUpdate{}}, nil
}
func (*boundaryStatusPageStub) CreateIncidentUpdate(_ context.Context, actor service.AuthenticatedUser, incidentID uint64, req model.IncidentStatusUpdateCreateRequest) (model.IncidentStatusUpdate, error) {
	now := time.Now().UTC()
	return model.IncidentStatusUpdate{ID: 1, IncidentID: incidentID, StatusPhase: req.StatusPhase, ImpactLevel: req.ImpactLevel, Headline: req.Headline, Message: req.Message, IsPublished: true, AuthorUserID: actor.ID, CreatedAt: now, UpdatedAt: now}, nil
}
func (*boundaryStatusPageStub) UpdateIncidentUpdate(_ context.Context, actor service.AuthenticatedUser, incidentID, updateID uint64, _ model.IncidentStatusUpdatePatchRequest) (model.IncidentStatusUpdate, error) {
	now := time.Now().UTC()
	u := actor.ID
	return model.IncidentStatusUpdate{ID: updateID, IncidentID: incidentID, StatusPhase: model.StatusUpdatePhaseMonitoring, ImpactLevel: model.StatusUpdateImpactMinor, Headline: "Updated", Message: "Updated", IsPublished: true, AuthorUserID: 1, UpdatedByUserID: &u, CreatedAt: now, UpdatedAt: now}, nil
}
func (*boundaryStatusPageStub) GetOverview(context.Context, service.AuthenticatedUser) (model.StatusOverviewResponse, error) {
	return model.StatusOverviewResponse{
		OverallStatus:      model.StatusPageStatusOperational,
		GeneratedAt:        time.Now().UTC(),
		Groups:             []model.StatusOverviewComponentGroup{},
		ActiveIncidents:    []model.StatusOverviewIncident{},
		RecentIncidents:    []model.StatusOverviewIncident{},
		MaintenanceWindows: []model.StatusOverviewMaintenanceWindow{},
	}, nil
}

type boundarySQLPrecheckStub struct{}

func (*boundarySQLPrecheckStub) LintPreview(_ context.Context, _ service.AuthenticatedUser, req model.SQLLintRequest) (model.SQLLintResponse, error) {
	return model.SQLLintResponse{
		Engine:         req.Engine,
		SQLSHA256:      strings.Repeat("a", 64),
		StatementCount: 1,
		RiskLevel:      "low",
		Findings:       []model.SQLPrecheckFinding{},
	}, nil
}
func (*boundarySQLPrecheckStub) List(_ context.Context, _ uint64, page, pageSize int) (model.ChangeSQLPrecheckListResponse, error) {
	p, ps := model.NormalizePagination(page, pageSize)
	return model.ChangeSQLPrecheckListResponse{Items: []model.ChangeSQLPrecheck{}, PageInfo: model.NewPageInfo(p, ps, 0)}, nil
}
func (*boundarySQLPrecheckStub) Get(_ context.Context, changeID, precheckID uint64) (model.ChangeSQLPrecheck, error) {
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
		CreatedAt:        time.Now().UTC(),
	}, nil
}
func (*boundarySQLPrecheckStub) Attach(_ context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLPrecheckCreateRequest) (model.ChangeSQLPrecheck, error) {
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
		CreatedAt:        time.Now().UTC(),
	}, nil
}

type boundaryTeamSnippetStub struct{}

func (*boundaryTeamSnippetStub) List(_ context.Context, q model.TeamSQLSnippetListQuery) (model.TeamSQLSnippetListResponse, error) {
	p, ps := model.NormalizePagination(q.Page, q.PageSize)
	return model.TeamSQLSnippetListResponse{Items: []model.TeamSQLSnippet{}, PageInfo: model.NewPageInfo(p, ps, 0)}, nil
}
func (*boundaryTeamSnippetStub) Get(_ context.Context, id uint64) (model.TeamSQLSnippet, error) {
	now := time.Now().UTC()
	teamID := uint64(1)
	return model.TeamSQLSnippet{ID: id, Name: "Boundary Snippet", EngineType: model.SnippetEngineMySQL, Statement: "SELECT 1", Tags: []string{}, OwningTeamID: &teamID, Version: 1, CreatedByUserID: 1, CreatedAt: now, UpdatedAt: now}, nil
}
func (*boundaryTeamSnippetStub) Create(_ context.Context, actor service.AuthenticatedUser, req model.TeamSQLSnippetCreateRequest) (model.TeamSQLSnippet, error) {
	now := time.Now().UTC()
	return model.TeamSQLSnippet{ID: 1, Name: req.Name, EngineType: req.EngineType, Statement: req.Statement, Tags: []string{}, IsGlobal: req.IsGlobal, OwningTeamID: req.OwningTeamID, Version: 1, CreatedByUserID: actor.ID, CreatedAt: now, UpdatedAt: now}, nil
}
func (*boundaryTeamSnippetStub) Update(_ context.Context, actor service.AuthenticatedUser, id uint64, req model.TeamSQLSnippetPatchRequest) (model.TeamSQLSnippet, error) {
	now := time.Now().UTC()
	teamID := uint64(1)
	u := actor.ID
	return model.TeamSQLSnippet{ID: id, Name: "Boundary Snippet v2", EngineType: model.SnippetEngineMySQL, Statement: "SELECT 1", Tags: []string{}, OwningTeamID: &teamID, Version: req.ExpectedVersion + 1, CreatedByUserID: 1, UpdatedByUserID: &u, CreatedAt: now, UpdatedAt: now}, nil
}
func (*boundaryTeamSnippetStub) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

type boundaryDBDiagnosticsStub struct{}

func (*boundaryDBDiagnosticsStub) ListCredentials(context.Context, service.AuthenticatedUser) (model.DBDiagCredentialListResponse, error) {
	return model.DBDiagCredentialListResponse{Items: []model.DBDiagCredential{}}, nil
}
func (*boundaryDBDiagnosticsStub) CreateCredential(_ context.Context, actor service.AuthenticatedUser, req model.DBDiagCredentialCreateRequest) (model.DBDiagCredential, error) {
	now := time.Now().UTC()
	return model.DBDiagCredential{ID: 1, Name: req.Name, Engine: req.Engine, CredentialKind: req.CredentialKind, KeyID: "k1", Version: 1, CreatedByUserID: actor.ID, RotatedAt: now, CreatedAt: now, UpdatedAt: now}, nil
}
func (*boundaryDBDiagnosticsStub) UpdateCredential(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DBDiagCredentialUpdateRequest) (model.DBDiagCredential, error) {
	now := time.Now().UTC()
	u := actor.ID
	return model.DBDiagCredential{ID: id, Name: "boundary-mysql-ro-v2", Engine: model.DBDiagEngineMySQL, CredentialKind: model.DBDiagCredKindDiagnosticRO, KeyID: "k1", Version: 2, CreatedByUserID: 1, UpdatedByUserID: &u, RotatedAt: now, CreatedAt: now, UpdatedAt: now}, nil
}
func (*boundaryDBDiagnosticsStub) DeleteCredential(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*boundaryDBDiagnosticsStub) TestCredential(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.DBDiagCredentialTestResult, error) {
	return model.DBDiagCredentialTestResult{CredentialID: id, Reachable: true, Flavor: model.DBDiagFlavorMySQL80, Version: "8.0.40", Capabilities: model.UnknownDBDiagCapabilities(), Warnings: []string{}, TestedAt: time.Now().UTC()}, nil
}
func (*boundaryDBDiagnosticsStub) ListTargets(context.Context, service.AuthenticatedUser) (model.DBDiagTargetListResponse, error) {
	return model.DBDiagTargetListResponse{Items: []model.DBDiagTarget{}}, nil
}
func (*boundaryDBDiagnosticsStub) CreateTarget(_ context.Context, actor service.AuthenticatedUser, req model.DBDiagTargetCreateRequest) (model.DBDiagTarget, error) {
	now := time.Now().UTC()
	return model.DBDiagTarget{ID: 1, ResourceID: req.ResourceID, ResourceName: "orders-mysql", EnvironmentID: 1, EnvironmentName: "prod", EnvironmentTier: model.EnvironmentTierProduction, TargetGeneration: 1, Engine: req.Engine, BoundHost: "10.0.0.10", BoundPort: 3306, DiagCredentialID: req.DiagCredentialID, DiagCredentialName: "boundary-mysql-ro", MonitoredReplicaResourceIDs: []uint64{}, Thresholds: model.DefaultDBDiagThresholds(), Enabled: true, Version: 1, CreatedByUserID: actor.ID, CreatedAt: now, UpdatedAt: now}, nil
}
func (*boundaryDBDiagnosticsStub) UpdateTarget(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DBDiagTargetUpdateRequest) (model.DBDiagTarget, error) {
	now := time.Now().UTC()
	u := actor.ID
	return model.DBDiagTarget{ID: id, ResourceID: 22, ResourceName: "orders-mysql", EnvironmentID: 1, EnvironmentName: "prod", EnvironmentTier: model.EnvironmentTierProduction, TargetGeneration: 1, Engine: model.DBDiagEngineMySQL, BoundHost: "10.0.0.10", BoundPort: 3306, DiagCredentialID: 1, DiagCredentialName: "boundary-mysql-ro", MonitoredReplicaResourceIDs: []uint64{}, Thresholds: model.DefaultDBDiagThresholds(), Enabled: true, Version: 2, CreatedByUserID: 1, UpdatedByUserID: &u, CreatedAt: now, UpdatedAt: now}, nil
}
func (*boundaryDBDiagnosticsStub) DeleteTarget(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*boundaryDBDiagnosticsStub) GetOverview(_ context.Context, _ service.AuthenticatedUser, resourceID uint64) (model.DBDiagOverviewResponse, error) {
	return model.DBDiagOverviewResponse{
		ResourceID: resourceID, ResourceName: "orders-mysql", TargetGeneration: 1, Engine: model.DBDiagEngineMySQL,
		ServerFlavor: model.DBDiagFlavorMySQL80, ServerVersion: "8.0.40", Status: model.DBDiagStatusHealthy,
		CapturedAt: time.Now().UTC(), Capabilities: model.UnknownDBDiagCapabilities(),
		Locks:       model.DBDiagLockSummary{Status: model.DBDiagCapAvailable, Sessions: []model.DBDiagSessionItem{}, BlockingWaits: []model.DBDiagLockWaitEdge{}, MetadataLockWaits: []model.DBDiagMetadataLockItem{}},
		Replication: model.DBDiagReplicationSummary{Status: model.DBDiagCapAvailable, Role: model.DBDiagRoleStandalone, Channels: []model.DBDiagReplicaChannel{}, GroupMembers: []model.DBDiagGroupReplicationMember{}},
		Deadlocks:   model.DBDiagDeadlocksSummary{Status: model.DBDiagCapAvailable},
		SlowDigests: model.DBDiagSlowDigestsSummary{Status: model.DBDiagCapAvailable, Items: []model.DBDiagSlowDigestItem{}},
	}, nil
}
func (*boundaryDBDiagnosticsStub) GetHistory(_ context.Context, _ service.AuthenticatedUser, resourceID uint64, page, pageSize int) (model.DBDiagHistoryResponse, error) {
	p, ps := model.NormalizePagination(page, pageSize)
	return model.DBDiagHistoryResponse{ResourceID: resourceID, TargetGeneration: 1, Items: []model.DBDiagSnapshotRecord{}, PageInfo: model.NewPageInfo(p, ps, 0)}, nil
}
func (*boundaryDBDiagnosticsStub) ExecuteRemediation(_ context.Context, actor service.AuthenticatedUser, resourceID uint64, req model.DBRemediationCreateRequest) (model.DBRemediationAction, error) {
	now := time.Now().UTC()
	oc := "delivered"
	return model.DBRemediationAction{
		ID: 1, ActionKey: "REM-000001", IdempotencyKey: req.IdempotencyKey, ResourceID: resourceID,
		TargetGeneration: 1, Engine: model.DBDiagEngineMySQL, ActionKind: req.ActionKind,
		TargetSessionRef: "42", FingerprintJSON: json.RawMessage(`{"sessionId":"42"}`), Reason: req.Reason,
		ActorUserID: actor.ID, StepUpProofRef: "totp:1:0123456789abcdef", Status: model.DBRemStatusDelivered,
		OutcomeCode: &oc, OutcomeSummary: "delivered", CreatedAt: now, UpdatedAt: now,
	}, nil
}
func (*boundaryDBDiagnosticsStub) ListRemediations(_ context.Context, _ service.AuthenticatedUser, resourceID uint64, page, pageSize int) (model.DBRemediationListResponse, error) {
	p, ps := model.NormalizePagination(page, pageSize)
	return model.DBRemediationListResponse{ResourceID: resourceID, TargetGeneration: 1, Items: []model.DBRemediationAction{}, PageInfo: model.NewPageInfo(p, ps, 0)}, nil
}
func (*boundaryDBDiagnosticsStub) GetSlowQueriesTop(_ context.Context, _ service.AuthenticatedUser, resourceID uint64, sortBy, schemaFilter string, limit int, _ bool) (model.DBSlowQueryTopResponse, error) {
	return model.DBSlowQueryTopResponse{
		ResourceID: resourceID, ResourceName: "orders-mysql", TargetGeneration: 1, Engine: model.DBDiagEngineMySQL,
		ServerFlavor: model.DBDiagFlavorMySQL80, ServerVersion: "8.0.40", CapturedAt: time.Now().UTC(),
		CapabilityStatus: model.DBDiagCapAvailable, SortBy: sortBy, SchemaFilter: schemaFilter, Limit: limit,
		Items: []model.DBSlowQueryTopItem{},
	}, nil
}
func (*boundaryDBDiagnosticsStub) GetSlowQueriesTrends(_ context.Context, _ service.AuthenticatedUser, resourceID uint64, hours int, digestFilter, schemaFilter string) (model.DBSlowQueryTrendsResponse, error) {
	return model.DBSlowQueryTrendsResponse{
		ResourceID: resourceID, TargetGeneration: 1, Engine: model.DBDiagEngineMySQL,
		Hours: hours, DigestFilter: digestFilter, SchemaFilter: schemaFilter,
		Points: []model.DBSlowQueryTrendPoint{},
	}, nil
}
func (*boundaryDBDiagnosticsStub) GetPGMaintenanceAdvisor(_ context.Context, _ service.AuthenticatedUser, resourceID uint64) (model.PGMaintenanceAdvisorResponse, error) {
	return model.PGMaintenanceAdvisorResponse{
		DatabaseID:      resourceID,
		DatabaseName:    "orders_pg",
		Engine:          model.DBDiagEnginePostgreSQL,
		CollectedAt:     time.Now().UTC(),
		Tables:          []model.PGTableMaintenanceItem{},
		UnusedIndexes:   []model.PGUnusedIndexItem{},
		SeqScanHotspots: []model.PGSeqScanHotspotItem{},
	}, nil
}
func (*boundaryDBDiagnosticsStub) CreateSlowQueryIndexDraft(_ context.Context, actor service.AuthenticatedUser, resourceID uint64, req model.DBSlowQueryDraftIndexRequest) (model.DBSlowQueryDraftIndexResponse, error) {
	now := time.Now().UTC()
	resID := resourceID
	return model.DBSlowQueryDraftIndexResponse{
		Change: model.ChangeRequest{
			ID: 1, Title: "Slow query index draft", ChangeType: model.ChangeTypeDatabaseDDL,
			ExecutionKind: model.ChangeExecutionKindManagedSQL, RiskLevel: model.ChangeRiskMedium,
			Status: model.ChangeStatusDraft, ResourceID: &resID, RequesterUserID: actor.ID,
			CreatedAt: now, UpdatedAt: now,
		},
		Precheck: model.ChangeSQLPrecheck{
			ID: 1, ChangeRequestID: 1, Engine: model.DBDiagEngineMySQL, DatabaseName: req.DatabaseName,
			SQLText: req.SQL, SQLSHA256: strings.Repeat("a", 64), StatementCount: 1,
			RiskLevel: "medium", LiveCheckStatus: model.LiveCheckStatusNotRequested, CreatedAt: now,
		},
		ReviewPath:             "/changes/1",
		SuggestedExecutionMode: model.SQLExecModeMySQLInplace,
	}, nil
}
func (*boundaryDBDiagnosticsStub) GetWorkloadAttribution(_ context.Context, _ *service.AuthenticatedUser, resourceID uint64, q model.DBWorkloadQuery) (model.DBWorkloadAttributionResponse, error) {
	now := time.Now().UTC()
	return model.DBWorkloadAttributionResponse{
		ResourceID:             resourceID,
		ResourceName:           "orders-mysql",
		Engine:                 model.DBDiagEngineMySQL,
		TargetGeneration:       1,
		Window:                 q.Window,
		From:                   now.Add(-time.Hour),
		To:                     now,
		Op:                     model.DBWorkloadOpAll,
		Metric:                 model.DBWorkloadMetricRowsAffected,
		CapabilityStatus:       model.DBWorkloadCapAvailable,
		Series:                 []model.DBWorkloadTableSeries{},
		ReplicationLagSeries:   []model.DBWorkloadReplicationLagPoint{},
		TimelineMarkers:        []model.DBWorkloadTimelineMarker{},
		Tables:                 []model.DBWorkloadTableSummary{},
		ReplicationLagCulprits: []model.DBWorkloadLagCulprit{},
	}, nil
}
func (*boundaryDBDiagnosticsStub) GetFleetHealthSummary(_ context.Context, _ *service.AuthenticatedUser, _ *uint64, _ string) (model.DBFleetHealthSummaryResponse, error) {
	return model.DBFleetHealthSummaryResponse{
		GeneratedAt: time.Now().UTC(),
		Items:       []model.DBFleetHealthSummaryItem{},
	}, nil
}
func (*boundaryDBDiagnosticsStub) GetHealthProfile(_ context.Context, _ *service.AuthenticatedUser, resourceID uint64, _ bool) (model.DBHealthProfileResponse, error) {
	now := time.Now().UTC()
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
func (*boundaryDBDiagnosticsStub) GetTableLifecycle(_ context.Context, _ *service.AuthenticatedUser, resourceID uint64, q model.DBTableLifecycleQuery) (model.DBTableLifecycleResponse, error) {
	resp := model.DBTableLifecycleResponse{
		ResourceID: resourceID, ResourceName: "orders-mysql", Engine: model.DBDiagEngineMySQL, TargetGeneration: 1,
		DatabaseName: q.Database, TableName: q.Table, Days: q.Days, CapabilityStatus: model.DBHealthCapAvailable,
	}
	model.NormalizeDBTableLifecycleResponse(&resp)
	return resp, nil
}
func (*boundaryDBDiagnosticsStub) ListHealthScoringPolicies(_ context.Context, _ service.AuthenticatedUser) (model.DBHealthScoringPolicyListResponse, error) {
	return model.DBHealthScoringPolicyListResponse{
		Items: []model.DBHealthScoringPolicy{},
		BuiltInDefault: model.DBHealthScoringPolicyTemplate{
			ScopeKey:   model.DBHealthPolicyScopeDefault,
			Weights:    model.DefaultDBHealthScoringWeights(),
			Thresholds: model.DefaultDBHealthScoringThresholds(),
		},
	}, nil
}
func (*boundaryDBDiagnosticsStub) UpsertHealthScoringPolicy(_ context.Context, actor service.AuthenticatedUser, scopeKey string, req model.DBHealthScoringPolicyUpsertRequest) (model.DBHealthScoringPolicy, error) {
	now := time.Now().UTC()
	uid := actor.ID
	return model.DBHealthScoringPolicy{
		ID: 1, ScopeKey: scopeKey, Weights: req.Weights, Thresholds: req.Thresholds,
		UpdatedByUserID: &uid, Version: 1, CreatedAt: now, UpdatedAt: now,
	}, nil
}
func (*boundaryDBDiagnosticsStub) DeleteHealthScoringPolicy(_ context.Context, _ service.AuthenticatedUser, _ string) error {
	return nil
}

type boundaryIncidentForensicsStub struct{}

func (*boundaryIncidentForensicsStub) GetIncidentForensics(_ context.Context, _ *service.AuthenticatedUser, incidentID uint64, _ *uint64) (model.IncidentForensicsResponse, error) {
	return model.IncidentForensicsResponse{
		IncidentID:       incidentID,
		CanManualCapture: true,
		History:          []model.IncidentForensicsHistoryItem{},
	}, nil
}
func (*boundaryIncidentForensicsStub) CaptureManual(_ context.Context, _ service.AuthenticatedUser, incidentID uint64) (model.IncidentForensicsCaptureResponse, error) {
	now := time.Now().UTC()
	return model.IncidentForensicsCaptureResponse{
		Snapshot: model.IncidentForensicsSnapshot{
			ID:             1,
			IncidentID:     incidentID,
			Engine:         model.DBDiagEngineMySQL,
			TriggerSource:  model.ForensicsTriggerManual,
			CaptureStatus:  model.ForensicsStatusSucceeded,
			CapturedAt:     now,
			RCAConclusions: []model.ForensicsRCAConclusion{},
			Snapshot: model.ForensicsSnapshotPayload{
				OverviewStatus:    "healthy",
				SessionStates:     []model.ForensicsSessionStateItem{},
				RootBlockers:      []model.ForensicsRootBlocker{},
				LongTransactions:  []model.ForensicsLongTransaction{},
				WriteStormTables:  []model.ForensicsWriteStormTable{},
				CorrelatedChanges: []model.ForensicsCorrelatedChange{},
			},
		},
	}, nil
}

type boundaryDBExecCredentialStub struct{}

func (*boundaryDBExecCredentialStub) ListCredentials(context.Context, service.AuthenticatedUser) (model.DBExecCredentialListResponse, error) {
	return model.DBExecCredentialListResponse{Items: []model.DBExecCredential{}}, nil
}
func (*boundaryDBExecCredentialStub) ListScopedCredentials(context.Context, service.AuthenticatedUser, *uint64) (model.DBExecCredentialSummaryListResponse, error) {
	return model.DBExecCredentialSummaryListResponse{Items: []model.DBExecCredentialSummary{}}, nil
}
func (*boundaryDBExecCredentialStub) CreateCredential(_ context.Context, actor service.AuthenticatedUser, req model.DBExecCredentialCreateRequest) (model.DBExecCredential, error) {
	now := time.Now().UTC()
	return model.DBExecCredential{ID: 1, Name: req.Name, ResourceID: req.ResourceID, Engine: req.Engine, BoundHost: "10.0.0.10", BoundPort: 3306, AllowedDatabases: req.AllowedDatabases, AllowedModes: req.AllowedModes, MaxDMLRowsPerChange: 50000, KeyID: "k1", Enabled: true, Version: 1, PolicyVersion: 1, CreatedByUserID: actor.ID, RotatedAt: now, CreatedAt: now, UpdatedAt: now}, nil
}
func (*boundaryDBExecCredentialStub) UpdateCredential(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DBExecCredentialUpdateRequest) (model.DBExecCredential, error) {
	now := time.Now().UTC()
	u := actor.ID
	return model.DBExecCredential{ID: id, Name: "boundary-orders-rw-v2", ResourceID: 22, Engine: model.DBExecEngineMySQL, BoundHost: "10.0.0.10", BoundPort: 3306, AllowedDatabases: []string{"appdb"}, AllowedModes: []string{model.SQLExecModeDMLSingleTX}, MaxDMLRowsPerChange: 50000, KeyID: "k1", Enabled: true, Version: 2, PolicyVersion: 1, CreatedByUserID: 1, UpdatedByUserID: &u, RotatedAt: now, CreatedAt: now, UpdatedAt: now}, nil
}
func (*boundaryDBExecCredentialStub) DeleteCredential(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*boundaryDBExecCredentialStub) TestCredential(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.DBExecCredentialTestResult, error) {
	return model.DBExecCredentialTestResult{CredentialID: id, Reachable: true, Engine: model.DBExecEngineMySQL, ServerFlavor: "mysql", EngineVersion: "8.0.40", BoundHost: "10.0.0.10", BoundPort: 3306, TestedAt: time.Now().UTC()}, nil
}

type boundarySQLExecPlanStub struct{}

func (*boundarySQLExecPlanStub) List(_ context.Context, _ uint64, page, pageSize int) (model.ChangeSQLExecutionPlanListResponse, error) {
	p, ps := model.NormalizePagination(page, pageSize)
	return model.ChangeSQLExecutionPlanListResponse{Items: []model.ChangeSQLExecutionPlan{}, PageInfo: model.NewPageInfo(p, ps, 0)}, nil
}
func (*boundarySQLExecPlanStub) CompileAndAttach(_ context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionPlanCreateRequest) (model.ChangeSQLExecutionPlan, error) {
	now := time.Now().UTC()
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

type boundarySQLExecStub struct{}

func (*boundarySQLExecStub) GetExecution(_ context.Context, changeID uint64) (model.ChangeSQLExecution, error) {
	now := time.Now().UTC()
	return model.ChangeSQLExecution{
		ID: 1, ExecutionKey: "SQE-2026-000001", ChangeRequestID: changeID, PlanID: 1, PrecheckID: 1,
		TargetResourceID: 22, CanonicalDBKey: "appdb", Status: model.SQLExecStatusQueued,
		ExecCredentialID: 1, ExecCredentialPolicyVersion: 1, Engine: model.DBExecEngineMySQL, ExecutionMode: model.SQLExecModeDMLSingleTX,
		InitiatedByUserID: 7, ControlSignal: model.SQLExecSignalNone, Version: 1, CreatedAt: now, UpdatedAt: now, Steps: []model.ChangeSQLExecutionStep{},
	}, nil
}
func (*boundarySQLExecStub) AdmitExecution(_ context.Context, actor service.AuthenticatedUser, changeID uint64, _ model.ChangeSQLExecutionAdmitRequest) (model.ChangeSQLExecution, error) {
	now := time.Now().UTC()
	return model.ChangeSQLExecution{
		ID: 1, ExecutionKey: "SQE-2026-000001", ChangeRequestID: changeID, PlanID: 1, PrecheckID: 1,
		TargetResourceID: 22, CanonicalDBKey: "appdb", Status: model.SQLExecStatusQueued,
		ExecCredentialID: 1, ExecCredentialPolicyVersion: 1, Engine: model.DBExecEngineMySQL, ExecutionMode: model.SQLExecModeDMLSingleTX,
		InitiatedByUserID: actor.ID, ControlSignal: model.SQLExecSignalNone, Version: 1, CreatedAt: now, UpdatedAt: now, Steps: []model.ChangeSQLExecutionStep{},
	}, nil
}
func (*boundarySQLExecStub) ScheduleExecution(_ context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionScheduleRequest) (model.ChangeRequest, error) {
	now := time.Now().UTC()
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
func (*boundarySQLExecStub) CancelScheduledExecution(_ context.Context, actor service.AuthenticatedUser, changeID uint64, _ model.ChangeSQLExecutionScheduleCancelRequest) (model.ChangeRequest, error) {
	now := time.Now().UTC()
	return model.ChangeRequest{
		ID: changeID, ChangeKey: "CHG-000001", Title: "Boundary Change", Status: model.ChangeStatusApproved,
		ExecutionKind: model.ChangeExecutionKindManagedSQL, RequesterUserID: actor.ID, Version: 3, CreatedAt: now, UpdatedAt: now,
		ScheduledExecution: &model.ChangeScheduledExecutionSummary{Status: model.ChangeScheduleStatusCancelled},
	}, nil
}
func (*boundarySQLExecStub) ReconcileExecution(_ context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionReconcileRequest) (model.ChangeSQLExecution, error) {
	now := time.Now().UTC()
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
func (*boundarySQLExecStub) ControlExecution(_ context.Context, _ service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionControlRequest) (model.ChangeSQLExecution, error) {
	now := time.Now().UTC()
	return model.ChangeSQLExecution{
		ID: 1, ExecutionKey: "SQE-2026-000001", ChangeRequestID: changeID, PlanID: 1, PrecheckID: 1,
		TargetResourceID: 22, CanonicalDBKey: "appdb", Status: model.SQLExecStatusPaused,
		ExecCredentialID: 1, ExecCredentialPolicyVersion: 1, Engine: model.DBExecEngineMySQL, ExecutionMode: model.SQLExecModeDMLBatched,
		InitiatedByUserID: 7, ControlSignal: req.Action, SignalSeq: 1, Version: 2, CreatedAt: now, UpdatedAt: now, Steps: []model.ChangeSQLExecutionStep{},
	}, nil
}
func (*boundarySQLExecStub) RollbackExecution(_ context.Context, _ service.AuthenticatedUser, changeID uint64, _ model.ChangeSQLExecutionRollbackRequest) (model.ChangeSQLExecutionRollbackResponse, error) {
	now := time.Now().UTC()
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
func (*boundarySQLExecStub) ApproveCutover(_ context.Context, _ service.AuthenticatedUser, changeID uint64, _ model.ChangeSQLExecutionCutoverRequest) (model.ChangeSQLExecution, error) {
	now := time.Now().UTC()
	return model.ChangeSQLExecution{
		ID: 1, ExecutionKey: "SQE-2026-000001", ChangeRequestID: changeID, PlanID: 1, PrecheckID: 1,
		TargetResourceID: 22, CanonicalDBKey: "appdb", Status: model.SQLExecStatusAwaitingCutover,
		ExecCredentialID: 1, ExecCredentialPolicyVersion: 1, Engine: model.DBExecEngineMySQL, ExecutionMode: model.SQLExecModeMySQLGhost,
		InitiatedByUserID: 7, ControlSignal: model.SQLExecSignalApproveCutover, SignalSeq: 1, Version: 2, CreatedAt: now, UpdatedAt: now, Steps: []model.ChangeSQLExecutionStep{},
	}, nil
}
func (*boundarySQLExecStub) RequestFlashbackPlan(_ context.Context, _ service.AuthenticatedUser, _ uint64) (model.ChangeSQLExecutionFlashbackPlanResponse, error) {
	return model.ChangeSQLExecutionFlashbackPlanResponse{ExecutionID: 1, ExecutionKey: "SQE-2026-000001", Status: "queued"}, nil
}

type boundaryDBDDLRunnerStub struct{}

func (*boundaryDBDDLRunnerStub) ListRunners(context.Context, service.AuthenticatedUser) (model.DBDDLRunnerListResponse, error) {
	return model.DBDDLRunnerListResponse{Items: []model.DBDDLRunner{}}, nil
}
func (*boundaryDBDDLRunnerStub) CreateRunner(_ context.Context, actor service.AuthenticatedUser, req model.DBDDLRunnerCreateRequest) (model.DBDDLRunnerIssueResponse, error) {
	now := time.Now().UTC()
	return model.DBDDLRunnerIssueResponse{
		Runner: model.DBDDLRunner{ID: 1, Name: req.Name, RunnerKey: "DDLRUN-000001", AllowedResourceIDs: req.AllowedResourceIDs, AllowedModes: req.AllowedModes, Status: model.DDLRunnerStatusActive, Version: 1, CreatedByUserID: actor.ID, CreatedAt: now, UpdatedAt: now},
		Token:  "chdr_" + strings.Repeat("a", 64),
	}, nil
}
func (*boundaryDBDDLRunnerStub) UpdateRunner(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DBDDLRunnerUpdateRequest) (model.DBDDLRunner, error) {
	now := time.Now().UTC()
	u := actor.ID
	return model.DBDDLRunner{ID: id, Name: "boundary-ghost-runner", RunnerKey: "DDLRUN-000001", AllowedResourceIDs: []uint64{22}, AllowedModes: []string{model.DDLRunnerModeMySQLGhost}, Status: model.DDLRunnerStatusDraining, Version: 2, CreatedByUserID: 1, UpdatedByUserID: &u, CreatedAt: now, UpdatedAt: now}, nil
}
func (*boundaryDBDDLRunnerStub) RotateToken(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.DBDDLRunnerRotateTokenRequest) (model.DBDDLRunnerIssueResponse, error) {
	now := time.Now().UTC()
	exp := now.Add(15 * time.Minute)
	return model.DBDDLRunnerIssueResponse{
		Runner:                 model.DBDDLRunner{ID: id, Name: "boundary-ghost-runner", RunnerKey: "DDLRUN-000001", AllowedResourceIDs: []uint64{22}, AllowedModes: []string{model.DDLRunnerModeMySQLGhost}, Status: model.DDLRunnerStatusActive, Version: 2, CreatedByUserID: 1, CreatedAt: now, UpdatedAt: now},
		Token:                  "chdr_" + strings.Repeat("b", 64),
		PreviousTokenExpiresAt: &exp,
	}, nil
}
func (*boundaryDBDDLRunnerStub) DeleteRunner(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*boundaryDBDDLRunnerStub) AuthenticateRunner(context.Context, string, string) (model.DBDDLRunner, error) {
	return model.DBDDLRunner{}, service.ErrDDLRunnerUnauthorized
}
func (*boundaryDBDDLRunnerStub) RecordHeartbeat(_ context.Context, r model.DBDDLRunner, _ model.DDLRunnerHeartbeatRequest) (model.DDLRunnerHeartbeatResponse, error) {
	return model.DDLRunnerHeartbeatResponse{RunnerID: r.ID, RunnerKey: r.RunnerKey, Status: r.Status, LastHeartbeatAt: time.Now().UTC()}, nil
}
func (*boundaryDBDDLRunnerStub) ClaimJob(context.Context, model.DBDDLRunner) (model.DDLRunnerClaimedJob, error) {
	return model.DDLRunnerClaimedJob{Claimed: false}, nil
}
func (*boundaryDBDDLRunnerStub) RenewLease(context.Context, model.DBDDLRunner, uint64, model.DDLRunnerLeaseRequest) (model.DDLRunnerLeaseResponse, error) {
	return model.DDLRunnerLeaseResponse{Renewed: true, LeaseExpiresAt: time.Now().UTC().Add(90 * time.Second), ControlSignal: model.SQLExecSignalNone}, nil
}
func (*boundaryDBDDLRunnerStub) CompleteJob(_ context.Context, _ model.DBDDLRunner, execID uint64, req model.DDLRunnerCompleteRequest) (model.DDLRunnerCompleteResponse, error) {
	return model.DDLRunnerCompleteResponse{ExecutionID: execID, Status: req.Outcome}, nil
}

type boundarySchemaDiffStub struct{}

func (*boundarySchemaDiffStub) Compare(context.Context, service.AuthenticatedUser, model.SchemaDiffRequest) (model.SchemaDiffResponse, error) {
	return model.SchemaDiffResponse{ContractVersion: "v1", EngineFamily: "mysql", DiffSHA256: strings.Repeat("a", 64)}, nil
}

func (*boundarySchemaDiffStub) CreateManagedChange(context.Context, service.AuthenticatedUser, model.SchemaDiffCreateChangeRequest) (model.SchemaDiffCreateChangeResponse, error) {
	return model.SchemaDiffCreateChangeResponse{
		Change:                 model.ChangeRequest{ID: 1, ChangeKey: "CHG-2026-000001", Status: model.ChangeStatusDraft, ExecutionKind: model.ChangeExecutionKindManagedSQL},
		Precheck:               model.ChangeSQLPrecheck{ID: 1},
		SuggestedExecutionMode: model.SQLExecModeMySQLInplace,
		DiffSHA256:             strings.Repeat("a", 64),
	}, nil
}

type boundaryDisclosureDiscoveryStub struct{}

func (*boundaryDisclosureDiscoveryStub) Discover(context.Context, service.AuthenticatedUser, model.DisclosureDiscoveryRequest) (model.DisclosureDiscoveryResponse, error) {
	return model.DisclosureDiscoveryResponse{RuleVersion: "v1", TargetResourceID: 22, Engine: "mysql", DatabaseName: "orders", ScanSHA256: strings.Repeat("a", 64)}, nil
}

func (*boundaryDisclosureDiscoveryStub) ApplySuggestions(context.Context, service.AuthenticatedUser, model.DisclosureDiscoveryApplyRequest) (model.DisclosureDiscoveryApplyResponse, error) {
	return model.DisclosureDiscoveryApplyResponse{UpdatedToMaskedCount: 1, TotalTightenedCount: 1}, nil
}

type boundaryGitOpsSQLStub struct{}

func (*boundaryGitOpsSQLStub) ListIntegrations(context.Context, service.AuthenticatedUser) (model.GitOpsSQLIntegrationListResponse, error) {
	return model.GitOpsSQLIntegrationListResponse{Items: []model.GitOpsSQLIntegration{}}, nil
}
func (*boundaryGitOpsSQLStub) CreateIntegration(_ context.Context, actor service.AuthenticatedUser, req model.GitOpsSQLIntegrationCreateRequest) (model.GitOpsSQLIntegrationIssueResponse, error) {
	now := time.Now().UTC()
	return model.GitOpsSQLIntegrationIssueResponse{
		Integration: model.GitOpsSQLIntegration{
			ID: 1, Name: req.Name, IntegrationKey: "chgo_boundary", WebhookPath: "/api/v1/gitops-sql-webhooks/chgo_boundary",
			Provider: req.Provider, RepoFullName: req.RepoFullName, SQLPathPrefix: "migrations/", DefaultTeamID: req.DefaultTeamID,
			SecretKeyID: "k1", Enabled: true, Version: 1, CreatedByUserID: actor.ID, RotatedAt: now, CreatedAt: now, UpdatedAt: now,
		},
		WebhookSecret: "chgo_sec_" + strings.Repeat("a", 32),
	}, nil
}
func (*boundaryGitOpsSQLStub) UpdateIntegration(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.GitOpsSQLIntegrationUpdateRequest) (model.GitOpsSQLIntegration, error) {
	now := time.Now().UTC()
	return model.GitOpsSQLIntegration{
		ID: id, Name: "Boundary GitOps Updated", IntegrationKey: "chgo_boundary", WebhookPath: "/api/v1/gitops-sql-webhooks/chgo_boundary",
		Provider: model.GitOpsSQLProviderGitHubActions, RepoFullName: "acme/orders", SQLPathPrefix: "migrations/", DefaultTeamID: 1,
		SecretKeyID: "k1", Enabled: true, Version: 2, CreatedByUserID: 1, RotatedAt: now, CreatedAt: now, UpdatedAt: now,
	}, nil
}
func (*boundaryGitOpsSQLStub) RotateSecret(_ context.Context, _ service.AuthenticatedUser, id uint64, _ model.GitOpsSQLRotateSecretRequest) (model.GitOpsSQLIntegrationIssueResponse, error) {
	now := time.Now().UTC()
	return model.GitOpsSQLIntegrationIssueResponse{
		Integration: model.GitOpsSQLIntegration{
			ID: id, Name: "Boundary GitOps", IntegrationKey: "chgo_boundary", WebhookPath: "/api/v1/gitops-sql-webhooks/chgo_boundary",
			Provider: model.GitOpsSQLProviderGitHubActions, RepoFullName: "acme/orders", SQLPathPrefix: "migrations/", DefaultTeamID: 1,
			SecretKeyID: "k1", Enabled: true, Version: 2, CreatedByUserID: 1, RotatedAt: now, CreatedAt: now, UpdatedAt: now,
		},
		WebhookSecret: "chgo_sec_" + strings.Repeat("b", 32),
	}, nil
}
func (*boundaryGitOpsSQLStub) DeleteIntegration(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*boundaryGitOpsSQLStub) RewrapAll(context.Context, service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{PrimaryKeyID: "k1", TotalCount: 1, RewrappedCount: 1}, nil
}
func (*boundaryGitOpsSQLStub) ProcessWebhook(context.Context, string, string, service.GitOpsSQLWebhookHeaders, []byte) (model.GitOpsSQLWebhookReceiptResponse, error) {
	return model.GitOpsSQLWebhookReceiptResponse{RevisionID: 1, RevisionKey: "GSR-000001", SQLSHA256: strings.Repeat("a", 64), StatusWritebackState: model.GitOpsStatusWritebackSkipped}, nil
}
func (*boundaryGitOpsSQLStub) ListRevisions(context.Context, service.AuthenticatedUser, string, uint64, int) (model.GitOpsSQLRevisionListResponse, error) {
	return model.GitOpsSQLRevisionListResponse{Items: []model.GitOpsSQLRevision{}}, nil
}
func (*boundaryGitOpsSQLStub) GetRevision(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.GitOpsSQLRevision, error) {
	now := time.Now().UTC()
	return model.GitOpsSQLRevision{
		ID: id, RevisionKey: "GSR-000001", IntegrationID: 1, OwningTeamID: 1, Status: model.GitOpsSQLRevisionPendingAdoption,
		GitRepo: "acme/orders", GitBranch: "main", GitCommitSHA: strings.Repeat("a", 40), GitFilePath: "migrations/001.sql",
		SQLDialect: "mysql", SQLSHA256: strings.Repeat("b", 64), StatusWritebackState: model.GitOpsStatusWritebackSkipped,
		Version: 1, CreatedAt: now, UpdatedAt: now,
	}, nil
}
func (*boundaryGitOpsSQLStub) RejectRevision(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.GitOpsSQLRevision, error) {
	now := time.Now().UTC()
	return model.GitOpsSQLRevision{
		ID: id, RevisionKey: "GSR-000001", IntegrationID: 1, OwningTeamID: 1, Status: model.GitOpsSQLRevisionRejected,
		GitRepo: "acme/orders", GitBranch: "main", GitCommitSHA: strings.Repeat("a", 40), GitFilePath: "migrations/001.sql",
		SQLDialect: "mysql", SQLSHA256: strings.Repeat("b", 64), StatusWritebackState: model.GitOpsStatusWritebackSkipped,
		Version: 2, CreatedAt: now, UpdatedAt: now,
	}, nil
}
func (*boundaryGitOpsSQLStub) AdoptRevision(_ context.Context, actor service.AuthenticatedUser, id uint64, req model.GitOpsSQLAdoptRequest) (model.SQLRolloutRun, error) {
	now := time.Now().UTC()
	revID := id
	return model.SQLRolloutRun{
		ID: 1, RunKey: "ROL-000001", PipelineID: 1, OwningTeamID: 1, Title: "Adopted", ChangeType: req.ChangeType,
		RiskLevel: model.ChangeRiskMedium, SQLSHA256: strings.Repeat("b", 64), SourceKind: model.SQLRolloutSourceGitOpsPR,
		GitOpsRevisionID: &revID, Status: model.SQLRolloutStatusDraft, CurrentStageOrdinal: 1, StageCount: 1,
		CreatedByUserID: actor.ID, Version: 1, CreatedAt: now, UpdatedAt: now, Stages: []model.SQLRolloutStageView{},
	}, nil
}

type boundarySQLRolloutStub struct{}

func (*boundarySQLRolloutStub) ListPipelines(context.Context, service.AuthenticatedUser, uint64) (model.SQLRolloutPipelineListResponse, error) {
	return model.SQLRolloutPipelineListResponse{Items: []model.SQLRolloutPipeline{}}, nil
}
func (*boundarySQLRolloutStub) GetPipeline(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.SQLRolloutPipeline, error) {
	now := time.Now().UTC()
	return model.SQLRolloutPipeline{ID: id, Name: "Boundary Pipe", OwningTeamID: 1, Enabled: true, Version: 1, CreatedByUserID: 7, CreatedAt: now, UpdatedAt: now, Stages: []model.SQLRolloutPipelineStage{}}, nil
}
func (*boundarySQLRolloutStub) CreatePipeline(_ context.Context, actor service.AuthenticatedUser, req model.SQLRolloutPipelineCreateRequest) (model.SQLRolloutPipeline, error) {
	now := time.Now().UTC()
	return model.SQLRolloutPipeline{ID: 1, Name: req.Name, OwningTeamID: req.OwningTeamID, Enabled: true, Version: 1, CreatedByUserID: actor.ID, CreatedAt: now, UpdatedAt: now, Stages: req.Stages}, nil
}
func (*boundarySQLRolloutStub) UpdatePipeline(_ context.Context, actor service.AuthenticatedUser, id uint64, req model.SQLRolloutPipelineUpdateRequest) (model.SQLRolloutPipeline, error) {
	now := time.Now().UTC()
	u := actor.ID
	return model.SQLRolloutPipeline{ID: id, Name: req.Name, OwningTeamID: 1, Enabled: req.Enabled, Version: req.ExpectedVersion + 1, CreatedByUserID: 7, UpdatedByUserID: &u, CreatedAt: now, UpdatedAt: now, Stages: req.Stages}, nil
}
func (*boundarySQLRolloutStub) DeletePipeline(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (*boundarySQLRolloutStub) ListRuns(context.Context, service.AuthenticatedUser, string, uint64, int) (model.SQLRolloutRunListResponse, error) {
	return model.SQLRolloutRunListResponse{Items: []model.SQLRolloutRun{}}, nil
}
func (*boundarySQLRolloutStub) GetRun(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.SQLRolloutRun, error) {
	now := time.Now().UTC()
	return model.SQLRolloutRun{ID: id, RunKey: "ROL-000001", PipelineID: 1, OwningTeamID: 1, Title: "Boundary Rollout", ChangeType: "database_ddl", RiskLevel: model.ChangeRiskMedium, SQLSHA256: strings.Repeat("a", 64), SourceKind: model.SQLRolloutSourceManual, Status: model.SQLRolloutStatusDraft, CurrentStageOrdinal: 1, StageCount: 1, CreatedByUserID: 7, Version: 1, CreatedAt: now, UpdatedAt: now, Stages: []model.SQLRolloutStageView{}}, nil
}
func (*boundarySQLRolloutStub) CreateRun(_ context.Context, actor service.AuthenticatedUser, req model.SQLRolloutCreateRequest) (model.SQLRolloutRun, error) {
	now := time.Now().UTC()
	return model.SQLRolloutRun{ID: 1, RunKey: "ROL-000001", PipelineID: req.PipelineID, OwningTeamID: 1, Title: req.Title, ChangeType: req.ChangeType, RiskLevel: model.ChangeRiskMedium, SQLSHA256: strings.Repeat("a", 64), SourceKind: model.SQLRolloutSourceManual, Status: model.SQLRolloutStatusDraft, CurrentStageOrdinal: 1, StageCount: 1, CreatedByUserID: actor.ID, Version: 1, CreatedAt: now, UpdatedAt: now, Stages: []model.SQLRolloutStageView{}}, nil
}
func (s *boundarySQLRolloutStub) CompileStage(ctx context.Context, actor service.AuthenticatedUser, runID uint64, _ uint32, _ model.SQLRolloutStageCompileRequest) (model.SQLRolloutRun, error) {
	return s.GetRun(ctx, actor, runID)
}
func (s *boundarySQLRolloutStub) SubmitStage(ctx context.Context, actor service.AuthenticatedUser, runID uint64, _ uint32) (model.SQLRolloutRun, error) {
	return s.GetRun(ctx, actor, runID)
}
func (s *boundarySQLRolloutStub) ApproveStage(ctx context.Context, actor service.AuthenticatedUser, runID uint64, _ uint32, _ model.SQLRolloutStageApproveRequest) (model.SQLRolloutRun, error) {
	return s.GetRun(ctx, actor, runID)
}
func (s *boundarySQLRolloutStub) ExecuteStage(ctx context.Context, actor service.AuthenticatedUser, runID uint64, stageOrdinal uint32, _ model.SQLRolloutStageExecuteRequest) (model.SQLRolloutStageExecuteResponse, error) {
	run, _ := s.GetRun(ctx, actor, runID)
	now := time.Now().UTC()
	return model.SQLRolloutStageExecuteResponse{
		RolloutRun: run, StageOrdinal: stageOrdinal, TargetOrdinal: 1, ChangeRequestID: 1,
		Execution: model.ChangeSQLExecution{ID: 1, ExecutionKey: "SQE-2026-000001", ChangeRequestID: 1, PlanID: 1, TargetResourceID: 22, CanonicalDBKey: "appdb", Status: model.SQLExecStatusQueued, ExecCredentialID: 1, ExecCredentialPolicyVersion: 1, Engine: model.DBExecEngineMySQL, ExecutionMode: model.SQLExecModeMySQLInplace, InitiatedByUserID: actor.ID, Version: 1, CreatedAt: now, UpdatedAt: now, Steps: []model.ChangeSQLExecutionStep{}},
	}, nil
}
func (s *boundarySQLRolloutStub) PauseRun(ctx context.Context, actor service.AuthenticatedUser, runID uint64, _ model.SQLRolloutPauseRequest) (model.SQLRolloutRun, error) {
	return s.GetRun(ctx, actor, runID)
}
func (s *boundarySQLRolloutStub) ResumeRun(ctx context.Context, actor service.AuthenticatedUser, runID uint64) (model.SQLRolloutRun, error) {
	return s.GetRun(ctx, actor, runID)
}
func (s *boundarySQLRolloutStub) CancelRun(ctx context.Context, actor service.AuthenticatedUser, runID uint64) (model.SQLRolloutRun, error) {
	return s.GetRun(ctx, actor, runID)
}

type boundaryMCPGovernanceStub struct{}

func (*boundaryMCPGovernanceStub) CreateSQLDraft(_ context.Context, actor service.AuthenticatedUser, req model.ChangeSQLDraftCreateRequest) (model.ChangeSQLDraftCreateResponse, error) {
	now := time.Now().UTC()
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

func (*boundaryMCPGovernanceStub) ExplainDisclosure(_ context.Context, _ service.AuthenticatedUser, targetResourceID uint64, databaseName, schemaName, tableName string) (model.DisclosureExplainResponse, error) {
	return model.DisclosureExplainResponse{
		TargetResourceID: targetResourceID, Engine: "mysql", DatabaseName: databaseName,
		SchemaName: schemaName, TableName: tableName,
		VisibilityScope: model.DisclosureExplainVisibilityShareableOnly,
		DefaultPolicy:   model.DisclosureExplainDefaultPolicyBlocked,
		Columns:         []model.DisclosureExplainColumn{},
	}, nil
}

type boundaryDataExportStub struct{}

func boundarySampleDataExportTicket(actor service.AuthenticatedUser, id uint64, status string) model.DataExportTicket {
	now := time.Now().UTC()
	return model.DataExportTicket{
		ID: id, TargetResourceID: 22, TargetDisplayName: "Orders MySQL", TargetEnvironment: "staging", TargetTier: "staging",
		Engine: model.DataExportEngineMySQL, DatabaseName: "orders",
		Statement: "SELECT id FROM users", StatementSHA256: strings.Repeat("b", 64), StatementPreview: "SELECT id FROM users",
		SpecSHA256: strings.Repeat("a", 64), Format: model.DataExportFormatCSV, MaxRows: 1000,
		MaskingMode: model.DataExportMaskingModeRedactMasked, TTLHours: 24, MaxDownloads: 1,
		Reason: "boundary test export", Status: status,
		ProjectedColumns: []string{"id"}, MaskedColumns: []string{},
		RequesterUserID: actor.ID, Version: 1, CreatedAt: now, UpdatedAt: now,
	}
}

func (*boundaryDataExportStub) Submit(_ context.Context, actor service.AuthenticatedUser, _ model.DataExportCreateRequest) (model.DataExportTicket, error) {
	return boundarySampleDataExportTicket(actor, 1, model.DataExportStatusPendingApproval), nil
}
func (*boundaryDataExportStub) List(_ context.Context, actor service.AuthenticatedUser, q model.DataExportListQuery) (model.DataExportListResponse, error) {
	return model.DataExportListResponse{
		Items:      []model.DataExportTicket{boundarySampleDataExportTicket(actor, 1, model.DataExportStatusPendingApproval)},
		Pagination: model.NewPageInfo(q.Page, q.PageSize, 1),
	}, nil
}
func (*boundaryDataExportStub) GetByID(_ context.Context, actor service.AuthenticatedUser, id uint64) (model.DataExportTicket, error) {
	return boundarySampleDataExportTicket(actor, id, model.DataExportStatusPendingApproval), nil
}
func (*boundaryDataExportStub) Approve(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DataExportApproveRequest) (model.DataExportTicket, error) {
	if actor.Role != "admin" {
		return model.DataExportTicket{}, service.ErrQueryCredentialForbidden
	}
	return boundarySampleDataExportTicket(actor, id, model.DataExportStatusApproved), nil
}
func (*boundaryDataExportStub) Reject(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DataExportDecisionRequest) (model.DataExportTicket, error) {
	if actor.Role != "admin" {
		return model.DataExportTicket{}, service.ErrQueryCredentialForbidden
	}
	return boundarySampleDataExportTicket(actor, id, model.DataExportStatusRejected), nil
}
func (*boundaryDataExportStub) Cancel(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DataExportDecisionRequest) (model.DataExportTicket, error) {
	return boundarySampleDataExportTicket(actor, id, model.DataExportStatusCancelled), nil
}
func (*boundaryDataExportStub) Revoke(_ context.Context, actor service.AuthenticatedUser, id uint64, _ model.DataExportDecisionRequest) (model.DataExportTicket, error) {
	return boundarySampleDataExportTicket(actor, id, model.DataExportStatusRevoked), nil
}
func (*boundaryDataExportStub) Download(_ context.Context, actor service.AuthenticatedUser, id uint64) (model.DataExportDownloadPayload, error) {
	t := boundarySampleDataExportTicket(actor, id, model.DataExportStatusConsumed)
	t.ArtifactSHA256 = strings.Repeat("c", 64)
	return model.DataExportDownloadPayload{
		Ticket: t, Filename: "controlhub-export-1.zip", ZipBytes: []byte("PK\x05\x06\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"),
	}, nil
}

type boundaryPresenceStub struct{}

type boundaryChangePreflightStub struct{}

func (*boundaryChangePreflightStub) Evaluate(_ context.Context, changeID uint64) (model.ChangePreflightResult, error) {
	now := time.Now().UTC()
	return model.ChangePreflightResult{
		ChangeRequestID: changeID, ChangeKey: "CHG-000001", ChangeSpecSHA256: strings.Repeat("a", 64),
		Verdict: model.PreflightStatusGreen, EvaluatedAt: now,
		Checks: []model.ChangePreflightCheckItem{}, AffectedOwners: []model.ChangePreflightAffectedOwner{},
	}, nil
}
func (s *boundaryChangePreflightStub) EvaluateAndPersist(ctx context.Context, _ service.AuthenticatedUser, changeID uint64) (model.ChangePreflightResult, error) {
	res, err := s.Evaluate(ctx, changeID)
	id := uint64(1)
	res.ReportID = &id
	return res, err
}
func (*boundaryChangePreflightStub) History(context.Context, uint64, int) (model.ChangePreflightHistoryResponse, error) {
	return model.ChangePreflightHistoryResponse{Items: []model.ChangePreflightResult{}}, nil
}
func (*boundaryChangePreflightStub) EvaluateRolloutStage(_ context.Context, rolloutID uint64, stageOrdinal uint32) (model.SQLRolloutStagePreflightResponse, error) {
	now := time.Now().UTC()
	return model.SQLRolloutStagePreflightResponse{
		RolloutRunID: rolloutID, StageOrdinal: stageOrdinal, Verdict: model.PreflightStatusGreen,
		EvaluatedAt: now, Targets: []model.SQLRolloutStagePreflightTargetItem{},
	}, nil
}

type boundaryApprovalWorkflowStub struct{}

func (*boundaryApprovalWorkflowStub) List(context.Context, service.AuthenticatedUser, string) (model.ApprovalWorkflowPolicyListResponse, error) {
	return model.ApprovalWorkflowPolicyListResponse{Items: []model.ApprovalWorkflowPolicy{}}, nil
}
func (*boundaryApprovalWorkflowStub) Create(_ context.Context, actor service.AuthenticatedUser, req model.ApprovalWorkflowPolicyUpsertRequest) (model.ApprovalWorkflowPolicy, error) {
	now := time.Now().UTC()
	return model.ApprovalWorkflowPolicy{
		ID: 1, Name: req.Name, TicketKind: req.TicketKind, Enabled: true, Priority: 100,
		Stages: req.Stages, Version: 1, CreatedByUserID: &actor.ID, CreatedAt: now, UpdatedAt: now,
	}, nil
}
func (*boundaryApprovalWorkflowStub) Update(_ context.Context, actor service.AuthenticatedUser, id uint64, req model.ApprovalWorkflowPolicyUpsertRequest) (model.ApprovalWorkflowPolicy, error) {
	now := time.Now().UTC()
	return model.ApprovalWorkflowPolicy{
		ID: id, Name: req.Name, TicketKind: req.TicketKind, Enabled: true, Priority: 100,
		Stages: req.Stages, Version: 2, UpdatedByUserID: &actor.ID, CreatedAt: now, UpdatedAt: now,
	}, nil
}
func (*boundaryApprovalWorkflowStub) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

func (*boundaryPresenceStub) Heartbeat(_ context.Context, _ service.AuthenticatedUser, _ model.PresenceHeartbeatRequest) (model.PresenceHeartbeatResponse, error) {
	return model.PresenceHeartbeatResponse{
		OK:           true,
		OnlineCount:  1,
		TodayMinutes: 5,
		ServerTime:   time.Now().UTC().Truncate(time.Second),
	}, nil
}

func (*boundaryPresenceStub) GetPresence(_ context.Context, actor service.AuthenticatedUser, rangeParam string) (model.TeamPresenceResponse, error) {
	if rangeParam == "" {
		rangeParam = model.PresenceRangeToday
	}
	now := time.Now().UTC().Truncate(time.Second)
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
			LastSeenAt:    now,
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

type boundaryAIProxyStub struct{}

func (*boundaryAIProxyStub) Chat(_ context.Context, req model.AIProxyChatRequest) (model.AIProxyChatResponse, error) {
	return model.AIProxyChatResponse{
		Content: "boundary ok",
		Model:   req.Model,
		Usage:   &model.AIProxyUsage{PromptTokens: 10, CompletionTokens: 5},
	}, nil
}

type boundarySQLAuditRuleStub struct{}

func (*boundarySQLAuditRuleStub) GetPolicy(_ context.Context, environmentID uint64) (model.SQLAuditRulePolicyResponse, error) {
	return model.SQLAuditRulePolicyResponse{
		EnvironmentID:   environmentID,
		EnvironmentName: "Global Default",
		IsGlobalDefault: environmentID == 0,
		Rules:           []model.SQLAuditRulePolicyItem{},
	}, nil
}

func (*boundarySQLAuditRuleStub) Update(_ context.Context, _ service.AuthenticatedUser, req model.SQLAuditRulePolicyUpdateRequest) (model.SQLAuditRulePolicyResponse, error) {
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

func (*boundarySQLAuditRuleStub) Reset(_ context.Context, _ service.AuthenticatedUser, req model.SQLAuditRulePolicyResetRequest) (model.SQLAuditRulePolicyResponse, error) {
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

type boundaryDataDictionaryStub struct{}

func (*boundaryDataDictionaryStub) ListNotes(_ context.Context, _ model.SchemaCatalogNoteFilter) (model.SchemaCatalogNoteListResponse, error) {
	return model.SchemaCatalogNoteListResponse{Items: []model.SchemaCatalogNote{}}, nil
}

func (*boundaryDataDictionaryStub) UpsertNote(_ context.Context, _ service.AuthenticatedUser, req model.SchemaCatalogNoteUpsertRequest) (model.SchemaCatalogNote, error) {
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

func (*boundaryDataDictionaryStub) DeleteNote(_ context.Context, _ service.AuthenticatedUser, _ uint64) error {
	return nil
}

func (*boundaryDataDictionaryStub) ListFavorites(_ context.Context, _ service.AuthenticatedUser) (model.FavoriteTableListResponse, error) {
	return model.FavoriteTableListResponse{Items: []model.FavoriteTable{}}, nil
}

func (*boundaryDataDictionaryStub) UpsertFavorite(_ context.Context, _ service.AuthenticatedUser, req model.FavoriteTableUpsertRequest) (model.FavoriteTable, error) {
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

func (*boundaryDataDictionaryStub) DeleteFavorite(_ context.Context, _ service.AuthenticatedUser, _ model.FavoriteTableDeleteKey) error {
	return nil
}

func (*boundaryDataDictionaryStub) GetERGraph(_ context.Context, _ service.AuthenticatedUser, targetID uint64, database, schema string, _ int) (model.ERGraphResponse, error) {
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

type boundaryDBMaintenanceStub struct{}

func (*boundaryDBMaintenanceStub) GetMaintenanceLockStatus(_ context.Context, resourceID uint64) (model.DBClusterMaintenanceLockResponse, error) {
	return model.DBClusterMaintenanceLockResponse{
		ResourceID:        resourceID,
		ClusterLockKey:    fmt.Sprintf("instance:%d", resourceID),
		ClusterKeySource:  model.ClusterKeySourceStandaloneInstance,
		MemberResourceIDs: []uint64{resourceID},
		Locked:            false,
	}, nil
}

func (*boundaryDBMaintenanceStub) EstimateArchive(_ context.Context, _ service.AuthenticatedUser, resourceID uint64, req model.DBArchiveEstimateRequest) (model.DBArchiveEstimateResponse, error) {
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

func (*boundaryDBMaintenanceStub) ScanGhostOrphans(_ context.Context, _ service.AuthenticatedUser, resourceID uint64, cooldownHours int) (model.DBGhostOrphanScanResponse, error) {
	return model.DBGhostOrphanScanResponse{
		ResourceID:       resourceID,
		Engine:           model.DBDiagEngineMySQL,
		ClusterLockKey:   fmt.Sprintf("instance:%d", resourceID),
		MinCooldownHours: cooldownHours,
		ScannedAt:        time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC),
		Items:            []model.DBGhostOrphanItem{},
	}, nil
}
