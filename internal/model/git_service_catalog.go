package model

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

const (
	GitServiceCatalogPath       = ".controlhub/service-catalog.json"
	GitServiceCatalogScanPath   = "/admin/service-catalog/git-scans"
	GitServiceCatalogRepository = "https://github.com/Fanduzi/ControlHub-Backend"
	GitServiceCatalogIdentity   = "fanduzi/controlhub-backend/staging"
	MaxGitServiceCatalogBytes   = 4096
)

var (
	gitCatalogRevision = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	gitCatalogScanID   = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,128}$`)
	gitCatalogTeam     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9 _.-]{0,79}$`)
	gitCatalogSystem   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	gitCatalogValue    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/-]{0,127}$`)
)

// GitServiceDeclaration records a team's statement of service ownership and
// dependency. The catalog's effective resource owner is managed separately.
type GitServiceDeclaration struct {
	DeclaredTeam string                     `json:"declaredTeam"`
	Database     ResourceExternalIdentifier `json:"database"`
}

func (d GitServiceDeclaration) Validate() error {
	if !gitCatalogTeam.MatchString(d.DeclaredTeam) || d.DeclaredTeam != strings.TrimSpace(d.DeclaredTeam) {
		return errors.New("invalid declared team")
	}
	if !gitCatalogSystem.MatchString(d.Database.System) || !gitCatalogValue.MatchString(d.Database.Value) {
		return errors.New("invalid database external identifier")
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
	Repository         string              `json:"repository"`
	Revision           string              `json:"revision"`
	DeclaredTeam       string              `json:"declaredTeam"`
	DatabaseResourceID uint64              `json:"databaseResourceId"`
	LastAttemptAt      time.Time           `json:"lastAttemptAt"`
	LastAttemptResult  CollectorScanResult `json:"lastAttemptResult"`
	LastSuccessAt      time.Time           `json:"lastSuccessAt"`
	MissingSince       *time.Time          `json:"missingSince,omitempty"`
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
