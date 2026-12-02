//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/serverboot"
)

func TestPGLockEvidenceHTTP(t *testing.T) {
	f := setupPGHTTPFixture(t)
	cfg := config.Config{JWTSecret: authzIntegrationSecret, PGHTTPEntries: true, PGLockEvidence: true, PersonalQueryTokens: true}
	deps, _ := serverboot.Build(f.db, cfg)
	router := api.NewRouter(deps)
	const otherEmail = "pg-lock-other@example.invalid"
	otherID := insertAuthzTestUser(t, f.db, otherEmail, "admin")
	t.Cleanup(func() { deleteAuthzTestUser(t, f.db, otherID) })
	otherLogin := mustLogin(t, router, otherEmail, "secret123")
	owner := issueCrossEngineToken(t, router, f.token)
	other := issueCrossEngineToken(t, router, otherLogin)

	// This connection exists only in the disposable fixture. The product
	// executes an ordinary governed SELECT and observes its wait read-only.
	blocker := connectPG(t, f.pg.host, f.pg.port, f.pg.db, pgMetaAdminUser, pgMetaAdminPassword)
	tx, err := blocker.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), "lock table app.orders in access exclusive mode"); err != nil {
		t.Fatal(err)
	}
	run := func(key, bearer, statement string, want int) string {
		t.Helper()
		data := fmt.Sprintf(`{"statement":%q,"database":%q,"clientExecutionId":%q,"maxRows":5,"capabilities":["cellTruncated-v1"]}`, statement, f.pg.db, key)
		response := doBearerWithBody(t, router, http.MethodPost, f.execute, bearer, data)
		if response.Code != want {
			t.Fatalf("governed PostgreSQL run %s = HTTP %d, want %d: %s", key, response.Code, want, response.Body.String())
		}
		var executionID uint64
		if err := f.db.QueryRowContext(t.Context(), `select id from query_executions where target_resource_id=? and client_execution_id=?`, f.targetID, key).Scan(&executionID); err != nil {
			t.Fatalf("terminal execution read: %v", err)
		}
		return strconv.FormatUint(executionID, 10)
	}
	const statement = "select id from app.orders order by id"
	blockedID := run("m9-waiting", owner.Secret, statement, http.StatusRequestTimeout)
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	unblockedID := run("m9-unblocked", owner.Secret, statement, http.StatusOK)
	const humanStatement = "select qty from app.orders order by id"
	humanID := run("m9-human", f.token, humanStatement, http.StatusOK)

	path := func(id string) string { return "/me/query-executions/" + id + "/lock-evidence" }
	read := func(id string, wait bool) model.PGLockEvidence {
		t.Helper()
		var evidence model.PGLockEvidence
		mustPGBody(t, doBearer(t, router, http.MethodGet, path(id), f.token), http.StatusOK, &evidence)
		if evidence.ExecutionID != id || evidence.TargetID != f.targetID || evidence.RecordedAt.IsZero() {
			t.Fatalf("persisted evidence has wrong execution identity: %+v", evidence)
		}
		if wait {
			if evidence.Status != model.PGLockWaitObserved || evidence.Wait == nil || evidence.Wait.BlockingSessions != 1 || evidence.Wait.ObservedAt.IsZero() {
				t.Fatalf("one observed blocker required: %+v", evidence)
			}
		} else if evidence.Status != model.PGLockNotObserved || evidence.Wait != nil {
			t.Fatalf("expected insufficient evidence: %+v", evidence)
		}
		return evidence
	}
	expected := []model.PGLockEvidence{read(blockedID, true), read(unblockedID, false), read(humanID, false)}
	unknown := doBearer(t, router, http.MethodGet, path("18446744073709551615"), otherLogin)
	foreign := doBearer(t, router, http.MethodGet, path(blockedID), otherLogin)
	if foreign.Code != http.StatusNotFound || unknown.Code != foreign.Code || unknown.Body.String() != foreign.Body.String() {
		t.Fatal("foreign execution was distinguishable from an unknown execution")
	}
	if denied := doBearer(t, router, http.MethodGet, path(blockedID), ""); denied.Code != 401 {
		t.Fatalf("unauthenticated lock read = %d", denied.Code)
	}
	cfg.PGLockEvidence = false
	closed, _ := serverboot.Build(f.db, cfg)
	closedRouter := api.NewRouter(closed)
	if denied := doBearer(t, closedRouter, http.MethodGet, path(blockedID), f.token); denied.Code != 404 {
		t.Fatalf("disabled lock read = %d", denied.Code)
	}

	historyPath := fmt.Sprintf("/query-targets/%d/executions?clientExecutionId=m9-human", f.targetID)
	for _, tc := range []struct {
		server http.Handler
		token  string
		want   *model.PGLockEvidence
	}{
		{router, f.token, &expected[2]},
		{router, otherLogin, nil}, // admin can see history, evidence belongs to its execution owner
		{closedRouter, f.token, nil},
	} {
		var history model.QueryExecutionCursorPage
		mustPGBody(t, doBearer(t, tc.server, http.MethodGet, historyPath, tc.token), http.StatusOK, &history)
		if len(history.Items) != 1 || !reflect.DeepEqual(history.Items[0].LockEvidence, tc.want) {
			t.Fatal("history did not project owner-scoped evidence correctly")
		}
	}
	var personalHistory model.PersonalExecutionPage
	mustPGBody(t, doBearer(t, router, http.MethodGet, "/me/ai-query-executions?executionId="+blockedID, f.token), http.StatusOK, &personalHistory)
	if len(personalHistory.Items) != 1 || !reflect.DeepEqual(personalHistory.Items[0].LockEvidence, &expected[0]) {
		t.Fatal("exact personal history did not project the persisted evidence")
	}

	connect := crossEngineMCPClient(t, router)
	mine, theirs := connect(owner.Secret), connect(other.Secret)
	for _, want := range expected {
		args := map[string]any{"executionId": want.ExecutionID}
		var got model.PGLockEvidence
		answer := personalMCPCall(t, mine, "get_pg_lock_evidence", args, "")
		if err := json.Unmarshal([]byte(answer), &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("stdio and workbench API evidence differ for execution %s: %v", want.ExecutionID, err)
		}
		personalMCPCall(t, theirs, "get_pg_lock_evidence", args, "query_execution_not_found")
	}
	if got := countWhere(t, f.db, `select count(*) from audit_events where actor_machine_principal_id=? and target_resource_id=? and event_type='query.execution.lock_evidence.read' and result='success'`, owner.Principal.ID, f.targetID); got != len(expected) {
		t.Fatalf("personal diagnostic reads must be machine-audited, got %d", got)
	}
	t.Logf("real PG lock and insufficient sample: executions %s/%s/%s, authenticated API and stdio agree; foreign IDs denied", blockedID, unblockedID, humanID)

	// Make only the optional observer's function inaccessible in this PG
	// fixture. The same real lock still times out the governed query.
	execPG(t, blocker, "revoke execute on function pg_catalog.pg_blocking_pids(integer) from public")
	deniedTx, err := blocker.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer deniedTx.Rollback(t.Context())
	if _, err := deniedTx.Exec(t.Context(), "lock table app.orders in access exclusive mode"); err != nil {
		t.Fatal(err)
	}
	deniedSampleID := run("m9-sample-denied", f.token, statement, http.StatusRequestTimeout)
	if err := deniedTx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	read(deniedSampleID, false)

	t.Run("chromium", func(t *testing.T) {
		front := os.Getenv("CONTROLHUB_PG_LOCK_BROWSER_CHECKOUT")
		if front == "" {
			t.Skip("requires the paired Chromium checkout")
		}
		server := httptest.NewServer(router)
		defer server.Close()
		payload, err := json.Marshal(struct {
			Database       string                 `json:"database"`
			HumanStatement string                 `json:"humanStatement"`
			Evidence       []model.PGLockEvidence `json:"evidence"`
		}{f.pg.db, humanStatement, expected})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		browser := exec.CommandContext(ctx, "node", "scripts/e2e/pg-lock-evidence.mjs", server.URL)
		browser.Dir, browser.Stdin = front, bytes.NewReader(payload)
		browser.Stdout, browser.Stderr = os.Stdout, os.Stderr
		if err := browser.Run(); err != nil {
			t.Fatalf("lock evidence Chromium: %v", err)
		}
	})
}
