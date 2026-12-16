package pgsql

import (
	"errors"
	"strings"
	"testing"
)

func TestUnknownColumnRejectsOnMaterializedScope(t *testing.T) {
	res := proofFixtures()

	cases := []struct {
		name    string
		sql     string
		wantCol string
	}{
		{"bare target", `SELECT nope FROM orders`, "nope"},
		{"qualified target", `SELECT o.nope FROM orders o`, "o.nope"},
		{"expression target", `SELECT o.id + o.nope AS x FROM orders o`, "o.nope"},
		{"where predicate", `SELECT id FROM orders WHERE nope = 1`, "nope"},
		{"derived table", `SELECT d.nope FROM (SELECT id FROM orders) d`, "d.nope"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Rewrite(tc.sql, "app", res)
			if err == nil {
				t.Fatalf("Rewrite(%q) succeeded, want validation_failed RejectError", tc.sql)
			}
			var rej *RejectError
			if !errors.As(err, &rej) {
				t.Fatalf("Rewrite(%q) err = %T (%v), want *RejectError", tc.sql, err, err)
			}
			if rej.Code != "validation_failed" {
				t.Fatalf("RejectError.Code = %q, want validation_failed", rej.Code)
			}
			if !strings.Contains(rej.Message, tc.wantCol) {
				t.Fatalf("RejectError.Message = %q, want column %q", rej.Message, tc.wantCol)
			}
			if strings.Contains(rej.Message, "pgsql") || strings.Contains(rej.Message, "42P") {
				t.Fatalf("RejectError.Message %q must not contain internal pgsql/42P prefix", rej.Message)
			}
		})
	}
}

func TestUnknownColumnPreservesPGSystemColumnsAndOpaqueScopes(t *testing.T) {
	res := proofFixtures()

	for _, sysCol := range []string{"ctid", "xmin", "xmax", "cmin", "cmax", "tableoid"} {
		t.Run("system_col/"+sysCol, func(t *testing.T) {
			r, err := Rewrite(`SELECT `+sysCol+` FROM orders`, "app", res)
			if err != nil {
				t.Fatalf("system column %s should not reject as unknown column: %v", sysCol, err)
			}
			if len(r.PublicProofs) != 1 || r.PublicProofs[0].Resolution != ProofUnresolved {
				t.Fatalf("system column %s proof = %+v, want ProofUnresolved", sysCol, r.PublicProofs)
			}
		})
	}

	t.Run("opaque_from_item_stays_unresolved", func(t *testing.T) {
		r, err := Rewrite(`SELECT g.x FROM generate_series(1, 5) AS g(x)`, "app", res)
		if err != nil {
			t.Fatalf("opaque FROM item should stay unresolved, got err: %v", err)
		}
		if len(r.PublicProofs) != 1 || r.PublicProofs[0].Resolution != ProofUnresolved {
			t.Fatalf("opaque FROM item proof = %+v, want ProofUnresolved", r.PublicProofs)
		}
	})

	t.Run("name_only_resolver_keeps_proof_unresolved", func(t *testing.T) {
		r, err := Rewrite(`SELECT id FROM orders`, "app", stubResolver{"app.orders": {"id", "amt"}})
		if err != nil {
			t.Fatalf("name-only resolver valid column err: %v", err)
		}
		if len(r.PublicProofs) != 1 || r.PublicProofs[0].Resolution != ProofUnresolved {
			t.Fatalf("name-only resolver proof = %+v, want ProofUnresolved", r.PublicProofs)
		}
	})
}

func TestDistinctOnResolvesOutputAliasOrdinalAndRejectsMissingKey(t *testing.T) {
	res := proofFixtures()

	t.Run("valid output alias in DISTINCT ON", func(t *testing.T) {
		r, err := Rewrite(`SELECT DISTINCT ON (k) id AS k FROM orders ORDER BY k`, "app", res)
		if err != nil {
			t.Fatalf("DISTINCT ON output alias unexpectedly rejected: %v", err)
		}
		if len(r.PublicProofs) != 1 || r.PublicProofs[0].Resolution != ProofComplete {
			t.Fatalf("unexpected proofs: %+v", r.PublicProofs)
		}
	})

	t.Run("valid ordinal in DISTINCT ON", func(t *testing.T) {
		r, err := Rewrite(`SELECT DISTINCT ON (1) id FROM orders ORDER BY 1`, "app", res)
		if err != nil {
			t.Fatalf("DISTINCT ON ordinal unexpectedly rejected: %v", err)
		}
		if len(r.PublicProofs) != 1 || r.PublicProofs[0].Resolution != ProofComplete {
			t.Fatalf("unexpected proofs: %+v", r.PublicProofs)
		}
	})

	t.Run("genuinely missing key in DISTINCT ON rejects with validation_failed", func(t *testing.T) {
		_, err := Rewrite(`SELECT DISTINCT ON (no_such_key) id FROM orders ORDER BY no_such_key`, "app", res)
		var rej *RejectError
		if !errors.As(err, &rej) || rej.Code != "validation_failed" || !strings.Contains(rej.Message, "no_such_key") {
			t.Fatalf("missing DISTINCT ON key err = %v, want validation_failed mentioning no_such_key", err)
		}
	})
}
