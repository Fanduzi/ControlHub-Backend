package model

import (
	"testing"
	"time"
)

func TestParseCronSchedule_RejectsNonPOSIXAndImpossibleDates(t *testing.T) {
	invalidExprs := []string{
		"",
		"@every 5m",
		"@daily",
		"* * * * * *", // 6 fields (seconds forbidden)
		"0 0 ? * MON",
		"0 0 L * *",
		"0 0 15W * *",
		"0 0 * * 5#2",
		"60 * * * *",
		"* 24 * * *",
		"* * 0 * *",
		"* * 32 * *",
		"* * * 13 *",
		"* * * * 8",
		"*/0 * * * *",
		"5-2 * * * *",
	}
	for _, expr := range invalidExprs {
		if _, err := ParseCronSchedule(expr); err == nil {
			t.Errorf("ParseCronSchedule(%q) succeeded, want error", expr)
		}
	}

	// Feb 31 parses syntactically, but Next/ValidateMinCadence MUST reject it!
	feb31, err := ParseCronSchedule("0 0 31 2 *")
	if err != nil {
		t.Fatalf("ParseCronSchedule(0 0 31 2 *): %v", err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := feb31.Next(now, time.UTC); err == nil {
		t.Fatal("expected Feb 31 Next() to fail within 5y horizon")
	}
	if err := feb31.ValidateMinCadence(5*time.Minute, time.UTC, now); err == nil {
		t.Fatal("expected Feb 31 ValidateMinCadence() to fail")
	}
}

func TestCronSchedule_DSTSpringForwardAndFallBack(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation(America/New_York): %v", err)
	}

	// Spring-forward in 2026: Sunday March 8 at 02:00 -> 03:00 EDT.
	// 02:30 local does NOT exist on 2026-03-08; must skip cleanly to 2026-03-09 02:30 EDT (06:30 UTC).
	springCron, err := ParseCronSchedule("30 2 * * *")
	if err != nil {
		t.Fatalf("ParseCronSchedule: %v", err)
	}
	beforeSpring := time.Date(2026, 3, 8, 6, 0, 0, 0, time.UTC) // 01:00 EST
	gotSpring, err := springCron.Next(beforeSpring, ny)
	if err != nil {
		t.Fatalf("spring Next: %v", err)
	}
	wantSpring := time.Date(2026, 3, 9, 6, 30, 0, 0, time.UTC) // 2026-03-09 02:30 EDT
	if !gotSpring.Equal(wantSpring) {
		t.Fatalf("spring-forward Next = %s, want %s", gotSpring.Format(time.RFC3339), wantSpring.Format(time.RFC3339))
	}

	// Fall-back in 2026: Sunday November 1 at 02:00 EDT -> 01:00 EST.
	// 01:30 local occurs TWICE: 05:30Z (EDT) and 06:30Z (EST).
	// Must fire ONCE at the earlier UTC instant (05:30Z) and NEVER fire again at 06:30Z!
	fallCron, err := ParseCronSchedule("30 1 * * *")
	if err != nil {
		t.Fatalf("ParseCronSchedule: %v", err)
	}
	beforeFall := time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC) // 01:00 EDT
	firstFall, err := fallCron.Next(beforeFall, ny)
	if err != nil {
		t.Fatalf("fall first Next: %v", err)
	}
	wantFirstFall := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC) // 01:30 EDT
	if !firstFall.Equal(wantFirstFall) {
		t.Fatalf("fall-back first Next = %s, want %s", firstFall.Format(time.RFC3339), wantFirstFall.Format(time.RFC3339))
	}

	// Calling Next right after 05:30Z (AND even inside the repeated 01:00 EST hour at 06:00Z)
	// must advance to Nov 2 01:30 EST (06:30Z), NEVER double-firing Nov 1 01:30 EST!
	wantSecondDay := time.Date(2026, 11, 2, 6, 30, 0, 0, time.UTC)
	for _, after := range []time.Time{
		firstFall,
		time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC), // 01:00 EST (repeated hour)
	} {
		next, err := fallCron.Next(after, ny)
		if err != nil {
			t.Fatalf("fall second Next(%s): %v", after, err)
		}
		if !next.Equal(wantSecondDay) {
			t.Fatalf("fall-back Next(%s) = %s, want %s (must not double-fire)", after.Format(time.RFC3339), next.Format(time.RFC3339), wantSecondDay.Format(time.RFC3339))
		}
	}
}

func TestCronSchedule_PerKindCadenceFloors(t *testing.T) {
	now := time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC)
	everyMin, _ := ParseCronSchedule("* * * * *")
	every4Min, _ := ParseCronSchedule("*/4 * * * *")
	every5Min, _ := ParseCronSchedule("*/5 * * * *")

	if err := everyMin.ValidateMinCadence(MinCadenceForScheduledJobKind(ScheduledJobKindActiveHealthProbe), time.UTC, now); err != nil {
		t.Fatalf("expected * * * * * allowed for active_health_probe (60s floor), got %v", err)
	}
	for _, kind := range []string{ScheduledJobKindTLSCertScan, ScheduledJobKindExpiryRadarSweep, ScheduledJobKindRunbookDryRun} {
		floor := MinCadenceForScheduledJobKind(kind)
		if err := everyMin.ValidateMinCadence(floor, time.UTC, now); err == nil {
			t.Errorf("expected * * * * * rejected for %s (floor %s)", kind, floor)
		}
		if err := every4Min.ValidateMinCadence(floor, time.UTC, now); err == nil {
			t.Errorf("expected */4 * * * * rejected for %s (floor %s)", kind, floor)
		}
		if err := every5Min.ValidateMinCadence(floor, time.UTC, now); err != nil {
			t.Errorf("expected */5 * * * * allowed for %s (floor %s), got %v", kind, floor, err)
		}
	}
}

func TestCronSchedule_DSTSpringForwardCadenceFloorAndMidnightWraparound(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation(America/New_York): %v", err)
	}

	// Astra P2-11: On Jan 1, 2026, `0,59 1,3 * * *` in America/New_York has 59m gaps
	// across the first 128 ticks, then collapses to 60s on March 8 (01:59 EST -> 03:00 EDT).
	dstTrap, err := ParseCronSchedule("0,59 1,3 * * *")
	if err != nil {
		t.Fatalf("ParseCronSchedule: %v", err)
	}
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := dstTrap.ValidateMinCadence(5*time.Minute, ny, jan1); err == nil {
		t.Fatal("expected ValidateMinCadence to reject DST spring-forward 60s gap for 0,59 1,3 * * * in America/New_York")
	}

	// Runtime enforcement: NextMinCadence skips 03:00 EDT (07:00Z, only 60s after 01:59 EST = 06:59Z)
	// and advances to 03:59 EDT (07:59Z).
	prevSlot := time.Date(2026, 3, 8, 6, 59, 0, 0, time.UTC)
	completedAt := time.Date(2026, 3, 8, 6, 59, 5, 0, time.UTC)
	nextSlot, err := dstTrap.NextMinCadence(completedAt, prevSlot, ny, 5*time.Minute)
	if err != nil {
		t.Fatalf("NextMinCadence: %v", err)
	}
	wantNext := time.Date(2026, 3, 8, 7, 59, 0, 0, time.UTC)
	if !nextSlot.Equal(wantNext) {
		t.Fatalf("NextMinCadence across DST jump = %s, want %s", nextSlot.Format(time.RFC3339), wantNext.Format(time.RFC3339))
	}

	// Normal */5 schedule must NOT skip the +5m slot when run took 40s after prevSlot.
	every5, _ := ParseCronSchedule("*/5 * * * *")
	normPrev := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	normDone := time.Date(2026, 6, 1, 10, 0, 40, 0, time.UTC)
	normNext, err := every5.NextMinCadence(normDone, normPrev, time.UTC, 5*time.Minute)
	if err != nil {
		t.Fatalf("normal NextMinCadence: %v", err)
	}
	if !normNext.Equal(time.Date(2026, 6, 1, 10, 5, 0, 0, time.UTC)) {
		t.Fatalf("normal */5 NextMinCadence = %s, want 10:05:00Z", normNext.Format(time.RFC3339))
	}

	// Internal P2-1: Sparse midnight-wraparound expression beyond 128 ticks must be rejected statically.
	sparseWrap, err := ParseCronSchedule("0,5,10,15,20,25,30,35,40,45,50,59 0-20/2,23 * * 0,2,4,6")
	if err != nil {
		t.Fatalf("ParseCronSchedule sparseWrap: %v", err)
	}
	if err := sparseWrap.ValidateMinCadence(5*time.Minute, time.UTC, jan1); err == nil {
		t.Fatal("expected ValidateMinCadence to reject sparse 23:59->00:00 wraparound cadence violation")
	}
}

func TestValidateProbeTargetHost_RejectsObfuscatedNumericHosts(t *testing.T) {
	for _, bad := range []string{"2130706433", "0177.0.0.1", "127.1", "0x7f000001"} {
		if _, err := ValidateProbeTargetHost(bad); err == nil {
			t.Errorf("ValidateProbeTargetHost(%q) succeeded, want error", bad)
		}
	}
	for _, good := range []string{"payments-api.internal", "svc-1", "10.20.1.5", "2001:db8::1"} {
		if _, err := ValidateProbeTargetHost(good); err != nil {
			t.Errorf("ValidateProbeTargetHost(%q) failed: %v", good, err)
		}
	}
}
