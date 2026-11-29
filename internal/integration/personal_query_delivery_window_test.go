//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
)

// Reserve at the first database clock. When the first query reaches settlement,
// let a second HTTP query consume the new minute's row, then settle there.
type budgetWindowTransition struct {
	*mysql.PersonalQueryBudget
	next            *mysql.PersonalQueryBudget
	enterNextWindow func()
}

func (b budgetWindowTransition) Settle(ctx context.Context, owner, reservation, execution uint64, rows int) error {
	b.enterNextWindow()
	return b.next.Settle(ctx, owner, reservation, execution, rows)
}

func TestPersonalBudgetHTTPDeliveryWindow429(t *testing.T) {
	_, target, db := setupQuerySandboxTarget(t)
	const epoch int64 = 1800000010
	current := mysql.NewPersonalQueryBudget(personalBudgetPool(t, epoch), 4, 1)
	next := mysql.NewPersonalQueryBudget(personalBudgetPool(t, epoch+60), 4, 1)
	router := func(b service.PersonalQueryBudget) http.Handler {
		deps, parts := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, PersonalQueryTokens: true})
		parts.QueryExecutionService.WithPersonalQueryBudget(b)
		return api.NewRouter(deps)
	}
	nextRouter := router(next)
	const email = "window-delivery@example.invalid"
	owner := insertAuthzTestUser(t, db, email, "editor")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, owner) })
	login := mustLogin(t, nextRouter, email, "secret123")
	rec := doBearerWithBody(t, nextRouter, "POST", "/me/machine-principals", login, `{"name":"window fixture"}`)
	var issued model.MachineCredentialIssue
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &issued) != nil || issued.Secret == "" {
		t.Fatal("fixture issuance failed")
	}
	path := fmt.Sprintf("/query-targets/%d/execute", target)
	query := func(key string) string {
		return fmt.Sprintf(`{"clientExecutionId":%q,"statement":"select id from qe_sandbox_fixtures where id=1","maxRows":1}`, key)
	}
	firstRouter := router(budgetWindowTransition{current, next, func() {
		r := doBearerWithBody(t, nextRouter, "POST", path, issued.Secret, query("new-window"))
		var result model.QueryExecuteResponse
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &result) != nil || result.RowCount != 1 {
			t.Fatal("second query did not consume the new window's row")
		}
	}})
	for _, attempt := range []struct {
		handler http.Handler
		key     string
	}{{firstRouter, "across-windows"}, {nextRouter, "admission-denied"}} {
		r := doBearerWithBody(t, attempt.handler, "POST", path, issued.Secret, query(attempt.key))
		var fault map[string]json.RawMessage
		if r.Code != http.StatusTooManyRequests || r.Header().Get("Retry-After") == "" || json.Unmarshal(r.Body.Bytes(), &fault) != nil || string(fault["error"]) != `"query_rate_limited"` || fault["rows"] != nil {
			t.Fatalf("%s: unexpected 429 envelope, HTTP %d", attempt.key, r.Code)
		}
	}
	var charged, executed, successfulAudits, admissionDenials int
	err := db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(e.row_count),0) FROM personal_query_reservations r JOIN query_executions e ON e.id=r.execution_id
		WHERE r.owner_user_id=? AND r.settled AND r.admitted_window=? AND r.charged_window=? AND r.charged_rows=0
		AND e.client_execution_id='across-windows' AND e.actor_machine_principal_id=? AND e.target_resource_id=? AND e.status='success'`, owner, epoch/60, epoch/60+1, issued.Principal.ID, target).Scan(&charged, &executed)
	if err != nil || charged != 1 || executed != 1 {
		t.Fatalf("delivery refusal evidence: reservations=%d executed rows=%d err=%v", charged, executed, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type='query.executed' AND result='success' AND actor_machine_principal_id=? AND target_resource_id=?`, issued.Principal.ID, target).Scan(&successfulAudits); err != nil || successfulAudits != 2 {
		t.Fatalf("successful execution audits=%d err=%v", successfulAudits, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM query_executions e LEFT JOIN personal_query_reservations r ON r.execution_id=e.id WHERE e.actor_machine_principal_id=? AND e.target_resource_id=? AND e.status='rejected' AND e.error_code='query_rate_limited' AND r.id IS NULL`, issued.Principal.ID, target).Scan(&admissionDenials); err != nil || admissionDenials != 1 {
		t.Fatalf("pre-execution admission refusals=%d err=%v", admissionDenials, err)
	}
}
