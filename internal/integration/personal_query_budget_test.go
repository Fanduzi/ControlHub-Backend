//go:build integration

package integration

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	driver "github.com/go-sql-driver/mysql"
)

// Use a DB-session clock only on the isolated metadata pool so tests exercise
// real window boundaries without timing assumptions on a busy CI runner.
func personalBudgetPool(t *testing.T, epoch int64) *sql.DB {
	t.Helper()
	cfg, err := driver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatal("fixture DSN unavailable")
	}
	if cfg.Params == nil {
		cfg.Params = make(map[string]string)
	}
	cfg.Params["timestamp"] = fmt.Sprint(epoch)
	connector, err := driver.NewConnector(cfg)
	if err != nil {
		t.Fatal("fixture connector unavailable")
	}
	pool := sql.OpenDB(connector)
	t.Cleanup(func() { pool.Close() })
	return pool
}

func TestPersonalBudgetHTTP(t *testing.T) {
	_, target, db := setupQuerySandboxTarget(t)
	const epoch int64 = 1800000010
	build := func() http.Handler {
		deps, parts := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, PersonalQueryTokens: true})
		parts.QueryExecutionService.WithPersonalQueryBudget(mysql.NewPersonalQueryBudget(personalBudgetPool(t, epoch), 4, 6))
		return api.NewRouter(deps)
	}
	router := build()
	actor := func(email string) (uint64, string) {
		t.Helper()
		id := insertAuthzTestUser(t, db, email, "editor")
		t.Cleanup(func() { deleteAuthzTestUser(t, db, id) })
		return id, mustLogin(t, router, email, "secret123")
	}
	alice, aliceSession := actor("quota-alice@example.invalid")
	bob, bobSession := actor("quota-bob@example.invalid")
	issue := func(session string) model.MachineCredentialIssue {
		t.Helper()
		r := doBearerWithBody(t, router, "POST", "/me/machine-principals", session, `{"name":"budget fixture client"}`)
		var issued model.MachineCredentialIssue
		if r.Code != 201 || json.Unmarshal(r.Body.Bytes(), &issued) != nil || issued.Secret == "" {
			t.Fatalf("issue returned HTTP %d", r.Code)
		}
		return issued
	}
	a1, a2, b := issue(aliceSession), issue(aliceSession), issue(bobSession)
	list := func(token string) model.PersonalTargetPage {
		t.Helper()
		r := doBearer(t, router, "GET", fmt.Sprintf("/query-targets?targetId=%d&q=Sandbox", target), token)
		var page model.PersonalTargetPage
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &page) != nil {
			t.Fatalf("discovery returned HTTP %d", r.Code)
		}
		return page
	}
	if page := list(a1.Secret); len(page.Items) != 1 || page.Items[0].ResourceID != target || page.Items[0].Engine != "mysql" {
		t.Fatal("eligible target not discoverable")
	}
	exec := func(token, stmt string, cap int, want int) int {
		t.Helper()
		data, err := json.Marshal(model.QueryExecuteRequest{Statement: stmt, MaxRows: cap})
		if err != nil {
			t.Fatal(err)
		}
		r := doBearerWithBody(t, router, "POST", fmt.Sprintf("/query-targets/%d/execute", target), token, string(data))
		if r.Code != want {
			t.Fatalf("query status %d, want %d", r.Code, want)
		}
		if want != 200 {
			var refused map[string]json.RawMessage
			if json.Unmarshal(r.Body.Bytes(), &refused) != nil || refused["rows"] != nil {
				t.Fatal("invalid refusal")
			}
			return 0
		}
		var out model.QueryExecuteResponse
		if json.Unmarshal(r.Body.Bytes(), &out) != nil || out.RowCount != len(out.Rows) {
			t.Fatal("invalid result")
		}
		return out.RowCount
	}
	const one = `select id from qe_sandbox_fixtures where id=1`
	const two = `select id from qe_sandbox_fixtures where id<=2 order by id`
	if exec(a1.Secret, one, 5, 200) != 1 || exec(a2.Secret, two, 5, 200) != 2 {
		t.Fatal("wrong returned row counts")
	}
	// Three rows remain. An over-large reservation is denied before execution.
	exec(a1.Secret, one, 4, 429)
	if exec(a2.Secret, one, 3, 200) != 1 {
		t.Fatal("exact available row reservation should settle to one row")
	}
	exec(a1.Secret, "update qe_sandbox_fixtures set id=id", 1, 400)
	// Four admitted calls, including the rejected SQL. A fresh application
	// instance and a newly issued third token still see the same owner charge.
	router = build()
	a3 := issue(aliceSession)
	exec(a3.Secret, one, 1, 429)
	if exec(b.Secret, two, 5, 200) != 2 {
		t.Fatal("another owner lost their own budget")
	}
	var used, rows int
	if err := db.QueryRow(`SELECT COUNT(*),SUM(charged_rows) FROM personal_query_reservations WHERE owner_user_id=? AND settled`, alice).Scan(&used, &rows); err != nil || used != 4 || rows != 4 {
		t.Fatalf("owner accounting calls=%d rows=%d err=%v", used, rows, err)
	}
	var refused int
	if err := db.QueryRow(`SELECT COUNT(*) FROM query_executions WHERE target_resource_id=? AND status='rejected' AND error_code='query_rate_limited' AND actor_machine_principal_id IN (?,?,?)`, target, a1.Principal.ID, a2.Principal.ID, a3.Principal.ID).Scan(&refused); err != nil || refused != 2 {
		t.Fatalf("budget refusal evidence count=%d err=%v", refused, err)
	}
	// Every admitted call's charge links to the execution it paid for, including
	// the SQL rejection that consumed a request but delivered no rows: the link,
	// the execution's own row count, its status and its owner must all agree.
	var linked, mismatched int
	if err := db.QueryRow(`SELECT COUNT(*),
			COALESCE(SUM(CASE WHEN e.id IS NULL OR e.row_count<>r.charged_rows OR p.owner_user_id<>r.owner_user_id OR (e.status='success')<>(r.charged_rows>0) THEN 1 ELSE 0 END),0)
		FROM personal_query_reservations r
		LEFT JOIN query_executions e ON e.id=r.execution_id
		LEFT JOIN machine_principals p ON p.id=e.actor_machine_principal_id
		WHERE r.owner_user_id=? AND r.settled AND r.execution_id IS NOT NULL`, alice).Scan(&linked, &mismatched); err != nil || linked != 4 || mismatched != 0 {
		t.Fatalf("charge reconciliation linked=%d mismatched=%d err=%v", linked, mismatched, err)
	}
	// A production target stays closed even when ordinary credential policy
	// would allow every environment. Moving the disposable target back restores it.
	mustExec(t, db, `UPDATE query_target_credentials SET environment_policy='all_environments' WHERE resource_id=?`, target)
	mustExec(t, db, `UPDATE resources SET environment_id=(SELECT id FROM environments WHERE slug='prod') WHERE id=?`, target)
	if len(list(b.Secret).Items) != 0 {
		t.Fatal("ineligible target in discovery")
	}
	exec(b.Secret, one, 1, 403)
	mustExec(t, db, `UPDATE resources SET environment_id=(SELECT id FROM environments WHERE slug='staging') WHERE id=?`, target)
	if len(list(b.Secret).Items) != 1 {
		t.Fatal("eligible target missing")
	}
	// A keyed legacy client cannot consume a truncated cell. Execution and audit
	// have already committed when the HTTP capability gate refuses delivery.
	mustExec(t, db, `ALTER TABLE qe_sandbox_fixtures MODIFY name TEXT NOT NULL`)
	mustExec(t, db, `UPDATE qe_sandbox_fixtures SET name=REPEAT('x',8193) WHERE id=1`)
	legacy := doBearerWithBody(t, router, "POST", fmt.Sprintf("/query-targets/%d/execute", target), b.Secret,
		`{"statement":"select name from qe_sandbox_fixtures where id=1","maxRows":1,"clientExecutionId":"budget-legacy-row"}`)
	if legacy.Code != http.StatusConflict || kmErrorCode(t, legacy) != "result_contract_upgrade_required" || strings.Contains(legacy.Body.String(), `"rows"`) {
		t.Fatal("expected a 409 capability refusal without rows")
	}
	var legacyLinks int
	if err := db.QueryRow(`SELECT COUNT(*) FROM personal_query_reservations r
		JOIN query_executions e ON e.id=r.execution_id
		JOIN query_execution_claims c ON c.execution_id=e.id AND c.target_resource_id=e.target_resource_id
		WHERE r.owner_user_id=? AND r.settled AND r.charged_rows=0 AND e.target_resource_id=? AND e.actor_machine_principal_id=?
		AND e.status='success' AND e.row_count=1 AND c.client_execution_id='budget-legacy-row'`, bob, target, b.Principal.ID).Scan(&legacyLinks); err != nil || legacyLinks != 1 {
		t.Errorf("legacy delivery refusal links=%d err=%v", legacyLinks, err)
	}
	var successes int
	countSuccess := func() int {
		t.Helper()
		if err := db.QueryRow(`SELECT COUNT(*) FROM query_executions WHERE target_resource_id=? AND actor_machine_principal_id=? AND status='success'`, target, b.Principal.ID).Scan(&successes); err != nil {
			t.Fatal(err)
		}
		return successes
	}
	// A failed admission never reaches execution. If settlement fails after a
	// real execution, its history stays truthful but no rows leave the API.
	before := countSuccess()
	mustExec(t, db, `CREATE TRIGGER quota_deny_reservation BEFORE INSERT ON personal_query_reservations FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture admission unavailable'`)
	t.Cleanup(func() { db.Exec(`DROP TRIGGER IF EXISTS quota_deny_reservation`) })
	exec(b.Secret, one, 1, 502)
	if countSuccess() != before {
		t.Fatal("target executed despite failed admission")
	}
	mustExec(t, db, `DROP TRIGGER quota_deny_reservation`)
	mustExec(t, db, `CREATE TRIGGER quota_deny_settlement BEFORE UPDATE ON personal_query_reservations FOR EACH ROW
		BEGIN IF NEW.settled THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture settlement unavailable'; END IF; END`)
	t.Cleanup(func() { db.Exec(`DROP TRIGGER IF EXISTS quota_deny_settlement`) })
	exec(b.Secret, one, 1, 502)
	if countSuccess() != before+1 {
		t.Fatal("missing actual execution evidence after failed settlement")
	}
	var pending int
	if err := db.QueryRow(`SELECT COUNT(*) FROM personal_query_reservations r JOIN query_executions e ON r.execution_id=e.id
		WHERE r.owner_user_id=? AND NOT r.settled AND r.charged_rows=1 AND e.target_resource_id=? AND e.actor_machine_principal_id=? AND e.status='success'`, bob, target, b.Principal.ID).Scan(&pending); err != nil || pending != 1 {
		t.Errorf("unsettled reservations linked to execution=%d err=%v", pending, err)
	}
	mustExec(t, db, `DROP TRIGGER quota_deny_settlement`)
	// A failed audit INSERT rolls back the link together with execution history.
	mustExec(t, db, `CREATE TRIGGER quota_deny_audit BEFORE INSERT ON audit_events FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture audit unavailable'`)
	t.Cleanup(func() { db.Exec(`DROP TRIGGER IF EXISTS quota_deny_audit`) })
	exec(b.Secret, one, 1, 502)
	var rolledBack int
	if err := db.QueryRow(`SELECT COUNT(*) FROM personal_query_reservations WHERE owner_user_id=? AND settled AND charged_rows=0 AND execution_id IS NULL`, bob).Scan(&rolledBack); err != nil || rolledBack != 1 || countSuccess() != before+1 {
		t.Errorf("rolled-back evidence left inconsistent accounting, unlinked=%d err=%v", rolledBack, err)
	}
}

func TestPersonalBudgetPostgreSQL(t *testing.T) {
	db := setupTestDB(t)
	pg := newPGDiscFixtureOn(t, "postgres:16-alpine")
	setupPGClaimEnv(t, pg)
	target := setupPGClaimTarget(t, db, pg, "pg-personal-budget")
	disclosure := mysql.NewQueryDisclosureRepository(db)
	insertPolicy(t, disclosure, target, pg.db, "app", "orders", "id", model.ResultDisclosureRawCopyAllowed)
	insertPolicy(t, disclosure, target, pg.db, "app", "orders", "qty", model.ResultDisclosureMaskedNoCopy)
	user := insertAuthzTestUser(t, db, "pg-personal-budget@example.invalid", "editor")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, user) })
	deps, _ := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, PersonalQueryTokens: true, PGHTTPEntries: true})
	router := api.NewRouter(deps)
	session := mustLogin(t, router, "pg-personal-budget@example.invalid", "secret123")
	r := doBearerWithBody(t, router, "POST", "/me/machine-principals", session, `{"name":"PG budget test"}`)
	var issue model.MachineCredentialIssue
	if r.Code != 201 || json.Unmarshal(r.Body.Bytes(), &issue) != nil || issue.Secret == "" {
		t.Fatal("failed to issue test credential")
	}
	list := doBearer(t, router, "GET", fmt.Sprintf("/query-targets?targetId=%d", target), issue.Secret)
	var targets model.PersonalTargetPage
	if list.Code != 200 || json.Unmarshal(list.Body.Bytes(), &targets) != nil || len(targets.Items) != 1 || len(targets.Items[0].Connections) != 1 || targets.Items[0].Connections[0].Database != pg.db {
		t.Fatal("PG discovery did not match the resolved connection")
	}
	for _, tc := range []struct {
		column string
		want   int
	}{{"id", 200}, {"qty", 403}} {
		body, _ := json.Marshal(model.QueryExecuteRequest{Statement: "select " + tc.column + " from app.orders order by id", Database: pg.db, ClientExecutionID: "budget-pg-" + tc.column, MaxRows: 5, Capabilities: []string{"cellTruncated"}})
		got := doBearerWithBody(t, router, "POST", fmt.Sprintf("/query-targets/%d/execute", target), issue.Secret, string(body))
		if got.Code != tc.want {
			t.Fatalf("PG %s status=%d want %d", tc.column, got.Code, tc.want)
		}
		if got.Code == 200 {
			var result model.QueryExecuteResponse
			if json.Unmarshal(got.Body.Bytes(), &result) != nil || result.RowCount != 2 || result.Context == nil || result.Context.Database != pg.db {
				t.Fatal("incorrect governed PG result")
			}
		} else {
			var fault map[string]json.RawMessage
			if json.Unmarshal(got.Body.Bytes(), &fault) != nil || fault["rows"] != nil {
				t.Fatal("restricted PG result was released")
			}
		}
	}
	// Both PostgreSQL attempts were admitted, so both charges must point at the
	// execution they paid for — including the disclosure refusal, which delivers
	// no rows and still owns its rejected execution row.
	var pgLinked, pgMismatched int
	if err := db.QueryRow(`SELECT COUNT(*),
			COALESCE(SUM(CASE WHEN e.id IS NULL OR p.owner_user_id<>r.owner_user_id OR e.row_count<r.charged_rows THEN 1 ELSE 0 END),0)
		FROM personal_query_reservations r
		LEFT JOIN query_executions e ON e.id=r.execution_id
		LEFT JOIN machine_principals p ON p.id=e.actor_machine_principal_id
		WHERE r.owner_user_id=? AND r.settled AND r.execution_id IS NOT NULL`, user).Scan(&pgLinked, &pgMismatched); err != nil || pgLinked != 2 || pgMismatched != 0 {
		t.Fatalf("PG charge reconciliation linked=%d mismatched=%d err=%v", pgLinked, pgMismatched, err)
	}
	mustExec(t, db, `UPDATE query_target_credentials SET enabled=0 WHERE resource_id=? AND database_name=?`, target, pg.db)
	body, _ := json.Marshal(model.QueryExecuteRequest{Statement: "select id from app.orders", Database: pg.db, ClientExecutionID: "budget-disabled-connection", MaxRows: 1})
	denied := doBearerWithBody(t, router, "POST", fmt.Sprintf("/query-targets/%d/execute", target), issue.Secret, string(body))
	if denied.Code != http.StatusForbidden || kmErrorCode(t, denied) != "query_connection_disabled" || strings.Contains(denied.Body.String(), `"rows"`) {
		t.Fatal("disabled PG connection did not return the expected access refusal")
	}
	var deniedLinks int
	if err := db.QueryRow(`SELECT COUNT(*) FROM personal_query_reservations r JOIN query_executions e ON e.id=r.execution_id
		WHERE r.owner_user_id=? AND r.settled AND r.charged_rows=0 AND e.target_resource_id=? AND e.actor_machine_principal_id=?
		AND e.database_name=? AND e.client_execution_id IS NULL AND e.status='rejected' AND e.error_code='query_not_allowed'`, user, target, issue.Principal.ID, pg.db).Scan(&deniedLinks); err != nil || deniedLinks != 1 {
		t.Fatalf("PG pre-claim refusal links=%d err=%v", deniedLinks, err)
	}
}

func TestPersonalBudgetConcurrentReservationsAndWindowBoundary(t *testing.T) {
	db := setupTestDB(t)
	owner := insertAuthzTestUser(t, db, "quota-concurrent@example.invalid", "editor")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, owner) })
	const epoch int64 = 1800000010
	current := mysql.NewPersonalQueryBudget(personalBudgetPool(t, epoch), 6, 6)
	next := mysql.NewPersonalQueryBudget(personalBudgetPool(t, epoch+60), 6, 6)
	start := make(chan struct{})
	var wg sync.WaitGroup
	grants := make(chan uint64, 12)
	rejected := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			id, err := current.Reserve(t.Context(), owner, 1)
			if err != nil {
				rejected <- err
			} else {
				grants <- id
			}
		}()
	}
	close(start)
	wg.Wait()
	close(grants)
	close(rejected)
	if len(grants) != 6 || len(rejected) != 6 {
		t.Fatalf("grants=%d denials=%d", len(grants), len(rejected))
	}
	for err := range rejected {
		if !errors.Is(err, service.ErrQueryRateLimited) {
			t.Fatalf("unexpected denial: %v", err)
		}
	}
	// One slot is occupied in the new delivery window. Only five old
	// reservations may release rows there, regardless of application restart.
	id, err := next.Reserve(t.Context(), owner, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = next.Settle(t.Context(), owner, id, 0, 1); err != nil {
		t.Fatal(err)
	}
	delivered, blocked := 0, 0
	for id := range grants {
		switch err := next.Settle(t.Context(), owner, id, 0, 1); {
		case err == nil:
			delivered++
		case errors.Is(err, service.ErrQueryRateLimited):
			blocked++
		default:
			t.Fatal(err)
		}
	}
	if delivered != 5 || blocked != 1 {
		t.Fatalf("late delivery=%d blocked=%d", delivered, blocked)
	}
	if err = next.Settle(t.Context(), owner, id, 0, 0); err == nil {
		t.Fatal("duplicate settlement accepted")
	}
}
