package model

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestParseSREWindow(t *testing.T) {
	for _, tc := range []struct {
		in       string
		wantWin  string
		wantDays int
		wantErr  bool
	}{
		{"", SREWindow30d, 30, false},
		{"7d", SREWindow7d, 7, false},
		{"30d", SREWindow30d, 30, false},
		{"90d", SREWindow90d, 90, false},
		{"30D", SREWindow30d, 30, false},
		{"14d", "", 0, true},
		{"365d", "", 0, true},
		{"all", "", 0, true},
	} {
		win, days, err := ParseSREWindow(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("ParseSREWindow(%q) expected error", tc.in)
			}
			continue
		}
		if err != nil || win != tc.wantWin || days != tc.wantDays {
			t.Fatalf("ParseSREWindow(%q) = (%q, %d, %v), want (%q, %d, nil)", tc.in, win, days, err, tc.wantWin, tc.wantDays)
		}
	}
}

func TestComputePercentileAndRatioNullDenominators(t *testing.T) {
	if got := ComputePercentileSeconds(nil, 50); got != nil {
		t.Fatalf("empty percentile = %v, want nil", *got)
	}
	if got := ComputeRatioPtr(0, 0); got != nil {
		t.Fatalf("zero denominator ratio = %v, want nil", *got)
	}
	if got := ComputeRatioPtr(3, 4); got == nil || *got != 0.75 {
		t.Fatalf("ComputeRatioPtr(3, 4) = %v, want 0.75", got)
	}

	samples := []float64{300, 60, 120, 600, 180}
	med := ComputePercentileSeconds(samples, 50)
	if med == nil || *med != 180 {
		t.Fatalf("median = %v, want 180", med)
	}
	p95 := ComputePercentileSeconds(samples, 95)
	if p95 == nil || *p95 != 540 {
		t.Fatalf("p95 = %v, want 540", p95)
	}

	// Verify JSON serialization produces explicit null on zero-denominator fields (never 0).
	resp := SREMetricsResponse{Window: SREWindow30d}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal SREMetricsResponse: %v", err)
	}
	js := string(raw)
	for _, field := range []string{
		`"mttaMedianSeconds":null`,
		`"mttaP95Seconds":null`,
		`"mttrMedianSeconds":null`,
		`"mttrP95Seconds":null`,
		`"p1p2PostmortemCompletionRate":null`,
		`"changeFailureRate":null`,
		`"successRate":null`,
		`"ciCompletenessRate":null`,
	} {
		if !strings.Contains(js, field) {
			t.Fatalf("JSON missing %s in %s", field, js)
		}
	}
}

func TestZeroFillSRETrendDaysUTC(t *testing.T) {
	from := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)
	pts := ZeroFillSRETrendDays(from, to)
	if len(pts) != 8 {
		t.Fatalf("len(pts) = %d, want 8 UTC calendar days covering [Dec 4..Dec 11]", len(pts))
	}
	if pts[0].Date != "2026-12-04" || pts[len(pts)-1].Date != "2026-12-11" {
		t.Fatalf("unexpected date span: first=%s last=%s", pts[0].Date, pts[len(pts)-1].Date)
	}
	for _, pt := range pts {
		if pt.MTTRMedianSeconds != nil || pt.IncidentsOpened != 0 || pt.ChangesCompleted != 0 {
			t.Fatalf("expected zero-filled point with nil mttrMedianSeconds: %+v", pt)
		}
	}
}
