package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/fan/controlhub/internal/model"
)

func TestClampCHPartitionLimit(t *testing.T) {
	for _, tc := range []struct {
		name           string
		requested      int
		serverMaxRows  uint64
		wantEffective  int
		wantQueryLimit int
		wantProbeExtra bool
	}{
		{name: "well below server max", requested: 30, serverMaxRows: 4096, wantEffective: 30, wantQueryLimit: 31, wantProbeExtra: true},
		{name: "fixture ceiling 32 with request 50 clamps without +1 overflow", requested: 50, serverMaxRows: 32, wantEffective: 32, wantQueryLimit: 32, wantProbeExtra: false},
		{name: "fixture ceiling 32 with request 32 disables probeExtra", requested: 32, serverMaxRows: 32, wantEffective: 32, wantQueryLimit: 32, wantProbeExtra: false},
		{name: "fixture ceiling 32 with request 31 keeps probeExtra", requested: 31, serverMaxRows: 32, wantEffective: 31, wantQueryLimit: 32, wantProbeExtra: true},
		{name: "fixture ceiling 32 with request 10 keeps probeExtra", requested: 10, serverMaxRows: 32, wantEffective: 10, wantQueryLimit: 11, wantProbeExtra: true},
		{name: "server max 1", requested: 10, serverMaxRows: 1, wantEffective: 1, wantQueryLimit: 1, wantProbeExtra: false},
		{name: "request over 100 caps at 100", requested: 250, serverMaxRows: 4096, wantEffective: 100, wantQueryLimit: 101, wantProbeExtra: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eff, ql, probe := clampCHPartitionLimit(tc.requested, tc.serverMaxRows)
			if eff != tc.wantEffective || ql != tc.wantQueryLimit || probe != tc.wantProbeExtra {
				t.Fatalf("clampCHPartitionLimit(%d, %d) = (%d, %d, %v), want (%d, %d, %v)",
					tc.requested, tc.serverMaxRows, eff, ql, probe, tc.wantEffective, tc.wantQueryLimit, tc.wantProbeExtra)
			}
		})
	}
}

func TestFormatCHPartitionTimeAndSanitizeComment(t *testing.T) {
	if got := formatCHPartitionTime(time.Time{}); got != nil {
		t.Fatalf("zero time = %q, want nil", *got)
	}
	if got := formatCHPartitionTime(time.Unix(0, 0).UTC()); got != nil {
		t.Fatalf("epoch-zero time = %q, want nil", *got)
	}
	if got := formatCHPartitionTime(time.Unix(-10, 0).UTC()); got != nil {
		t.Fatalf("pre-epoch time = %q, want nil", *got)
	}
	ts := time.Date(2026, 12, 25, 14, 30, 0, 0, time.FixedZone("UTC+8", 8*3600))
	got := formatCHPartitionTime(ts)
	if got == nil || *got != "2026-12-25T06:30:00Z" {
		t.Fatalf("formatCHPartitionTime = %v, want 2026-12-25T06:30:00Z", got)
	}

	comment := sanitizeCHSchemaComment("  line1\x00\x07\nline2\t" + strings.Repeat("a", 300))
	if strings.ContainsAny(comment, "\x00\x07\n\t") || len([]rune(comment)) > chSchemaCommentMaxRunes {
		t.Fatalf("unsanitized comment: len=%d %q", len([]rune(comment)), comment)
	}
	if !strings.HasPrefix(comment, "line1 line2 ") {
		t.Fatalf("unexpected comment prefix: %q", comment)
	}

	if !isCHAccessDenied(&ch.Exception{Code: 497, Message: "ACCESS_DENIED"}) {
		t.Fatal("expected code 497 to match isCHAccessDenied")
	}
	if isCHAccessDenied(&ch.Exception{Code: 396, Message: "TOO_MANY_ROWS"}) {
		t.Fatal("code 396 must not match isCHAccessDenied")
	}
}

func TestCHKeyExpressionHygieneAndPartitionDisclosureGate(t *testing.T) {
	approvedCols := map[string]string{
		"id":         "UInt32",
		"event_date": "Date",
		"event_time": "DateTime",
		"region":     "String",
	}
	modes := map[string]model.ResultDisclosureMode{
		"id":         model.ResultDisclosureRawCopyAllowed,
		"event_date": model.ResultDisclosureRawCopyAllowed,
		"event_time": model.ResultDisclosureRawCopyAllowed,
		"region":     model.ResultDisclosureMaskedNoCopy,
	}

	// 1. Key expression parser extracts exact referenced columns and fails closed on unverified syntax.
	for _, tc := range []struct {
		expr     string
		wantCols []string
		wantOK   bool
	}{
		{expr: "", wantCols: nil, wantOK: true},
		{expr: "id", wantCols: []string{"id"}, wantOK: true},
		{expr: "event_date, region, event_time", wantCols: []string{"event_date", "region", "event_time"}, wantOK: true},
		{expr: "(event_date, id)", wantCols: []string{"event_date", "id"}, wantOK: true},
		{expr: "toYYYYMM(event_date)", wantCols: []string{"event_date"}, wantOK: true},
		{expr: "toDate(event_time, 'UTC')", wantCols: []string{"event_time"}, wantOK: true},
		{expr: "`event_date`, toStartOfDay(`event_time`)", wantCols: []string{"event_date", "event_time"}, wantOK: true},
		{expr: "tuple()", wantCols: nil, wantOK: true},
		{expr: "id % 16", wantCols: []string{"id"}, wantOK: true},
		{expr: "CAST(id AS String)", wantOK: false},
		{expr: "json_col.nested", wantOK: false},
		{expr: "arr[1]", wantOK: false},
		{expr: "id -- comment", wantOK: false},
		{expr: "toYYYYMM('unterminated", wantOK: false},
		{expr: "`fn`(id)", wantOK: false},
	} {
		cols, ok := parseCHKeyExpressionColumns(tc.expr)
		if ok != tc.wantOK || !slices.Equal(cols, tc.wantCols) {
			t.Fatalf("parseCHKeyExpressionColumns(%q) = (%v, %v), want (%v, %v)", tc.expr, cols, ok, tc.wantCols, tc.wantOK)
		}
	}

	// 2. sanitizeCHKeyExpression preserves approved expressions and suppresses any unapproved/unverified reference.
	if got := sanitizeCHKeyExpression("event_date, region", approvedCols); got != "event_date, region" {
		t.Fatalf("approved key expr = %q", got)
	}
	if got := sanitizeCHKeyExpression("toYYYYMM(event_date)", approvedCols); got != "toYYYYMM(event_date)" {
		t.Fatalf("approved fn key expr = %q", got)
	}
	if got := sanitizeCHKeyExpression("tuple()", approvedCols); got != "tuple()" {
		t.Fatalf("tuple() key expr = %q", got)
	}
	for _, suppressed := range []string{
		"event_date, unapproved_secret",
		"toYYYYMM(unapproved_date)",
		"CAST(id AS String)",
		"nested.col",
	} {
		if got := sanitizeCHKeyExpression(suppressed, approvedCols); got != "" {
			t.Fatalf("sanitizeCHKeyExpression(%q) = %q, want empty suppression", suppressed, got)
		}
	}

	// 3. chPartitionKeyRawApproved allows empty or raw-approved expressions, and denies masked/unapproved/unverified.
	if ok, has := chPartitionKeyRawApproved("", approvedCols, modes); !ok || has {
		t.Fatalf("empty partition key = (%v, %v), want (true, false)", ok, has)
	}
	if ok, has := chPartitionKeyRawApproved("toYYYYMM(event_date)", approvedCols, modes); !ok || !has {
		t.Fatalf("raw partition key = (%v, %v), want (true, true)", ok, has)
	}
	for _, blocked := range []string{
		"region",                   // masked_no_copy
		"event_date, region",       // mixed raw + masked
		"unapproved_partition_col", // unapproved
		"CAST(event_date AS Int)",  // unverified syntax
	} {
		if ok, has := chPartitionKeyRawApproved(blocked, approvedCols, modes); ok || !has {
			t.Fatalf("chPartitionKeyRawApproved(%q) = (%v, %v), want (false, true)", blocked, ok, has)
		}
	}

	// 4. Metadata batching & driver error classification.
	if got := chMetadataBatchSize(0); got != chMetadataMaxBatchSize {
		t.Fatalf("chMetadataBatchSize(0) = %d", got)
	}
	if got := chMetadataBatchSize(32); got != 32 {
		t.Fatalf("chMetadataBatchSize(32) = %d", got)
	}
	if got := chMetadataBatchSize(4096); got != chMetadataMaxBatchSize {
		t.Fatalf("chMetadataBatchSize(4096) = %d", got)
	}
	for _, code := range []int32{158, 396, 241} {
		if err := chMetadataError(&ch.Exception{Code: code, Message: "budget"}); !errors.Is(err, ErrQueryResultTooLarge) {
			t.Fatalf("chMetadataError(%d) = %v, want ErrQueryResultTooLarge", code, err)
		}
	}
	if err := chMetadataError(&ch.Exception{Code: 159, Message: "timeout"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("chMetadataError(159) = %v, want DeadlineExceeded", err)
	}
	if err := chMetadataError(&ch.Exception{Code: 497, Message: "denied"}); !errors.Is(err, ErrQueryNotAllowed) {
		t.Fatalf("chMetadataError(497) = %v, want ErrQueryNotAllowed", err)
	}
}
