//go:build integration

package integration

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
)

// Use distinct live users and credentials through the HTTP router. Failure
// diagnostics deliberately omit response bodies that can carry a one-time secret.
func TestPersonalQueryCredentialOwnershipHTTP(t *testing.T) {
	executor, target, db := setupQuerySandboxTarget(t)
	executor.WithPersonalQueryBudget(mysql.NewPersonalQueryBudget(db, 30, 1000))
	users := mysql.NewUserRepository(db)
	ownerOnly := service.NewMachinePrincipalService(mysql.NewMachinePrincipalRepository(db))
	machines := service.NewMachinePrincipalService(mysql.NewMachinePrincipalRepository(db)).WithPersonalQueries()
	router := api.NewRouter(api.Dependencies{
		AuthService:             service.NewAuthService(users, authzIntegrationSecret),
		AuditService:            service.NewAuditService(mysql.NewAuditRepository(db)),
		MachinePrincipalService: machines, MachineCredentialService: machines,
		QueryExecutionService: executor, QueryExecutionAuth: api.QueryExecutionAuthConfig{Clock: time.Now},
	})
	actor := func(email string) (uint64, string) {
		id := insertAuthzTestUser(t, db, email, "editor")
		t.Cleanup(func() { deleteAuthzTestUser(t, db, id) })
		return id, mustLogin(t, router, email, "secret123")
	}
	alice, aliceSession := actor("personal-alice@example.invalid")
	bob, bobSession := actor("personal-bob@example.invalid")
	call := func(method, path, token, body string, status int) []byte {
		t.Helper()
		rec := doBearerWithBody(t, router, method, path, token, body)
		if rec.Code != status {
			t.Fatalf("%s %s: HTTP %d, want %d", method, path, rec.Code, status)
		}
		return rec.Body.Bytes()
	}
	issue := func(owner uint64, session string) model.MachineCredentialIssue {
		t.Helper()
		var result model.MachineCredentialIssue
		if err := json.Unmarshal(call(http.MethodPost, "/me/machine-principals", session, `{"name":"local query client"}`, 201), &result); err != nil {
			t.Fatal("invalid credential envelope")
		}
		if result.Secret == "" || result.Principal.OwnerUserID == nil || *result.Principal.OwnerUserID != owner || result.Credential.ID == 0 || len(result.Credential.Scopes) != 1 || result.Credential.Scopes[0] != model.MachineScopeGovernedSelect {
			t.Fatal("wrong personal issue contract")
		}
		return result
	}
	a, b := issue(alice, aliceSession), issue(bob, bobSession)
	if _, err := ownerOnly.Authenticate(t.Context(), a.Secret, model.MachineScopeGovernedSelect); !errors.Is(err, service.ErrMachineScopeDenied) {
		t.Fatal("default assembly accepted a personal credential")
	}
	if _, err := ownerOnly.CreateOwn(t.Context(), service.AuthenticatedUser{ID: alice, Role: "editor"}, model.PersonalMachinePrincipalCreateRequest{Name: "closed"}); !errors.Is(err, service.ErrPersonalQueryDisabled) {
		t.Fatal("default assembly allowed personal issuance")
	}
	if a.Principal.ID == b.Principal.ID {
		t.Fatal("test users must have independent machine identities")
	}
	for _, user := range []struct {
		session          string
		owner, principal uint64
	}{{aliceSession, alice, a.Principal.ID}, {bobSession, bob, b.Principal.ID}} {
		var list struct {
			Items []model.MachinePrincipalListItem `json:"items"`
		}
		if err := json.Unmarshal(call(http.MethodGet, "/me/machine-principals", user.session, "", 200), &list); err != nil {
			t.Fatal("invalid lifecycle list")
		}
		if len(list.Items) != 1 || list.Items[0].ID != user.principal || list.Items[0].OwnerUserID == nil || *list.Items[0].OwnerUserID != user.owner {
			t.Fatal("wrong ownership scope in list")
		}
	}
	call(http.MethodPost, "/me/machine-principals", aliceSession, `{"name":"other","ownerUserId":1}`, 400)
	call(http.MethodPost, "/me/machine-principals", aliceSession, `{"name":"other","scopes":["audit:read"]}`, 400)
	queryPath := fmt.Sprintf("/query-targets/%d/execute", target)
	const body = `{"statement":"SELECT id FROM qe_sandbox_fixtures WHERE id = 1"}`
	for _, who := range []struct {
		token           string
		user, principal uint64
	}{{aliceSession, alice, 0}, {a.Secret, alice, a.Principal.ID}, {b.Secret, bob, b.Principal.ID}} {
		var result model.QueryExecuteResponse
		if err := json.Unmarshal(call(http.MethodPost, queryPath, who.token, body, 200), &result); err != nil || result.ExecutionID == 0 || len(result.Rows) != 1 || fmt.Sprint(result.Rows[0]) != "[1]" {
			t.Fatal("governed answer mismatch")
		}
		var user, principal, owner sql.Null[uint64]
		if err := db.QueryRow(`SELECT e.actor_user_id, e.actor_machine_principal_id, p.owner_user_id FROM query_executions e LEFT JOIN machine_principals p ON p.id=e.actor_machine_principal_id WHERE e.id=?`, result.ExecutionID).Scan(&user, &principal, &owner); err != nil {
			t.Fatal(err)
		}
		if who.principal == 0 {
			if !user.Valid || user.V != who.user || principal.Valid || owner.Valid {
				t.Fatal("human execution attribution mismatch")
			}
		} else if user.Valid || !principal.Valid || principal.V != who.principal || !owner.Valid || owner.V != who.user {
			t.Fatal("personal agent attribution mismatch")
		}
	}
	revokeA := fmt.Sprintf("/me/machine-credentials/%d/revoke", a.Credential.ID)
	call(http.MethodGet, "/me/machine-principals", a.Secret, "", 403)
	call(http.MethodPost, "/me/machine-principals", a.Secret, `{"name":"invalid actor"}`, 403)
	call(http.MethodPost, revokeA, a.Secret, "", 403)
	call(http.MethodPost, revokeA, bobSession, "", 404)
	call(http.MethodPost, revokeA, aliceSession, "", 204)
	call(http.MethodPost, queryPath, a.Secret, body, 401)
	call(http.MethodPost, queryPath, b.Secret, body, 200)
	if err := users.SetActive(bob, false); err != nil {
		t.Fatal(err)
	}
	call(http.MethodPost, queryPath, b.Secret, body, 401)
	if err := users.SetActive(bob, true); err != nil {
		t.Fatal(err)
	}
	call(http.MethodPost, queryPath, b.Secret, body, 401)
	bobSession = mustLogin(t, router, "personal-bob@example.invalid", "secret123")
	replacement := issue(bob, bobSession)
	call(http.MethodPost, queryPath, replacement.Secret, body, 200)
	var after struct {
		Items []struct {
			ID               uint64                             `json:"id"`
			OwnerInvalidated bool                               `json:"ownerInvalidated"`
			Credentials      []model.MachineCredentialLifecycle `json:"credentials"`
		} `json:"items"`
	}
	if err := json.Unmarshal(call(http.MethodGet, "/me/machine-principals", bobSession, "", 200), &after); err != nil || len(after.Items) != 2 {
		t.Fatal("could not list both personal principals after reactivation")
	}
	for _, item := range after.Items {
		old := item.ID == b.Principal.ID
		wantID := replacement.Credential.ID
		if old {
			wantID = b.Credential.ID
		}
		if (!old && item.ID != replacement.Principal.ID) || item.OwnerInvalidated != old || len(item.Credentials) != 1 || item.Credentials[0].ID != wantID || item.Credentials[0].RevokedAt != nil {
			t.Fatalf("reactivated owner's list disagrees with authentication for principal %d", item.ID)
		}
	}
}
