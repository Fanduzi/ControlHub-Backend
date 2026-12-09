package service

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestCHWorksheetTypedPredicateAndUserWindow(t *testing.T) {
	c := chCatalog{types: map[string]map[string]string{"events": {"label": "String", "id": "UInt64"}}, modes: map[string]map[string]model.ResultDisclosureMode{"events": {"label": model.ResultDisclosureRawCopyAllowed, "id": model.ResultDisclosureRawCopyAllowed}}}
	compile := func(stmt string, max int) *chCompiled {
		t.Helper()
		q, err := parseCHSelect(stmt)
		if err != nil {
			t.Fatal(err)
		}
		r, err := q.compile("app", c, max, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	a := compile("SELECT id FROM events WHERE label = 'O''Brien' LIMIT 10", 3)
	b := compile("SELECT id FROM events WHERE label = 'Jane' LIMIT 2", 3)
	if a.params["worksheet_value"] != "O'Brien" || strings.Contains(a.sql, "Brien") || a.digest != b.digest || a.limit != 3 || a.fetch != 4 || b.limit != 2 || b.fetch != 2 {
		t.Fatalf("incorrect binding, evidence shape or bounded limit")
	}
}

func TestCHWorksheetDialectBindings(t *testing.T) {
	c := chCatalog{types: map[string]map[string]string{"events": {"id": "UInt64", "label": "String"}}, modes: map[string]map[string]model.ResultDisclosureMode{"events": {"id": model.ResultDisclosureRawCopyAllowed, "label": model.ResultDisclosureRawCopyAllowed}}}
	compile := func(sql string) (*chCompiled, error) {
		q, err := parseCHSelect(sql)
		if err != nil {
			return nil, err
		}
		return q.compile("app", c, 10, nil)
	}
	a, err := compile("SELECT id FROM events WHERE (id >= 42 AND id < 84) OR label = 'O''Brien'")
	if err != nil {
		t.Fatal(err)
	}
	b, err := compile("SELECT id FROM events WHERE (id >= 100 AND id < 120) OR label = 'hello'")
	if err != nil {
		t.Fatal(err)
	}
	if a.digest != b.digest || len(a.params) != 3 || a.params["worksheet_value"] != "42" || a.params["worksheet_value2"] != "84" || a.params["worksheet_value3"] != "O'Brien" || strings.Contains(a.sql, "Brien") {
		t.Fatal("each predicate needs its own typed parameter; evidence must ignore literals")
	}
	for _, sql := range []string{"SELECT DISTINCT id FROM events", "SELECT id FROM events FINAL", "SELECT id FROM events WHERE id GLOBAL IN (1,2)", "SELECT id FROM events WHERE id IN (SELECT id FROM events)", "SELECT id FROM events WHERE id < label", "SELECT id FROM events HAVING id > 5", "SELECT id FROM events JOIN other ON events.id = other.id", "SELECT id FROM events LIMIT 2 OFFSET 1", "SELECT id FROM events UNION ALL SELECT id FROM events", "SELECT id FROM events FORMAT CSV", "SELECT id FROM events WHERE " + strings.Repeat("id=1 OR ", 32) + "id=2"} {
		if _, err := compile(sql); err == nil {
			t.Errorf("unexpectedly accepted %q", sql)
		}
	}
}

func TestCHTemplateBindsOnlyDeclaredPredicateValues(t *testing.T) {
	catalog := chCatalog{
		types: map[string]map[string]string{"events": {"id": "UInt32", "label": "String"}},
		modes: map[string]map[string]model.ResultDisclosureMode{"events": {"id": model.ResultDisclosureRawCopyAllowed, "label": model.ResultDisclosureRawCopyAllowed}},
	}
	definitions := []model.QuerySavedStatementParameterDefinition{{Name: "id", Type: model.QuerySavedStatementParameterInteger}, {Name: "label", Type: model.QuerySavedStatementParameterString}}
	statement := "SELECT id FROM events /* :ignored */ WHERE (id >= :id AND label = :label) OR label = ':literal'"
	raw := map[string]json.RawMessage{"id": json.RawMessage(`4294967295`), "label": json.RawMessage(`"O'Brien"`)}
	compile := func() (*chCompiled, error) {
		query, template, err := prepareCHTemplate(statement, definitions, raw, false)
		if err != nil {
			return nil, err
		}
		selected, err := parseCHSelect(query)
		if err != nil {
			return nil, err
		}
		selected.template = template
		return selected.compile("app", catalog, 0, nil)
	}
	result, err := compile()
	if err != nil || result.params["worksheet_value"] != "4294967295" || result.params["worksheet_value2"] != "O'Brien" || result.params["worksheet_value3"] != ":literal" || strings.Contains(result.sql, "Brien") {
		t.Fatalf("incorrect Native filter binding: %v", err)
	}
	raw["id"] = json.RawMessage(`4294967296`)
	var invalid *TemplateValueValidationError
	if _, err := compile(); !errors.As(err, &invalid) || invalid.Fields["id"] != "invalid" {
		t.Fatalf("expected controlled UInt32 range error, got %v", err)
	}
}

func TestCHWorksheetRejectsOutsideGrammar(t *testing.T) {
	for _, s := range []string{"", "SELECT * FROM events", "SELECT id FROM db.events", "SELECT id FROM events; SELECT id FROM events", "SELECT id FROM events WHERE id =", "SELECT id FROM events LIMIT -1", "SELECT id FROM events ORDER BY missing", "SELECT id, count(*) FROM events", "SELECT id FROM events GROUP BY id", "SELECT id,id FROM events", "SELECT id FROM events WHERE label = 'unterminated"} {
		if _, err := parseCHSelect(s); err == nil {
			t.Errorf("expected rejection for %q", s)
		}
	}
}

func TestCHApprovalRemoteTLS(t *testing.T) {
	writeApproval := func(t *testing.T, manifest map[string]any) *CHPreview {
		t.Helper()
		dir := t.TempDir()
		raw, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "active.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		return &CHPreview{dir: dir}
	}
	baseTables := map[string]any{
		"events": map[string]any{
			"UUID":    "c9990000-0000-4000-8000-000000000001",
			"Columns": []string{"id"},
		},
	}
	makeTarget := func(env, host string, port int) model.QueryTarget {
		return model.QueryTarget{
			ResourceID: 42,
			ConnectionContext: model.QueryTargetConnectionContext{
				Engine: "clickhouse", Environment: env, Host: host, Port: port,
			},
		}
	}
	for _, tc := range []struct {
		name           string
		target         model.QueryTarget
		manifest       map[string]any
		wantErr        bool
		wantServerName string
	}{
		{
			name:   "default loopback accepted",
			target: makeTarget("Staging", "127.0.0.1", 9440),
			manifest: map[string]any{
				"TargetID": 42, "Environment": "Staging", "Address": "127.0.0.1:9440",
				"Database": "analytics", "User": "reader", "CredentialRef": "CH_RO",
				"Users": []uint64{7}, "Tables": baseTables,
			},
			wantServerName: "127.0.0.1",
		},
		{
			name:   "default rejects non-loopback host",
			target: makeTarget("Staging", "ch.staging.internal", 9440),
			manifest: map[string]any{
				"TargetID": 42, "Environment": "Staging", "Address": "ch.staging.internal:9440",
				"Database": "analytics", "User": "reader", "CredentialRef": "CH_RO",
				"Users": []uint64{7}, "Tables": baseTables,
			},
			wantErr: true,
		},
		{
			name:   "default rejects serverName without remoteTLS",
			target: makeTarget("Staging", "127.0.0.1", 9440),
			manifest: map[string]any{
				"TargetID": 42, "Environment": "Staging", "Address": "127.0.0.1:9440",
				"Database": "analytics", "User": "reader", "CredentialRef": "CH_RO",
				"serverName": "ch.staging.internal",
				"Users":      []uint64{7}, "Tables": baseTables,
			},
			wantErr: true,
		},
		{
			name:   "remoteTLS accepts non-loopback DNS with valid serverName",
			target: makeTarget("Staging", "ch.staging.internal", 9440),
			manifest: map[string]any{
				"TargetID": 42, "Environment": "Staging", "Address": "ch.staging.internal:9440",
				"Database": "analytics", "User": "reader", "CredentialRef": "CH_RO",
				"remoteTLS": true, "serverName": "ch-cluster.staging.internal",
				"Users": []uint64{7}, "Tables": baseTables,
			},
			wantServerName: "ch-cluster.staging.internal",
		},
		{
			name:   "remoteTLS accepts remote IP with explicit IP serverName",
			target: makeTarget("Development", "10.20.30.40", 9440),
			manifest: map[string]any{
				"TargetID": 42, "Environment": "Development", "Address": "10.20.30.40:9440",
				"Database": "analytics", "User": "reader", "CredentialRef": "CH_RO",
				"remoteTLS": true, "serverName": "10.20.30.40",
				"Users": []uint64{7}, "Tables": baseTables,
			},
			wantServerName: "10.20.30.40",
		},
		{
			name:   "remoteTLS rejects missing serverName",
			target: makeTarget("Staging", "ch.staging.internal", 9440),
			manifest: map[string]any{
				"TargetID": 42, "Environment": "Staging", "Address": "ch.staging.internal:9440",
				"Database": "analytics", "User": "reader", "CredentialRef": "CH_RO",
				"remoteTLS": true,
				"Users":     []uint64{7}, "Tables": baseTables,
			},
			wantErr: true,
		},
		{
			name:   "remoteTLS rejects wildcard serverName",
			target: makeTarget("Staging", "ch.staging.internal", 9440),
			manifest: map[string]any{
				"TargetID": 42, "Environment": "Staging", "Address": "ch.staging.internal:9440",
				"Database": "analytics", "User": "reader", "CredentialRef": "CH_RO",
				"remoteTLS": true, "serverName": "*.staging.internal",
				"Users": []uint64{7}, "Tables": baseTables,
			},
			wantErr: true,
		},
		{
			name:   "remoteTLS rejects serverName with spaces",
			target: makeTarget("Staging", "ch.staging.internal", 9440),
			manifest: map[string]any{
				"TargetID": 42, "Environment": "Staging", "Address": "ch.staging.internal:9440",
				"Database": "analytics", "User": "reader", "CredentialRef": "CH_RO",
				"remoteTLS": true, "serverName": "ch staging.internal",
				"Users": []uint64{7}, "Tables": baseTables,
			},
			wantErr: true,
		},
		{
			name:   "remoteTLS still refuses Production",
			target: makeTarget("Production", "ch.prod.internal", 9440),
			manifest: map[string]any{
				"TargetID": 42, "Environment": "Production", "Address": "ch.prod.internal:9440",
				"Database": "analytics", "User": "reader", "CredentialRef": "CH_RO",
				"remoteTLS": true, "serverName": "ch.prod.internal",
				"Users": []uint64{7}, "Tables": baseTables,
			},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := writeApproval(t, tc.manifest)
			a, err := s.approval(tc.target, 7)
			if tc.wantErr {
				if !errors.Is(err, ErrQueryNotAllowed) {
					t.Fatalf("approval err=%v, want ErrQueryNotAllowed", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("approval err=%v", err)
			}
			if got := a.tlsServerName(tc.target.ConnectionContext.Host); got != tc.wantServerName {
				t.Fatalf("tlsServerName=%q, want %q", got, tc.wantServerName)
			}
		})
	}
}

func TestCHWorksheetExpandedPredicatesAndAggregates(t *testing.T) {
	raw := model.ResultDisclosureRawCopyAllowed
	masked := model.ResultDisclosureMaskedNoCopy
	c := chCatalog{
		types: map[string]map[string]string{
			"events": {
				"id": "UInt64", "code": "UInt32", "service": "String",
				"note": "Nullable(String)", "day": "Date", "ts": "DateTime('UTC')",
				"secret_num": "UInt64", "secret_str": "String",
			},
		},
		modes: map[string]map[string]model.ResultDisclosureMode{
			"events": {
				"id": raw, "code": raw, "service": raw, "note": raw,
				"day": raw, "ts": raw, "secret_num": masked, "secret_str": masked,
			},
		},
	}
	compile := func(sql string) (*chCompiled, error) {
		q, err := parseCHSelect(sql)
		if err != nil {
			return nil, err
		}
		return q.compile("app", c, 20, nil)
	}

	t.Run("IN and NOT IN typed binds and literal-free digest", func(t *testing.T) {
		r1, err := compile("SELECT id FROM events WHERE service IN ('api', 'worker') AND id NOT IN (1, 2)")
		if err != nil {
			t.Fatal(err)
		}
		r2, err := compile("SELECT id FROM events WHERE service IN ('web', 'cron') AND id NOT IN (10, 20)")
		if err != nil {
			t.Fatal(err)
		}
		if r1.digest != r2.digest || len(r1.params) != 4 || strings.Contains(r1.sql, "worker") {
			t.Fatalf("unexpected IN compilation: sql=%s params=%v", r1.sql, r1.params)
		}
	})

	t.Run("IS NULL and IS NOT NULL", func(t *testing.T) {
		r, err := compile("SELECT id FROM events WHERE note IS NULL OR (note IS NOT NULL AND service = 'api')")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(r.sql, "src.`note` IS NULL") || !strings.Contains(r.sql, "src.`note` IS NOT NULL") {
			t.Fatalf("unexpected IS NULL SQL: %s", r.sql)
		}
	})

	t.Run("governed single-column aggregates with and without GROUP BY", func(t *testing.T) {
		r, err := compile("SELECT service, count() AS n, sum(code) AS total_code, avg(id) AS avg_id, min(day) AS first_day, max(note) AS last_note, uniqExact(ts) AS unique_ts FROM events GROUP BY service ORDER BY total_code DESC LIMIT 5")
		if err != nil {
			t.Fatal(err)
		}
		wantTypes := map[string]string{
			"service": "String", "n": "UInt64", "total_code": "UInt64",
			"avg_id": "Float64", "first_day": "Date", "last_note": "Nullable(String)", "unique_ts": "UInt64",
		}
		for _, col := range r.columns {
			if wantTypes[col.Name] != col.DatabaseType {
				t.Fatalf("col %s type=%s want %s", col.Name, col.DatabaseType, wantTypes[col.Name])
			}
		}
		if !strings.Contains(r.sql, "ORDER BY sum(src.`code`) DESC") {
			t.Fatalf("unexpected ORDER BY in SQL: %s", r.sql)
		}
		// Ungrouped with default aliases and case-insensitive UNIQEXACT.
		r2, err := compile("SELECT SUM(id), AVG(code), MIN(service), MAX(day), UNIQEXACT(service) FROM events WHERE note IS NOT NULL")
		if err != nil {
			t.Fatal(err)
		}
		if len(r2.columns) != 5 || r2.columns[0].Name != "sum_id" || r2.columns[4].Name != "uniqExact_service" {
			t.Fatalf("unexpected default aggregate aliases: %+v", r2.columns)
		}
	})

	t.Run("fail-closed negative cases", func(t *testing.T) {
		for _, tc := range []struct {
			sql     string
			wantErr error
		}{
			// IN / NOT IN rejections
			{"SELECT id FROM events WHERE id IN ()", ErrQueryValidationFailed},
			{"SELECT id FROM events WHERE id GLOBAL IN (1, 2)", ErrQueryValidationFailed},
			{"SELECT id FROM events WHERE id GLOBAL NOT IN (1, 2)", ErrQueryValidationFailed},
			{"SELECT id FROM events WHERE id IN (SELECT id FROM events)", ErrQueryValidationFailed},
			{"SELECT id FROM events WHERE id IN (code)", ErrQueryValidationFailed},
			{"SELECT id FROM events WHERE id IN (" + strings.TrimSuffix(strings.Repeat("1,", 33), ",") + ")", ErrQueryValidationFailed},
			{"SELECT id FROM events WHERE secret_num IN (1, 2)", ErrQueryDisclosureBlocked},
			{"SELECT id FROM events WHERE secret_str NOT IN ('a')", ErrQueryDisclosureBlocked},
			{"SELECT id FROM events WHERE unknown_col IN (1)", ErrQueryDisclosureBlocked},
			// IS NULL rejections
			{"SELECT id FROM events WHERE secret_str IS NULL", ErrQueryDisclosureBlocked},
			{"SELECT id FROM events WHERE unknown_col IS NOT NULL", ErrQueryDisclosureBlocked},
			// Aggregate rejections
			{"SELECT sum(service) FROM events", ErrQueryValidationFailed},
			{"SELECT avg(day) FROM events", ErrQueryValidationFailed},
			{"SELECT avg(note) FROM events", ErrQueryValidationFailed},
			{"SELECT sum(secret_num) FROM events", ErrQueryDisclosureBlocked},
			{"SELECT avg(secret_num) FROM events", ErrQueryDisclosureBlocked},
			{"SELECT min(secret_str) FROM events", ErrQueryDisclosureBlocked},
			{"SELECT max(secret_str) FROM events", ErrQueryDisclosureBlocked},
			{"SELECT uniqExact(secret_str) FROM events", ErrQueryDisclosureBlocked},
			{"SELECT uniqExact(unknown_col) FROM events", ErrQueryDisclosureBlocked},
			{"SELECT uniq(service) FROM events", ErrQueryValidationFailed},
			{"SELECT groupArray(service) FROM events", ErrQueryValidationFailed},
			{"SELECT count(DISTINCT service) FROM events", ErrQueryValidationFailed},
			{"SELECT sum(DISTINCT id) FROM events", ErrQueryValidationFailed},
			{"SELECT sum(*) FROM events", ErrQueryValidationFailed},
			{"SELECT sum(id + 1) FROM events", ErrQueryValidationFailed},
			{"SELECT service, code, sum(id) FROM events GROUP BY service", ErrQueryValidationFailed},
			{"SELECT service, sum(id) FROM events", ErrQueryValidationFailed},
			{"SELECT sum(id) AS total FROM events WHERE total > 5", ErrQueryValidationFailed},
		} {
			if _, err := compile(tc.sql); !errors.Is(err, tc.wantErr) {
				t.Errorf("%q: err=%v, want %v", tc.sql, err, tc.wantErr)
			}
		}
	})
}
