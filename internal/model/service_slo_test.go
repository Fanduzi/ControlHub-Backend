package model

import (
	"math"
	"testing"
	"time"
)

func TestServiceSLOValidationBounds(t *testing.T) {
	// Closed SLI kinds.
	for _, valid := range []string{SLIKindProbeAvailability, SLIKindIncidentAvailability, SLIKindIncidentMTTR, SLIKindChangeFailureRate} {
		if got, err := ValidateSLIKind(valid); err != nil || got != valid {
			t.Fatalf("ValidateSLIKind(%q) = (%q, %v)", valid, got, err)
		}
	}
	if _, err := ValidateSLIKind("custom_promql"); err == nil {
		t.Fatal("expected invalid sliKind to fail")
	}

	// Closed window days.
	for _, d := range []int{7, 30, 90} {
		if err := ValidateSLOWindowDays(d); err != nil {
			t.Fatalf("ValidateSLOWindowDays(%d) = %v", d, err)
		}
	}
	for _, bad := range []int{0, 1, 14, 60, 365} {
		if err := ValidateSLOWindowDays(bad); err == nil {
			t.Fatalf("ValidateSLOWindowDays(%d) expected error", bad)
		}
	}

	// Ratio SLIs strictly prevent target <= 0 and target >= 100 (zero-budget divide-by-zero).
	for _, kind := range []string{SLIKindProbeAvailability, SLIKindIncidentAvailability, SLIKindChangeFailureRate} {
		for _, bad := range []float64{-1, 0, 100, 100.0001, math.NaN(), math.Inf(1)} {
			if _, err := ValidateSLOTargetValue(kind, bad); err == nil {
				t.Fatalf("ValidateSLOTargetValue(%s, %v) expected error", kind, bad)
			}
		}
		if got, err := ValidateSLOTargetValue(kind, 99.9); err != nil || got != 99.9 {
			t.Fatalf("ValidateSLOTargetValue(%s, 99.9) = (%v, %v)", kind, got, err)
		}
	}

	// incident_mttr target bounds: (0, 604800].
	for _, bad := range []float64{-10, 0, 604801, math.NaN()} {
		if _, err := ValidateSLOTargetValue(SLIKindIncidentMTTR, bad); err == nil {
			t.Fatalf("ValidateSLOTargetValue(incident_mttr, %v) expected error", bad)
		}
	}
	if got, err := ValidateSLOTargetValue(SLIKindIncidentMTTR, 1800); err != nil || got != 1800 {
		t.Fatalf("ValidateSLOTargetValue(incident_mttr, 1800) = (%v, %v)", got, err)
	}

	// Burn rate thresholds: fast >= slow, bounded (0, 100].
	if _, _, err := ValidateSLOBurnThresholds(2.0, 6.0); err == nil {
		t.Fatal("expected fast < slow to fail")
	}
	if _, _, err := ValidateSLOBurnThresholds(0, 0); err == nil {
		t.Fatal("expected zero burn thresholds to fail")
	}
	if _, _, err := ValidateSLOBurnThresholds(101, 6); err == nil {
		t.Fatal("expected > 100 burn threshold to fail")
	}
	if f, s, err := ValidateSLOBurnThresholds(14.4, 6.0); err != nil || f != 14.4 || s != 6.0 {
		t.Fatalf("ValidateSLOBurnThresholds(14.4, 6.0) = (%v, %v, %v)", f, s, err)
	}
}

func TestEvaluateProbeAvailabilitySLOZeroFakeAndBurnRates(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	winStart := now.Add(-30 * 24 * time.Hour)
	slo := ServiceSLO{
		SLIKind:               SLIKindProbeAvailability,
		TargetValue:           99.0, // 1% error budget
		WindowDays:            30,
		BurnRateFastThreshold: 14.4,
		BurnRateSlowThreshold: 6.0,
	}

	// Zero denominator (even with unknown observations!) must return null + insufficient_data.
	zeroEval := EvaluateProbeAvailabilitySLO(slo, winStart, now, ProbeBucketCounts{Unknown: 25}, ProbeBucketCounts{}, ProbeBucketCounts{})
	if zeroEval.DataStatus != SLODataStatusInsufficientData || zeroEval.BudgetStatus != SLOBudgetStatusInsufficientData {
		t.Fatalf("zero denom statuses = (%s, %s)", zeroEval.DataStatus, zeroEval.BudgetStatus)
	}
	if zeroEval.ActualPercent != nil || zeroEval.BudgetRemainingPercent != nil || zeroEval.BurnRate1h != nil || zeroEval.BurnRate6h != nil || zeroEval.TargetMet != nil {
		t.Fatalf("zero denom must return strictly nil pointers: %+v", zeroEval)
	}
	if zeroEval.UnknownCount != 25 || zeroEval.TotalCount != 0 {
		t.Fatalf("unknown count / total count = (%d, %d), want (25, 0)", zeroEval.UnknownCount, zeroEval.TotalCount)
	}

	// 995 healthy, 3 warning, 2 critical, 50 unknown -> denom=1000, good=995, bad=5 (0.5% bad).
	// Target 99% -> allowed bad 1% -> 50% budget consumed -> 50% remaining.
	// 1h: 8 healthy, 2 critical -> 20% bad / 1% allowed = 20x burn rate (>= 14.4 -> critical!).
	// 6h: 92 healthy, 8 warning -> 8% bad / 1% allowed = 8x burn rate.
	eval := EvaluateProbeAvailabilitySLO(
		slo, winStart, now,
		ProbeBucketCounts{Healthy: 995, Warning: 3, Critical: 2, Unknown: 50},
		ProbeBucketCounts{Healthy: 8, Critical: 2},
		ProbeBucketCounts{Healthy: 92, Warning: 8},
	)
	if eval.DataStatus != SLODataStatusOK || eval.BudgetStatus != SLOBudgetStatusCritical {
		t.Fatalf("statuses = (%s, %s), want (ok, critical)", eval.DataStatus, eval.BudgetStatus)
	}
	if eval.ActualPercent == nil || *eval.ActualPercent != 99.5 {
		t.Fatalf("actualPercent = %v, want 99.5", eval.ActualPercent)
	}
	if eval.BudgetRemainingPercent == nil || *eval.BudgetRemainingPercent != 50.0 {
		t.Fatalf("budgetRemainingPercent = %v, want 50.0", eval.BudgetRemainingPercent)
	}
	if eval.BurnRate1h == nil || *eval.BurnRate1h != 20.0 {
		t.Fatalf("burnRate1h = %v, want 20.0", eval.BurnRate1h)
	}
	if eval.BurnRate6h == nil || *eval.BurnRate6h != 8.0 {
		t.Fatalf("burnRate6h = %v, want 8.0", eval.BurnRate6h)
	}
	if eval.TargetMet == nil || !*eval.TargetMet {
		t.Fatalf("targetMet = %v, want true", eval.TargetMet)
	}

	// Overspent budget reports honest negative budgetRemainingPercent and exhausted status.
	over := EvaluateProbeAvailabilitySLO(
		slo, winStart, now,
		ProbeBucketCounts{Healthy: 970, Critical: 30}, // 3% bad vs 1% allowed -> -200% remaining
		ProbeBucketCounts{}, ProbeBucketCounts{},
	)
	if over.BudgetStatus != SLOBudgetStatusExhausted || over.BudgetRemainingPercent == nil || *over.BudgetRemainingPercent != -200.0 {
		t.Fatalf("overspent = status:%s rem:%v, want exhausted / -200", over.BudgetStatus, over.BudgetRemainingPercent)
	}
}

func TestEvaluateIncidentAvailabilityMergesOverlappingIntervals(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	winStart := now.Add(-10 * time.Hour)
	slo := ServiceSLO{
		SLIKind:               SLIKindIncidentAvailability,
		TargetValue:           90.0, // 10% error budget = 1h in a 10h window
		WindowDays:            7,
		BurnRateFastThreshold: 14.4,
		BurnRateSlowThreshold: 6.0,
	}

	// Brand-new resource (< 1h old) returns insufficient_data + nil pointers.
	young := EvaluateIncidentAvailabilitySLO(slo, winStart, now, now.Add(-30*time.Minute), nil)
	if young.DataStatus != SLODataStatusInsufficientData || young.ActualPercent != nil {
		t.Fatalf("young resource eval = %+v, want insufficient_data", young)
	}

	// Three heavily overlapping incidents spanning [02:00..04:00], [02:30..03:30], [03:00..05:00]
	// plus an incident starting before effStart.
	// Effective window = [02:00..12:00] = 10h (36000s); union downtime = [02:00..05:00] = 3h (10800s) -> 70% avail!
	// Naive sum would have been 2h+1h+2h+... > 5h!
	intervals := []TimeInterval{
		{Start: now.Add(-12 * time.Hour), End: now.Add(-8 * time.Hour)}, // clamped to [02:00..04:00]
		{Start: now.Add(-9*time.Hour - 30*time.Minute), End: now.Add(-8*time.Hour - 30*time.Minute)},
		{Start: now.Add(-9 * time.Hour), End: now.Add(-7 * time.Hour)}, // extends union to 05:00
	}
	eval := EvaluateIncidentAvailabilitySLO(slo, winStart, now, winStart.Add(-24*time.Hour), intervals)
	if eval.DataStatus != SLODataStatusOK {
		t.Fatalf("status = %s, want ok", eval.DataStatus)
	}
	if eval.DowntimeSeconds == nil || *eval.DowntimeSeconds != 10800 {
		t.Fatalf("downtimeSeconds = %v, want 10800 (3h merged)", eval.DowntimeSeconds)
	}
	if eval.ActualPercent == nil || *eval.ActualPercent != 70.0 {
		t.Fatalf("actualPercent = %v, want 70.0", eval.ActualPercent)
	}
	if eval.BudgetStatus != SLOBudgetStatusExhausted {
		t.Fatalf("budgetStatus = %s, want exhausted", eval.BudgetStatus)
	}
}

func TestEvaluateIncidentMTTRAndCFRZeroFake(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	winStart := now.Add(-7 * 24 * time.Hour)

	mttrSLO := ServiceSLO{SLIKind: SLIKindIncidentMTTR, TargetValue: 600, WindowDays: 7}
	zeroMTTR := EvaluateIncidentMTTRSLO(mttrSLO, winStart, now, nil)
	if zeroMTTR.DataStatus != SLODataStatusInsufficientData || zeroMTTR.ActualSeconds != nil || zeroMTTR.BurnRate1h != nil || zeroMTTR.BurnRateOverall != nil {
		t.Fatalf("zero MTTR = %+v", zeroMTTR)
	}
	evalMTTR := EvaluateIncidentMTTRSLO(mttrSLO, winStart, now, []float64{120, 300, 900})
	if evalMTTR.DataStatus != SLODataStatusOK || evalMTTR.ActualSeconds == nil || *evalMTTR.ActualSeconds != 300 {
		t.Fatalf("MTTR median = %v, want 300", evalMTTR.ActualSeconds)
	}
	if evalMTTR.BurnRate1h != nil || evalMTTR.BurnRate6h != nil || evalMTTR.BurnRateOverall != nil || evalMTTR.BudgetRemainingPercent != nil {
		t.Fatalf("incident_mttr must NEVER fabricate burn rates: %+v", evalMTTR)
	}
	if evalMTTR.TargetMet == nil || !*evalMTTR.TargetMet {
		t.Fatalf("MTTR targetMet = %v, want true", evalMTTR.TargetMet)
	}

	cfrSLO := ServiceSLO{SLIKind: SLIKindChangeFailureRate, TargetValue: 10.0, WindowDays: 30, BurnRateFastThreshold: 14.4, BurnRateSlowThreshold: 6.0}
	zeroCFR := EvaluateChangeFailureRateSLO(cfrSLO, winStart, now, 0, 0)
	if zeroCFR.DataStatus != SLODataStatusInsufficientData || zeroCFR.ActualPercent != nil || zeroCFR.BudgetRemainingPercent != nil {
		t.Fatalf("zero CFR = %+v", zeroCFR)
	}
	evalCFR := EvaluateChangeFailureRateSLO(cfrSLO, winStart, now, 1, 20) // 5% failure vs 10% target -> 50% budget remaining
	if evalCFR.ActualPercent == nil || *evalCFR.ActualPercent != 5.0 || evalCFR.BudgetRemainingPercent == nil || *evalCFR.BudgetRemainingPercent != 50.0 {
		t.Fatalf("CFR eval = %+v, want actual=5.0 rem=50.0", evalCFR)
	}
	if evalCFR.TargetMet == nil || !*evalCFR.TargetMet {
		t.Fatalf("CFR targetMet = %v, want true", evalCFR.TargetMet)
	}
}
