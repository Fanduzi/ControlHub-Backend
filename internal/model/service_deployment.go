package model

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const MaxDeploymentSourceURLLength = 512

var deploymentEventID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
var deploymentSourceURL = regexp.MustCompile(`^https://github\.com/[a-zA-Z0-9][a-zA-Z0-9-]{0,38}/[a-zA-Z0-9_.-]{1,100}/commit/[a-f0-9]{40}$`)
var deploymentHostLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// DeploymentReceipt is one completed deployment of an existing service CI.
type DeploymentReceipt struct {
	EventID       string    `json:"eventId"`
	ServiceID     uint64    `json:"serviceId"`
	EnvironmentID uint64    `json:"environmentId"`
	DeployedAt    time.Time `json:"deployedAt"`
	SourceURL     string    `json:"sourceUrl"`
}

const (
	InvestigationVisibilityPersonal = "personal"
	InvestigationVisibilityShared   = "shared"
	InvestigationScopeAll           = "all"
	InvestigationScopePersonal      = "personal"
	InvestigationScopeShared        = "shared"
)

func ValidInvestigationVisibility(value string) bool {
	return value == InvestigationVisibilityPersonal || value == InvestigationVisibilityShared
}

func ValidInvestigationScope(value string) bool {
	return value == InvestigationScopeAll || value == InvestigationScopePersonal || value == InvestigationScopeShared
}

// Validate bounds the conclusion a run may carry. Free text is stored but never
// copied into the audit trail.
func (r SaveInvestigationRequest) Validate() error {
	if r.Deployment == "" || len(r.Deployment) > 128 || strings.TrimSpace(r.Conclusion) == "" || len(strings.TrimSpace(r.Conclusion)) > 2000 {
		return errors.New("a deployment event and a bounded conclusion are required")
	}
	if r.Evidence == nil || r.CaptureToken == "" || r.Evidence.Selected == nil || r.Evidence.Selected.EventID != r.Deployment {
		return errors.New("the reviewed evidence and its capture token are required")
	}
	if r.Visibility != "" && !ValidInvestigationVisibility(r.Visibility) {
		return errors.New("visibility must be personal or shared")
	}
	return nil
}

func (r DeploymentReceipt) Validate(now time.Time) error {
	if !deploymentEventID.MatchString(r.EventID) || r.ServiceID == 0 || r.EnvironmentID == 0 {
		return errors.New("valid deployment, service and environment identities are required")
	}
	if r.DeployedAt.Year() < 1000 || r.DeployedAt.Year() > 9999 || r.DeployedAt.After(now) {
		return errors.New("a completed deployment time is required")
	}
	if err := ValidateDeploymentSourceURL(r.SourceURL); err != nil {
		return err
	}
	return nil
}

// ValidateDeploymentEventID reports whether eventID satisfies the canonical
// service_deployments.event_id identifier contract.
func ValidateDeploymentEventID(eventID string) bool {
	return deploymentEventID.MatchString(eventID)
}

// ValidateDeploymentSourceURL enforces strict HTTPS deployment source URLs
// across GitHub, GitLab, ArgoCD, and generic CI/CD providers (up to 512 ASCII
// characters, no credentials, no query/fragment, no path traversal, and no
// loopback/private/IP-literal hosts).
func ValidateDeploymentSourceURL(raw string) error {
	if raw == "" || len(raw) > MaxDeploymentSourceURLLength {
		return errors.New("a valid HTTPS deployment source link (<= 512 chars) is required")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] >= 0x7f {
			return errors.New("deployment source link must contain printable ASCII without whitespace")
		}
	}
	if err := validateCleanHTTPSPathRaw(raw); err != nil {
		return err
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return errors.New("deployment source link must be a clean https:// URL without credentials, query parameters, or fragments")
	}
	if err := validateCleanHTTPSPathDecoded(u.Path); err != nil {
		return err
	}
	if deploymentSourceURL.MatchString(raw) {
		return nil
	}
	if u.Path == "" || u.Path == "/" {
		return errors.New("deployment source link must include a resource path")
	}
	if err := validatePublicHTTPSHostname(u.Hostname()); err != nil {
		return err
	}
	return nil
}

// ValidateSourceURLPrefix validates an optional admin-configured HTTPS prefix
// enforced on CI/CD webhook sourceUrl values.
func ValidateSourceURLPrefix(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > 255 {
		return "", errors.New("allowedSourceUrlPrefix must not exceed 255 characters")
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] <= 0x20 || trimmed[i] >= 0x7f {
			return "", errors.New("allowedSourceUrlPrefix must contain printable ASCII without whitespace")
		}
	}
	if err := validateCleanHTTPSPathRaw(trimmed); err != nil {
		return "", errors.New("allowedSourceUrlPrefix must not contain path traversal or encoded separators")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", errors.New("allowedSourceUrlPrefix must be a clean https:// URL without credentials, query, or fragment")
	}
	if err := validateCleanHTTPSPathDecoded(u.Path); err != nil {
		return "", errors.New("allowedSourceUrlPrefix must not contain path traversal")
	}
	if err := validatePublicHTTPSHostname(u.Hostname()); err != nil {
		return "", err
	}
	return trimmed, nil
}

// MatchesAllowedSourceURLPrefix checks whether sourceURL strictly resides under
// the configured HTTPS prefix using parsed scheme, exact normalized host:port,
// and path-segment boundaries (blocking host-suffix, port, sibling-org, and
// percent-encoded traversal bypasses) (P0-3).
func MatchesAllowedSourceURLPrefix(sourceURL, prefix string) bool {
	if err := ValidateDeploymentSourceURL(sourceURL); err != nil {
		return false
	}
	cleanPrefix, err := ValidateSourceURLPrefix(prefix)
	if err != nil || cleanPrefix == "" {
		return false
	}
	src, err := url.Parse(sourceURL)
	if err != nil {
		return false
	}
	pfx, err := url.Parse(cleanPrefix)
	if err != nil {
		return false
	}
	if !strings.EqualFold(src.Scheme, "https") || !strings.EqualFold(pfx.Scheme, "https") {
		return false
	}
	if normalizedHTTPSHostPort(src) != normalizedHTTPSHostPort(pfx) {
		return false
	}
	pPath := strings.TrimRight(pfx.Path, "/")
	if pPath == "" {
		return true
	}
	return src.Path == pPath || strings.HasPrefix(src.Path, pPath+"/")
}

func normalizedHTTPSHostPort(u *url.URL) string {
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	port := strings.TrimSpace(u.Port())
	if port == "" || port == "443" {
		return host
	}
	return host + ":" + port
}

func validateCleanHTTPSPathRaw(raw string) error {
	lower := strings.ToLower(raw)
	if strings.Contains(raw, "/./") || strings.Contains(raw, "/../") ||
		strings.HasSuffix(raw, "/.") || strings.HasSuffix(raw, "/..") ||
		strings.Contains(raw, "\\") ||
		strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return errors.New("deployment source link contains disallowed path traversal or encoded separators")
	}
	return nil
}

func validateCleanHTTPSPathDecoded(decodedPath string) error {
	for _, seg := range strings.Split(decodedPath, "/") {
		if seg == "." || seg == ".." {
			return errors.New("deployment source link contains disallowed path traversal")
		}
	}
	return nil
}

func validatePublicHTTPSHostname(host string) error {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" || len(h) > 253 {
		return errors.New("deployment source link requires a valid hostname")
	}
	if _, err := netip.ParseAddr(h); err == nil {
		return errors.New("deployment source link must use a DNS hostname, not an IP literal")
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		h == "metadata.google.internal" || strings.HasSuffix(h, ".metadata.google.internal") ||
		h == "metadata.goog" || strings.HasSuffix(h, ".metadata.goog") ||
		h == "metadata.tencentyun.com" || strings.HasSuffix(h, ".metadata.tencentyun.com") ||
		h == "instance-data" || h == "instance-data.ec2.internal" {
		return errors.New("deployment source link host is forbidden")
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return errors.New("deployment source link host must be a fully qualified domain name")
	}
	for _, lbl := range labels {
		if !deploymentHostLabel.MatchString(lbl) {
			return errors.New("deployment source link contains an invalid hostname")
		}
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

// ServiceInvestigation seeds an investigation from one service deployment.
// The receipts are the service's own completed deployments in the window, so a
// selected receipt is always attributable to this service and environment.
type ServiceInvestigation struct {
	Service             InvestigationService      `json:"service"`
	EnvironmentID       uint64                    `json:"environmentId"`
	WindowStart         time.Time                 `json:"windowStart"`
	WindowEnd           time.Time                 `json:"windowEnd"`
	Deployments         []DeploymentReceipt       `json:"deployments"`
	Selected            *DeploymentReceipt        `json:"selected"`
	Dependencies        []InvestigationDependency `json:"dependencies"`
	TopologyTruncated   bool                      `json:"topologyTruncated"`
	DeploymentTruncated bool                      `json:"deploymentTruncated"`
	Latency             *InvestigationLatency     `json:"latency,omitempty"`
	ErrorRate           *InvestigationErrorRate   `json:"errorRate,omitempty"`
	// CaptureToken binds a save to exactly the evidence this response returned.
	CaptureToken string `json:"captureToken,omitempty"`
}

// InvestigationLatency is the bounded latency evidence captured for a receipt.
type InvestigationLatency struct {
	State       string                      `json:"state"`
	Source      string                      `json:"source"`
	Metric      string                      `json:"metric"`
	Start       time.Time                   `json:"start"`
	End         time.Time                   `json:"end"`
	SampledAt   *time.Time                  `json:"sampledAt,omitempty"`
	StepSeconds int                         `json:"stepSeconds"`
	HasGaps     bool                        `json:"hasGaps"`
	Points      []InvestigationLatencyPoint `json:"points"`
}

type InvestigationLatencyPoint struct {
	At      time.Time `json:"at"`
	Seconds float64   `json:"seconds"`
}

// InvestigationErrorRate is the bounded 5xx error-rate evidence (0..1 ratio)
// captured for a receipt from the operator-configured Prometheus.
type InvestigationErrorRate struct {
	State       string                        `json:"state"`
	Source      string                        `json:"source"`
	Metric      string                        `json:"metric"`
	Start       time.Time                     `json:"start"`
	End         time.Time                     `json:"end"`
	SampledAt   *time.Time                    `json:"sampledAt,omitempty"`
	StepSeconds int                           `json:"stepSeconds"`
	HasGaps     bool                          `json:"hasGaps"`
	Points      []InvestigationErrorRatePoint `json:"points"`
}

type InvestigationErrorRatePoint struct {
	At    time.Time `json:"at"`
	Ratio float64   `json:"ratio"`
}

type InvestigationService struct {
	ServiceID    uint64 `json:"serviceId"`
	Name         string `json:"name"`
	Owner        string `json:"owner,omitempty"`
	DeclaredTeam string `json:"declaredTeam,omitempty"`
}

// InvestigationDependency is one direct depends_on target of the service.
// Freshness describes the recorded evidence, never a causal judgement.
type InvestigationDependency struct {
	ResourceID uint64 `json:"resourceId"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	Freshness  string `json:"freshness"`
}

type DeploymentServiceEvidence struct {
	Owner   string
	Catalog *GitServiceCatalog
}

// SavedInvestigationRun is one immutable capture of an investigation. A rerun
// always writes a new run and keeps the earlier evidence untouched.
type SavedInvestigationRun struct {
	ID            uint64                  `json:"id"`
	ServiceID     uint64                  `json:"serviceId"`
	EnvironmentID uint64                  `json:"environmentId"`
	Visibility    string                  `json:"visibility"`
	OwnedByCaller bool                    `json:"ownedByCaller"`
	AuthorLabel   string                  `json:"authorLabel,omitempty"`
	ParentRunID   *uint64                 `json:"parentRunId"`
	Conclusion    string                  `json:"conclusion"`
	Evidence      ServiceInvestigation    `json:"evidence"`
	Execution     *InvestigationExecution `json:"execution,omitempty"`
	CapturedAt    time.Time               `json:"capturedAt"`
}

// InvestigationExecutionSummary carries non-sensitive metadata for a governed
// execution attached to an investigation run. It never carries SQL, parameter
// values, or result rows.
type InvestigationExecutionSummary struct {
	TargetID   uint64    `json:"targetId"`
	TargetName string    `json:"targetName,omitempty"`
	Engine     string    `json:"engine"`
	Status     string    `json:"status"`
	RowCount   int       `json:"rowCount"`
	RecordedAt time.Time `json:"recordedAt"`
}

// InvestigationExecution is the owned governed execution evidence a run cites.
// For non-owner readers of a shared run, private executionId and lockEvidence
// are omitted and OwnerOnlyRedacted is set to true.
type InvestigationExecution struct {
	ExecutionID       string                         `json:"executionId,omitempty"`
	Summary           *InvestigationExecutionSummary `json:"summary,omitempty"`
	LockEvidence      *PGLockEvidence                `json:"lockEvidence,omitempty"`
	OwnerOnlyRedacted bool                           `json:"ownerOnlyRedacted,omitempty"`
}

type SaveInvestigationRequest struct {
	Deployment   string                `json:"deployment"`
	Conclusion   string                `json:"conclusion"`
	Visibility   string                `json:"visibility,omitempty"`
	ExecutionID  string                `json:"executionId,omitempty"`
	Evidence     *ServiceInvestigation `json:"evidence"`
	CaptureToken string                `json:"captureToken"`
}

type RerunInvestigationRequest struct {
	Conclusion string `json:"conclusion,omitempty"`
	Visibility string `json:"visibility,omitempty"`
}

type SavedInvestigationRunPage struct {
	Items []SavedInvestigationRun `json:"items"`
}
