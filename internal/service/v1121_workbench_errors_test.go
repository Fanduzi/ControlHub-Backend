package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/pgsql"
)

func TestClassifyPGExecTransportError_UndefinedColumnAndSyntaxError(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		sqlState string
		wantMsg  string
	}{
		{"42703", "unknown column referenced in query"},
		{"42601", "SQL syntax error"},
	} {
		t.Run(tc.sqlState, func(t *testing.T) {
			got := classifyPGExecTransportError(&pgconn.PgError{Code: tc.sqlState, Message: "raw pg detail"})
			var rej *pgsql.RejectError
			if !errors.As(got, &rej) {
				t.Fatalf("err = %T (%v), want *pgsql.RejectError", got, got)
			}
			if rej.Code != "validation_failed" || rej.Message != tc.wantMsg {
				t.Fatalf("got code=%q msg=%q, want validation_failed / %q", rej.Code, rej.Message, tc.wantMsg)
			}
			if strings.Contains(rej.Message, "raw pg detail") {
				t.Fatalf("reject message leaked raw driver text: %q", rej.Message)
			}
		})
	}
}

func TestPreflight_UnknownColumnMapsToValidationFailed(t *testing.T) {
	t.Parallel()

	inspector := &fakeSchemaInspector{
		detail: &ObjectDetail{
			Name: "customers",
			Columns: []ColumnSummary{
				{Name: "id", Type: "bigint"},
				{Name: "status", Type: "varchar(32)"},
			},
		},
	}
	reader := &fakeDisclosureReader{
		policies: map[disclosureScopeKeyT]model.ResultDisclosurePolicy{
			disclosureScopeKey("testdb", "", "customers", "id"): {Mode: model.ResultDisclosureRawCopyAllowed},
		},
	}
	svc := newTestDisclosureService(reader, inspector, &fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 1}}})

	for _, stmt := range []string{
		"SELECT nonexistent_col FROM customers",
		"SELECT id FROM customers WHERE nonexistent_col = 1",
	} {
		t.Run(stmt, func(t *testing.T) {
			_, err := svc.Preflight(context.Background(), testDSN, 1, GuardedQuery{OriginalStatement: stmt})
			if !errors.Is(err, ErrQueryValidationFailed) {
				t.Fatalf("Preflight(%q) err = %v, want ErrQueryValidationFailed", stmt, err)
			}
			if errors.Is(err, ErrQueryDisclosureBlocked) {
				t.Fatalf("Preflight(%q) must not collapse unknown column into ErrQueryDisclosureBlocked", stmt)
			}
			if !strings.Contains(err.Error(), "nonexistent_col") || !strings.Contains(err.Error(), "customers") {
				t.Fatalf("err = %q, want column and table names", err.Error())
			}
		})
	}
}

func TestPreflight_CollectsAllBlockedColumnsDeduplicatedAndCapped(t *testing.T) {
	t.Parallel()

	cols := make([]ColumnSummary, 0, 25)
	cols = append(cols, ColumnSummary{Name: "id"}, ColumnSummary{Name: "masked_col"}, ColumnSummary{Name: "bad_mode_col"})
	for i := 1; i <= 22; i++ {
		cols = append(cols, ColumnSummary{Name: fmt.Sprintf("secret_%02d", i)})
	}
	inspector := &fakeSchemaInspector{detail: &ObjectDetail{Name: "users", Columns: cols}}
	reader := &fakeDisclosureReader{
		policies: map[disclosureScopeKeyT]model.ResultDisclosurePolicy{
			disclosureScopeKey("testdb", "", "users", "id"):           {Mode: model.ResultDisclosureRawCopyAllowed},
			disclosureScopeKey("testdb", "", "users", "masked_col"):   {Mode: model.ResultDisclosureMaskedNoCopy},
			disclosureScopeKey("testdb", "", "users", "bad_mode_col"): {Mode: model.ResultDisclosureMode("corrupted")},
		},
	}
	svc := newTestDisclosureService(reader, inspector, &fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 1}}})

	// Multi-column block covering missing_policy, invalid_policy, and clause_requires_raw.
	_, err := svc.Preflight(context.Background(), testDSN, 1, GuardedQuery{
		OriginalStatement: "SELECT id, secret_01, secret_01, bad_mode_col FROM users WHERE masked_col = 'x' AND secret_01 = 'y'",
	})
	var blocked *DisclosureBlockedError
	if !errors.As(err, &blocked) || !errors.Is(err, ErrQueryDisclosureBlocked) {
		t.Fatalf("err = %v, want *DisclosureBlockedError wrapping ErrQueryDisclosureBlocked", err)
	}
	details := blocked.Details()
	if details["users.secret_01"] != DisclosureBlockedReasonMissingPolicy {
		t.Fatalf("details[users.secret_01] = %q, want missing_policy", details["users.secret_01"])
	}
	if details["users.bad_mode_col"] != DisclosureBlockedReasonInvalidPolicy {
		t.Fatalf("details[users.bad_mode_col] = %q, want invalid_policy", details["users.bad_mode_col"])
	}
	if details["users.masked_col"] != DisclosureBlockedReasonClauseRequiresRaw {
		t.Fatalf("details[users.masked_col] = %q, want clause_requires_raw", details["users.masked_col"])
	}
	if len(details) != 3 {
		t.Fatalf("expected 3 deduplicated blocked columns, got %v", details)
	}

	// Cap at 20 columns when SELECT * hits 23 blocked columns.
	_, err = svc.Preflight(context.Background(), testDSN, 1, GuardedQuery{
		OriginalStatement: "SELECT * FROM users",
	})
	if !errors.As(err, &blocked) {
		t.Fatalf("SELECT * err = %v, want *DisclosureBlockedError", err)
	}
	if len(blocked.Columns) != 20 {
		t.Fatalf("blocked.Columns len = %d, want capped at 20", len(blocked.Columns))
	}
	if blocked.Total != 23 {
		t.Fatalf("blocked.Total = %d, want 23", blocked.Total)
	}
	if !strings.Contains(blocked.SafeMessage(), "(+18 more)") {
		t.Fatalf("SafeMessage = %q, want truncation count", blocked.SafeMessage())
	}
}

func TestPGDisclosurePlan_CollectsAllBlockedColumnsWithSchema(t *testing.T) {
	t.Parallel()

	catalog := map[pgsql.SourceOccurrenceID]pgsql.SourceOccurrence{100: pgEntityOcc(100, 7)}
	rw := pgTestRewrite(catalog,
		[]pgsql.SourceRef{colDep(100, 0)},
		[]pgsql.SourceRef{colDep(100, 1)},
		[]pgsql.SourceRef{colDep(100, 2)},
	)
	bind := pgTestBind("id", "email", "bad")
	reader := &fakePGPolicyReader{
		policies: map[pgPolicyKey]model.ResultDisclosureMode{
			{"db_a", "app", "orders", "id"}: model.ResultDisclosureRawCopyAllowed,
		},
		rawModes: map[pgPolicyKey]model.ResultDisclosureMode{
			{"db_a", "app", "orders", "bad"}: "invalid",
		},
	}

	_, err := resolvePGDisclosurePlan(context.Background(), reader, 1, "db_a", rw, bind)
	var blocked *DisclosureBlockedError
	if !errors.As(err, &blocked) || !errors.Is(err, ErrQueryDisclosureBlocked) {
		t.Fatalf("err = %v, want *DisclosureBlockedError", err)
	}
	details := blocked.Details()
	if details["app.orders.email"] != DisclosureBlockedReasonMissingPolicy {
		t.Fatalf("details[app.orders.email] = %q, want missing_policy", details["app.orders.email"])
	}
	if details["app.orders.bad"] != DisclosureBlockedReasonInvalidPolicy {
		t.Fatalf("details[app.orders.bad] = %q, want invalid_policy", details["app.orders.bad"])
	}
	if len(details) != 2 {
		t.Fatalf("expected 2 blocked PG columns, got %v", details)
	}
}

func TestMySQLAttempt_PreservesTypedDisclosureBlockedAndMapsUnknownColumnToValidationFailed(t *testing.T) {
	t.Parallel()

	t.Run("typed DisclosureBlockedError preserved safely", func(t *testing.T) {
		typed := NewDisclosureBlockedError([]DisclosureBlockedColumn{
			{Database: "appdb", Object: "users", Column: "phone", Reason: DisclosureBlockedReasonMissingPolicy},
			{Database: "appdb", Object: "users", Column: "email", Reason: DisclosureBlockedReasonClauseRequiresRaw},
		})
		svc, repo, _, _, _ := executionScaffoldWithDisclosure(t, &fakeDisclosureService{preflightErr: typed})
		_, err := svc.Execute(context.Background(), userExecutionIdentity(7), 9001, keyedRequest("typed-blk-1"))
		if !errors.Is(err, ErrQueryNotAllowed) || !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("err = %v, want ErrQueryNotAllowed+ErrQueryDisclosureBlocked", err)
		}
		var got *DisclosureBlockedError
		if !errors.As(err, &got) {
			t.Fatalf("expected *DisclosureBlockedError in chain, got %v", err)
		}
		if got.Details()["users.phone"] != DisclosureBlockedReasonMissingPolicy ||
			got.Details()["users.email"] != DisclosureBlockedReasonClauseRequiresRaw {
			t.Fatalf("unexpected details: %v", got.Details())
		}
		if len(repo.finalizeCalls) != 1 || repo.finalizeCalls[0].ErrorCode != "query_result_disclosure_blocked" {
			t.Fatalf("finalizeCalls = %+v", repo.finalizeCalls)
		}
	})

	t.Run("unknown column preflight error maps to validation_failed", func(t *testing.T) {
		valErr := fmt.Errorf("%w: unknown column %q on table %q", ErrQueryValidationFailed, "nope", "users")
		svc, repo, _, _, _ := executionScaffoldWithDisclosure(t, &fakeDisclosureService{preflightErr: valErr})
		_, err := svc.Execute(context.Background(), userExecutionIdentity(7), 9001, keyedRequest("unk-col-1"))
		if !errors.Is(err, ErrQueryValidationFailed) {
			t.Fatalf("err = %v, want ErrQueryValidationFailed", err)
		}
		if len(repo.finalizeCalls) != 1 || repo.finalizeCalls[0].ErrorCode != "validation_failed" {
			t.Fatalf("finalizeCalls = %+v, want validation_failed", repo.finalizeCalls)
		}
	})
}

func TestDisclosureBlockedError_PreservesExactPGIdentifiersAndQuotesAmbiguousKeys(t *testing.T) {
	t.Parallel()

	t.Run("trailing whitespace columns remain distinct", func(t *testing.T) {
		blocked := NewDisclosureBlockedError([]DisclosureBlockedColumn{
			{Database: "db_a", Schema: "app", Object: "orders", Column: "note", Reason: DisclosureBlockedReasonMissingPolicy},
			{Database: "db_a", Schema: "app", Object: "orders", Column: "note ", Reason: DisclosureBlockedReasonMissingPolicy},
		})
		if blocked.Total != 2 || len(blocked.Columns) != 2 {
			t.Fatalf("expected 2 distinct columns, got total=%d cols=%+v", blocked.Total, blocked.Columns)
		}
		details := blocked.Details()
		if len(details) != 2 {
			t.Fatalf("expected 2 distinct detail keys, got %v", details)
		}
		if details["app.orders.note"] != DisclosureBlockedReasonMissingPolicy {
			t.Fatalf("missing simple key app.orders.note in %v", details)
		}
		if details[`app.orders."note "`] != DisclosureBlockedReasonMissingPolicy {
			t.Fatalf("missing quoted whitespace key app.orders.\"note \" in %v", details)
		}
		sanitized := blocked.Sanitized()
		if sanitized == nil || sanitized.Total != 2 || len(sanitized.Details()) != 2 {
			t.Fatalf("Sanitized() collapsed whitespace keys: %+v", sanitized)
		}
	})

	t.Run("dotted table and column names do not collide", func(t *testing.T) {
		blocked := NewDisclosureBlockedError([]DisclosureBlockedColumn{
			{Database: "db_a", Schema: "app", Object: "a.b", Column: "c", Reason: DisclosureBlockedReasonMissingPolicy},
			{Database: "db_a", Schema: "app", Object: "a", Column: "b.c", Reason: DisclosureBlockedReasonInvalidPolicy},
		})
		if blocked.Total != 2 || len(blocked.Columns) != 2 {
			t.Fatalf("expected 2 distinct columns, got total=%d cols=%+v", blocked.Total, blocked.Columns)
		}
		details := blocked.Details()
		if len(details) != 2 {
			t.Fatalf("expected 2 non-colliding keys, got %v", details)
		}
		if details[`app."a.b".c`] != DisclosureBlockedReasonMissingPolicy {
			t.Fatalf("missing app.\"a.b\".c in %v", details)
		}
		if details[`app.a."b.c"`] != DisclosureBlockedReasonInvalidPolicy {
			t.Fatalf("missing app.a.\"b.c\" in %v", details)
		}
	})
}

func TestMySQLDisclosurePreflight_TruncatedMetadataDoesNotClaimUnknownColumn(t *testing.T) {
	t.Parallel()

	inspector := &fakeSchemaInspector{
		detail: &ObjectDetail{
			Name:      "orders",
			Truncated: true,
			Columns:   []ColumnSummary{{Name: "id", Type: "bigint"}},
		},
	}
	reader := &fakeDisclosureReader{
		policies: map[disclosureScopeKeyT]model.ResultDisclosurePolicy{
			disclosureScopeKey("testdb", "", "orders", "id"): {
				Mode: model.ResultDisclosureRawCopyAllowed,
			},
		},
	}
	svc := newTestDisclosureService(reader, inspector, &fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 1}}})

	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"projected column past cap", "SELECT col_513 FROM orders"},
		{"predicate column past cap", "SELECT id FROM orders WHERE col_513 = 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Preflight(context.Background(), testDSN, 1, GuardedQuery{OriginalStatement: tc.sql})
			if !errors.Is(err, ErrQueryDisclosureBlocked) {
				t.Fatalf("Preflight(%q) err = %v, want ErrQueryDisclosureBlocked", tc.sql, err)
			}
			if errors.Is(err, ErrQueryValidationFailed) {
				t.Fatalf("Preflight(%q) must not claim ErrQueryValidationFailed when metadata is truncated: %v", tc.sql, err)
			}
			var uerr *UnknownColumnError
			if errors.As(err, &uerr) {
				t.Fatalf("Preflight(%q) must not wrap UnknownColumnError when metadata is truncated: %v", tc.sql, err)
			}
		})
	}
}
