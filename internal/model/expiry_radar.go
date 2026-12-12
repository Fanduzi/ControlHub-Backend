package model

import (
	"errors"
	"math"
	"strings"
	"time"
)

// Closed expiry radar item kinds (ADR-6).
const (
	ExpiryItemKindTLSCert           = "tls_cert"
	ExpiryItemKindMachineCredential = "machine_credential"
	ExpiryItemKindQueryAccessGrant  = "query_access_grant"
)

// Closed expiry radar urgency buckets (ADR-6).
const (
	ExpiryBucketExpired    = "expired"
	ExpiryBucket1d         = "1d"
	ExpiryBucket7d         = "7d"
	ExpiryBucket14d        = "14d"
	ExpiryBucket30d        = "30d"
	ExpiryBucketExpiring1h = "expiring_1h"
	ExpiryBucketHealthy    = "healthy"
)

// Expiry radar bounds.
const (
	DefaultExpiryHorizonDays       = 30
	MaxExpiryHorizonDays           = 90
	DefaultExpiryRadarListPageSize = 20
	MaxExpiryRadarListPageSize     = 100
)

// ValidateExpiryItemKind validates an optional/required expiry itemKind filter.
func ValidateExpiryItemKind(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case ExpiryItemKindTLSCert,
		ExpiryItemKindMachineCredential,
		ExpiryItemKindQueryAccessGrant:
		return v, nil
	default:
		return "", errors.New("itemKind must be one of tls_cert, machine_credential, query_access_grant")
	}
}

// ValidateExpiryBucket validates an expiry radar urgency bucket filter.
func ValidateExpiryBucket(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case ExpiryBucketExpired,
		ExpiryBucket1d,
		ExpiryBucket7d,
		ExpiryBucket14d,
		ExpiryBucket30d,
		ExpiryBucketExpiring1h,
		ExpiryBucketHealthy:
		return v, nil
	default:
		return "", errors.New("bucket must be one of expired, 1d, 7d, 14d, 30d, expiring_1h, healthy")
	}
}

// ClassifyExpiryBucket assigns each expiring item to its SINGLE most urgent
// bucket and determines whether an outbox event should be emitted (ADR-6).
//
// Per-kind threshold matrix:
//   - tls_cert & machine_credential: <=0 expired (critical), <=24h 1d (critical),
//     <=7d 7d (critical), <=14d 14d (warning), <=30d 30d (warning), >30d healthy.
//   - query_access_grant (max lifetime 24h): <=0 expired (no webhook spam),
//     <=1h & approvedDurationMinutes >= 240 -> expiring_1h (warning), else healthy.
func ClassifyExpiryBucket(itemKind string, expiresAt, now time.Time, approvedDurationMinutes int) (bucket string, eventType string, shouldAlert bool) {
	remaining := expiresAt.UTC().Sub(now.UTC())
	switch itemKind {
	case ExpiryItemKindQueryAccessGrant:
		if remaining <= 0 {
			return ExpiryBucketExpired, "", false
		}
		if remaining <= time.Hour && approvedDurationMinutes >= 240 {
			return ExpiryBucketExpiring1h, WebhookEventExpiryWarning, true
		}
		return ExpiryBucketHealthy, "", false

	default:
		switch {
		case remaining <= 0:
			return ExpiryBucketExpired, WebhookEventExpiryCritical, true
		case remaining <= 24*time.Hour:
			return ExpiryBucket1d, WebhookEventExpiryCritical, true
		case remaining <= 7*24*time.Hour:
			return ExpiryBucket7d, WebhookEventExpiryCritical, true
		case remaining <= 14*24*time.Hour:
			return ExpiryBucket14d, WebhookEventExpiryWarning, true
		case remaining <= 30*24*time.Hour:
			return ExpiryBucket30d, WebhookEventExpiryWarning, true
		default:
			return ExpiryBucketHealthy, "", false
		}
	}
}

// ExpiryBucketRank returns a deterministic urgency sort key (lower = more urgent).
func ExpiryBucketRank(bucket string) int {
	switch bucket {
	case ExpiryBucketExpired:
		return 0
	case ExpiryBucketExpiring1h:
		return 1
	case ExpiryBucket1d:
		return 2
	case ExpiryBucket7d:
		return 3
	case ExpiryBucket14d:
		return 4
	case ExpiryBucket30d:
		return 5
	default:
		return 6
	}
}

// ExpiryDaysRemaining returns floor((expiresAt - now) / 24h) computed dynamically.
func ExpiryDaysRemaining(expiresAt, now time.Time) int {
	return int(math.Floor(expiresAt.UTC().Sub(now.UTC()).Hours() / 24.0))
}

// ExpiryHoursRemaining returns floor((expiresAt - now) / 1h) computed dynamically.
func ExpiryHoursRemaining(expiresAt, now time.Time) int {
	return int(math.Floor(expiresAt.UTC().Sub(now.UTC()).Hours()))
}

// ResourceTLSCertificate is the persisted latest TLS certificate metadata
// snapshot for one CMDB resource (never contains private keys or raw PEMs).
type ResourceTLSCertificate struct {
	ResourceID        uint64     `json:"resourceId"`
	TargetHost        string     `json:"targetHost"`
	Port              int        `json:"port"`
	ServerName        string     `json:"serverName"`
	SubjectCN         string     `json:"subjectCn"`
	IssuerCN          string     `json:"issuerCn"`
	SerialHex         string     `json:"serialHex"`
	FingerprintSHA256 string     `json:"fingerprintSha256"`
	TLSVersion        string     `json:"tlsVersion"`
	NotBefore         *time.Time `json:"notBefore"`
	NotAfter          *time.Time `json:"notAfter"`
	ChainVerified     bool       `json:"chainVerified"`
	ScanStatus        string     `json:"scanStatus"`
	LastError         *string    `json:"lastError"`
	ScannedAt         time.Time  `json:"scannedAt"`
	UpdatedAt         time.Time  `json:"updatedAt"`
}

// ExpiryRadarTLSMetadata exposes public non-secret TLS certificate fields.
type ExpiryRadarTLSMetadata struct {
	TargetHost        string     `json:"targetHost"`
	Port              int        `json:"port"`
	ServerName        string     `json:"serverName"`
	SubjectCN         string     `json:"subjectCn"`
	IssuerCN          string     `json:"issuerCn"`
	SerialHex         string     `json:"serialHex"`
	FingerprintSHA256 string     `json:"fingerprintSha256"`
	TLSVersion        string     `json:"tlsVersion"`
	NotBefore         *time.Time `json:"notBefore"`
	ChainVerified     bool       `json:"chainVerified"`
	ScanStatus        string     `json:"scanStatus"`
	LastError         *string    `json:"lastError"`
	ScannedAt         time.Time  `json:"scannedAt"`
}

// ExpiryRadarCredentialMetadata exposes non-secret machine credential metadata.
// NEVER includes lookup_id, secret_hash, plaintext tokens, or owner emails.
type ExpiryRadarCredentialMetadata struct {
	PrincipalID   uint64     `json:"principalId"`
	PrincipalName string     `json:"principalName"`
	PrincipalKind string     `json:"principalKind"` // "personal" or "service"
	Scopes        []string   `json:"scopes"`
	LastUsedAt    *time.Time `json:"lastUsedAt"`
}

// ExpiryRadarQueryGrantMetadata exposes non-secret JIT query grant metadata.
// NEVER exposes requester email addresses.
type ExpiryRadarQueryGrantMetadata struct {
	GrantKind               string `json:"grantKind"`
	DatabaseName            string `json:"databaseName"`
	ApprovedDurationMinutes int    `json:"approvedDurationMinutes"`
}

// ExpiryRadarItem is one unified, scope-filtered expiring asset on GET /ops/expiry-radar.
type ExpiryRadarItem struct {
	ItemKind        string                         `json:"itemKind"`
	ItemID          uint64                         `json:"itemId"`
	DisplayName     string                         `json:"displayName"`
	ResourceID      *uint64                        `json:"resourceId"`
	ResourceType    *ResourceType                  `json:"resourceType"`
	EnvironmentID   *uint64                        `json:"environmentId"`
	EnvironmentSlug *string                        `json:"environmentSlug"`
	EnvironmentTier *string                        `json:"environmentTier"`
	OwnerName       *string                        `json:"ownerName"`
	Bucket          string                         `json:"bucket"`
	ExpiresAt       time.Time                      `json:"expiresAt"`
	DaysRemaining   int                            `json:"daysRemaining"`
	HoursRemaining  int                            `json:"hoursRemaining"`
	TLS             *ExpiryRadarTLSMetadata        `json:"tls,omitempty"`
	Credential      *ExpiryRadarCredentialMetadata `json:"credential,omitempty"`
	QueryGrant      *ExpiryRadarQueryGrantMetadata `json:"queryGrant,omitempty"`
}

// ExpiryRadarSummary provides scope-honest aggregate counts across visible items.
type ExpiryRadarSummary struct {
	Total              int `json:"total"`
	Expired            int `json:"expired"`
	Critical           int `json:"critical"`
	Warning            int `json:"warning"`
	Healthy            int `json:"healthy"`
	TLSCerts           int `json:"tlsCerts"`
	MachineCredentials int `json:"machineCredentials"`
	QueryAccessGrants  int `json:"queryAccessGrants"`
}

// ExpiryRadarListQuery filters GET /ops/expiry-radar.
type ExpiryRadarListQuery struct {
	ItemKind      string
	Bucket        string
	EnvironmentID *uint64
	HorizonDays   int
	Page          int
	PageSize      int
}

// ExpiryRadarListResponse wraps summary counts and paginated expiring items.
type ExpiryRadarListResponse struct {
	Summary  ExpiryRadarSummary `json:"summary"`
	Items    []ExpiryRadarItem  `json:"items"`
	PageInfo PageInfo           `json:"pageInfo"`
}
