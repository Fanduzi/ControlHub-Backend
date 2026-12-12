package service

import (
	"context"
	"errors"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

type fakeTeamSnippetRepo struct {
	created model.TeamSQLSnippetCreateRequest
	updated model.TeamSQLSnippetPatchRequest
}

func (f *fakeTeamSnippetRepo) ListTeamSQLSnippets(context.Context, model.TeamSQLSnippetListQuery) ([]model.TeamSQLSnippet, int, error) {
	return []model.TeamSQLSnippet{}, 0, nil
}

func (f *fakeTeamSnippetRepo) GetTeamSQLSnippetByID(context.Context, uint64) (model.TeamSQLSnippet, error) {
	return model.TeamSQLSnippet{}, ErrTeamSnippetNotFound
}

func (f *fakeTeamSnippetRepo) CreateTeamSQLSnippetWithAudit(_ context.Context, actor AuthenticatedUser, req model.TeamSQLSnippetCreateRequest) (model.TeamSQLSnippet, error) {
	f.created = req
	return model.TeamSQLSnippet{
		ID:              1,
		Name:            req.Name,
		EngineType:      req.EngineType,
		Statement:       req.Statement,
		Tags:            req.Tags,
		IsGlobal:        req.IsGlobal,
		OwningTeamID:    req.OwningTeamID,
		Version:         1,
		CreatedByUserID: actor.ID,
	}, nil
}

func (f *fakeTeamSnippetRepo) UpdateTeamSQLSnippetWithAudit(_ context.Context, _ AuthenticatedUser, id uint64, req model.TeamSQLSnippetPatchRequest, validateSQL func(string, string) error) (model.TeamSQLSnippet, error) {
	f.updated = req
	eng := model.SnippetEngineMySQL
	if req.EngineType != nil {
		eng = *req.EngineType
	}
	stmt := "SELECT 1"
	if req.Statement != nil {
		stmt = *req.Statement
	}
	if validateSQL != nil {
		if err := validateSQL(eng, stmt); err != nil {
			return model.TeamSQLSnippet{}, err
		}
	}
	return model.TeamSQLSnippet{ID: id, EngineType: eng, Statement: stmt, Version: req.ExpectedVersion + 1}, nil
}

func (f *fakeTeamSnippetRepo) DeleteTeamSQLSnippetWithAudit(context.Context, AuthenticatedUser, uint64) (string, error) {
	return model.SnippetEngineMySQL, nil
}

func TestTeamSQLSnippetService_ReadOnlyASTAndAuthValidation(t *testing.T) {
	repo := &fakeTeamSnippetRepo{}
	svc := NewTeamSQLSnippetService(repo, NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}))

	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	editor := AuthenticatedUser{ID: 7, Role: "editor"}
	viewer := AuthenticatedUser{ID: 9, Role: "viewer"}
	teamID := uint64(3)
	globalCtx := model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope())
	scopedAdminCtx := model.WithAccessScope(context.Background(), model.AccessScope{
		TeamIDs: []uint64{3},
	})

	// Viewer is strictly read-only.
	if _, err := svc.Create(globalCtx, viewer, model.TeamSQLSnippetCreateRequest{
		Name: "test", EngineType: "mysql", Statement: "SELECT 1", OwningTeamID: &teamID,
	}); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("viewer create err = %v, want ErrQueryCredentialForbidden", err)
	}

	// Global snippet requires unrestricted global admin (editor and scoped admin rejected).
	if _, err := svc.Create(globalCtx, editor, model.TeamSQLSnippetCreateRequest{
		Name: "global-1", EngineType: "mysql", Statement: "SELECT 1", IsGlobal: true,
	}); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("editor global create err = %v, want ErrQueryCredentialForbidden", err)
	}
	if _, err := svc.Create(scopedAdminCtx, admin, model.TeamSQLSnippetCreateRequest{
		Name: "global-2", EngineType: "mysql", Statement: "SELECT 1", IsGlobal: true,
	}); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("scoped admin global create err = %v, want ErrQueryCredentialForbidden", err)
	}

	// Unicode C1/format/combining-mark-only names rejected before MySQL CHECK (name <> '').
	for _, badName := range []string{"", "   ", "\u0098", "\u200b", "\u05af", "abc\u0098def"} {
		if _, err := svc.Create(globalCtx, admin, model.TeamSQLSnippetCreateRequest{
			Name: badName, EngineType: "mysql", Statement: "SELECT 1", IsGlobal: true,
		}); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("bad name %q err = %v, want ErrValidationFailed", badName, err)
		}
	}

	// Valid read-only SELECT across all 4 engines passes (including string literals containing INTO OUTFILE or /*! ).
	validCases := []struct{ engine, sql string }{
		{"mysql", "SELECT id, status FROM orders WHERE id = 1 LIMIT 10"},
		{"mysql", "SELECT '/*!50000 literal*/' AS marker FROM orders LIMIT 1"},
		{"tidb", "SELECT id FROM orders LIMIT 5"},
		{"postgresql", "SELECT id, status FROM public.orders LIMIT 10"},
		{"clickhouse", "SELECT toDate(ts) AS day, count() FROM events WHERE tenant = 'a' GROUP BY day LIMIT 20"},
		{"clickhouse", "SELECT 'INTO OUTFILE' AS label FROM events LIMIT 5"},
	}
	for _, tc := range validCases {
		if _, err := svc.Create(globalCtx, admin, model.TeamSQLSnippetCreateRequest{
			Name: "valid-" + tc.engine, EngineType: tc.engine, Statement: tc.sql, IsGlobal: true, Tags: []string{"OPS", "read_only"},
		}); err != nil {
			t.Fatalf("valid %s snippet err = %v", tc.engine, err)
		}
	}

	// Writes, multi-statements, INTO OUTFILE, and external ClickHouse table functions are rejected!
	forbiddenCases := []struct{ engine, sql string }{
		{"mysql", "DELETE FROM orders WHERE id = 1"},
		{"mysql", "SELECT 1; DROP TABLE orders"},
		{"mysql", "SELECT SLEEP(10)"},
		{"mysql", "SELECT /*!50000 1 */ FROM orders LIMIT 1"},
		{"mysql", "SELECT 1--1/*!90000 INTO OUTFILE '/tmp/pwn' */"},
		{"tidb", "SELECT /*!40100 1 */ FROM orders LIMIT 1"},
		{"tidb", "UPDATE orders SET status = 'x' WHERE id = 1"},
		{"postgresql", "UPDATE orders SET status = 'x' WHERE id = 1"},
		{"postgresql", "SELECT pg_sleep(5)"},
		{"postgresql", "SELECT 1; DROP TABLE orders"},
		{"clickhouse", "INSERT INTO events VALUES (1)"},
		{"clickhouse", "DROP TABLE events"},
		{"clickhouse", "SELECT 1; SELECT 2"},
		{"clickhouse", "SELECT * FROM events INTO OUTFILE '/tmp/pwn.csv'"},
		{"clickhouse", "SELECT * FROM events INTO /*comment*/ OUTFILE '/tmp/pwn.csv'"},
		{"clickhouse", "SELECT * FROM numbers(1000000)"},
		{"clickhouse", "SELECT id FROM events SETTINGS max_threads = 1"},
		{"clickhouse", "SELECT id FROM events FORMAT JSON"},
		{"clickhouse", "SELECT * FROM url('http://169.254.169.254/latest/meta-data', 'RawBlob')"},
		{"clickhouse", "SELECT * FROM file('/etc/passwd', 'LineAsString')"},
		{"clickhouse", "SELECT * FROM s3('https://bucket.s3.amazonaws.com/k', 'CSV')"},
		{"clickhouse", "SELECT * FROM remote('127.0.0.1:9000', 'default', 'events')"},
		{"clickhouse", "SELECT * FROM mysql('127.0.0.1:3306', 'db', 'tbl', 'u', 'p')"},
		{"clickhouse", "SELECT * FROM postgresql('127.0.0.1:5432', 'db', 'tbl', 'u', 'p')"},
		{"clickhouse", "SELECT * FROM hdfs('hdfs://host/path', 'TSV')"},
		{"clickhouse", "SELECT * FROM jdbc('ds', 'SELECT 1')"},
		{"clickhouse", "SELECT * FROM odbc('dsn', 'tbl')"},
		{"clickhouse", "SELECT sleep(3)"},
	}
	for _, tc := range forbiddenCases {
		if _, err := svc.Create(globalCtx, admin, model.TeamSQLSnippetCreateRequest{
			Name: "bad", EngineType: tc.engine, Statement: tc.sql, IsGlobal: true,
		}); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("expected ErrValidationFailed for %s %q, got %v", tc.engine, tc.sql, err)
		}
	}

	// Patch requires positive expectedVersion.
	name := "renamed"
	if _, err := svc.Update(globalCtx, editor, 1, model.TeamSQLSnippetPatchRequest{
		ExpectedVersion: 0,
		Name:            &name,
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("expectedVersion=0 err = %v, want ErrValidationFailed", err)
	}

	// Scoped admin (AccessMode == "scoped", even with Unrestricted AccessScope) must be refused on isGlobal=true.
	scopedAdmin := AuthenticatedUser{
		ID:          99,
		Role:        "admin",
		AccessMode:  model.AccessModeScoped,
		AccessScope: model.UnrestrictedAccessScope(),
	}
	if _, err := svc.Create(globalCtx, scopedAdmin, model.TeamSQLSnippetCreateRequest{
		Name: "Scoped Admin Global Attempt", EngineType: "mysql", Statement: "SELECT 1", IsGlobal: true,
	}); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("scoped admin isGlobal=true err = %v, want ErrQueryCredentialForbidden", err)
	}
}
