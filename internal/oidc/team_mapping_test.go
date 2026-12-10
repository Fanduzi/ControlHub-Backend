package oidc

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestParseTeamGroupsMapAndValidation(t *testing.T) {
	t.Run("JSON object map", func(t *testing.T) {
		m, err := ParseTeamGroupsMap(`{"idp-payments":"payments-platform","idp-data":"data-eng"}`)
		if err != nil {
			t.Fatalf("ParseTeamGroupsMap JSON: %v", err)
		}
		if m["idp-payments"] != "payments-platform" || m["idp-data"] != "data-eng" {
			t.Fatalf("unexpected parsed map: %#v", m)
		}
	})

	t.Run("comma-separated key=value pairs", func(t *testing.T) {
		m, err := ParseTeamGroupsMap("eng-core=core-team, eng-sre=sre-ops")
		if err != nil {
			t.Fatalf("ParseTeamGroupsMap pairs: %v", err)
		}
		if m["eng-core"] != "core-team" || m["eng-sre"] != "sre-ops" {
			t.Fatalf("unexpected parsed map: %#v", m)
		}
	})

	t.Run("invalid team slug rejected", func(t *testing.T) {
		if _, err := ParseTeamGroupsMap(`{"idp-bad":"UPPER_NOT_ALLOWED"}`); err == nil {
			t.Fatal("expected invalid team slug to be rejected")
		}
		if _, err := ParseTeamGroupsMap("bad-entry-without-equals"); err == nil {
			t.Fatal("expected malformed pair to be rejected")
		}
	})

	t.Run("ParseConfig requires GROUPS_CLAIM when TEAM_GROUPS_MAP is set", func(t *testing.T) {
		env := map[string]string{
			"CONTROLHUB_OIDC_ISSUER":          "https://idp.example.com",
			"CONTROLHUB_OIDC_CLIENT_ID":       "client-1",
			"CONTROLHUB_OIDC_CLIENT_SECRET":   "secret-1",
			"CONTROLHUB_OIDC_TEAM_GROUPS_MAP": `{"idp-payments":"payments"}`,
		}
		if _, err := ParseConfig(func(k string) string { return env[k] }, "https://controlhub.example.com"); err == nil {
			t.Fatal("expected ParseConfig to fail when TEAM_GROUPS_MAP is configured without GROUPS_CLAIM")
		}
		env["CONTROLHUB_OIDC_GROUPS_CLAIM"] = "groups"
		cfg, err := ParseConfig(func(k string) string { return env[k] }, "https://controlhub.example.com")
		if err != nil {
			t.Fatalf("expected valid OIDC config with GROUPS_CLAIM + TEAM_GROUPS_MAP, got %v", err)
		}
		if !cfg.TeamMapping().Enabled() || cfg.TeamGroupsMap["idp-payments"] != "payments" {
			t.Fatalf("unexpected parsed team mapping: %+v", cfg.TeamMapping())
		}
	})

	t.Run("ResolveTeamSlugs deduplicates and sorts", func(t *testing.T) {
		mapping := GroupTeamMapping{
			GroupsClaim: "groups",
			TeamGroupsMap: map[string]string{
				"g1": "zeta-team",
				"g2": "alpha-team",
				"g3": "alpha-team",
			},
		}
		got := mapping.ResolveTeamSlugs([]string{"g1", "unmapped", "g2", "g3", "  "})
		want := []string{"alpha-team", "zeta-team"}
		if !slices.Equal(got, want) {
			t.Fatalf("ResolveTeamSlugs = %v, want %v", got, want)
		}
	})

	t.Run("extractStringSliceClaim distinguishes missing claim from explicit empty array", func(t *testing.T) {
		if groups, present := extractStringSliceClaim(map[string]json.RawMessage{}, "groups"); present || groups != nil {
			t.Fatalf("missing claim = (%v, %v), want (nil, false)", groups, present)
		}
		if groups, present := extractStringSliceClaim(map[string]json.RawMessage{"groups": json.RawMessage(`null`)}, "groups"); present || groups != nil {
			t.Fatalf("null claim = (%v, %v), want (nil, false)", groups, present)
		}
		if groups, present := extractStringSliceClaim(map[string]json.RawMessage{"groups": json.RawMessage(`[]`)}, "groups"); !present || len(groups) != 0 {
			t.Fatalf("explicit empty [] claim = (%v, %v), want ([], true)", groups, present)
		}
	})
}
