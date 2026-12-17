package model

import (
	"fmt"
	"strings"
)

// Tightening-only disclosure discovery status values.
const (
	DisclosureDiscoveryStateExposedRaw          = "exposed_raw"
	DisclosureDiscoveryStateUnconfiguredBlocked = "unconfigured_blocked"
	DisclosureDiscoveryStateAlreadyMasked       = "already_masked"
)

// Disclosure actions permitted via apply-suggestions.
// Administrators may tighten exposed_raw rows (to masked_no_copy or delete back
// to fail-closed blocked) and also create explicit masked_no_copy policies for
// unconfigured_blocked sensitive columns in bulk.
const (
	DisclosureTightenToMasked   = "tighten_to_masked"
	DisclosureActionMask        = "mask"
	DisclosureTightenDeleteRow  = "delete_policy"
	DisclosureRecommendKeepBlk  = "keep_blocked"
	DisclosureRecommendKeepMask = "keep_masked"
)

// IsDisclosureMaskAction reports whether action requests applying masked_no_copy
// (tightening exposed_raw or creating a masked policy for unconfigured_blocked).
func IsDisclosureMaskAction(action string) bool {
	return action == DisclosureTightenToMasked || action == DisclosureActionMask
}

const MaxDisclosureDiscoveryApplyItems = 200

// DisclosureDiscoveryRequest scans read-only catalog metadata of one target
// database/schema and joins live query_result_disclosure_policies.
type DisclosureDiscoveryRequest struct {
	TargetResourceID uint64 `json:"targetResourceId"`
	DatabaseName     string `json:"databaseName"`
	SchemaName       string `json:"schemaName,omitempty"`
}

// Validate checks required identifier fields before resolver checks.
func (r DisclosureDiscoveryRequest) Validate() error {
	if r.TargetResourceID == 0 {
		return fmt.Errorf("targetResourceId must be positive")
	}
	if strings.TrimSpace(r.DatabaseName) == "" {
		return fmt.Errorf("databaseName is required")
	}
	if err := ValidateIdentifierShape("databaseName", r.DatabaseName, true); err != nil {
		return err
	}
	if r.SchemaName != "" {
		if err := ValidateIdentifierShape("schemaName", r.SchemaName, false); err != nil {
			return err
		}
	}
	return nil
}

// DisclosureDiscoveryItem describes one classified column and its current
// disclosure posture.
type DisclosureDiscoveryItem struct {
	ObjectName        string               `json:"objectName"`
	ColumnName        string               `json:"columnName"`
	DataType          string               `json:"dataType"`
	RuleID            string               `json:"ruleId"`
	Category          string               `json:"category"`
	Confidence        string               `json:"confidence"`
	Reason            string               `json:"reason"`
	MatchSource       string               `json:"matchSource,omitempty"`
	BusinessNote      string               `json:"businessNote,omitempty"`
	Tags              []string             `json:"tags,omitempty"`
	PolicyState       string               `json:"policyState"`
	CurrentPolicyID   *uint64              `json:"currentPolicyId,omitempty"`
	CurrentMode       ResultDisclosureMode `json:"currentMode"`
	Actionable        bool                 `json:"actionable"`
	AllowedActions    []string             `json:"allowedActions"`
	RecommendedAction string               `json:"recommendedAction"`
}

// DisclosureDiscoverySummary holds risk counts over discovered columns.
type DisclosureDiscoverySummary struct {
	ScannedTables        int `json:"scannedTables"`
	ScannedColumns       int `json:"scannedColumns"`
	SensitiveColumns     int `json:"sensitiveColumns"`
	ExposedRawCount      int `json:"exposedRawCount"`
	UnconfiguredBlocked  int `json:"unconfiguredBlockedCount"`
	AlreadyMaskedCount   int `json:"alreadyMaskedCount"`
	ActionableExposedRaw int `json:"actionableExposedRawCount"`
	BusinessNoteMatched  int `json:"businessNoteMatchedCount,omitempty"`
}

// DisclosureDiscoveryResponse returns the sorted, tightening-only scan results.
type DisclosureDiscoveryResponse struct {
	RuleVersion      string                     `json:"ruleVersion"`
	TargetResourceID uint64                     `json:"targetResourceId"`
	Engine           string                     `json:"engine"`
	DatabaseName     string                     `json:"databaseName"`
	SchemaName       string                     `json:"schemaName,omitempty"`
	Truncated        bool                       `json:"truncated"`
	ScanSHA256       string                     `json:"scanSha256"`
	Summary          DisclosureDiscoverySummary `json:"summary"`
	Items            []DisclosureDiscoveryItem  `json:"items"`
}

// DisclosureDiscoveryApplyItem selects one exposed_raw policy to tighten/delete
// or one unconfigured_blocked sensitive column to explicitly mask (policyId=0).
type DisclosureDiscoveryApplyItem struct {
	PolicyID   uint64 `json:"policyId,omitempty"`
	ObjectName string `json:"objectName"`
	ColumnName string `json:"columnName"`
	Action     string `json:"action"` // tighten_to_masked | mask | delete_policy
}

// Validate validates one discovery apply selection item.
func (i DisclosureDiscoveryApplyItem) Validate() error {
	if err := ValidateIdentifierShape("objectName", i.ObjectName, true); err != nil {
		return err
	}
	if err := ValidateIdentifierShape("columnName", i.ColumnName, true); err != nil {
		return err
	}
	switch i.Action {
	case DisclosureTightenToMasked, DisclosureActionMask:
		return nil
	case DisclosureTightenDeleteRow:
		if i.PolicyID == 0 {
			return fmt.Errorf("policyId must be positive for %s", DisclosureTightenDeleteRow)
		}
		return nil
	default:
		return fmt.Errorf("action must be %q, %q, or %q", DisclosureTightenToMasked, DisclosureActionMask, DisclosureTightenDeleteRow)
	}
}

// DisclosureDiscoveryApplyRequest applies administrator-selected tightening
// transitions atomically under expectedScanSha256 + row-level verification.
type DisclosureDiscoveryApplyRequest struct {
	TargetResourceID   uint64                         `json:"targetResourceId"`
	DatabaseName       string                         `json:"databaseName"`
	SchemaName         string                         `json:"schemaName,omitempty"`
	ExpectedScanSHA256 string                         `json:"expectedScanSha256"`
	Items              []DisclosureDiscoveryApplyItem `json:"items"`
}

// Validate enforces bounded non-empty unique tightening selections.
func (r DisclosureDiscoveryApplyRequest) Validate() error {
	base := DisclosureDiscoveryRequest{
		TargetResourceID: r.TargetResourceID,
		DatabaseName:     r.DatabaseName,
		SchemaName:       r.SchemaName,
	}
	if err := base.Validate(); err != nil {
		return err
	}
	if len(strings.TrimSpace(r.ExpectedScanSHA256)) != 64 || !IsLowerHex(strings.TrimSpace(r.ExpectedScanSHA256)) {
		return fmt.Errorf("expectedScanSha256 must be a 64-character lowercase hex SHA-256 digest")
	}
	if len(r.Items) == 0 || len(r.Items) > MaxDisclosureDiscoveryApplyItems {
		return fmt.Errorf("items must contain between 1 and %d entries", MaxDisclosureDiscoveryApplyItems)
	}
	seenIDs := make(map[uint64]struct{}, len(r.Items))
	seenCols := make(map[string]struct{}, len(r.Items))
	for _, it := range r.Items {
		if err := it.Validate(); err != nil {
			return err
		}
		if it.PolicyID > 0 {
			if _, dup := seenIDs[it.PolicyID]; dup {
				return fmt.Errorf("duplicate policyId %d in items", it.PolicyID)
			}
			seenIDs[it.PolicyID] = struct{}{}
		}
		colKey := it.ObjectName + "\x00" + it.ColumnName
		if _, dup := seenCols[colKey]; dup {
			return fmt.Errorf("duplicate column %s.%s in items", it.ObjectName, it.ColumnName)
		}
		seenCols[colKey] = struct{}{}
	}
	return nil
}

// DisclosureDiscoveryApplyResponse reports exact counts committed.
type DisclosureDiscoveryApplyResponse struct {
	UpdatedToMaskedCount int `json:"updatedToMaskedCount"`
	CreatedMaskedCount   int `json:"createdMaskedCount,omitempty"`
	DeletedPolicyCount   int `json:"deletedPolicyCount"`
	TotalTightenedCount  int `json:"totalTightenedCount"`
}
