package model

import (
	"strings"
	"testing"
)

func TestAccessScopeAllowsAndSQLPredicate(t *testing.T) {
	t.Run("unrestricted allows everything and emits no predicate", func(t *testing.T) {
		s := UnrestrictedAccessScope()
		if !s.Allows(1, 2) || !s.Allows(99, 88) {
			t.Fatal("unrestricted scope must allow all pairs")
		}
		if sqlExpr, args, ok := s.ResourceSQLPredicate("r"); ok || sqlExpr != "" || len(args) != 0 {
			t.Fatalf("unrestricted SQL predicate = (%q, %v, %v), want empty/false", sqlExpr, args, ok)
		}
	})

	t.Run("zero-value or deny-all scope fails closed", func(t *testing.T) {
		for _, s := range []AccessScope{{}, DenyAllAccessScope(), {DenyAll: true}} {
			if s.Allows(1, 1) || s.Allows(0, 0) {
				t.Fatalf("scope %+v must deny all resources", s)
			}
			sqlExpr, args, ok := s.ResourceSQLPredicate("r")
			if !ok || sqlExpr != "1 = 0" || len(args) != 0 {
				t.Fatalf("deny-all SQL predicate = (%q, %v, %v), want (1 = 0, nil, true)", sqlExpr, args, ok)
			}
		}
	})

	t.Run("within-row AND and cross-row OR semantics", func(t *testing.T) {
		s := AccessScope{
			Rules: []AccessScopeRule{
				{EnvironmentID: uint64Ptr(10), OwnerID: uint64Ptr(20)}, // env=10 AND owner=20
				{EnvironmentID: uint64Ptr(30)},                         // env=30 AND any owner
				{OwnerID: uint64Ptr(40)},                               // any env AND owner=40
			},
		}
		if !s.Allows(10, 20) {
			t.Fatal("expected (10,20) allowed by paired rule")
		}
		if s.Allows(10, 21) || s.Allows(11, 20) {
			t.Fatal("partial match of paired rule must be denied")
		}
		if !s.Allows(30, 999) {
			t.Fatal("expected env-only rule to allow any owner")
		}
		if !s.Allows(999, 40) {
			t.Fatal("expected owner-only rule to allow any env")
		}
		if s.Allows(99, 99) {
			t.Fatal("unmatched pair must be denied")
		}
		sqlExpr, args, ok := s.ResourceSQLPredicate("r")
		if !ok || !strings.Contains(sqlExpr, "r.environment_id = ?") || !strings.Contains(sqlExpr, "r.owner_id = ?") || len(args) != 4 {
			t.Fatalf("unexpected aliased predicate: expr=%q args=%v ok=%v", sqlExpr, args, ok)
		}
		unaliased, args2, ok2 := s.ResourceSQLPredicate("")
		if !ok2 || strings.Contains(unaliased, ".") || len(args2) != 4 {
			t.Fatalf("unexpected unaliased predicate: expr=%q args=%v ok=%v", unaliased, args2, ok2)
		}
	})

	t.Run("operational entity scope enforces resource OR team and fails closed on uncorrelated rows", func(t *testing.T) {
		scoped := ScopedAccessScope([]AccessScopeRule{{EnvironmentID: uint64Ptr(1), OwnerID: uint64Ptr(2)}}).WithTeamIDs([]uint64{7, 7, 0, 9})
		if !scoped.HasTeam(7) || !scoped.HasTeam(9) || scoped.HasTeam(8) || scoped.HasTeam(0) {
			t.Fatalf("unexpected HasTeam results for %+v", scoped.TeamIDs)
		}
		if !scoped.AllowsOperationalEntity(uint64Ptr(1), uint64Ptr(2), nil) {
			t.Fatal("in-scope resource must be allowed")
		}
		if !scoped.AllowsOperationalEntity(nil, nil, uint64Ptr(7)) {
			t.Fatal("owning team membership must be allowed")
		}
		if scoped.AllowsOperationalEntity(uint64Ptr(1), uint64Ptr(99), uint64Ptr(8)) {
			t.Fatal("out-of-scope resource and non-member team must be denied")
		}
		if scoped.AllowsOperationalEntity(nil, nil, nil) {
			t.Fatal("uncorrelated row (nil resource and nil team) must fail closed for scoped users")
		}
		sqlExpr, args, ok := scoped.OperationalEntitySQLPredicate("r", "i.owning_team_id")
		if !ok || !strings.Contains(sqlExpr, "r.id is not null") || !strings.Contains(sqlExpr, "i.owning_team_id in (?,?)") || len(args) != 4 {
			t.Fatalf("unexpected operational SQL predicate: expr=%q args=%v ok=%v", sqlExpr, args, ok)
		}

		// Member of team 5 with zero team_scopes rules still fails closed on resources,
		// but can see operational entities directly owned by team 5.
		teamOnly := ScopedAccessScope(nil).WithTeamIDs([]uint64{5})
		if teamOnly.Allows(1, 2) {
			t.Fatal("team-only scoped user with no team_scopes must still fail closed on resources")
		}
		if !teamOnly.AllowsOperationalEntity(nil, nil, uint64Ptr(5)) {
			t.Fatal("team-only scoped user must see entities owned by team 5")
		}
		if teamOnly.AllowsOperationalEntity(nil, nil, nil) {
			t.Fatal("team-only scoped user must not see uncorrelated rows")
		}
		teamExpr, teamArgs, teamOK := teamOnly.OperationalEntitySQLPredicate("r", "i.owning_team_id")
		if !teamOK || strings.Contains(teamExpr, "r.id") || teamExpr != "((i.owning_team_id in (?)))" || len(teamArgs) != 1 {
			t.Fatalf("unexpected team-only predicate: expr=%q args=%v ok=%v", teamExpr, teamArgs, teamOK)
		}

		// Zero-value scope fails closed completely.
		zeroExpr, zeroArgs, zeroOK := (AccessScope{}).OperationalEntitySQLPredicate("r", "i.owning_team_id")
		if !zeroOK || zeroExpr != "1 = 0" || len(zeroArgs) != 0 {
			t.Fatalf("zero scope operational predicate = (%q, %v, %v), want 1 = 0", zeroExpr, zeroArgs, zeroOK)
		}
	})
}

func TestEnvironmentCanonicalTierAndFailClosedIsProduction(t *testing.T) {
	cases := []struct {
		name     string
		env      Environment
		wantTier string
		wantProd bool
	}{
		{"explicit production", Environment{Slug: "staging", Tier: "production"}, EnvironmentTierProduction, true},
		{"explicit staging overrides prod-like name", Environment{Slug: "prod-like", Tier: "staging"}, EnvironmentTierStaging, false},
		{"explicit development", Environment{Slug: "custom", Tier: "development"}, EnvironmentTierDevelopment, false},
		{"explicit test", Environment{Slug: "custom", Tier: "test"}, EnvironmentTierTest, false},
		{"unknown explicit tier fails closed", Environment{Slug: "staging", Tier: "sandbox"}, EnvironmentTierProduction, true},
		{"legacy empty tier infers staging", Environment{Slug: "staging"}, EnvironmentTierStaging, false},
		{"legacy empty tier infers stage", Environment{Slug: "stage"}, EnvironmentTierStaging, false},
		{"legacy empty tier infers dev", Environment{Slug: "dev"}, EnvironmentTierDevelopment, false},
		{"legacy empty tier infers qa", Environment{Slug: "qa"}, EnvironmentTierTest, false},
		{"legacy empty tier unknown slug fails closed", Environment{Slug: "canary-eu", Name: "Canary EU"}, EnvironmentTierProduction, true},
		{"legacy empty tier empty fails closed", Environment{}, EnvironmentTierProduction, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.env.EffectiveTier(); got != tc.wantTier {
				t.Fatalf("EffectiveTier() = %q, want %q", got, tc.wantTier)
			}
			if got := tc.env.IsProduction(); got != tc.wantProd {
				t.Fatalf("IsProduction() = %v, want %v", got, tc.wantProd)
			}
		})
	}
}

func TestRejectForbiddenSecretKeys_DataNameMapExemptions(t *testing.T) {
	// Legitimate database column/field/key names like "password" or "secret" inside
	// disclosure/allowlist data-name maps must be permitted.
	allowed := []struct {
		name string
		raw  string
	}{
		{"redis keys and hashFields", `{"address":"127.0.0.1:6379","keys":{"password":"string","secret":"hash"},"hashFields":{"secret":["password","token"]}}`},
		{"mongo collections fields", `{"address":"127.0.0.1:27017","database":"app","collections":{"users":{"password":"masked","secret":"masked"}}}`},
		{"clickhouse tables with secret table name and password column", `{"address":"127.0.0.1:9000","database":"analytics","tables":{"secret":{"uuid":"t1","columns":["password","token"]}}}`},
	}
	for _, tc := range allowed {
		t.Run(tc.name, func(t *testing.T) {
			if err := rejectForbiddenSecretKeys([]byte(tc.raw)); err != nil {
				t.Fatalf("legitimate data-name map rejected: %v", err)
			}
		})
	}

	// Schema-level secret keys MUST still fail closed!
	forbidden := []struct {
		name string
		raw  string
	}{
		{"root password", `{"address":"127.0.0.1:6379","password":"leak"}`},
		{"root dsn", `{"address":"127.0.0.1:9000","dsn":"clickhouse://u:p@h/db"}`},
		{"root uri", `{"address":"127.0.0.1:27017","uri":"mongodb://u:p@h/db"}`},
		{"nested tls privateKey", `{"address":"127.0.0.1:9000","tls":{"privateKey":"pem"}}`},
		{"root secret", `{"address":"127.0.0.1:6379","secret":"abc"}`},
	}
	for _, tc := range forbidden {
		t.Run(tc.name, func(t *testing.T) {
			if err := rejectForbiddenSecretKeys([]byte(tc.raw)); err == nil {
				t.Fatalf("expected forbidden secret rejection for %s", tc.name)
			}
		})
	}
}
