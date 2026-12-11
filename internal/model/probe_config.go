package model

import (
	"errors"
	"strings"
	"time"
)

// ProbeProtocol identifies the read-only health probing protocol configured for a CI.
type ProbeProtocol string

const (
	ProbeProtocolTCP   ProbeProtocol = "tcp"
	ProbeProtocolHTTP  ProbeProtocol = "http"
	ProbeProtocolHTTPS ProbeProtocol = "https"
	ProbeProtocolDNS   ProbeProtocol = "dns"
	ProbeProtocolTLS   ProbeProtocol = "tls"
)

// Validate verifies the probe protocol is one of the five read-only protocols.
func (p ProbeProtocol) Validate() error {
	switch p {
	case ProbeProtocolTCP, ProbeProtocolHTTP, ProbeProtocolHTTPS, ProbeProtocolDNS, ProbeProtocolTLS:
		return nil
	default:
		return errors.New("protocol must be one of tcp, http, https, dns, tls")
	}
}

// ResourceProbeConfig represents an admin-governed read-only health probe
// configuration attached to a single CMDB resource. The target host is always
// derived from the resource's own CMDB profile, never an arbitrary URL.
type ResourceProbeConfig struct {
	ResourceID     uint64        `json:"resourceId"`
	ResourceType   ResourceType  `json:"resourceType,omitempty"`
	ResourceName   string        `json:"resourceName,omitempty"`
	EnvironmentID  uint64        `json:"environmentId,omitempty"`
	Protocol       ProbeProtocol `json:"protocol"`
	Port           *int          `json:"port,omitempty"`
	Path           *string       `json:"path,omitempty"`
	ExpectedStatus *int          `json:"expectedStatus,omitempty"`
	TLSServerName  *string       `json:"tlsServerName,omitempty"`
	Enabled        bool          `json:"enabled"`
	UpdatedBy      *uint64       `json:"updatedBy,omitempty"`
	CreatedAt      time.Time     `json:"createdAt"`
	UpdatedAt      time.Time     `json:"updatedAt"`
}

// ResourceProbeConfigListResponse wraps probe config discovery results.
type ResourceProbeConfigListResponse struct {
	Items []ResourceProbeConfig `json:"items"`
}

// ResourceProbeConfigUpsertRequest defines PUT /resources/{id}/probe-config input.
type ResourceProbeConfigUpsertRequest struct {
	Protocol       ProbeProtocol `json:"protocol"`
	Port           *int          `json:"port,omitempty"`
	Path           *string       `json:"path,omitempty"`
	ExpectedStatus *int          `json:"expectedStatus,omitempty"`
	TLSServerName  *string       `json:"tlsServerName,omitempty"`
	Enabled        *bool         `json:"enabled,omitempty"`
}

// ValidateProbePath enforces strict read-only HTTP/HTTPS probe path safety:
// must start with '/', never '//', max 255 chars, no '@', backslash, fragment,
// whitespace, or ASCII control characters (including CR/LF).
func ValidateProbePath(path string) error {
	if len(path) == 0 {
		return errors.New("path must not be empty when provided")
	}
	if len(path) > 255 {
		return errors.New("path must be at most 255 characters")
	}
	if path[0] != '/' {
		return errors.New("path must start with '/'")
	}
	if strings.HasPrefix(path, "//") {
		return errors.New("path must not start with '//'")
	}
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c <= 0x20 || c == 0x7f || c == '@' || c == '\\' || c == '#' {
			return errors.New("path must not contain whitespace, control characters, '@', '#', or '\\'")
		}
	}
	return nil
}

// ValidateProbeTLSServerName enforces a strict DNS hostname for TLS SNI overrides.
func ValidateProbeTLSServerName(name string) error {
	if len(name) == 0 {
		return errors.New("tlsServerName must not be empty when provided")
	}
	if len(name) > 255 {
		return errors.New("tlsServerName must be at most 255 characters")
	}
	if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") {
		return errors.New("tlsServerName must be a valid DNS hostname without leading or trailing dots")
	}
	labels := strings.Split(name, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return errors.New("tlsServerName must be a valid DNS hostname")
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("tlsServerName labels must not start or end with '-'")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
			if !isAlphaNum && c != '-' {
				return errors.New("tlsServerName must contain only ASCII hostname characters")
			}
		}
	}
	return nil
}
