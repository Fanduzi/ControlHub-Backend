//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/serverboot"
)

func TestQueryConnectionProbeHTTP(t *testing.T) {
	myID, db := newCredentialApiTarget(t, true)
	admin := insertAuthzTestUser(t, db, "connection-test-admin@example.com", "admin")
	other := insertAuthzTestUser(t, db, "connection-test-editor@example.com", "editor")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, admin); deleteAuthzTestUser(t, db, other) })
	deps, _ := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, PGHTTPEntries: true})
	h := api.NewRouter(deps)
	adminToken := mustLogin(t, h, "connection-test-admin@example.com", "secret123")
	otherToken := mustLogin(t, h, "connection-test-editor@example.com", "secret123")
	path := func(id uint64, database string) string {
		base := fmt.Sprintf("/query-targets/%d/credential", id)
		if database == "" {
			return base
		}
		return base + "?" + url.Values{"database": {database}}.Encode()
	}
	probePath := func(id uint64, database string) string {
		base := fmt.Sprintf("/query-targets/%d/credential/test", id)
		if database == "" {
			return base
		}
		return base + "?" + url.Values{"database": {database}}.Encode()
	}
	save := func(id uint64, database, schema, ref string) {
		t.Helper()
		p, _ := json.Marshal(model.QueryCredentialUpsertRequest{CredentialRef: ref, Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly, DefaultSchema: schema})
		mustPGBody(t, doBearerWithBody(t, h, http.MethodPut, path(id, database), adminToken, string(p)), 200, nil)
	}
	probe := func(id uint64, database, status string) {
		t.Helper()
		var result model.QueryConnectionTestResult
		rec := doBearer(t, h, http.MethodPost, probePath(id, database), adminToken)
		mustPGBody(t, rec, 200, &result)
		if result.Status != status || rec.Body.String() != fmt.Sprintf("{\"status\":%q}\n", status) {
			t.Fatalf("expected fixed status %s: %s", status, rec.Body.String())
		}
	}
	myPath := probePath(myID, "")
	mustPGError(t, doBearer(t, h, http.MethodPost, myPath, ""), 401, "unauthorized")
	mustPGError(t, doBearer(t, h, http.MethodPost, myPath, otherToken), 403, "forbidden")
	mustPGError(t, doBearerWithBody(t, h, http.MethodPost, myPath, adminToken, `{"host":"client-controlled.invalid"}`), 400, "validation_failed")
	mustPGError(t, doBearer(t, h, http.MethodPost, myPath+"?database=x&database=y", adminToken), 400, "validation_failed")
	probe(myID, "", "missing_metadata")
	save(myID, "", "", "PROBE_ABSENT")
	probe(myID, "", "secret_missing")
	myCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatal("invalid fixture DSN")
	}
	mustExec(t, db, "CREATE USER 'm4_probe'@'%' IDENTIFIED BY 'm4-disposable-test-secret'")
	mustExec(t, db, "GRANT SELECT ON controlhub_test.* TO 'm4_probe'@'%'")
	t.Cleanup(func() { mustExec(t, db, "DROP USER IF EXISTS 'm4_probe'@'%'") })
	myCfg.User, myCfg.Passwd = "m4_probe", "m4-incorrect-fixture-secret"
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_PROBE_MY_BAD", myCfg.FormatDSN())
	save(myID, "", "", "PROBE_MY_BAD")
	probe(myID, "", "authentication_failed")
	myCfg.Passwd = "m4-disposable-test-secret"
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_PROBE_MY_OK", myCfg.FormatDSN())
	save(myID, "", "", "PROBE_MY_OK")
	probe(myID, "", "connected")
	myCfg.DBName = "m4_database_not_present"
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_PROBE_MY_DB", myCfg.FormatDSN())
	save(myID, "", "", "PROBE_MY_DB")
	probe(myID, "", "database_unavailable")

	pg := newPGDiscFixtureOn(t, "postgres:16-alpine")
	pgID := createPGInstance(t, db, "m4-probe-pg", envStaging, pg.host, pg.port)
	pgDSN := pgKeywordDSN(pg.host, pg.port, pg.db, pgDiscRole, pgStmtPassword, 3)
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_PROBE_PG_OK", pgDSN)
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_PROBE_PG_BAD", pgKeywordDSN(pg.host, pg.port, pg.db, pgDiscRole, "bad-disposable-secret", 3))
	save(pgID, pg.db, "app", "PROBE_PG_BAD")
	probe(pgID, pg.db, "authentication_failed")
	save(pgID, pg.db, "m4_unknown_schema", "PROBE_PG_OK")
	probe(pgID, pg.db, "schema_unavailable")
	save(pgID, pg.db, "app", "PROBE_PG_OK")
	probe(pgID, pg.db, "connected")
	save(pgID, "m4_other_database", "app", "PROBE_PG_OK")
	probe(pgID, "m4_other_database", "database_mismatch")
	mustExec(t, db, "UPDATE query_target_credentials SET enabled=0 WHERE resource_id=? AND database_name=?", pgID, pg.db)
	probe(pgID, pg.db, "disabled")

	// An allowed TCP endpoint stalls before sending any MySQL banner.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	stallDone := make(chan struct{})
	defer close(stallDone)
	go func() {
		c, err := listener.Accept()
		if err == nil {
			defer c.Close()
			<-stallDone
		}
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	mustExec(t, db, "UPDATE resource_profiles_database_instance SET host='127.0.0.1',port=? WHERE resource_id=?", port, myID)
	myCfg.Addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_PROBE_MY_STALL", myCfg.FormatDSN())
	save(myID, "", "", "PROBE_MY_STALL")
	probe(myID, "", "timeout")
	if count := countWhere(t, db, "SELECT COUNT(*) FROM query_executions WHERE target_resource_id IN (?,?)", myID, pgID); count != 0 {
		t.Fatalf("probe wrote executions: %d", count)
	}
	if count := countWhere(t, db, "SELECT COUNT(*) FROM audit_events WHERE target_resource_id IN (?,?) AND actor_user_id=? AND event_type='query.credential.tested'", myID, pgID, admin); count != 11 {
		t.Fatalf("expected 11 attributed test outcomes, got %d", count)
	}
}
