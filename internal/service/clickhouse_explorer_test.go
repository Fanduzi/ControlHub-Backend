package service

import (
	"strings"
	"testing"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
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
