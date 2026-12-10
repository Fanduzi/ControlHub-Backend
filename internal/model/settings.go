// Package model provides domain entities for the resource management system.
package model

import (
	"strings"
	"time"
)

// Canonical environment tiers (single source of truth for production safety,
// MFA production-access gating, workbook engine policy, and personal tokens).
const (
	EnvironmentTierProduction  = "production"
	EnvironmentTierStaging     = "staging"
	EnvironmentTierDevelopment = "development"
	EnvironmentTierTest        = "test"
)

// NormalizeEnvironmentTier canonicalizes a stored environment tier value.
// Returns empty string when raw is empty or unrecognized.
func NormalizeEnvironmentTier(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case EnvironmentTierProduction:
		return EnvironmentTierProduction
	case EnvironmentTierStaging:
		return EnvironmentTierStaging
	case EnvironmentTierDevelopment:
		return EnvironmentTierDevelopment
	case EnvironmentTierTest:
		return EnvironmentTierTest
	default:
		return ""
	}
}

// InferEnvironmentTier derives a fail-closed canonical environment tier from
// slug/name when explicit tier metadata is absent (legacy/test fixtures).
// Unknown or production-prefixed values always resolve to "production".
func InferEnvironmentTier(slug, name string) string {
	s := strings.ToLower(strings.TrimSpace(slug))
	n := strings.ToLower(strings.TrimSpace(name))
	if strings.HasPrefix(s, "prod") || strings.HasPrefix(n, "prod") {
		return EnvironmentTierProduction
	}
	if s != "" {
		switch s {
		case "staging", "stage":
			return EnvironmentTierStaging
		case "dev", "development":
			return EnvironmentTierDevelopment
		case "test", "testing", "qa":
			return EnvironmentTierTest
		default:
			return EnvironmentTierProduction
		}
	}
	switch n {
	case "staging", "stage":
		return EnvironmentTierStaging
	case "dev", "development":
		return EnvironmentTierDevelopment
	case "test", "testing", "qa":
		return EnvironmentTierTest
	default:
		return EnvironmentTierProduction
	}
}

type Environment struct {
	ID          uint64    `json:"id"`
	Name        string    `json:"name"`
	Slug        string    `json:"slug"`
	Tier        string    `json:"tier"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"createdAt"`
}

// EffectiveTier returns the canonical tier of the environment, falling back to
// slug/name inference only when Tier is unset, and failing closed to production
// for unknown or empty values.
func (e Environment) EffectiveTier() string {
	if strings.TrimSpace(e.Tier) != "" {
		if t := NormalizeEnvironmentTier(e.Tier); t != "" {
			return t
		}
		return EnvironmentTierProduction
	}
	return InferEnvironmentTier(e.Slug, e.Name)
}

// IsProduction reports whether the environment belongs to the production tier.
// Unknown or empty tiers fail closed as production.
func (e Environment) IsProduction() bool {
	return e.EffectiveTier() == EnvironmentTierProduction
}

type Owner struct {
	ID        uint64    `json:"id"`
	Name      string    `json:"name"`
	Email     string    `json:"email"`
	CreatedAt time.Time `json:"createdAt"`
}

type Role struct {
	ID          uint64    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"createdAt"`
}
