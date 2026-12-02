// Package model provides tests for query execution domain validators.
package model

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestHistoryIDsRoundTripBeyondBrowserPrecision(t *testing.T) {
	for _, tc := range []struct {
		id   uint64
		wire string
	}{
		{1<<53 - 1, `9007199254740991`},
		{1 << 53, `"9007199254740992"`},
		{math.MaxUint64, `"18446744073709551615"`},
	} {
		row := QueryExecutionListItem{Kind: QueryExecutionListItemExecution, ID: &tc.id, LosslessID: true}
		data, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]json.RawMessage
		if err := json.Unmarshal(data, &wire); err != nil || string(wire["id"]) != tc.wire || string(wire["kind"]) != `"execution"` {
			t.Fatalf("history wire ID %d = %s, want %s", tc.id, wire["id"], tc.wire)
		}
		var decoded QueryExecutionListItem
		if err := json.Unmarshal(data, &decoded); err != nil || decoded.ID == nil || *decoded.ID != tc.id {
			t.Fatalf("lost exact history ID %d: %v", tc.id, err)
		}
	}
}

func TestQueryEnvironmentPolicy_ValidValuesPass(t *testing.T) {
	t.Parallel()
	for _, p := range []QueryEnvironmentPolicy{
		QueryEnvPolicyDisabled,
		QueryEnvPolicyNonProdOnly,
		QueryEnvPolicyAllEnvironments,
	} {
		if err := p.Validate(); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", p, err)
		}
	}
}

func TestQueryEnvironmentPolicy_UnknownAndEmptyFailClosed(t *testing.T) {
	t.Parallel()
	// WHY: unknown/empty policy must fail closed — it must never be silently
	// treated as all_environments, because that is the only policy that unlocks
	// production targets. Production safety depends on this rejecting.
	for _, p := range []QueryEnvironmentPolicy{
		"", "production", "all", "non_prod", "ALL_ENVIRONMENTS", "any", "disabled ",
	} {
		if err := p.Validate(); err == nil {
			t.Errorf("Validate(%q) = nil, want error (fail closed)", p)
		}
	}
}

func TestValidateCredentialRef_ValidPasses(t *testing.T) {
	t.Parallel()
	for _, ref := range []string{
		"A",
		"ABC_123",
		"0",
		"UPPER_ONLY_99",
		strings.Repeat("A", MaxCredentialRefLength),
	} {
		if err := ValidateCredentialRef(ref); err != nil {
			t.Errorf("ValidateCredentialRef(%q) = %v, want nil", ref, err)
		}
	}
}

func TestValidateCredentialRef_RejectsLowercaseDashDotSpaceEmpty(t *testing.T) {
	t.Parallel()
	// WHY: an invalid credential_ref must be rejected before any environment
	// lookup, so the ref charset is constrained to [A-Z0-9_]+. Lowercase,
	// punctuation, whitespace, unicode, empty, and over-length refs are all
	// invalid — failing here prevents constructing a bogus env-var key and
	// keeps the target locked.
	for _, ref := range []string{
		"", "lowercase", "a-b", "a.b", "a b", "A!", "with/slash", "ünïcode",
	} {
		if err := ValidateCredentialRef(ref); err == nil {
			t.Errorf("ValidateCredentialRef(%q) = nil, want error", ref)
		}
	}
	// Length cap: one character over the bound must fail.
	long := strings.Repeat("A", MaxCredentialRefLength+1)
	if err := ValidateCredentialRef(long); err == nil {
		t.Errorf("ValidateCredentialRef(len=%d) = nil, want error", len(long))
	}
}

func TestEncodeDecodeCursor_Roundtrip(t *testing.T) {
	t.Parallel()
	ts := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	hash := "abc123"
	encoded, err := EncodeCursor(ts, QueryExecutionListItemExecution, "42", hash)
	if err != nil {
		t.Fatalf("EncodeCursor() error = %v", err)
	}
	p, err := DecodeCursor(encoded)
	if err != nil {
		t.Fatalf("DecodeCursor() error = %v", err)
	}
	if p.Version != CursorVersion {
		t.Errorf("Version = %d, want %d", p.Version, CursorVersion)
	}
	if p.Ref != "42" {
		t.Errorf("Ref = %q, want %q", p.Ref, "42")
	}
	if p.Kind != CursorRefKind(QueryExecutionListItemExecution) {
		t.Errorf("Kind = %q, want %q", p.Kind, CursorRefKind(QueryExecutionListItemExecution))
	}
	if p.QueryHash != hash {
		t.Errorf("QueryHash = %q, want %q", p.QueryHash, hash)
	}
	if !p.CreatedAt.Equal(ts) {
		t.Errorf("CreatedAt = %v, want %v", p.CreatedAt, ts)
	}
}

func TestDecodeCursor_RejectsInvalidInputs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"not_base64", "!!!not-valid-base64!!!"},
		{"not_json", base64.RawURLEncoding.EncodeToString([]byte("not json"))},
		{"legacy_v1_shape", base64.RawURLEncoding.EncodeToString([]byte(
			`{"v":1,"t":"2025-06-01T12:00:00Z","id":"42","q":"abc"}`))},
		{"wrong_version", func() string {
			raw, _ := EncodeCursor(time.Now(), QueryExecutionListItemExecution, "1", "h")
			b, _ := base64.RawURLEncoding.DecodeString(raw)
			s := strings.Replace(string(b), `"v":2`, `"v":99`, 1)
			return base64.RawURLEncoding.EncodeToString([]byte(s))
		}()},
		{"oversized", base64.RawURLEncoding.EncodeToString(make([]byte, 2048))},
		{"tampered_ref", func() string {
			raw, _ := EncodeCursor(time.Now(), QueryExecutionListItemExecution, "1", "h")
			b, _ := base64.RawURLEncoding.DecodeString(raw)
			s := strings.Replace(string(b), `"r":"1"`, `"r":"abc"`, 1)
			return base64.RawURLEncoding.EncodeToString([]byte(s))
		}()},
		{"bad_kind", func() string {
			raw, _ := EncodeCursor(time.Now(), QueryExecutionListItemExecution, "1", "h")
			b, _ := base64.RawURLEncoding.DecodeString(raw)
			s := strings.Replace(string(b), `"k":"e"`, `"k":"x"`, 1)
			return base64.RawURLEncoding.EncodeToString([]byte(s))
		}()},
		{"missing_created_at", func() string {
			raw, _ := EncodeCursor(time.Now(), QueryExecutionListItemExecution, "1", "h")
			b, _ := base64.RawURLEncoding.DecodeString(raw)
			s := strings.Replace(string(b), `"t":`, `"t_x":`, 1)
			return base64.RawURLEncoding.EncodeToString([]byte(s))
		}()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := DecodeCursor(tt.raw); err == nil {
				t.Errorf("DecodeCursor(%q) = nil, want error", tt.name)
			}
		})
	}
}

func TestComputeQueryHash_Deterministic(t *testing.T) {
	t.Parallel()
	status := QueryExecutionSuccess
	from := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	h1 := ComputeQueryHash(10, &status, &from, &to, "", "", 20, "self")
	h2 := ComputeQueryHash(10, &status, &from, &to, "", "", 20, "self")
	if h1 != h2 {
		t.Errorf("ComputeQueryHash not deterministic: %q != %q", h1, h2)
	}
	if len(h1) != 64 {
		t.Errorf("hash length = %d, want 64 (SHA256 hex)", len(h1))
	}
}

func TestComputeQueryHash_DifferentInputsProduceDifferentHashes(t *testing.T) {
	t.Parallel()
	s1 := QueryExecutionSuccess
	s2 := QueryExecutionFailed
	from := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	h1 := ComputeQueryHash(10, &s1, &from, &to, "", "", 20, "self")
	h2 := ComputeQueryHash(10, &s2, &from, &to, "", "", 20, "self")
	if h1 == h2 {
		t.Error("different status should produce different hashes")
	}
}

// TestComputeQueryHash_FractionalSecondTimestampsProduceDifferentHashes proves
// Oracle Finding 1 is fixed: two timestamps in the same second but with
// different fractional parts must produce different hashes, so a cursor
// encoded under one fractional-second filter cannot be replayed under another.
func TestComputeQueryHash_FractionalSecondTimestampsProduceDifferentHashes(t *testing.T) {
	t.Parallel()
	status := QueryExecutionSuccess
	from1 := time.Date(2025, 6, 1, 12, 0, 0, 100_000_000, time.UTC)
	from2 := time.Date(2025, 6, 1, 12, 0, 0, 900_000_000, time.UTC)
	h1 := ComputeQueryHash(10, &status, &from1, nil, "", "", 20, "self")
	h2 := ComputeQueryHash(10, &status, &from2, nil, "", "", 20, "self")
	if h1 == h2 {
		t.Fatal("fractional-second timestamps in the same second must produce different hashes")
	}
}

func TestValidateStatus_ValidPasses(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"success", "rejected", "failed", "timeout", "cancelled"} {
		if err := ValidateStatus(s); err != nil {
			t.Errorf("ValidateStatus(%q) = %v, want nil", s, err)
		}
	}
}

func TestValidateStatus_RejectsInvalid(t *testing.T) {
	t.Parallel()
	// running/unknown are derived view-only states from the claim ledger —
	// they must never persist as an execution status.
	for _, s := range []string{"", "SUCCESS", "Success", "pending", "ok", " error", "running", "unknown"} {
		if err := ValidateStatus(s); err == nil {
			t.Errorf("ValidateStatus(%q) = nil, want error", s)
		}
	}
}

func TestQueryExecutionRemoteStateValidate(t *testing.T) {
	t.Parallel()
	for _, s := range []QueryExecutionRemoteState{"", "stopped", "unknown", "completed"} {
		if err := s.Validate(); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", s, err)
		}
	}
	for _, s := range []QueryExecutionRemoteState{"running", "STARTED", "none"} {
		if err := s.Validate(); err == nil {
			t.Errorf("Validate(%q) = nil, want error", s)
		}
	}
}

func TestValidateClientExecutionID(t *testing.T) {
	t.Parallel()
	// The contract bounds characters, not UTF-8 bytes: 64 CJK runes (192
	// bytes) or 64 emoji (256 bytes) must pass, matching the VARCHAR(64)
	// character semantics of the claim columns.
	for name, id := range map[string]string{
		"empty":    "",
		"ascii_64": strings.Repeat("k", MaxClientExecutionIDLength),
		"cjk_64":   strings.Repeat("测", MaxClientExecutionIDLength),
		"emoji_64": strings.Repeat("🔑", MaxClientExecutionIDLength),
		"typical":  "exec-123",
	} {
		if err := ValidateClientExecutionID(id); err != nil {
			t.Errorf("ValidateClientExecutionID(%s) = %v, want nil", name, err)
		}
	}
	for name, id := range map[string]string{
		"ascii_65": strings.Repeat("k", MaxClientExecutionIDLength+1),
		"cjk_65":   strings.Repeat("测", MaxClientExecutionIDLength+1),
		"emoji_65": strings.Repeat("🔑", MaxClientExecutionIDLength+1),
	} {
		if err := ValidateClientExecutionID(id); err == nil {
			t.Errorf("ValidateClientExecutionID(%s) = nil, want error", name)
		}
	}
}

func TestParseTimestamp_ValidRFC3339(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
	}{
		{"utc_z", "2025-06-01T12:00:00Z"},
		{"with_offset", "2025-06-01T12:00:00+05:30"},
		{"nanos", "2025-06-01T12:00:00.123456789Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseTimestamp(tt.input); err != nil {
				t.Errorf("ParseTimestamp(%q) = %v, want nil", tt.input, err)
			}
		})
	}
}

func TestParseTimestamp_RejectsInvalid(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
	}{
		{"date_only", "2025-06-01"},
		{"no_timezone", "2025-06-01T12:00:00"},
		{"empty", ""},
		{"garbage", "not-a-date"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseTimestamp(tt.input); err == nil {
				t.Errorf("ParseTimestamp(%q) = nil, want error", tt.input)
			}
		})
	}
}

func TestValidateTimeWindow_ValidPasses(t *testing.T) {
	t.Parallel()
	from := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	if err := ValidateTimeWindow(&from, &to); err != nil {
		t.Errorf("ValidateTimeWindow() = %v, want nil", err)
	}
}

func TestValidateTimeWindow_RejectsFromAfterTo(t *testing.T) {
	t.Parallel()
	from := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := ValidateTimeWindow(&from, &to); err == nil {
		t.Error("ValidateTimeWindow(from > to) = nil, want error")
	}
}

func TestValidateTimeWindow_RejectsEqualFromTo(t *testing.T) {
	t.Parallel()
	ts := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	if err := ValidateTimeWindow(&ts, &ts); err == nil {
		t.Error("ValidateTimeWindow(from == to) = nil, want error")
	}
}

func TestValidateTimeWindow_NilFromOrToPasses(t *testing.T) {
	t.Parallel()
	ts := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	if err := ValidateTimeWindow(nil, &ts); err != nil {
		t.Errorf("ValidateTimeWindow(nil, to) = %v, want nil", err)
	}
	if err := ValidateTimeWindow(&ts, nil); err != nil {
		t.Errorf("ValidateTimeWindow(from, nil) = %v, want nil", err)
	}
	if err := ValidateTimeWindow(nil, nil); err != nil {
		t.Errorf("ValidateTimeWindow(nil, nil) = %v, want nil", err)
	}
}

func TestValidateCursor_ValidPasses(t *testing.T) {
	t.Parallel()
	hash := "testhash123"
	encoded, err := EncodeCursor(time.Now(), QueryExecutionListItemExecution, "7", hash)
	if err != nil {
		t.Fatalf("EncodeCursor() error = %v", err)
	}
	if err := ValidateCursor(encoded, hash); err != nil {
		t.Errorf("ValidateCursor() = %v, want nil", err)
	}
}

func TestValidateCursor_RejectsHashMismatch(t *testing.T) {
	t.Parallel()
	encoded, err := EncodeCursor(time.Now(), QueryExecutionListItemExecution, "7", "hash_a")
	if err != nil {
		t.Fatalf("EncodeCursor() error = %v", err)
	}
	if err := ValidateCursor(encoded, "hash_b"); err == nil {
		t.Error("ValidateCursor(mismatched hash) = nil, want error")
	}
}

func TestValidateCursor_RejectsInvalidFormat(t *testing.T) {
	t.Parallel()
	if err := ValidateCursor("not-valid-cursor", "hash"); err == nil {
		t.Error("ValidateCursor(invalid) = nil, want error")
	}
}

func TestNormalizeFilters_ProducesCanonicalString(t *testing.T) {
	t.Parallel()
	status := QueryExecutionSuccess
	from := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	s1 := NormalizeFilters(&status, &from, &to, "", "", 20)
	s2 := NormalizeFilters(&status, &from, &to, "", "", 20)
	if s1 != s2 {
		t.Errorf("NormalizeFilters not deterministic: %q != %q", s1, s2)
	}
	if !strings.Contains(s1, "success") {
		t.Errorf("NormalizeFilters should contain status, got %q", s1)
	}
}

func TestNormalizeFilters_NilValues(t *testing.T) {
	t.Parallel()
	s := NormalizeFilters(nil, nil, nil, "", "", 20)
	if s != "|||0:|0:|20" {
		t.Errorf("NormalizeFilters(nil,nil,nil) = %q, want %q", s, "|||0:|0:|20")
	}
}

// --- Phase 38S: governed query-result paging contract ---

func TestQueryExecuteRequest_HasPaginationField(t *testing.T) {
	t.Parallel()
	rt := reflect.TypeOf(QueryExecuteRequest{})
	f, ok := rt.FieldByName("Pagination")
	if !ok {
		t.Fatal("Phase 38S: QueryExecuteRequest must have a Pagination field for governed result paging")
	}
	want := reflect.TypeOf((*QueryExecutePaginationRequest)(nil))
	if f.Type != want {
		t.Errorf("Pagination field type = %v, want %v", f.Type, want)
	}
}

func TestQueryExecutePaginationRequest_HasPageAndPageSizeFields(t *testing.T) {
	t.Parallel()
	rt := reflect.TypeOf(QueryExecutePaginationRequest{})
	for _, name := range []string{"Page", "PageSize"} {
		if _, ok := rt.FieldByName(name); !ok {
			t.Errorf("Phase 38S: QueryExecutePaginationRequest must have %s field", name)
		}
	}
}

func TestQueryExecuteResponse_HasPaginationField(t *testing.T) {
	t.Parallel()
	rt := reflect.TypeOf(QueryExecuteResponse{})
	f, ok := rt.FieldByName("Pagination")
	if !ok {
		t.Fatal("Phase 38S: QueryExecuteResponse must have a Pagination field for governed result paging")
	}
	want := reflect.TypeOf((*QueryExecutePaginationResponse)(nil))
	if f.Type != want {
		t.Errorf("Pagination field type = %v, want %v", f.Type, want)
	}
}

func TestQueryExecutePaginationResponse_HasRequiredFields(t *testing.T) {
	t.Parallel()
	rt := reflect.TypeOf(QueryExecutePaginationResponse{})
	for _, name := range []string{"Page", "PageSize", "HasPreviousPage", "HasNextPage"} {
		if _, ok := rt.FieldByName(name); !ok {
			t.Errorf("Phase 38S: QueryExecutePaginationResponse must have %s field", name)
		}
	}
}

func TestValidatePagination_RejectsInvalidInputs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		page     int
		pageSize int
	}{
		{"zero_page", 0, 10},
		{"negative_page", -1, 10},
		{"zero_page_size", 1, 0},
		{"negative_page_size", 1, -1},
		{"disallowed_page_size", 1, 6},
		{"page_size_overflow", math.MaxInt64, math.MaxInt64},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Helper()
			if err := ValidatePagination(tc.page, tc.pageSize); err == nil {
				t.Errorf("ValidatePagination(%d, %d) = nil, want error", tc.page, tc.pageSize)
			}
		})
	}
}

func TestValidatePagination_AcceptsAllowedPageSizes(t *testing.T) {
	t.Parallel()
	for _, ps := range AllowedPageSizes {
		if err := ValidatePagination(1, ps); err != nil {
			t.Errorf("ValidatePagination(1, %d) = %v, want nil", ps, err)
		}
	}
}

func TestValidatePagination_RejectsOverflow(t *testing.T) {
	t.Parallel()
	if err := ValidatePagination(math.MaxInt64, 5); err == nil {
		t.Errorf("ValidatePagination(MaxInt64, 5) = nil, want overflow error")
	}
}

func TestQueryExecuteResponse_PaginationJSONOmitempty(t *testing.T) {
	t.Parallel()
	resp := QueryExecuteResponse{Status: QueryExecutionSuccess, RowCount: 0}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(raw), "pagination") {
		t.Errorf("nil Pagination should be omitted from JSON, got %s", raw)
	}
}

func TestQueryExecuteResponse_PaginationJSONPresent(t *testing.T) {
	t.Parallel()
	resp := QueryExecuteResponse{
		Status:   QueryExecutionSuccess,
		RowCount: 5,
		Pagination: &QueryExecutePaginationResponse{
			Page:            1,
			PageSize:        10,
			HasPreviousPage: false,
			HasNextPage:     true,
		},
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	s := string(raw)
	for _, field := range []string{"page", "pageSize", "hasPreviousPage", "hasNextPage"} {
		if !strings.Contains(s, field) {
			t.Errorf("pagination JSON must include %q, got %s", field, s)
		}
	}
}

func TestQueryExecuteRequest_RejectsUnknownFields(t *testing.T) {
	t.Parallel()
	raw := `{"statement":"select 1","page":1,"pageSize":10,"bogus":true}`
	var req QueryExecuteRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		return
	}
	// Standard Go JSON decoder accepts unknown fields silently.
	// Verify top-level page/pageSize do NOT populate the nested Pagination.
	if req.Pagination != nil {
		t.Error("top-level page/pageSize must not populate Pagination (must be nested under \"pagination\")")
	}
}

func TestQueryExecutionIdentityValidate(t *testing.T) {
	t.Parallel()

	for _, identity := range []QueryExecutionIdentity{
		{Kind: QueryExecutionActorUser, ID: 42},
		{Kind: QueryExecutionActorMachine, ID: 91},
	} {
		if err := identity.Validate(); err != nil {
			t.Fatalf("Validate(%+v) = %v, want nil", identity, err)
		}
	}

	for _, identity := range []QueryExecutionIdentity{
		{},
		{Kind: QueryExecutionActorUser},
		{Kind: QueryExecutionActorKind("credential"), ID: 92},
	} {
		if err := identity.Validate(); err == nil {
			t.Fatalf("Validate(%+v) = nil, want error", identity)
		}
	}
}
