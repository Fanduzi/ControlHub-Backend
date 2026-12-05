// Package model provides domain entities for the resource management system.
package model

import (
	"reflect"
	"testing"
	"time"
)

func TestNormalizeMachineScopesAcceptsOnlyClosedSet(t *testing.T) {
	got, err := NormalizeMachineScopes([]MachineScope{
		MachineScopeHealthWrite,
		MachineScopeNamedViewsRead,
		MachineScopeInventoryIngest,
		MachineScopeInventoryRead,
		MachineScopeRelationsRead,
		MachineScopeGovernedSelect,
		MachineScopeAuditRead,
	})
	if err != nil {
		t.Fatalf("NormalizeMachineScopes: %v", err)
	}
	want := []MachineScope{
		MachineScopeInventoryRead,
		MachineScopeRelationsRead,
		MachineScopeGovernedSelect,
		MachineScopeAuditRead,
		MachineScopeNamedViewsRead,
		MachineScopeInventoryIngest,
		MachineScopeHealthWrite,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("scopes = %v, want %v", got, want)
	}

	for name, scopes := range map[string][]MachineScope{
		"empty":     nil,
		"unknown":   {"inventory:write"},
		"duplicate": {MachineScopeInventoryRead, MachineScopeInventoryRead},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NormalizeMachineScopes(scopes); err == nil {
				t.Fatal("expected closed-scope validation error")
			}
		})
	}
}

func TestPersonalCredentialLifetimeUsesServerClock(t *testing.T) {
	now := time.Date(2026, 11, 29, 10, 12, 13, 0, time.UTC)
	for _, days := range []int{1, 30, 90} {
		expiry, err := (PersonalMachinePrincipalCreateRequest{LifetimeDays: &days}).Expiry(now)
		if err != nil || !expiry.Equal(now.Add(time.Duration(days)*24*time.Hour)) {
			t.Fatalf("lifetime %d: got %v, %v", days, expiry, err)
		}
	}
	one, over := 1, 91
	for _, req := range []PersonalMachinePrincipalCreateRequest{{LifetimeDays: new(int)}, {LifetimeDays: &one, ExpiresAt: &now}, {LifetimeDays: &over}} {
		if _, err := req.Expiry(now); err == nil {
			t.Fatal("invalid personal expiry was accepted")
		}
	}
}

func TestResolveMachineCredentialExpiryDefaultsAndCapsLifetime(t *testing.T) {
	now := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)

	got, err := ResolveMachineCredentialExpiry(now, nil)
	if err != nil {
		t.Fatalf("default expiry: %v", err)
	}
	if want := now.Add(30 * 24 * time.Hour); !got.Equal(want) {
		t.Fatalf("default expiry = %v, want %v", got, want)
	}

	max := now.Add(90 * 24 * time.Hour)
	if got, err := ResolveMachineCredentialExpiry(now, &max); err != nil || !got.Equal(max) {
		t.Fatalf("maximum expiry = %v, %v; want %v, nil", got, err, max)
	}

	for name, expiry := range map[string]time.Time{
		"not future": now,
		"over max":   max.Add(time.Microsecond),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ResolveMachineCredentialExpiry(now, &expiry); err == nil {
				t.Fatal("expected expiry validation error")
			}
		})
	}
}

func TestNormalizeMachineScopesKeepsCatalogSyncDedicated(t *testing.T) {
	for _, scopes := range [][]MachineScope{
		{MachineScopeCatalogSync, MachineScopeInventoryIngest},
		{MachineScopeInventoryRead, MachineScopeCatalogSync},
	} {
		if _, err := NormalizeMachineScopes(scopes); err == nil {
			t.Fatalf("catalog sync accepted alongside %v; its scan state must stay on one source", scopes[0])
		}
	}
	if got, err := NormalizeMachineScopes([]MachineScope{MachineScopeCatalogSync}); err != nil || len(got) != 1 || got[0] != MachineScopeCatalogSync {
		t.Fatalf("dedicated catalog scope = %v %v", got, err)
	}
}

func TestNormalizePersonalMachineScopesAcceptsOnlyAllowlist(t *testing.T) {
	got, err := NormalizePersonalMachineScopes([]MachineScope{
		MachineScopeInvestigationsDraft,
		MachineScopeGovernedSelect,
		MachineScopeRelationsRead,
		MachineScopeInventoryRead,
		MachineScopeInvestigationsRead,
	})
	if err != nil {
		t.Fatalf("NormalizePersonalMachineScopes: %v", err)
	}
	want := []MachineScope{
		MachineScopeInventoryRead,
		MachineScopeRelationsRead,
		MachineScopeGovernedSelect,
		MachineScopeInvestigationsRead,
		MachineScopeInvestigationsDraft,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("personal scopes = %v, want %v", got, want)
	}
	// Canonical ordering matches NormalizeMachineScopes so DB round-trips stay identical.
	roundTrip, err := NormalizeMachineScopes(got)
	if err != nil || !reflect.DeepEqual(roundTrip, want) {
		t.Fatalf("NormalizeMachineScopes(NormalizePersonalMachineScopes) = %v, %v", roundTrip, err)
	}

	for name, scopes := range map[string][]MachineScope{
		"empty":           nil,
		"unknown":         {"inventory:write"},
		"duplicate":       {MachineScopeGovernedSelect, MachineScopeGovernedSelect},
		"audit read":      {MachineScopeAuditRead},
		"named views":     {MachineScopeNamedViewsRead},
		"ingest":          {MachineScopeInventoryIngest},
		"health write":    {MachineScopeHealthWrite},
		"catalog sync":    {MachineScopeCatalogSync},
		"deployments":     {MachineScopeDeploymentsWrite},
		"mixed forbidden": {MachineScopeGovernedSelect, MachineScopeAuditRead},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NormalizePersonalMachineScopes(scopes); err == nil {
				t.Fatalf("NormalizePersonalMachineScopes(%v) succeeded, want rejection", scopes)
			}
		})
	}

	if !IsPersonalOnlyMachineScope(MachineScopeInvestigationsRead) || !IsPersonalOnlyMachineScope(MachineScopeInvestigationsDraft) {
		t.Fatal("investigations scopes must be classified personal-only")
	}
	for _, shared := range []MachineScope{
		MachineScopeInventoryRead, MachineScopeRelationsRead, MachineScopeGovernedSelect,
		MachineScopeAuditRead, MachineScopeNamedViewsRead, MachineScopeInventoryIngest,
		MachineScopeHealthWrite, MachineScopeCatalogSync, MachineScopeDeploymentsWrite,
	} {
		if IsPersonalOnlyMachineScope(shared) {
			t.Fatalf("%s must not be classified personal-only", shared)
		}
	}
}
