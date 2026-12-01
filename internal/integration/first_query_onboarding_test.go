//go:build integration

package integration

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
)

func TestFirstQueryOnboardingHTTP(t *testing.T) {
	front := os.Getenv("CONTROLHUB_ONBOARDING_BROWSER_CHECKOUT")
	if front == "" {
		t.Skip("set CONTROLHUB_ONBOARDING_BROWSER_CHECKOUT to the paired Chromium checkout")
	}
	myID, db := newCredentialApiTarget(t, true)
	mustExec(t, db, "UPDATE resources SET name='00-m4-onboard-mysql',display_name='MySQL Onboarding Fixture' WHERE id=?", myID)
	mustExec(t, db, "CREATE DATABASE IF NOT EXISTS m4_fixture_query")
	mustExec(t, db, "CREATE TABLE m4_fixture_query.orders (order_id BIGINT PRIMARY KEY, state VARCHAR(24))")
	mustExec(t, db, "INSERT INTO m4_fixture_query.orders VALUES (401, 'mysql-first-read')")
	mustExec(t, db, "CREATE USER 'm4_onboard'@'%' IDENTIFIED BY 'm4-onboarding-fixture-secret'")
	mustExec(t, db, "GRANT SELECT ON m4_fixture_query.orders TO 'm4_onboard'@'%'")
	t.Cleanup(func() {
		mustExec(t, db, "DROP USER IF EXISTS 'm4_onboard'@'%'")
		mustExec(t, db, "DROP DATABASE IF EXISTS m4_fixture_query")
	})
	my, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatal("invalid MySQL fixture DSN")
	}
	my.User, my.Passwd, my.DBName = "m4_onboard", "m4-invalid-fixture-secret", "m4_fixture_query"
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_M4_MYSQL_BAD", my.FormatDSN())
	my.Passwd = "m4-onboarding-fixture-secret"
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_M4_MYSQL_OK", my.FormatDSN())

	pg := newPGDiscFixtureOn(t, "postgres:16-alpine")
	pgID := createPGInstance(t, db, "00-m4-onboard-postgresql", envStaging, pg.host, pg.port)
	mustExec(t, db, "UPDATE resources SET display_name='PostgreSQL Onboarding Fixture' WHERE id=?", pgID)
	conn := connectPG(t, pg.host, pg.port, pg.db, pgMetaAdminUser, pgMetaAdminPassword)
	execPG(t, conn, "CREATE TABLE app.m4_orders (order_id BIGINT PRIMARY KEY, state TEXT)")
	execPG(t, conn, "INSERT INTO app.m4_orders VALUES (402, 'pg-first-read')")
	execPG(t, conn, "GRANT SELECT ON app.m4_orders TO "+pgDiscRole)
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_M4_PG_BAD", pgKeywordDSN(pg.host, pg.port, "wrong_m4_database", pgDiscRole, pgStmtPassword, 3))
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_M4_PG_OK", pgKeywordDSN(pg.host, pg.port, pg.db, pgDiscRole, pgStmtPassword, 3))
	disclosure := mysql.NewQueryDisclosureRepository(db)
	for _, field := range []string{"order_id", "state"} {
		insertPolicy(t, disclosure, myID, "m4_fixture_query", "", "orders", field, model.ResultDisclosureRawCopyAllowed)
		insertPolicy(t, disclosure, pgID, pg.db, "app", "m4_orders", field, model.ResultDisclosureRawCopyAllowed)
	}
	admin := insertAuthzTestUser(t, db, "m4-onboarding-admin@example.com", "admin")
	editor := insertAuthzTestUser(t, db, "m4-onboarding-editor@example.com", "editor")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, admin); deleteAuthzTestUser(t, db, editor) })
	deps, _ := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, PGHTTPEntries: true})
	server := httptest.NewServer(api.NewRouter(deps))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "scripts/e2e/first-query-onboarding.mjs", server.URL, strconv.FormatUint(myID, 10), strconv.FormatUint(pgID, 10), strconv.FormatUint(envStaging, 10), pg.db)
	cmd.Dir, cmd.Stdout, cmd.Stderr = front, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("onboarding Chromium: %v", err)
	}
	for _, id := range []uint64{myID, pgID} {
		for _, check := range []struct {
			query string
			actor uint64
		}{
			{"SELECT COUNT(*) FROM audit_events WHERE target_resource_id=? AND actor_user_id=? AND event_type='query.credential.tested' AND result='failed'", admin},
			{"SELECT COUNT(*) FROM audit_events WHERE target_resource_id=? AND actor_user_id=? AND event_type='query.credential.tested' AND result='success'", admin},
			{"SELECT COUNT(*) FROM audit_events WHERE target_resource_id=? AND actor_user_id=? AND event_type='query.executed' AND result='success'", editor},
			{"SELECT COUNT(*) FROM query_executions WHERE target_resource_id=? AND actor_user_id=? AND status='success'", editor},
		} {
			if got := countWhere(t, db, check.query, id, check.actor); got != 1 {
				t.Fatalf("expected one attributed row for %d, actor %d: %d", id, check.actor, got)
			}
		}
	}
	t.Log("PASS first-query onboarding: two targets, attributed administrator failures and successes, editor query and probe refusal")
}
