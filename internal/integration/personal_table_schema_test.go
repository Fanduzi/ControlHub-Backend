//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	driver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
)

// Give each fixture connection a readable business table and a second table
// whose readable column differs from its raw-copy-approved column.
func setPersonalMCPColumnGrants(t *testing.T, db *sql.DB, td tidbKeyedFixture) {
	t.Helper()
	const ddl = `CREATE TABLE %smcp_disjoint_ledger (approved_hidden VARCHAR(16), visible_unapproved VARCHAR(16))`
	mustExec(t, db, fmt.Sprintf(ddl, ""))
	t.Cleanup(func() { mustExec(t, db, `DROP TABLE mcp_disjoint_ledger`) })
	mustExec(t, db, `CREATE USER 'mcp_fixture_reader'@'%' IDENTIFIED BY 'disposable-mcp-reader'`)
	t.Cleanup(func() { mustExec(t, db, `DROP USER 'mcp_fixture_reader'@'%'`) })
	cfg, err := driver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatal("fixture DSN unavailable")
	}
	cfg.User, cfg.Passwd = "mcp_fixture_reader", "disposable-mcp-reader"
	mustExec(t, db, "GRANT SELECT ON "+cfg.DBName+".mcp_handoff_orders TO 'mcp_fixture_reader'@'%'")
	mustExec(t, db, "GRANT SELECT (visible_unapproved) ON "+cfg.DBName+".mcp_disjoint_ledger TO 'mcp_fixture_reader'@'%'")
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_"+sandboxCredentialRef, cfg.FormatDSN())

	mustTiDBExec(t, td.rt.admin, fmt.Sprintf(ddl, td.schema+"."))
	principal := "'" + tidbKeyedROUser + "'@'%'"
	mustTiDBExec(t, td.rt.admin, "GRANT SELECT ON "+td.schema+".mcp_handoff_orders TO "+principal)
	mustTiDBExec(t, td.rt.admin, "GRANT SELECT (visible_unapproved) ON "+td.schema+".mcp_disjoint_ledger TO "+principal)
	mustTiDBExec(t, td.rt.admin, "REVOKE SELECT ON "+td.schema+".* FROM "+principal)
}

type unavailablePersonalSchemaAudit struct {
	*mysql.MySQLQueryDisclosureRepository
}

func (unavailablePersonalSchemaAudit) InsertPersonalMetadataAudit(context.Context, uint64, uint64, string, string) error {
	return errors.New("fixture audit unavailable")
}

func TestPersonalTableSchemaPaging(t *testing.T) {
	_, targetID, db := setupQuerySandboxTarget(t)
	const name = "z_mcp_wide_table"
	const hiddenColumns = 130
	const visibleColumns = model.PersonalSchemaColumnLimit + 1
	policies := mysql.NewQueryDisclosureRepository(db)
	database := testDBName(t)
	var definitions []string
	for i := range hiddenColumns + visibleColumns {
		column := fmt.Sprintf("field_%03d", i)
		definitions = append(definitions, column+" INT")
		if i >= hiddenColumns {
			insertPolicy(t, policies, targetID, database, "", name, column, model.ResultDisclosureRawCopyAllowed)
		}
	}
	mustExec(t, db, "CREATE TABLE "+name+" ("+strings.Join(definitions, ",")+") COMMENT='Ledger for current dispatches'")
	t.Cleanup(func() { mustExec(t, db, "DROP TABLE "+name) })
	// Policies for removed tables simulate a page with no live matches.
	for i := range model.PersonalSchemaTablesPerPage {
		insertPolicy(t, policies, targetID, database, "", fmt.Sprintf("a_archived_%03d", i), "id", model.ResultDisclosureRawCopyAllowed)
	}
	deps, parts := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, PersonalQueryTokens: true})
	router := api.NewRouter(deps)
	owner := insertAuthzTestUser(t, db, "mcp-paged-schema@example.invalid", "editor")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, owner) })
	login := mustLogin(t, router, "mcp-paged-schema@example.invalid", "secret123")
	issue := doBearerWithBody(t, router, http.MethodPost, "/me/machine-principals", login, `{"name":"Metadata pagination"}`)
	var token model.MachineCredentialIssue
	if issue.Code != 201 || json.Unmarshal(issue.Body.Bytes(), &token) != nil || token.Secret == "" {
		t.Fatal("could not issue personal fixture token")
	}
	path := fmt.Sprintf("/query-targets/%d/personal-table-schema", targetID)
	read := func(query string) model.PersonalTableSchemaResponse {
		t.Helper()
		r := doBearer(t, router, http.MethodGet, path+query, token.Secret)
		var schema model.PersonalTableSchemaResponse
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &schema) != nil {
			t.Fatalf("metadata read returned status %d", r.Code)
		}
		return schema
	}
	first := read("")
	if len(first.Tables) != 0 || !first.Truncated || first.NextPage == nil || *first.NextPage != 2 {
		t.Fatalf("missing continuation after filtered directory page: %+v", first)
	}
	second := read("?page=2")
	if second.NextPage != nil || second.Truncated || len(second.Tables) != 2 || second.Tables[1].Name != name || second.Tables[1].Comment != "Ledger for current dispatches" {
		t.Fatalf("directory lost a table with late visible columns: %+v", second)
	}
	detail := read("?table=" + name)
	if !detail.Truncated || detail.NextPage != nil || len(detail.Tables) != 1 || len(detail.Tables[0].Columns) != model.PersonalSchemaColumnLimit {
		t.Fatal("wide table did not report the 100-column limit")
	}
	for i, col := range detail.Tables[0].Columns {
		if col.Name != fmt.Sprintf("field_%03d", hiddenColumns+i) || col.DataType != "int" || !col.Nullable {
			t.Fatalf("unexpected column %d in declaration order: %+v", i, col)
		}
	}
	mustExec(t, db, `UPDATE query_result_disclosure_policies SET mode='masked_no_copy' WHERE target_resource_id=? AND object_name=? AND column_name=?`, targetID, name, "field_230")
	exact := read("?table=" + name)
	if exact.Truncated || len(exact.Tables) != 1 || len(exact.Tables[0].Columns) != model.PersonalSchemaColumnLimit {
		t.Fatal("an exact fit must reflect current policy and report complete coverage")
	}
	parts.QueryExecutionService.WithPersonalTableSchema(unavailablePersonalSchemaAudit{policies})
	refused := doBearer(t, router, http.MethodGet, path+"?table="+name, token.Secret)
	mustPGError(t, refused, http.StatusBadGateway, "query_backend_error")
	if strings.Contains(refused.Body.String(), name) || strings.Contains(refused.Body.String(), "Ledger for current dispatches") {
		t.Fatal("unaudited metadata reached the response")
	}
}
