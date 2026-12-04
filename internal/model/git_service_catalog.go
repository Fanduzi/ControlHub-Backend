package model

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

const (
	GitServiceCatalogPath            = ".controlhub/service-catalog.json"
	GitServiceCatalogScanPath        = "/admin/service-catalog/git-scans"
	GitServiceCatalogRepository      = "https://github.com/Fanduzi/ControlHub-Backend"
	GitServiceCatalogIdentity        = "fanduzi/controlhub-backend/staging"
	MaxGitServiceCatalogBytes        = 4096
	MaxGitServiceCatalogDependencies = 16
)

var (
	gitCatalogRevision = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	gitCatalogScanID   = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,128}$`)
	gitCatalogTeam     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9 _.-]{0,79}$`)
	gitCatalogSystem   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	gitCatalogValue    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/-]{0,127}$`)
)

// GitServiceDeclaration records a team's statement of service ownership and
// dependencies. The catalog's effective resource owner is managed separately.
// Legacy manifests declare a single `database`; multi-dependency manifests may
// declare `dependencies` (1..16 unique external identifiers) or both.
type GitServiceDeclaration struct {
	DeclaredTeam string                       `json:"declaredTeam"`
	Database     ResourceExternalIdentifier   `json:"database,omitzero"`
	Dependencies []ResourceExternalIdentifier `json:"dependencies,omitempty"`
}

func (d GitServiceDeclaration) hasLegacyDatabase() bool {
	return d.Database.System != "" || d.Database.Value != ""
}

// EffectiveDependencies returns the ordered, deduplicated dependency identifiers
// declared by this manifest (legacy `database` first when present, then any
// additional entries in `dependencies`).
func (d GitServiceDeclaration) EffectiveDependencies() []ResourceExternalIdentifier {
	out := make([]ResourceExternalIdentifier, 0, len(d.Dependencies)+1)
	seen := make(map[ResourceExternalIdentifier]struct{}, len(d.Dependencies)+1)
	if d.hasLegacyDatabase() {
		out = append(out, d.Database)
		seen[d.Database] = struct{}{}
	}
	for _, dep := range d.Dependencies {
		if _, dup := seen[dep]; dup {
			continue
		}
		seen[dep] = struct{}{}
		out = append(out, dep)
	}
	return out
}

func (d GitServiceDeclaration) Validate() error {
	if !gitCatalogTeam.MatchString(d.DeclaredTeam) || d.DeclaredTeam != strings.TrimSpace(d.DeclaredTeam) {
		return errors.New("invalid declared team")
	}
	if d.hasLegacyDatabase() {
		if !gitCatalogSystem.MatchString(d.Database.System) || !gitCatalogValue.MatchString(d.Database.Value) {
			return errors.New("invalid database external identifier")
		}
	}
	if d.Dependencies != nil && len(d.Dependencies) == 0 {
		return errors.New("dependencies must not be empty when supplied")
	}
	if len(d.Dependencies) > MaxGitServiceCatalogDependencies {
		return errors.New("too many declared dependencies")
	}
	seenDeps := make(map[ResourceExternalIdentifier]struct{}, len(d.Dependencies))
	for _, dep := range d.Dependencies {
		if !gitCatalogSystem.MatchString(dep.System) || !gitCatalogValue.MatchString(dep.Value) {
			return errors.New("invalid dependency external identifier")
		}
		if _, dup := seenDeps[dep]; dup {
			return errors.New("duplicate dependency external identifier")
		}
		seenDeps[dep] = struct{}{}
	}
	effective := d.EffectiveDependencies()
	if len(effective) == 0 || len(effective) > MaxGitServiceCatalogDependencies {
		return errors.New("at least one and at most 16 dependencies are required")
	}
	return nil
}

// A complete manifest can explicitly report no service. An incomplete or
// failed scan never conveys an authoritative omission.
type GitServiceScan struct {
	ScanID   string                 `json:"scanId"`
	Revision string                 `json:"revision,omitempty"`
	Result   CollectorScanResult    `json:"result"`
	Service  *GitServiceDeclaration `json:"service"`
}

type GitServiceCatalog struct {
	Repository            string              `json:"repository"`
	Revision              string              `json:"revision"`
	DeclaredTeam          string              `json:"declaredTeam"`
	DatabaseResourceID    uint64              `json:"databaseResourceId"`
	DependencyResourceIDs []uint64            `json:"dependencyResourceIds,omitempty"`
	LastAttemptAt         time.Time           `json:"lastAttemptAt"`
	LastAttemptResult     CollectorScanResult `json:"lastAttemptResult"`
	LastSuccessAt         time.Time           `json:"lastSuccessAt"`
	MissingSince          *time.Time          `json:"missingSince,omitempty"`
}

func (s GitServiceScan) Validate() error {
	if !gitCatalogScanID.MatchString(s.ScanID) {
		return errors.New("invalid catalog scan ID")
	}
	if (s.Result == CollectorScanResultComplete || s.Revision != "") && !gitCatalogRevision.MatchString(s.Revision) {
		return errors.New("invalid Git commit id")
	}
	switch s.Result {
	case CollectorScanResultComplete:
		if s.Service != nil {
			return s.Service.Validate()
		}
	case CollectorScanResultIncomplete, CollectorScanResultFailed:
		if s.Service != nil {
			return errors.New("an unsuccessful scan must not contain a service declaration")
		}
	default:
		return errors.New("unsupported catalog scan result")
	}
	return nil
}
