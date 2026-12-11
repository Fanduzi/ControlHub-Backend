package service

import (
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestResolveCivilHandoffUTC_DSTGolden(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load America/New_York: %v", err)
	}

	t.Run("spring-forward nonexistent 02:30 normalizes to 03:30 EDT (07:30Z)", func(t *testing.T) {
		got := ResolveCivilHandoffUTC(2026, time.March, 8, 2, 30, ny)
		want := time.Date(2026, time.March, 8, 7, 30, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Fatalf("spring-forward 02:30 = %s (NY: %s), want %s (03:30 EDT)", got.Format(time.RFC3339), got.In(ny).Format(time.RFC3339), want.Format(time.RFC3339))
		}
		if got.In(ny).Hour() != 3 || got.In(ny).Minute() != 30 {
			t.Fatalf("normalized local time = %s, want 03:30", got.In(ny).Format(time.RFC3339))
		}
	})

	t.Run("fall-back ambiguous 01:30 resolves deterministically to EARLIER EDT instant (05:30Z)", func(t *testing.T) {
		got := ResolveCivilHandoffUTC(2026, time.November, 1, 1, 30, ny)
		wantEarlier := time.Date(2026, time.November, 1, 5, 30, 0, 0, time.UTC) // 01:30 EDT (-04:00)
		later := time.Date(2026, time.November, 1, 6, 30, 0, 0, time.UTC)       // 01:30 EST (-05:00)
		if !got.Equal(wantEarlier) {
			t.Fatalf("fall-back 01:30 = %s, want earlier instant %s (not later %s)", got.Format(time.RFC3339), wantEarlier.Format(time.RFC3339), later.Format(time.RFC3339))
		}
		zone, offset := got.In(ny).Zone()
		if zone != "EDT" || offset != -4*3600 {
			t.Fatalf("fall-back resolved zone = %s (%d), want EDT (-14400)", zone, offset)
		}
	})

	t.Run("23h spring-forward day and 25h fall-back day preserve civil shift boundaries", func(t *testing.T) {
		spec, err := ParseOncallRotationSpec("America/New_York", "2026-03-07", "09:00", 1)
		if err != nil {
			t.Fatalf("ParseOncallRotationSpec: %v", err)
		}
		// Shift 0 spans 2026-03-07 09:00 EST (14:00Z) -> 2026-03-08 09:00 EDT (13:00Z): 23 hours!
		w0 := spec.ShiftWindowForIndex(0)
		if dur := w0.EndUTC.Sub(w0.StartUTC); dur != 23*time.Hour {
			t.Fatalf("spring-forward shift duration = %v, want 23h", dur)
		}
		// 1 minute before handoff (12:59Z = 08:59 EDT) is still shift 0; at 13:00Z (09:00 EDT) is shift 1!
		gotBefore, ok := spec.ShiftWindowAt(time.Date(2026, time.March, 8, 12, 59, 0, 0, time.UTC))
		if !ok || gotBefore.Index != 0 {
			t.Fatalf("08:59 EDT shift = (%+v, %v), want index 0", gotBefore, ok)
		}
		gotAt, ok := spec.ShiftWindowAt(time.Date(2026, time.March, 8, 13, 0, 0, 0, time.UTC))
		if !ok || gotAt.Index != 1 {
			t.Fatalf("09:00 EDT shift = (%+v, %v), want index 1", gotAt, ok)
		}

		// Fall-back day: 2026-10-31 09:00 EDT (13:00Z) -> 2026-11-01 09:00 EST (14:00Z): 25 hours!
		fallSpec, err := ParseOncallRotationSpec("America/New_York", "2026-10-31", "09:00", 1)
		if err != nil {
			t.Fatalf("ParseOncallRotationSpec fall: %v", err)
		}
		wf0 := fallSpec.ShiftWindowForIndex(0)
		if dur := wf0.EndUTC.Sub(wf0.StartUTC); dur != 25*time.Hour {
			t.Fatalf("fall-back shift duration = %v, want 25h", dur)
		}
		// At 13:30Z (08:30 EST, 24.5h after start!) shift is STILL 0 (proves no /24h bug!).
		gotStill0, ok := fallSpec.ShiftWindowAt(time.Date(2026, time.November, 1, 13, 30, 0, 0, time.UTC))
		if !ok || gotStill0.Index != 0 {
			t.Fatalf("08:30 EST shift = (%+v, %v), want index 0", gotStill0, ok)
		}
		gotNext1, ok := fallSpec.ShiftWindowAt(time.Date(2026, time.November, 1, 14, 0, 0, 0, time.UTC))
		if !ok || gotNext1.Index != 1 {
			t.Fatalf("09:00 EST shift = (%+v, %v), want index 1", gotNext1, ok)
		}
	})

	t.Run("Feb-29 leap-day handoffs across 2024 and 2028", func(t *testing.T) {
		for _, year := range []int{2024, 2028} {
			startStr := time.Date(year, time.February, 28, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
			spec, err := ParseOncallRotationSpec("UTC", startStr, "08:00", 1)
			if err != nil {
				t.Fatalf("year %d spec: %v", year, err)
			}
			w1 := spec.ShiftWindowForIndex(1)
			wantStart := time.Date(year, time.February, 29, 8, 0, 0, 0, time.UTC)
			wantEnd := time.Date(year, time.March, 1, 8, 0, 0, 0, time.UTC)
			if !w1.StartUTC.Equal(wantStart) || !w1.EndUTC.Equal(wantEnd) {
				t.Fatalf("year %d leap shift = [%s, %s), want [%s, %s)", year, w1.StartUTC, w1.EndUTC, wantStart, wantEnd)
			}
			// Also test starting directly on Feb 29 with 7-day shifts.
			leapStart := time.Date(year, time.February, 29, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
			weekly, err := ParseOncallRotationSpec("UTC", leapStart, "09:00", 7)
			if err != nil {
				t.Fatalf("year %d weekly leap spec: %v", year, err)
			}
			ww0 := weekly.ShiftWindowForIndex(0)
			if !ww0.EndUTC.Equal(time.Date(year, time.March, 7, 9, 0, 0, 0, time.UTC)) {
				t.Fatalf("year %d weekly leap end = %s, want March 7 09:00Z", year, ww0.EndUTC)
			}
		}
	})

	t.Run("midnight spring-forward DST resolves to 01:00 on transition day (America/Santiago and Asia/Beirut)", func(t *testing.T) {
		santiago, err := time.LoadLocation("America/Santiago")
		if err != nil {
			t.Fatalf("load America/Santiago: %v", err)
		}
		// Chile springs forward on 2026-09-06 at local midnight: 2026-09-05 23:59:59 -04 -> 2026-09-06 01:00:00 -03 (04:00Z).
		gotSantiagoMidnight := ResolveCivilHandoffUTC(2026, time.September, 6, 0, 0, santiago)
		wantSantiagoMidnight := time.Date(2026, time.September, 6, 4, 0, 0, 0, time.UTC)
		if !gotSantiagoMidnight.Equal(wantSantiagoMidnight) {
			t.Fatalf("America/Santiago 2026-09-06 00:00 = %s (local %s), want %s (2026-09-06T01:00:00-03:00)",
				gotSantiagoMidnight.Format(time.RFC3339), gotSantiagoMidnight.In(santiago).Format(time.RFC3339), wantSantiagoMidnight.Format(time.RFC3339))
		}
		if local := gotSantiagoMidnight.In(santiago); local.Day() != 6 || local.Hour() != 1 || local.Minute() != 0 {
			t.Fatalf("America/Santiago local = %s, want 2026-09-06 01:00", local.Format(time.RFC3339))
		}

		gotSantiago0030 := ResolveCivilHandoffUTC(2026, time.September, 6, 0, 30, santiago)
		wantSantiago0030 := time.Date(2026, time.September, 6, 4, 30, 0, 0, time.UTC)
		if !gotSantiago0030.Equal(wantSantiago0030) {
			t.Fatalf("America/Santiago 2026-09-06 00:30 = %s (local %s), want %s",
				gotSantiago0030.Format(time.RFC3339), gotSantiago0030.In(santiago).Format(time.RFC3339), wantSantiago0030.Format(time.RFC3339))
		}

		// Positive-offset midnight spring-forward: Asia/Beirut 2026-03-29 jumps 00:00 +02 -> 01:00 +03 (2026-03-28T22:00:00Z).
		// Without pre-gap dayStart.Add(-time.Second), Go's normalized dayStart (+03) wrongly resolves this to 2026-03-28 23:00+02!
		beirut, err := time.LoadLocation("Asia/Beirut")
		if err != nil {
			t.Fatalf("load Asia/Beirut: %v", err)
		}
		gotBeirutMidnight := ResolveCivilHandoffUTC(2026, time.March, 29, 0, 0, beirut)
		wantBeirutMidnight := time.Date(2026, time.March, 28, 22, 0, 0, 0, time.UTC)
		if !gotBeirutMidnight.Equal(wantBeirutMidnight) {
			t.Fatalf("Asia/Beirut 2026-03-29 00:00 = %s (local %s), want %s (2026-03-29T01:00:00+03:00)",
				gotBeirutMidnight.Format(time.RFC3339), gotBeirutMidnight.In(beirut).Format(time.RFC3339), wantBeirutMidnight.Format(time.RFC3339))
		}
		if local := gotBeirutMidnight.In(beirut); local.Day() != 29 || local.Hour() != 1 || local.Minute() != 0 {
			t.Fatalf("Asia/Beirut local = %s, want 2026-03-29 01:00", local.Format(time.RFC3339))
		}
	})
}

func TestBuildScheduleTimeline_VersionedMembersAndOverrides(t *testing.T) {
	spec, err := ParseOncallRotationSpec("UTC", "2026-06-01", "09:00", 1)
	if err != nil {
		t.Fatal(err)
	}
	day1 := time.Date(2026, time.June, 1, 9, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, time.June, 2, 9, 0, 0, 0, time.UTC)
	day3 := time.Date(2026, time.June, 3, 9, 0, 0, 0, time.UTC)
	day4 := time.Date(2026, time.June, 4, 9, 0, 0, 0, time.UTC)

	// Version 1 [epoch, day3): [user 10, user 20]
	// Version 2 [day3, NULL):  [user 20, user 30, user 40] (user 10 removed at day3 handoff!)
	members := []model.OncallRotationMember{
		{ID: 1, Position: 0, UserID: 10, DisplayName: "Alice", EffectiveFrom: time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC), EffectiveTo: &day3},
		{ID: 2, Position: 1, UserID: 20, DisplayName: "Bob", EffectiveFrom: time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC), EffectiveTo: &day3},
		{ID: 3, Position: 0, UserID: 20, DisplayName: "Bob", EffectiveFrom: day3, EffectiveTo: nil},
		{ID: 4, Position: 1, UserID: 30, DisplayName: "Carol", EffectiveFrom: day3, EffectiveTo: nil},
		{ID: 5, Position: 2, UserID: 40, DisplayName: "Dave", EffectiveFrom: day3, EffectiveTo: nil},
	}

	// Half-open override on day2 from 12:00Z to 16:00Z by Carol (30).
	ovStart := time.Date(2026, time.June, 2, 12, 0, 0, 0, time.UTC)
	ovEnd := time.Date(2026, time.June, 2, 16, 0, 0, 0, time.UTC)
	overrides := []model.OncallOverride{
		{ID: 77, UserID: 30, DisplayName: "Carol", StartsAt: ovStart, EndsAt: ovEnd},
	}

	segs, err := BuildScheduleTimeline(spec, members, overrides, day1, day4)
	if err != nil {
		t.Fatalf("BuildScheduleTimeline: %v", err)
	}
	// Expected:
	// 0: [day1, day2) user 10 (rotation, v1 slot 0)
	// 1: [day2, 12:00) user 20 (rotation, v1 slot 1)
	// 2: [12:00, 16:00) user 30 (override #77)
	// 3: [16:00, day3) user 20 (rotation, v1 slot 1)
	// 4: [day3, day4) user 40 (rotation, v2 shift index 2 % 3 = 2 -> Dave!)
	if len(segs) != 5 {
		t.Fatalf("segments len = %d, want 5: %+v", len(segs), segs)
	}
	if segs[0].UserID != 10 || segs[0].Source != model.OncallSourceRotation || !segs[0].EndsAt.Equal(day2) {
		t.Fatalf("seg 0 = %+v, want historical user 10 ending at day2 untouched by v2", segs[0])
	}
	if segs[1].UserID != 20 || !segs[1].StartsAt.Equal(day2) || !segs[1].EndsAt.Equal(ovStart) {
		t.Fatalf("seg 1 = %+v, want user 20 from day2 to override start", segs[1])
	}
	if segs[2].UserID != 30 || segs[2].Source != model.OncallSourceOverride || segs[2].OverrideID == nil || *segs[2].OverrideID != 77 {
		t.Fatalf("seg 2 = %+v, want override 77 by user 30", segs[2])
	}
	if segs[3].UserID != 20 || !segs[3].StartsAt.Equal(ovEnd) || !segs[3].EndsAt.Equal(day3) {
		t.Fatalf("seg 3 = %+v, want user 20 after override", segs[3])
	}
	if segs[4].UserID != 40 || segs[4].Source != model.OncallSourceRotation {
		t.Fatalf("seg 4 = %+v, want v2 user 40 at shift index 2", segs[4])
	}

	// Half-open boundary test: at ovEnd exact instant, override is ENDED -> back to user 20!
	curAtEnd, _ := ResolveCurrentOnCall(spec, members, overrides, ovEnd)
	if curAtEnd == nil || curAtEnd.UserID != 20 || curAtEnd.Source != model.OncallSourceRotation {
		t.Fatalf("at exact override end %s got %+v, want rotation user 20", ovEnd, curAtEnd)
	}
	// At ovStart exact instant, override is ACTIVE -> user 30!
	curAtStart, _ := ResolveCurrentOnCall(spec, members, overrides, ovStart)
	if curAtStart == nil || curAtStart.UserID != 30 || curAtStart.Source != model.OncallSourceOverride {
		t.Fatalf("at exact override start %s got %+v, want override user 30", ovStart, curAtStart)
	}
}
