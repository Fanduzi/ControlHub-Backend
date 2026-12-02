package model

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

var deploymentEventID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
var deploymentSourceURL = regexp.MustCompile(`^https://github\.com/[a-zA-Z0-9][a-zA-Z0-9-]{0,38}/[a-zA-Z0-9_.-]{1,100}/commit/[a-f0-9]{40}$`)

// DeploymentReceipt is one completed deployment of an existing service CI.
type DeploymentReceipt struct {
	EventID       string    `json:"eventId"`
	ServiceID     uint64    `json:"serviceId"`
	EnvironmentID uint64    `json:"environmentId"`
	DeployedAt    time.Time `json:"deployedAt"`
	SourceURL     string    `json:"sourceUrl"`
}

func (r DeploymentReceipt) Validate(now time.Time) error {
	if !deploymentEventID.MatchString(r.EventID) || r.ServiceID == 0 || r.EnvironmentID == 0 {
		return errors.New("valid deployment, service and environment identities are required")
	}
	if r.DeployedAt.Year() < 1000 || r.DeployedAt.Year() > 9999 || r.DeployedAt.After(now) {
		return errors.New("a completed deployment time is required")
	}
	if !deploymentSourceURL.MatchString(r.SourceURL) || strings.Contains(r.SourceURL, "/./") || strings.Contains(r.SourceURL, "/../") {
		return errors.New("a GitHub commit source link is required")
	}
	return nil
}

type DeploymentDependency struct {
	ServiceID    uint64              `json:"serviceId"`
	Name         string              `json:"name"`
	Owner        string              `json:"owner,omitempty"`
	DeclaredTeam string              `json:"declaredTeam,omitempty"`
	Freshness    string              `json:"freshness"`
	Deployments  []DeploymentReceipt `json:"deployments"`
}

type DeploymentInvestigation struct {
	SymptomAt           time.Time              `json:"symptomAt"`
	WindowStart         time.Time              `json:"windowStart"`
	EnvironmentID       uint64                 `json:"environmentId"`
	TopologyTruncated   bool                   `json:"topologyTruncated"`
	DeploymentTruncated bool                   `json:"deploymentTruncated"`
	Services            []DeploymentDependency `json:"services"`
}

type DeploymentServiceEvidence struct {
	Owner   string
	Catalog *GitServiceCatalog
}
