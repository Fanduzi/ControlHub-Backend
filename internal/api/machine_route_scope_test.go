// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type scopeMatrixMachineService struct {
	granted         model.MachineScope
	personalOwnerID uint64
	mfaEnrolled     bool
	requireProdMFA  bool
	err             error
	calls           int
}

func (s *scopeMatrixMachineService) ListOwn(context.Context, service.AuthenticatedUser) ([]model.MachinePrincipalListItem, error) {
	return nil, nil
}

func (s *scopeMatrixMachineService) CreateOwn(context.Context, service.AuthenticatedUser, model.PersonalMachinePrincipalCreateRequest) (model.MachineCredentialIssue, error) {
	return model.MachineCredentialIssue{}, nil
}

func (s *scopeMatrixMachineService) RevokeOwn(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

func (s *scopeMatrixMachineService) Authenticate(_ context.Context, _ string, required model.MachineScope) (model.MachinePrincipalIdentity, error) {
	s.calls++
	if s.err != nil {
		return model.MachinePrincipalIdentity{}, s.err
	}
	if required != s.granted {
		return model.MachinePrincipalIdentity{}, service.ErrMachineScopeDenied
	}
	return model.MachinePrincipalIdentity{
		ID:                         91,
		Name:                       "collector-a",
		CredentialID:               92,
		PersonalOwnerID:            s.personalOwnerID,
		Scopes:                     []model.MachineScope{s.granted},
		AccessScope:                model.UnrestrictedAccessScope(),
		OwnerMFAEnrolled:           s.mfaEnrolled,
		PolicyRequireMFAProdAccess: s.requireProdMFA,
	}, nil
}

func (*scopeMatrixMachineService) List(context.Context, service.AuthenticatedUser) ([]model.MachinePrincipalListItem, error) {
	return nil, nil
}

func (*scopeMatrixMachineService) Create(context.Context, service.AuthenticatedUser, model.MachinePrincipalCreateRequest) (model.MachineCredentialIssue, error) {
	return model.MachineCredentialIssue{}, nil
}

func (*scopeMatrixMachineService) Rotate(context.Context, service.AuthenticatedUser, uint64, model.MachineCredentialRotateRequest) (model.MachineCredentialIssue, error) {
	return model.MachineCredentialIssue{}, nil
}

func (*scopeMatrixMachineService) Revoke(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

type scopeMatrixNamedViewService struct{ shared bool }

func (*scopeMatrixNamedViewService) List(context.Context, service.AuthenticatedUser) ([]model.NamedInventoryView, error) {
	return nil, errors.New("machine request fell back to user-scoped List")
}

func (s *scopeMatrixNamedViewService) ListShared(context.Context) ([]model.NamedInventoryView, error) {
	s.shared = true
	return []model.NamedInventoryView{}, nil
}

func (*scopeMatrixNamedViewService) Create(context.Context, service.AuthenticatedUser, model.NamedInventoryViewCreateRequest) (model.NamedInventoryView, error) {
	return model.NamedInventoryView{}, nil
}

func (*scopeMatrixNamedViewService) Update(context.Context, service.AuthenticatedUser, uint64, model.NamedInventoryViewUpdateRequest) error {
	return nil
}

func (*scopeMatrixNamedViewService) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

func TestMachineRouteScopeMatrix(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		path       string
		granted    model.MachineScope
		wantStatus int
		wantCode   string
		wantShared bool
	}{
		{"inventory read", http.MethodGet, "/resources/not-an-id", model.MachineScopeInventoryRead, http.StatusBadRequest, "validation_failed", false},
		{"relations read", http.MethodGet, "/resources/not-an-id/relations", model.MachineScopeRelationsRead, http.StatusBadRequest, "validation_failed", false},
		{"topology read", http.MethodGet, "/resources/not-an-id/topology", model.MachineScopeRelationsRead, http.StatusBadRequest, "validation_failed", false},
		{"environment topology read", http.MethodGet, "/environments/not-an-id/topology", model.MachineScopeRelationsRead, http.StatusBadRequest, "validation_failed", false},
		{"audit read", http.MethodGet, "/resources/not-an-id/audit-events", model.MachineScopeAuditRead, http.StatusBadRequest, "validation_failed", false},
		{"audit export stays admin operator session only", http.MethodGet, "/audit-events/export", model.MachineScopeAuditRead, http.StatusForbidden, "machine_scope_denied", false},
		{"shared named views", http.MethodGet, "/inventory/views", model.MachineScopeNamedViewsRead, http.StatusOK, "", true},
		{"governed select execute", http.MethodPost, "/query-targets/22/execute", model.MachineScopeGovernedSelect, http.StatusBadRequest, "validation_failed", false},
		{"collector ingestion preview", http.MethodPost, "/admin/ingestions/preview", model.MachineScopeInventoryIngest, http.StatusBadRequest, "validation_failed", false},
		{"collector ingestion confirm", http.MethodPost, "/admin/ingestions/confirm", model.MachineScopeInventoryIngest, http.StatusBadRequest, "validation_failed", false},
		{"collector health observation", http.MethodPost, "/resources/not-an-id/health-observations", model.MachineScopeHealthWrite, http.StatusBadRequest, "validation_failed", false},
		{"deployments write scope cannot patch resources", http.MethodPatch, "/resources/1", model.MachineScopeDeploymentsWrite, http.StatusForbidden, "machine_scope_denied", false},
		{"deployments write scope cannot read audit", http.MethodGet, "/audit-events", model.MachineScopeDeploymentsWrite, http.StatusForbidden, "machine_scope_denied", false},
		{"deployments write scope cannot execute queries", http.MethodPost, "/query-targets/22/execute", model.MachineScopeDeploymentsWrite, http.StatusForbidden, "machine_scope_denied", false},
		{"ingestion scope cannot write health", http.MethodPost, "/resources/not-an-id/health-observations", model.MachineScopeInventoryIngest, http.StatusForbidden, "machine_scope_denied", false},
		{"health scope cannot ingest", http.MethodPost, "/admin/ingestions/preview", model.MachineScopeHealthWrite, http.StatusForbidden, "machine_scope_denied", false},
		{"personal AI history requires human session", http.MethodGet, "/me/ai-query-executions", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"active queries stay operator session only", http.MethodGet, "/query-executions/active", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"kill active query stays operator session only", http.MethodPost, "/query-executions/active/aq_0123456789abcdef0123456789abcdef/kill", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"create query access request stays operator session only", http.MethodPost, "/query-access-requests", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"list query access requests stays operator session only", http.MethodGet, "/query-access-requests", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"cancel query access request stays operator session only", http.MethodPost, "/query-access-requests/1/cancel", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"approve query access request stays operator session only", http.MethodPost, "/query-access-requests/1/approve", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"reject query access request stays operator session only", http.MethodPost, "/query-access-requests/1/reject", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"revoke query access request stays operator session only", http.MethodPost, "/query-access-requests/1/revoke", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"execution history stays user only", http.MethodGet, "/query-targets/22/executions", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"related records stay user only", http.MethodPost, "/query-targets/22/related-records", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"explain stays user only", http.MethodPost, "/query-targets/22/explain", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"Redis key discovery is an approved governed read", http.MethodGet, "/query-targets/22/redis/keys?pattern=order%3A%2A", model.MachineScopeGovernedSelect, http.StatusForbidden, "query_not_allowed", false},
		{"Redis key tree discovery is an approved governed read", http.MethodGet, "/query-targets/22/redis/keys?mode=tree&prefix=order%3A", model.MachineScopeGovernedSelect, http.StatusForbidden, "query_not_allowed", false},
		{"Redis key discovery needs governed select", http.MethodGet, "/query-targets/22/redis/keys?pattern=order%3A%2A", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"MongoDB collections browser is an approved governed read", http.MethodGet, "/query-targets/22/mongo/collections", model.MachineScopeGovernedSelect, http.StatusForbidden, "query_not_allowed", false},
		{"MongoDB collections browser needs governed select", http.MethodGet, "/query-targets/22/mongo/collections", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"ClickHouse catalog is an approved governed read", http.MethodGet, "/query-targets/22/clickhouse-preview", model.MachineScopeGovernedSelect, http.StatusNotFound, "query_target_not_found", false},
		{"ClickHouse catalog needs governed select", http.MethodGet, "/query-targets/22/clickhouse-preview", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"ClickHouse schema explorer is an approved governed read", http.MethodGet, "/query-targets/22/clickhouse/schema", model.MachineScopeGovernedSelect, http.StatusForbidden, "query_not_allowed", false},
		{"ClickHouse schema explorer needs governed select", http.MethodGet, "/query-targets/22/clickhouse/schema", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"ClickHouse partitions explorer is an approved governed read", http.MethodGet, "/query-targets/22/clickhouse/partitions?table=events", model.MachineScopeGovernedSelect, http.StatusForbidden, "query_not_allowed", false},
		{"ClickHouse partitions explorer needs governed select", http.MethodGet, "/query-targets/22/clickhouse/partitions?table=events", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"ClickHouse preview stays User only", http.MethodPost, "/query-targets/22/clickhouse-preview", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"schema stays user only", http.MethodGet, "/query-targets/22/schema/databases", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"schema namespaces stay user only", http.MethodGet, "/query-targets/22/schema/schemas?database=orders", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"credential stays user only", http.MethodGet, "/query-targets/22/credential", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"saved statements stay user only", http.MethodGet, "/query-targets/22/saved-statements", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"saved execution stays user only", http.MethodPost, "/query-targets/22/saved-statements/7/execute", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"missing route scope", http.MethodGet, "/resources/not-an-id", model.MachineScopeAuditRead, http.StatusForbidden, "machine_scope_denied", false},
		{"inventory mutation denied", http.MethodPatch, "/resources/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"collector patch denied", http.MethodPatch, "/resources/1", model.MachineScopeInventoryIngest, http.StatusForbidden, "machine_scope_denied", false},
		{"collector archive denied", http.MethodPost, "/resources/1/archive", model.MachineScopeInventoryIngest, http.StatusForbidden, "machine_scope_denied", false},
		{"unlisted admin route denied", http.MethodGet, "/admin/machine-principals", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"list managed users stays operator session only", http.MethodGet, "/admin/users", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"create managed user stays operator session only", http.MethodPost, "/admin/users", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"update managed user stays operator session only", http.MethodPatch, "/admin/users/7", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"revoke managed user sessions stays operator session only", http.MethodPost, "/admin/users/7/revoke-sessions", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change own password stays operator session only", http.MethodPost, "/me/password", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"get own profile stays operator session only", http.MethodGet, "/me/profile", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"patch own profile stays operator session only", http.MethodPatch, "/me/profile", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"presence heartbeat stays operator session only", http.MethodPost, "/presence/heartbeat", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"team presence read stays operator session only", http.MethodGet, "/presence", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"agent bridge install-info stays operator session only", http.MethodGet, "/agent-bridge/install-info", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"ai proxy chat stays operator session only", http.MethodPost, "/ai-assistant/proxy/chat", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"revoke own sessions stays operator session only", http.MethodPost, "/me/sessions/revoke-all", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"list governance webhooks stays operator session only", http.MethodGet, "/admin/webhooks", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"create governance webhook stays operator session only", http.MethodPost, "/admin/webhooks", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"rewrap governance webhooks stays operator session only", http.MethodPost, "/admin/webhooks/rewrap", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"update governance webhook stays operator session only", http.MethodPatch, "/admin/webhooks/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"delete governance webhook stays operator session only", http.MethodDelete, "/admin/webhooks/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"test governance webhook stays operator session only", http.MethodPost, "/admin/webhooks/1/test", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"list governance webhook deliveries stays operator session only", http.MethodGet, "/admin/webhooks/1/deliveries", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"replay governance webhook delivery stays operator session only", http.MethodPost, "/admin/webhooks/1/deliveries/1/replay", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"list managed credential secrets stays operator session only", http.MethodGet, "/admin/query-credential-secrets", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"rewrap managed credential secrets stays operator session only", http.MethodPost, "/admin/query-credential-secrets/rewrap", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"upsert managed credential secret stays operator session only", http.MethodPut, "/admin/query-credential-secrets/ORDER_MYSQL_RO", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"delete managed credential secret stays operator session only", http.MethodDelete, "/admin/query-credential-secrets/ORDER_MYSQL_RO", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"get own mfa totp stays operator session only", http.MethodGet, "/me/mfa/totp", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"enroll own mfa totp stays operator session only", http.MethodPost, "/me/mfa/totp/enroll", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"verify own mfa totp stays operator session only", http.MethodPost, "/me/mfa/totp/verify", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"regenerate own mfa recovery codes stays operator session only", http.MethodPost, "/me/mfa/totp/recovery-codes/regenerate", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"disable own mfa totp stays operator session only", http.MethodPost, "/me/mfa/totp/disable", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"admin reset user mfa stays operator session only", http.MethodPost, "/admin/users/7/reset-mfa", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"workbook engines diagnostics stays operator session only", http.MethodGet, "/ops/workbook-engines", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"list workbook engine configs stays operator session only", http.MethodGet, "/admin/workbook-engines", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"get workbook engine config stays operator session only", http.MethodGet, "/admin/workbook-engines/22", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"upsert workbook engine config stays operator session only", http.MethodPut, "/admin/workbook-engines/22", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"delete workbook engine config stays operator session only", http.MethodDelete, "/admin/workbook-engines/22", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"onboarding summary stays operator session only", http.MethodGet, "/admin/onboarding/summary", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"public teams directory stays operator session only", http.MethodGet, "/teams", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"my security policy stays operator session only", http.MethodGet, "/security-policy/me", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"admin security policy read stays operator session only", http.MethodGet, "/admin/security-policy", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin security policy write stays operator session only", http.MethodPut, "/admin/security-policy", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin teams list stays operator session only", http.MethodGet, "/admin/teams", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin teams create stays operator session only", http.MethodPost, "/admin/teams", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin teams update stays operator session only", http.MethodPatch, "/admin/teams/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin teams archive stays operator session only", http.MethodDelete, "/admin/teams/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin team members list stays operator session only", http.MethodGet, "/admin/teams/1/members", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin team member upsert stays operator session only", http.MethodPut, "/admin/teams/1/members/7", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin team member remove stays operator session only", http.MethodDelete, "/admin/teams/1/members/7", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin team scopes replace stays operator session only", http.MethodPut, "/admin/teams/1/scopes", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin alert integrations list stays operator session only", http.MethodGet, "/admin/alert-integrations", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin alert integrations create stays operator session only", http.MethodPost, "/admin/alert-integrations", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin alert integrations update stays operator session only", http.MethodPatch, "/admin/alert-integrations/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin alert integrations delete stays operator session only", http.MethodDelete, "/admin/alert-integrations/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin alert integrations rotate stays operator session only", http.MethodPost, "/admin/alert-integrations/1/rotate-secret", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"alert silences list stays operator session only", http.MethodGet, "/alert-silences", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"alert silences create stays operator session only", http.MethodPost, "/alert-silences", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"alert silences expire stays operator session only", http.MethodDelete, "/alert-silences/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"incidents list stays operator session only", http.MethodGet, "/incidents", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"incidents create stays operator session only", http.MethodPost, "/incidents", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"incidents detail stays operator session only", http.MethodGet, "/incidents/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"incidents acknowledge stays operator session only", http.MethodPost, "/incidents/1/acknowledge", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"incidents mitigate stays operator session only", http.MethodPost, "/incidents/1/mitigate", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"incidents resolve stays operator session only", http.MethodPost, "/incidents/1/resolve", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"incidents reopen stays operator session only", http.MethodPost, "/incidents/1/reopen", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"incidents add note stays operator session only", http.MethodPost, "/incidents/1/notes", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"incidents postmortem stays operator session only", http.MethodPut, "/incidents/1/postmortem", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"incidents link investigation stays operator session only", http.MethodPost, "/incidents/1/link-investigation", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"blast radius read", http.MethodGet, "/resources/not-an-id/blast-radius", model.MachineScopeRelationsRead, http.StatusBadRequest, "validation_failed", false},
		{"blast radius needs relations read", http.MethodGet, "/resources/1/blast-radius", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"probe configs batch list read", http.MethodGet, "/resource-probe-configs", model.MachineScopeInventoryRead, http.StatusOK, "", false},
		{"probe config single read", http.MethodGet, "/resources/not-an-id/probe-config", model.MachineScopeInventoryRead, http.StatusBadRequest, "validation_failed", false},
		{"probe config write stays admin operator session only", http.MethodPut, "/resources/1/probe-config", model.MachineScopeHealthWrite, http.StatusForbidden, "machine_scope_denied", false},
		{"probe config delete stays admin operator session only", http.MethodDelete, "/resources/1/probe-config", model.MachineScopeHealthWrite, http.StatusForbidden, "machine_scope_denied", false},
		{"oncall schedules list stays operator session only", http.MethodGet, "/oncall/schedules", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"oncall schedules create stays operator session only", http.MethodPost, "/oncall/schedules", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"oncall schedule detail stays operator session only", http.MethodGet, "/oncall/schedules/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"oncall schedule update stays operator session only", http.MethodPatch, "/oncall/schedules/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"oncall schedule delete stays operator session only", http.MethodDelete, "/oncall/schedules/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"oncall schedule current stays operator session only", http.MethodGet, "/oncall/schedules/1/current", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"oncall schedule timeline stays operator session only", http.MethodGet, "/oncall/schedules/1/timeline", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"oncall override create stays operator session only", http.MethodPost, "/oncall/schedules/1/overrides", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"oncall override delete stays operator session only", http.MethodDelete, "/oncall/schedules/1/overrides/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"escalation policies list stays operator session only", http.MethodGet, "/escalation-policies", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"escalation policies create stays operator session only", http.MethodPost, "/escalation-policies", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"escalation policy detail stays operator session only", http.MethodGet, "/escalation-policies/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"escalation policy update stays operator session only", http.MethodPatch, "/escalation-policies/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"escalation policy delete stays operator session only", http.MethodDelete, "/escalation-policies/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"governance windows list stays operator session only", http.MethodGet, "/governance-windows", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"governance windows create stays operator session only", http.MethodPost, "/governance-windows", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"governance window detail stays operator session only", http.MethodGet, "/governance-windows/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"governance window cancel stays operator session only", http.MethodPost, "/governance-windows/1/cancel", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"changes list stays operator session only", http.MethodGet, "/changes", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"changes create stays operator session only", http.MethodPost, "/changes", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change detail stays operator session only", http.MethodGet, "/changes/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change patch stays operator session only", http.MethodPatch, "/changes/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change submit stays operator session only", http.MethodPost, "/changes/1/submit", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change approve stays operator session only", http.MethodPost, "/changes/1/approve", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change reject stays operator session only", http.MethodPost, "/changes/1/reject", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change start stays operator session only", http.MethodPost, "/changes/1/start", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change complete stays operator session only", http.MethodPost, "/changes/1/complete", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change cancel stays operator session only", http.MethodPost, "/changes/1/cancel", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin runbook targets list stays operator session only", http.MethodGet, "/admin/runbook-targets", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin runbook targets create stays operator session only", http.MethodPost, "/admin/runbook-targets", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin runbook targets rewrap stays operator session only", http.MethodPost, "/admin/runbook-targets/rewrap", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin runbook target detail stays operator session only", http.MethodGet, "/admin/runbook-targets/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin runbook target update stays operator session only", http.MethodPatch, "/admin/runbook-targets/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin runbook target delete stays operator session only", http.MethodDelete, "/admin/runbook-targets/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"runbooks list stays operator session only", http.MethodGet, "/runbooks", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"runbooks create stays operator session only", http.MethodPost, "/runbooks", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"runbook detail stays operator session only", http.MethodGet, "/runbooks/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"runbook versions create stays operator session only", http.MethodPost, "/runbooks/1/versions", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"runbook publish stays operator session only", http.MethodPost, "/runbooks/1/publish", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"runbook archive stays operator session only", http.MethodPost, "/runbooks/1/archive", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"runbook dry-run stays operator session only", http.MethodPost, "/runbooks/1/dry-run", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"runbook execution create stays operator session only", http.MethodPost, "/runbooks/1/executions", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"runbook executions list stays operator session only", http.MethodGet, "/runbook-executions", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"runbook execution detail stays operator session only", http.MethodGet, "/runbook-executions/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"runbook execution approve stays operator session only", http.MethodPost, "/runbook-executions/1/approve", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"runbook execution reject stays operator session only", http.MethodPost, "/runbook-executions/1/reject", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"runbook execution execute stays operator session only", http.MethodPost, "/runbook-executions/1/execute", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"runbook execution cancel stays operator session only", http.MethodPost, "/runbook-executions/1/cancel", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"discovery runs list stays operator session only", http.MethodGet, "/ops/discovery-runs", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sre metrics summary stays operator session only", http.MethodGet, "/ops/metrics/sre", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sre metrics trends stays operator session only", http.MethodGet, "/ops/metrics/sre/trends", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on incidents", http.MethodGet, "/incidents", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on incident detail", http.MethodGet, "/incidents/1", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on incident forensics", http.MethodGet, "/incidents/1/forensics", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on incident forensics capture", http.MethodPost, "/incidents/1/forensics/capture", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on database workload", http.MethodGet, "/databases/22/workload", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on databases health summary", http.MethodGet, "/databases/health-summary", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on database health profile", http.MethodGet, "/databases/22/health-profile", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on table lifecycle", http.MethodGet, "/databases/22/tables/lifecycle?table=orders", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on admin health scoring policies list", http.MethodGet, "/admin/db-health-scoring-policies", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on admin health scoring policies upsert", http.MethodPut, "/admin/db-health-scoring-policies/default", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on admin health scoring policies delete", http.MethodDelete, "/admin/db-health-scoring-policies/engine:mysql", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on changes", http.MethodGet, "/changes", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on governance windows", http.MethodGet, "/governance-windows", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on runbooks", http.MethodGet, "/runbooks", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on runbook dry-run", http.MethodPost, "/runbooks/1/dry-run", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on sre metrics", http.MethodGet, "/ops/metrics/sre", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on discovery runs", http.MethodGet, "/ops/discovery-runs", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on slos", http.MethodGet, "/ops/slos", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with postmortem:draft rejected on draft get", http.MethodGet, "/incidents/1/postmortem-draft", model.MachineScopePostmortemDraft, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with postmortem:draft rejected on draft put", http.MethodPut, "/incidents/1/postmortem-draft", model.MachineScopePostmortemDraft, http.StatusForbidden, "machine_scope_denied", false},
		{"service token rejected on draft promote", http.MethodPost, "/incidents/1/postmortem-draft/promote", model.MachineScopePostmortemDraft, http.StatusForbidden, "machine_scope_denied", false},
		{"service token rejected on slo create", http.MethodPost, "/ops/slos", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token rejected on slo update", http.MethodPatch, "/ops/slos/1", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token rejected on slo delete", http.MethodDelete, "/ops/slos/1", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin im callbacks list stays operator session only", http.MethodGet, "/admin/im-callbacks", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin im callbacks create stays operator session only", http.MethodPost, "/admin/im-callbacks", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin im callbacks rewrap stays operator session only", http.MethodPost, "/admin/im-callbacks/rewrap", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin im callback detail stays operator session only", http.MethodGet, "/admin/im-callbacks/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin im callback update stays operator session only", http.MethodPatch, "/admin/im-callbacks/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin im callback delete stays operator session only", http.MethodDelete, "/admin/im-callbacks/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin im identities list stays operator session only", http.MethodGet, "/admin/im-identities", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin im identities create stays operator session only", http.MethodPost, "/admin/im-identities", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin im identities delete stays operator session only", http.MethodDelete, "/admin/im-identities/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin ci integrations list stays operator session only", http.MethodGet, "/admin/ci-integrations", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin ci integrations create stays operator session only", http.MethodPost, "/admin/ci-integrations", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin ci integrations rewrap stays operator session only", http.MethodPost, "/admin/ci-integrations/rewrap", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin ci integration detail stays operator session only", http.MethodGet, "/admin/ci-integrations/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin ci integration update stays operator session only", http.MethodPatch, "/admin/ci-integrations/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin ci integration delete stays operator session only", http.MethodDelete, "/admin/ci-integrations/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin kms status stays operator session only", http.MethodGet, "/admin/security/kms-status", model.MachineScopeAuditRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin kms self-test stays operator session only", http.MethodPost, "/admin/security/kms-test", model.MachineScopeAuditRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin unified vault rewrap stays operator session only", http.MethodPost, "/admin/security/vault/rewrap", model.MachineScopeAuditRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin compliance posture stays operator session only", http.MethodGet, "/admin/compliance/posture", model.MachineScopeAuditRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin compliance exports list stays operator session only", http.MethodGet, "/admin/compliance/evidence-packs", model.MachineScopeAuditRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin compliance evidence pack export stays operator session only", http.MethodPost, "/admin/compliance/evidence-packs", model.MachineScopeAuditRead, http.StatusForbidden, "machine_scope_denied", false},
		{"scheduled jobs list stays operator session only", http.MethodGet, "/ops/schedules", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"scheduled jobs create stays operator session only", http.MethodPost, "/ops/schedules", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"scheduled job detail stays operator session only", http.MethodGet, "/ops/schedules/1", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"scheduled job update stays operator session only", http.MethodPatch, "/ops/schedules/1", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"scheduled job delete stays operator session only", http.MethodDelete, "/ops/schedules/1", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"scheduled job runs stays operator session only", http.MethodGet, "/ops/schedules/1/runs", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"scheduled job trigger stays operator session only", http.MethodPost, "/ops/schedules/1/trigger", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"expiry radar stays operator session only", http.MethodGet, "/ops/expiry-radar", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db health digest preview stays operator session only", http.MethodGet, "/ops/db-health-digest/preview", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db health digest preview rejects inventory:read machine token", http.MethodGet, "/ops/db-health-digest/preview", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"status overview stays operator session only", http.MethodGet, "/status/overview", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"incident status updates list stays operator session only", http.MethodGet, "/incidents/1/status-updates", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"incident status updates create stays operator session only", http.MethodPost, "/incidents/1/status-updates", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"incident status updates update stays operator session only", http.MethodPatch, "/incidents/1/status-updates/1", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin status components list stays operator session only", http.MethodGet, "/admin/status-page/components", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin status components create stays operator session only", http.MethodPost, "/admin/status-page/components", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin status components update stays operator session only", http.MethodPatch, "/admin/status-page/components/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"admin status components delete stays operator session only", http.MethodDelete, "/admin/status-page/components/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql change lint preview stays operator session only", http.MethodPost, "/changes/sql-lint", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change sql prechecks list stays operator session only", http.MethodGet, "/changes/1/sql-prechecks", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change sql prechecks attach stays operator session only", http.MethodPost, "/changes/1/sql-prechecks", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change sql precheck detail stays operator session only", http.MethodGet, "/changes/1/sql-prechecks/1", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql audit rules read stays operator session only", http.MethodGet, "/sql-audit-rules", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql audit rules update stays operator session only", http.MethodPut, "/admin/sql-audit-rules", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql audit rules reset stays operator session only", http.MethodPost, "/admin/sql-audit-rules/reset", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"schema catalog search alias stays operator session only", http.MethodGet, "/schema-catalog/search?q=order_id", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"schema catalog notes list stays operator session only", http.MethodGet, "/schema-catalog/notes", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"schema catalog notes upsert stays operator session only", http.MethodPut, "/schema-catalog/notes", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"schema catalog notes delete stays operator session only", http.MethodDelete, "/schema-catalog/notes/1", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"favorite tables list stays operator session only", http.MethodGet, "/me/favorite-tables", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"favorite tables upsert stays operator session only", http.MethodPut, "/me/favorite-tables", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"favorite tables delete stays operator session only", http.MethodDelete, "/me/favorite-tables?resourceId=22&database=orders&table=users", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"query target er graph stays operator session only", http.MethodGet, "/query-targets/22/er-graph?database=orders", model.MachineScopeGovernedSelect, http.StatusForbidden, "machine_scope_denied", false},
		{"team sql snippets list stays operator session only", http.MethodGet, "/query/team-snippets", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"team sql snippets create stays operator session only", http.MethodPost, "/query/team-snippets", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"team sql snippet detail stays operator session only", http.MethodGet, "/query/team-snippets/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"team sql snippet update stays operator session only", http.MethodPatch, "/query/team-snippets/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"team sql snippet delete stays operator session only", http.MethodDelete, "/query/team-snippets/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"schema diff compare stays operator session only", http.MethodPost, "/query/schema-diff", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"schema diff create-change stays operator session only", http.MethodPost, "/query/schema-diff/create-change", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"disclosure discovery scan stays operator session only", http.MethodPost, "/admin/query-disclosure-policies/discover", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"disclosure discovery apply stays operator session only", http.MethodPost, "/admin/query-disclosure-policies/apply-suggestions", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db diag credentials list stays operator session only", http.MethodGet, "/admin/db-diagnostic-credentials", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db diag credentials create stays operator session only", http.MethodPost, "/admin/db-diagnostic-credentials", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db diag credential update stays operator session only", http.MethodPut, "/admin/db-diagnostic-credentials/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db diag credential delete stays operator session only", http.MethodDelete, "/admin/db-diagnostic-credentials/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db diag credential test stays operator session only", http.MethodPost, "/admin/db-diagnostic-credentials/1/test", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db diag targets list stays operator session only", http.MethodGet, "/admin/db-diagnostic-targets", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db diag targets create stays operator session only", http.MethodPost, "/admin/db-diagnostic-targets", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db diag target update stays operator session only", http.MethodPut, "/admin/db-diagnostic-targets/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db diag target delete stays operator session only", http.MethodDelete, "/admin/db-diagnostic-targets/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db diag overview stays operator session only", http.MethodGet, "/databases/22/diagnostics/overview", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db diag history stays operator session only", http.MethodGet, "/databases/22/diagnostics/history", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db slow queries top stays operator session only", http.MethodGet, "/databases/22/slow-queries/top", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db slow queries trends stays operator session only", http.MethodGet, "/databases/22/slow-queries/trends", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db slow queries draft index stays operator session only", http.MethodPost, "/databases/22/slow-queries/draft-index-change", model.MachineScopeSQLChangeDraft, http.StatusForbidden, "machine_scope_denied", false},
		{"db pg maintenance advisor stays operator session only", http.MethodGet, "/databases/22/pg-maintenance-advisor", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db remediations list stays operator session only", http.MethodGet, "/databases/22/remediations", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db remediations execute stays operator session only", http.MethodPost, "/databases/22/remediations", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"service token with ops:read rejected on database maintenance lock", http.MethodGet, "/databases/22/maintenance-lock", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db maintenance archive estimate stays operator session only", http.MethodPost, "/databases/22/maintenance/archive-estimate", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db maintenance ghost orphans stays operator session only", http.MethodGet, "/databases/22/maintenance/ghost-orphans", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db exec credentials scoped list stays operator session only", http.MethodGet, "/db-execution-credentials", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"query disclosure policies bulk stays operator session only", http.MethodPut, "/query-disclosure-policies/bulk", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db exec credentials list stays operator session only", http.MethodGet, "/admin/db-execution-credentials", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db exec credentials create stays operator session only", http.MethodPost, "/admin/db-execution-credentials", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db exec credential update stays operator session only", http.MethodPut, "/admin/db-execution-credentials/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db exec credential delete stays operator session only", http.MethodDelete, "/admin/db-execution-credentials/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db exec credential test stays operator session only", http.MethodPost, "/admin/db-execution-credentials/1/test", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db ddl runners list stays operator session only", http.MethodGet, "/admin/db-ddl-runners", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db ddl runners create stays operator session only", http.MethodPost, "/admin/db-ddl-runners", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db ddl runner update stays operator session only", http.MethodPut, "/admin/db-ddl-runners/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db ddl runner rotate-token stays operator session only", http.MethodPost, "/admin/db-ddl-runners/1/rotate-token", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"db ddl runner delete stays operator session only", http.MethodDelete, "/admin/db-ddl-runners/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change sql execution plans list stays operator session only", http.MethodGet, "/changes/1/execution-plans", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change sql execution plan compile stays operator session only", http.MethodPost, "/changes/1/execution-plans", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change sql execution get stays operator session only", http.MethodGet, "/changes/1/execution", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change sql execution admit stays operator session only", http.MethodPost, "/changes/1/execution", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change sql execution control stays operator session only", http.MethodPost, "/changes/1/execution/control", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change sql execution cut-over stays operator session only", http.MethodPost, "/changes/1/execution/cut-over", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change sql execution flashback-plan stays operator session only", http.MethodPost, "/changes/1/execution/flashback-plan", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change sql execution rollback stays operator session only", http.MethodPost, "/changes/1/execution/rollback", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"change sql execution reconcile stays operator session only", http.MethodPost, "/changes/1/execution/reconcile", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"ddl runner heartbeat rejects chmp machine token", http.MethodPost, "/ddl-runner/heartbeat", model.MachineScopeOpsRead, http.StatusUnauthorized, "unauthorized", false},
		{"ddl runner claim rejects chmp machine token", http.MethodPost, "/ddl-runner/claim", model.MachineScopeOpsRead, http.StatusUnauthorized, "unauthorized", false},
		{"ddl runner lease rejects chmp machine token", http.MethodPost, "/ddl-runner/executions/1/lease", model.MachineScopeOpsRead, http.StatusUnauthorized, "unauthorized", false},
		{"ddl runner complete rejects chmp machine token", http.MethodPost, "/ddl-runner/executions/1/complete", model.MachineScopeOpsRead, http.StatusUnauthorized, "unauthorized", false},
		{"gitops sql integrations list stays operator session only", http.MethodGet, "/admin/gitops-sql-integrations", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"gitops sql integrations create stays operator session only", http.MethodPost, "/admin/gitops-sql-integrations", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"gitops sql integrations rewrap stays operator session only", http.MethodPost, "/admin/gitops-sql/rewrap", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"gitops sql integration update stays operator session only", http.MethodPatch, "/admin/gitops-sql-integrations/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"gitops sql integration rotate stays operator session only", http.MethodPost, "/admin/gitops-sql-integrations/1/rotate-secret", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"gitops sql integration delete stays operator session only", http.MethodDelete, "/admin/gitops-sql-integrations/1", model.MachineScopeInventoryRead, http.StatusForbidden, "machine_scope_denied", false},
		{"gitops sql revisions list stays operator session only", http.MethodGet, "/gitops-sql-revisions", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"gitops sql revision detail stays operator session only", http.MethodGet, "/gitops-sql-revisions/1", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"gitops sql revision adopt stays operator session only", http.MethodPost, "/gitops-sql-revisions/1/adopt", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"gitops sql revision reject stays operator session only", http.MethodPost, "/gitops-sql-revisions/1/reject", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql rollout pipelines list stays operator session only", http.MethodGet, "/sql-rollout-pipelines", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql rollout pipeline detail stays operator session only", http.MethodGet, "/sql-rollout-pipelines/1", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql rollout pipeline create stays operator session only", http.MethodPost, "/sql-rollout-pipelines", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql rollout pipeline update stays operator session only", http.MethodPut, "/sql-rollout-pipelines/1", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql rollout pipeline delete stays operator session only", http.MethodDelete, "/sql-rollout-pipelines/1", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql rollouts list stays operator session only", http.MethodGet, "/sql-rollouts", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql rollout detail stays operator session only", http.MethodGet, "/sql-rollouts/1", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql rollout create stays operator session only", http.MethodPost, "/sql-rollouts", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql rollout stage compile stays operator session only", http.MethodPost, "/sql-rollouts/1/stages/1/compile", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql rollout stage submit stays operator session only", http.MethodPost, "/sql-rollouts/1/stages/1/submit", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql rollout stage approve stays operator session only", http.MethodPost, "/sql-rollouts/1/stages/1/approve", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql rollout stage execute stays operator session only", http.MethodPost, "/sql-rollouts/1/stages/1/execute", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql rollout pause stays operator session only", http.MethodPost, "/sql-rollouts/1/pause", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql rollout resume stays operator session only", http.MethodPost, "/sql-rollouts/1/resume", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
		{"sql rollout cancel stays operator session only", http.MethodPost, "/sql-rollouts/1/cancel", model.MachineScopeOpsRead, http.StatusForbidden, "machine_scope_denied", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			machine := &scopeMatrixMachineService{granted: tc.granted}
			views := &scopeMatrixNamedViewService{}
			server := NewTestServer()
			server.deps.MachinePrincipalService = machine
			server.deps.MachineCredentialService = machine
			server.deps.NamedInventoryViewService = views
			server.deps.QueryExecutionService = &stubQueryExec{}
			server.deps.QueryExplainService = &stubExplainAPI{}
			server.deps.QueryAccessRequestService = service.NewQueryAccessRequestService(newAPITestAccessStore(), nil, nil)
			server.deps.UserAdminService = &stubUserAdminAPI{}
			server.deps.UserMFAService = &stubUserMFABoundaryAPI{}
			server.deps.TeamService = &stubTeamBoundaryAPI{}
			server.deps.SecurityPolicyService = &stubSecurityPolicyBoundaryAPI{}
			server.deps.WebhookService = &stubWebhookBoundaryAPI{}
			server.deps.AlertIntegrationService = &stubAlertIntegrationBoundaryAPI{}
			server.deps.AlertIntakeService = &stubAlertIntakeBoundaryAPI{}
			server.deps.IncidentService = &stubIncidentBoundaryAPI{}
			server.deps.IncidentForensicsService = &stubIncidentForensicsBoundaryAPI{}
			server.deps.PostmortemDraftService = &stubPostmortemDraftBoundaryAPI{}
			server.deps.OncallService = &stubOncallBoundaryAPI{}
			server.deps.EscalationPolicyService = &stubEscalationPolicyBoundaryAPI{}
			server.deps.BlastRadiusService = &stubBlastRadiusBoundaryAPI{}
			server.deps.ProbeConfigService = &stubProbeConfigBoundaryAPI{}
			server.deps.GovernanceWindowService = &stubGovernanceWindowBoundaryAPI{}
			server.deps.ChangeRequestService = &stubChangeRequestBoundaryAPI{}
			server.deps.RunbookTargetService = &stubRunbookTargetBoundaryAPI{}
			server.deps.RunbookService = &stubRunbookBoundaryAPI{}
			server.deps.RunbookExecutionService = &stubRunbookExecutionBoundaryAPI{}
			server.deps.DiscoveryRunService = &stubDiscoveryRunBoundaryAPI{}
			server.deps.SREMetricsService = &stubSREMetricsBoundaryAPI{}
			server.deps.ServiceSLOService = &stubServiceSLOBoundaryAPI{}
			server.deps.IMCallbackService = &stubIMCallbackBoundaryAPI{}
			server.deps.CIIntegrationService = &stubCIIntegrationBoundaryAPI{}
			server.deps.KMSSecurityService = &stubKMSSecurityBoundaryAPI{}
			server.deps.ComplianceService = &stubComplianceBoundaryAPI{}
			server.deps.ScheduledJobService = &stubScheduledJobBoundaryAPI{}
			server.deps.ExpiryRadarService = &stubExpiryRadarBoundaryAPI{}
			server.deps.DBHealthDigestService = &stubDBHealthDigestBoundaryAPI{}
			server.deps.StatusPageService = &stubStatusPageBoundaryAPI{}
			server.deps.SQLPrecheckService = &stubSQLPrecheckBoundaryAPI{}
			server.deps.SQLAuditRuleService = &stubSQLAuditRuleBoundaryAPI{}
			server.deps.DataDictionaryService = &stubDataDictionaryBoundaryAPI{}
			server.deps.TeamSQLSnippetService = &stubTeamSnippetBoundaryAPI{}
			server.deps.SchemaDiffService = &stubSchemaDiffBoundaryAPI{}
			server.deps.DisclosureDiscoveryService = &stubDisclosureDiscoveryBoundaryAPI{}
			server.deps.DBDiagnosticsService = &stubDBDiagnosticsBoundaryAPI{}
			server.deps.DBMaintenanceService = &stubDBMaintenanceBoundaryAPI{}
			server.deps.IncidentForensicsService = &stubIncidentForensicsBoundaryAPI{}
			server.deps.DBExecCredentialService = &stubDBExecCredentialBoundaryAPI{}
			server.deps.DBDDLRunnerService = &stubDBDDLRunnerBoundaryAPI{}
			server.deps.SQLExecPlanService = &stubSQLExecPlanBoundaryAPI{}
			server.deps.SQLExecService = &stubSQLExecBoundaryAPI{}
			server.deps.ChangePreflightService = &stubChangePreflightBoundaryAPI{}
			server.deps.ApprovalWorkflowService = &stubApprovalWorkflowBoundaryAPI{}
			server.deps.GitOpsSQLService = &stubGitOpsSQLBoundaryAPI{}
			server.deps.SQLRolloutService = &stubSQLRolloutBoundaryAPI{}
			server.deps.QueryCredentialSecretService = &stubQueryCredentialSecretBoundaryAPI{}
			server.deps.WorkbookEngineConfigService = &stubWorkbookEngineConfigBoundaryAPI{}
			server.deps.OnboardingSummaryService = &stubOnboardingSummaryBoundaryAPI{}
			server.deps.PresenceService = &stubPresenceBoundaryAPI{}
			server.deps.AIProxyService = &stubAIProxyBoundaryAPI{}
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Authorization", "Bearer chmp_route-test.secret")
			rec := httptest.NewRecorder()

			NewRouter(server.deps).ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantCode != "" && !strings.Contains(rec.Body.String(), `"error":"`+tc.wantCode+`"`) {
				t.Fatalf("body = %s, want controlled code %q", rec.Body.String(), tc.wantCode)
			}
			if views.shared != tc.wantShared {
				t.Fatalf("ListShared called = %t, want %t", views.shared, tc.wantShared)
			}
		})
	}
}

func TestMachineHealthObservationUsesVerifiedPrincipalObserver(t *testing.T) {
	machine := &scopeMatrixMachineService{granted: model.MachineScopeHealthWrite}
	server := NewTestServer()
	server.deps.MachineCredentialService = machine
	req := httptest.NewRequest(http.MethodPost, "/resources/1/health-observations", strings.NewReader(`{"status":"warning","observedAt":"2026-08-30T00:00:00Z","observer":"spoofed"}`))
	req.Header.Set("Authorization", "Bearer chmp_route-test.secret")
	rec := httptest.NewRecorder()

	NewRouter(server.deps).ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	resource, err := server.deps.ResourceService.Get(1)
	if err != nil {
		t.Fatal(err)
	}
	if resource.HealthObserver != "machine:collector-a" {
		t.Fatalf("observer = %q, want verified machine principal", resource.HealthObserver)
	}
}

func TestMachineExecutePassesPrincipalIdentityNotCredential(t *testing.T) {
	machine := &scopeMatrixMachineService{granted: model.MachineScopeGovernedSelect}
	stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{Status: model.QueryExecutionSuccess}}
	server := NewTestServer()
	server.deps.MachineCredentialService = machine
	server.deps.QueryExecutionService = stub
	req := httptest.NewRequest(http.MethodPost, "/query-targets/22/execute", strings.NewReader(`{"statement":"select 1"}`))
	req.Header.Set("Authorization", "Bearer chmp_route-test.secret")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	NewRouter(server.deps).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	want := model.QueryExecutionIdentity{Kind: model.QueryExecutionActorMachine, ID: 91}
	if stub.gotIdentity != want {
		t.Fatalf("identity = %+v, want %+v (credential id 92 must not become evidence identity)", stub.gotIdentity, want)
	}
}

func TestMachineCredentialErrorsAreControlledAndOmitSecret(t *testing.T) {
	tests := []struct {
		name string
		err  error
		code string
	}{
		{"malformed", service.ErrMachineCredentialInvalid, "machine_credential_invalid"},
		{"expired", service.ErrMachineCredentialExpired, "machine_credential_expired"},
		{"revoked", service.ErrMachineCredentialRevoked, "machine_credential_revoked"},
		{"scope", service.ErrMachineScopeDenied, "machine_scope_denied"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			machine := &scopeMatrixMachineService{err: tc.err}
			server := NewTestServer()
			server.deps.MachinePrincipalService = machine
			server.deps.MachineCredentialService = machine
			secret := "chmp_route-test.do-not-echo"
			req := httptest.NewRequest(http.MethodGet, "/resources/not-an-id", nil)
			req.Header.Set("Authorization", "Bearer "+secret)
			rec := httptest.NewRecorder()

			NewRouter(server.deps).ServeHTTP(rec, req)

			if !strings.Contains(rec.Body.String(), `"error":"`+tc.code+`"`) {
				t.Fatalf("body = %s, want controlled code %q", rec.Body.String(), tc.code)
			}
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatal("controlled error echoed the machine credential")
			}
		})
	}
}

func TestRecordServiceDeploymentRejectsPersonalMachinePrincipal(t *testing.T) {
	personal := &scopeMatrixMachineService{granted: model.MachineScopeDeploymentsWrite, personalOwnerID: 7}
	server := NewTestServer()
	server.deps.MachineCredentialService = personal
	server.deps.DeploymentService = service.NewDeploymentService(nil, nil, nil)
	body := `{"eventId":"rel-1","serviceId":1,"environmentId":2,"deployedAt":"2026-12-03T12:00:00Z","sourceUrl":"https://github.com/Fanduzi/ControlHub-Backend/commit/` + strings.Repeat("a", 40) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/admin/service-deployments", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer chmp_personal.secret")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	NewRouter(server.deps).ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"machine_scope_denied"`) {
		t.Fatalf("personal token on /admin/service-deployments = %d %s, want 403 machine_scope_denied", rec.Code, rec.Body.String())
	}
}

type stubPersonalSREBudget struct {
	reserveErr error
	reserved   int
	settled    int
}

func (b *stubPersonalSREBudget) Reserve(context.Context, uint64, int) (uint64, error) {
	b.reserved++
	if b.reserveErr != nil {
		return 0, b.reserveErr
	}
	return uint64(b.reserved), nil
}

func (b *stubPersonalSREBudget) Settle(context.Context, uint64, uint64, uint64, int) error {
	b.settled++
	return nil
}

func TestPersonalSRERouteScopeBudgetAndMFAMatrix(t *testing.T) {
	newPersonalRouter := func(granted model.MachineScope, budget service.PersonalQueryBudget, requireProdMFA, mfaEnrolled bool) http.Handler {
		machine := &scopeMatrixMachineService{
			granted:         granted,
			personalOwnerID: 7,
			requireProdMFA:  requireProdMFA,
			mfaEnrolled:     mfaEnrolled,
		}
		server := NewTestServer()
		server.deps.MachinePrincipalService = machine
		server.deps.MachineCredentialService = machine
		server.deps.PersonalQueryBudget = budget
		server.deps.IncidentService = &stubIncidentBoundaryAPI{}
		server.deps.IncidentForensicsService = &stubIncidentForensicsBoundaryAPI{}
		server.deps.PostmortemDraftService = &stubPostmortemDraftBoundaryAPI{}
		server.deps.BlastRadiusService = &stubBlastRadiusBoundaryAPI{}
		server.deps.GovernanceWindowService = &stubGovernanceWindowBoundaryAPI{}
		server.deps.ChangeRequestService = &stubChangeRequestBoundaryAPI{}
		server.deps.ChangePreflightService = &stubChangePreflightBoundaryAPI{}
		server.deps.ApprovalWorkflowService = &stubApprovalWorkflowBoundaryAPI{}
		server.deps.SQLExecService = &stubSQLExecBoundaryAPI{}
		server.deps.RunbookService = &stubRunbookBoundaryAPI{}
		server.deps.RunbookExecutionService = &stubRunbookExecutionBoundaryAPI{}
		server.deps.DiscoveryRunService = &stubDiscoveryRunBoundaryAPI{}
		server.deps.SREMetricsService = &stubSREMetricsBoundaryAPI{}
		server.deps.ServiceSLOService = &stubServiceSLOBoundaryAPI{}
		server.deps.SQLPrecheckService = &stubSQLPrecheckBoundaryAPI{}
		server.deps.SQLAuditRuleService = &stubSQLAuditRuleBoundaryAPI{}
		server.deps.TeamSQLSnippetService = &stubTeamSnippetBoundaryAPI{}
		server.deps.SchemaDiffService = &stubSchemaDiffBoundaryAPI{}
		server.deps.DisclosureDiscoveryService = &stubDisclosureDiscoveryBoundaryAPI{}
		server.deps.DBDiagnosticsService = &stubDBDiagnosticsBoundaryAPI{}
		server.deps.DBMaintenanceService = &stubDBMaintenanceBoundaryAPI{}
		server.deps.DBHealthDigestService = &stubDBHealthDigestBoundaryAPI{}
		server.deps.DBExecCredentialService = &stubDBExecCredentialBoundaryAPI{}
		return NewRouter(server.deps)
	}

	// 1. Every allowed personal SRE read + draft route succeeds and charges PersonalQueryBudget.
	allowedCases := []struct {
		name       string
		method     string
		path       string
		body       string
		scope      model.MachineScope
		wantStatus int
	}{
		{"list incidents", http.MethodGet, "/incidents", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get incident (zero HTTP 500)", http.MethodGet, "/incidents/1", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get incident forensics", http.MethodGet, "/incidents/1/forensics", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get database workload", http.MethodGet, "/databases/22/workload", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get databases health summary", http.MethodGet, "/databases/health-summary", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get database health profile", http.MethodGet, "/databases/22/health-profile", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get table lifecycle timeline", http.MethodGet, "/databases/22/tables/lifecycle?table=orders", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get database maintenance lock", http.MethodGet, "/databases/22/maintenance-lock", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get blast radius", http.MethodGet, "/resources/1/blast-radius", "", model.MachineScopeRelationsRead, http.StatusOK},
		{"list changes", http.MethodGet, "/changes", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get change", http.MethodGet, "/changes/1", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get change preflight", http.MethodGet, "/changes/1/preflight", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get change preflight history", http.MethodGet, "/changes/1/preflight/history", "", model.MachineScopeOpsRead, http.StatusOK},
		{"list governance windows", http.MethodGet, "/governance-windows", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get governance window", http.MethodGet, "/governance-windows/1", "", model.MachineScopeOpsRead, http.StatusOK},
		{"list runbooks", http.MethodGet, "/runbooks", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get runbook", http.MethodGet, "/runbooks/1", "", model.MachineScopeOpsRead, http.StatusOK},
		{"dry-run runbook", http.MethodPost, "/runbooks/1/dry-run", `{}`, model.MachineScopeOpsRead, http.StatusOK},
		{"sre metrics summary", http.MethodGet, "/ops/metrics/sre", "", model.MachineScopeOpsRead, http.StatusOK},
		{"sre metrics trends", http.MethodGet, "/ops/metrics/sre/trends", "", model.MachineScopeOpsRead, http.StatusOK},
		{"list discovery runs", http.MethodGet, "/ops/discovery-runs", "", model.MachineScopeOpsRead, http.StatusOK},
		{"list service slos", http.MethodGet, "/ops/slos", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get service slo", http.MethodGet, "/ops/slos/1", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get postmortem draft via ops:read", http.MethodGet, "/incidents/1/postmortem-draft", "", model.MachineScopeOpsRead, http.StatusOK},
		{"get postmortem draft via postmortem:draft", http.MethodGet, "/incidents/1/postmortem-draft", "", model.MachineScopePostmortemDraft, http.StatusOK},
		{"put postmortem draft", http.MethodPut, "/incidents/1/postmortem-draft", `{"summary":"AI draft"}`, model.MachineScopePostmortemDraft, http.StatusOK},
		{"delete postmortem draft", http.MethodDelete, "/incidents/1/postmortem-draft", "", model.MachineScopePostmortemDraft, http.StatusNoContent},
	}
	for _, tc := range allowedCases {
		t.Run("allowed/"+tc.name, func(t *testing.T) {
			budget := &stubPersonalSREBudget{}
			router := newPersonalRouter(tc.scope, budget, false, false)
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer chmp_personal.secret")
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if budget.reserved != 1 || budget.settled != 1 {
				t.Fatalf("budget = reserved:%d settled:%d, want 1/1", budget.reserved, budget.settled)
			}
		})
	}

	// 2. Every mutating, approval, execute, promote, and SLO-write route stays strictly 403 machine_scope_denied.
	forbiddenCases := []struct {
		method string
		path   string
		scope  model.MachineScope
	}{
		{http.MethodPost, "/incidents", model.MachineScopeOpsRead},
		{http.MethodPost, "/incidents/1/acknowledge", model.MachineScopeOpsRead},
		{http.MethodPost, "/incidents/1/mitigate", model.MachineScopeOpsRead},
		{http.MethodPost, "/incidents/1/resolve", model.MachineScopeOpsRead},
		{http.MethodPost, "/incidents/1/reopen", model.MachineScopeOpsRead},
		{http.MethodPost, "/incidents/1/notes", model.MachineScopeOpsRead},
		{http.MethodPut, "/incidents/1/postmortem", model.MachineScopePostmortemDraft},
		{http.MethodPost, "/incidents/1/postmortem-draft/promote", model.MachineScopePostmortemDraft},
		{http.MethodPost, "/incidents/1/postmortem-draft/promote", model.MachineScopeOpsRead},
		{http.MethodPost, "/incidents/1/link-investigation", model.MachineScopeOpsRead},
		{http.MethodPut, "/incidents/1/postmortem-draft", model.MachineScopeOpsRead},
		{http.MethodDelete, "/incidents/1/postmortem-draft", model.MachineScopeOpsRead},
		{http.MethodPost, "/changes", model.MachineScopeOpsRead},
		{http.MethodPatch, "/changes/1", model.MachineScopeOpsRead},
		{http.MethodPost, "/changes/1/submit", model.MachineScopeOpsRead},
		{http.MethodPost, "/changes/1/approve", model.MachineScopeOpsRead},
		{http.MethodPost, "/changes/1/reject", model.MachineScopeOpsRead},
		{http.MethodPost, "/changes/1/start", model.MachineScopeOpsRead},
		{http.MethodPost, "/changes/1/complete", model.MachineScopeOpsRead},
		{http.MethodPost, "/changes/1/cancel", model.MachineScopeOpsRead},
		{http.MethodPost, "/changes/1/preflight", model.MachineScopeOpsRead},
		{http.MethodGet, "/sql-rollouts/1/stages/1/preflight", model.MachineScopeOpsRead},
		{http.MethodGet, "/admin/approval-workflows", model.MachineScopeOpsRead},
		{http.MethodPost, "/admin/approval-workflows", model.MachineScopeOpsRead},
		{http.MethodPut, "/admin/approval-workflows/1", model.MachineScopeOpsRead},
		{http.MethodDelete, "/admin/approval-workflows/1", model.MachineScopeOpsRead},
		{http.MethodPost, "/changes/1/execution/schedule", model.MachineScopeOpsRead},
		{http.MethodPost, "/changes/1/execution/schedule/cancel", model.MachineScopeOpsRead},
		{http.MethodPost, "/governance-windows", model.MachineScopeOpsRead},
		{http.MethodPost, "/governance-windows/1/cancel", model.MachineScopeOpsRead},
		{http.MethodPost, "/runbooks", model.MachineScopeOpsRead},
		{http.MethodPost, "/runbooks/1/versions", model.MachineScopeOpsRead},
		{http.MethodPost, "/runbooks/1/publish", model.MachineScopeOpsRead},
		{http.MethodPost, "/runbooks/1/archive", model.MachineScopeOpsRead},
		{http.MethodPost, "/runbooks/1/executions", model.MachineScopeOpsRead},
		{http.MethodGet, "/runbook-executions", model.MachineScopeOpsRead},
		{http.MethodPost, "/runbook-executions/1/approve", model.MachineScopeOpsRead},
		{http.MethodPost, "/runbook-executions/1/reject", model.MachineScopeOpsRead},
		{http.MethodPost, "/runbook-executions/1/execute", model.MachineScopeOpsRead},
		{http.MethodPost, "/runbook-executions/1/cancel", model.MachineScopeOpsRead},
		{http.MethodPost, "/ops/slos", model.MachineScopeOpsRead},
		{http.MethodPatch, "/ops/slos/1", model.MachineScopeOpsRead},
		{http.MethodDelete, "/ops/slos/1", model.MachineScopeOpsRead},
		{http.MethodPost, "/changes/sql-lint", model.MachineScopeOpsRead},
		{http.MethodGet, "/changes/1/sql-prechecks", model.MachineScopeOpsRead},
		{http.MethodPost, "/changes/1/sql-prechecks", model.MachineScopeOpsRead},
		{http.MethodGet, "/changes/1/sql-prechecks/1", model.MachineScopeOpsRead},
		{http.MethodGet, "/sql-audit-rules", model.MachineScopeOpsRead},
		{http.MethodPut, "/admin/sql-audit-rules", model.MachineScopeOpsRead},
		{http.MethodPost, "/admin/sql-audit-rules/reset", model.MachineScopeOpsRead},
		{http.MethodGet, "/query/team-snippets", model.MachineScopeOpsRead},
		{http.MethodPost, "/query/team-snippets", model.MachineScopeOpsRead},
		{http.MethodGet, "/query/team-snippets/1", model.MachineScopeOpsRead},
		{http.MethodPatch, "/query/team-snippets/1", model.MachineScopeOpsRead},
		{http.MethodDelete, "/query/team-snippets/1", model.MachineScopeOpsRead},
		{http.MethodPost, "/query/schema-diff", model.MachineScopeOpsRead},
		{http.MethodPost, "/query/schema-diff/create-change", model.MachineScopeOpsRead},
		{http.MethodPost, "/admin/query-disclosure-policies/discover", model.MachineScopeOpsRead},
		{http.MethodPost, "/admin/query-disclosure-policies/apply-suggestions", model.MachineScopeOpsRead},
		{http.MethodGet, "/admin/db-diagnostic-credentials", model.MachineScopeOpsRead},
		{http.MethodPost, "/admin/db-diagnostic-credentials", model.MachineScopeOpsRead},
		{http.MethodPut, "/admin/db-diagnostic-credentials/1", model.MachineScopeOpsRead},
		{http.MethodDelete, "/admin/db-diagnostic-credentials/1", model.MachineScopeOpsRead},
		{http.MethodPost, "/admin/db-diagnostic-credentials/1/test", model.MachineScopeOpsRead},
		{http.MethodGet, "/admin/db-diagnostic-targets", model.MachineScopeOpsRead},
		{http.MethodPost, "/admin/db-diagnostic-targets", model.MachineScopeOpsRead},
		{http.MethodPut, "/admin/db-diagnostic-targets/1", model.MachineScopeOpsRead},
		{http.MethodDelete, "/admin/db-diagnostic-targets/1", model.MachineScopeOpsRead},
		{http.MethodGet, "/admin/db-health-scoring-policies", model.MachineScopeOpsRead},
		{http.MethodPut, "/admin/db-health-scoring-policies/default", model.MachineScopeOpsRead},
		{http.MethodDelete, "/admin/db-health-scoring-policies/engine:mysql", model.MachineScopeOpsRead},
		{http.MethodGet, "/databases/22/diagnostics/overview", model.MachineScopeOpsRead},
		{http.MethodGet, "/databases/22/diagnostics/history", model.MachineScopeOpsRead},
		{http.MethodPost, "/incidents/1/forensics/capture", model.MachineScopeOpsRead},
		{http.MethodGet, "/databases/22/slow-queries/top", model.MachineScopeOpsRead},
		{http.MethodGet, "/databases/22/slow-queries/trends", model.MachineScopeOpsRead},
		{http.MethodPost, "/databases/22/slow-queries/draft-index-change", model.MachineScopeSQLChangeDraft},
		{http.MethodGet, "/databases/22/pg-maintenance-advisor", model.MachineScopeOpsRead},
		{http.MethodGet, "/databases/22/remediations", model.MachineScopeOpsRead},
		{http.MethodPost, "/databases/22/remediations", model.MachineScopeOpsRead},
		{http.MethodPost, "/databases/22/maintenance/archive-estimate", model.MachineScopeOpsRead},
		{http.MethodGet, "/databases/22/maintenance/ghost-orphans", model.MachineScopeOpsRead},
		{http.MethodGet, "/db-execution-credentials", model.MachineScopeOpsRead},
		{http.MethodGet, "/ops/db-health-digest/preview", model.MachineScopeOpsRead},
		{http.MethodPut, "/query-disclosure-policies/bulk", model.MachineScopeOpsRead},
	}
	for _, tc := range forbiddenCases {
		t.Run("forbidden/"+tc.method+"_"+tc.path+"_"+string(tc.scope), func(t *testing.T) {
			router := newPersonalRouter(tc.scope, &stubPersonalSREBudget{}, false, false)
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer chmp_personal.secret")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"machine_scope_denied"`) {
				t.Fatalf("%s %s = %d %s, want 403 machine_scope_denied", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		})
	}

	// 3. Fail-closed budget checks: unwired budget -> 502, exhausted budget -> 429 + Retry-After.
	t.Run("budget unwired fails closed 502", func(t *testing.T) {
		router := newPersonalRouter(model.MachineScopeOpsRead, nil, false, false)
		req := httptest.NewRequest(http.MethodGet, "/incidents", nil)
		req.Header.Set("Authorization", "Bearer chmp_personal.secret")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), `"error":"query_backend_error"`) {
			t.Fatalf("unwired budget = %d %s, want 502 query_backend_error", rec.Code, rec.Body.String())
		}
	})
	t.Run("budget exhausted returns 429 with Retry-After", func(t *testing.T) {
		router := newPersonalRouter(model.MachineScopeOpsRead, &stubPersonalSREBudget{reserveErr: service.ErrQueryRateLimited}, false, false)
		req := httptest.NewRequest(http.MethodGet, "/incidents", nil)
		req.Header.Set("Authorization", "Bearer chmp_personal.secret")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" || !strings.Contains(rec.Body.String(), `"error":"query_rate_limited"`) {
			t.Fatalf("exhausted budget = %d retry=%q %s, want 429 query_rate_limited", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
		}
	})

	// 4. Fail-closed personal prod-MFA gate on multi-entity SRE list/aggregate routes.
	for _, listPath := range []string{
		"/incidents",
		"/changes",
		"/governance-windows",
		"/runbooks",
		"/ops/metrics/sre",
		"/ops/metrics/sre/trends",
		"/ops/discovery-runs",
		"/ops/slos",
	} {
		t.Run("prod_mfa_fail_closed/"+listPath, func(t *testing.T) {
			router := newPersonalRouter(model.MachineScopeOpsRead, &stubPersonalSREBudget{}, true, false)
			req := httptest.NewRequest(http.MethodGet, listPath, nil)
			req.Header.Set("Authorization", "Bearer chmp_personal.secret")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"mfa_enrollment_required"`) {
				t.Fatalf("GET %s without MFA = %d %s, want 403 mfa_enrollment_required", listPath, rec.Code, rec.Body.String())
			}
		})
	}
}
