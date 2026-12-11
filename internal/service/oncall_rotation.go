package service

import (
	"fmt"
	"sort"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// OncallRotationSpec captures the immutable civil-time parameters required to
// compute shift boundaries and rotation slot indices without ever dividing
// time.Duration by 24h ([W2-P0-1]).
type OncallRotationSpec struct {
	Location        *time.Location
	StartYear       int
	StartMonth      time.Month
	StartDay        int
	HandoffHour     int
	HandoffMinute   int
	ShiftLengthDays int
}

// ParseOncallRotationSpec parses validated schedule fields into an OncallRotationSpec.
func ParseOncallRotationSpec(timezone, rotationStartDate, handoffTime string, shiftLengthDays uint32) (OncallRotationSpec, error) {
	_, loc, err := model.ValidateIANAName(timezone)
	if err != nil {
		return OncallRotationSpec{}, err
	}
	_, y, m, d, err := model.ValidateRotationStartDate(rotationStartDate)
	if err != nil {
		return OncallRotationSpec{}, err
	}
	_, hh, mm, err := model.ValidateHandoffTime(handoffTime)
	if err != nil {
		return OncallRotationSpec{}, err
	}
	if err := model.ValidateShiftLengthDays(shiftLengthDays); err != nil {
		return OncallRotationSpec{}, err
	}
	return OncallRotationSpec{
		Location:        loc,
		StartYear:       y,
		StartMonth:      m,
		StartDay:        d,
		HandoffHour:     hh,
		HandoffMinute:   mm,
		ShiftLengthDays: int(shiftLengthDays),
	}, nil
}

// CivilDaysBetween returns the exact count of civil calendar days from
// (startY, startM, startD) to (curY, curM, curD). UTC calendar dates have no
// DST, so every day is strictly 86,400 seconds including leap days (Feb 29).
func CivilDaysBetween(startY int, startM time.Month, startD, curY int, curM time.Month, curD int) int64 {
	startUTC := time.Date(startY, startM, startD, 0, 0, 0, 0, time.UTC)
	curUTC := time.Date(curY, curM, curD, 0, 0, 0, 0, time.UTC)
	return int64(curUTC.Sub(startUTC) / (24 * time.Hour))
}

// ResolveCivilHandoffUTC resolves a local civil wall time (year, month, day,
// hour, minute) in loc into a deterministic UTC instant ([W2-P0-1]):
//   - Spring-forward nonexistent wall time (e.g. America/New_York 2026-03-08 02:30):
//     interpreted against the pre-transition offset, normalizing forward by the
//     DST gap (02:30 EST -> 03:30 EDT = 07:30Z).
//   - Fall-back ambiguous wall time (e.g. America/New_York 2026-11-01 01:30):
//     ALWAYS resolves deterministically to the EARLIER UTC instant (01:30 EDT = 05:30Z).
func ResolveCivilHandoffUTC(year int, month time.Month, day int, hour, minute int, loc *time.Location) time.Time {
	cand := time.Date(year, month, day, hour, minute, 0, 0, loc)
	cy, cm, cd := cand.Date()
	ch, cmin, _ := cand.Clock()

	if cy == year && cm == month && cd == day && ch == hour && cmin == minute {
		// Wall time exists in loc. Check whether it falls inside a fall-back overlap
		// where cand landed on the second (standard-time) occurrence.
		zoneStart, _ := cand.ZoneBounds()
		if !zoneStart.IsZero() {
			_, offsetCand := cand.Zone()
			_, offsetBefore := zoneStart.Add(-time.Second).Zone()
			if offsetBefore > offsetCand {
				jump := time.Duration(offsetBefore-offsetCand) * time.Second
				earlier := cand.Add(-jump).In(loc)
				ey, em, ed := earlier.Date()
				eh, emin, _ := earlier.Clock()
				if ey == year && em == month && ed == day && eh == hour && emin == minute {
					return earlier.UTC()
				}
			}
		}
		return cand.UTC()
	}

	// Nonexistent wall time inside a spring-forward gap: derive the pre-gap
	// zone offset from 1 second before local midnight (dayStart.Add(-time.Second))
	// rather than normalized dayStart so midnight-DST transitions (e.g.
	// America/Santiago or Asia/Beirut jumping 00:00 -> 01:00) resolve cleanly to
	// 01:00 local time on the transition day instead of the previous evening.
	dayStart := time.Date(year, month, day, 0, 0, 0, 0, loc)
	preProbe := dayStart.Add(-time.Second)
	_, offsetPre := preProbe.Zone()
	if _, zoneEnd := preProbe.ZoneBounds(); !zoneEnd.IsZero() {
		// Use the offset immediately prior to the forward transition.
		_, offsetBeforeJump := zoneEnd.Add(-time.Second).Zone()
		offsetPre = offsetBeforeJump
	}
	utcWall := time.Date(year, month, day, hour, minute, 0, 0, time.UTC)
	return utcWall.Add(-time.Duration(offsetPre) * time.Second).UTC()
}

// ShiftWindow captures one civil-time rotation shift [StartUTC, EndUTC).
type ShiftWindow struct {
	Index    int64
	StartUTC time.Time
	EndUTC   time.Time
}

// RotationStartUTC returns the exact UTC instant of shift 0's start boundary.
func (s OncallRotationSpec) RotationStartUTC() time.Time {
	return ResolveCivilHandoffUTC(s.StartYear, s.StartMonth, s.StartDay, s.HandoffHour, s.HandoffMinute, s.Location)
}

// ShiftWindowForIndex returns the exact [StartUTC, EndUTC) boundaries for shiftIndex
// using calendar AddDate(0, 0, n) so DST 23h/25h days and Feb-29 leap days stay exact.
func (s OncallRotationSpec) ShiftWindowForIndex(shiftIndex int64) ShiftWindow {
	baseDate := time.Date(s.StartYear, s.StartMonth, s.StartDay, 0, 0, 0, 0, time.UTC)
	startDate := baseDate.AddDate(0, 0, int(shiftIndex)*s.ShiftLengthDays)
	endDate := baseDate.AddDate(0, 0, int(shiftIndex+1)*s.ShiftLengthDays)
	sy, sm, sd := startDate.Date()
	ey, em, ed := endDate.Date()
	return ShiftWindow{
		Index:    shiftIndex,
		StartUTC: ResolveCivilHandoffUTC(sy, sm, sd, s.HandoffHour, s.HandoffMinute, s.Location),
		EndUTC:   ResolveCivilHandoffUTC(ey, em, ed, s.HandoffHour, s.HandoffMinute, s.Location),
	}
}

// ShiftWindowAt resolves the shift window containing instant atUTC.
// Returns ok=false if atUTC is strictly before RotationStartUTC().
func (s OncallRotationSpec) ShiftWindowAt(atUTC time.Time) (ShiftWindow, bool) {
	at := atUTC.UTC()
	if at.Before(s.RotationStartUTC()) {
		return ShiftWindow{}, false
	}

	local := at.In(s.Location)
	ly, lm, ld := local.Date()
	todayHandoff := ResolveCivilHandoffUTC(ly, lm, ld, s.HandoffHour, s.HandoffMinute, s.Location)

	effDate := time.Date(ly, lm, ld, 0, 0, 0, 0, time.UTC)
	if at.Before(todayHandoff) {
		effDate = effDate.AddDate(0, 0, -1)
	}
	ey, em, ed := effDate.Date()
	deltaDays := CivilDaysBetween(s.StartYear, s.StartMonth, s.StartDay, ey, em, ed)
	if deltaDays < 0 {
		return ShiftWindow{}, false
	}

	idx := deltaDays / int64(s.ShiftLengthDays)
	win := s.ShiftWindowForIndex(idx)
	// Guard rare midnight/DST boundary edge cases with at most one step adjustment.
	for at.Before(win.StartUTC) && idx > 0 {
		idx--
		win = s.ShiftWindowForIndex(idx)
	}
	for !at.Before(win.EndUTC) {
		idx++
		win = s.ShiftWindowForIndex(idx)
	}
	return win, true
}

// NextHandoffAfter returns the next scheduled shift handoff strictly after atUTC.
// When atUTC is before rotation start, it returns RotationStartUTC().
func (s OncallRotationSpec) NextHandoffAfter(atUTC time.Time) time.Time {
	at := atUTC.UTC()
	start := s.RotationStartUTC()
	if at.Before(start) {
		return start
	}
	win, ok := s.ShiftWindowAt(at)
	if !ok {
		return start
	}
	return win.EndUTC
}

// MembersEffectiveAt filters versioned rotation members active at instant atUTC
// (`effective_from <= atUTC && (effective_to == nil || effective_to > atUTC)`),
// sorted deterministically by position ascending.
func MembersEffectiveAt(allMembers []model.OncallRotationMember, atUTC time.Time) []model.OncallRotationMember {
	at := atUTC.UTC()
	out := make([]model.OncallRotationMember, 0)
	for _, m := range allMembers {
		if m.EffectiveFrom.UTC().After(at) {
			continue
		}
		if m.EffectiveTo != nil && !m.EffectiveTo.UTC().After(at) {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Position != out[j].Position {
			return out[i].Position < out[j].Position
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// BuildScheduleTimeline computes exact half-open UTC [from, to) on-call segments
// combining civil-time shifts, versioned member rosters effective at each shift
// start, and non-overlapping UTC overrides.
func BuildScheduleTimeline(
	spec OncallRotationSpec,
	allMembers []model.OncallRotationMember,
	overrides []model.OncallOverride,
	fromUTC, toUTC time.Time,
) ([]model.OncallTimelineSegment, error) {
	from := fromUTC.UTC()
	to := toUTC.UTC()
	if !to.After(from) {
		return nil, fmt.Errorf("timeline 'to' must be after 'from'")
	}
	baseSegments := buildBaseRotationSegments(spec, allMembers, from, to)
	return applyOverridesToSegments(baseSegments, overrides, from, to), nil
}

// ResolveEffectiveSpecVersion returns the parsed OncallRotationSpec active at
// instant atUTC along with its optional EffectiveTo cutover boundary.
func ResolveEffectiveSpecVersion(
	specVersions []model.OncallScheduleSpecVersion,
	fallback model.OncallSchedule,
	atUTC time.Time,
) (OncallRotationSpec, *time.Time, error) {
	at := atUTC.UTC()
	var matched *model.OncallScheduleSpecVersion
	for i := range specVersions {
		v := &specVersions[i]
		if v.EffectiveFrom.UTC().After(at) {
			continue
		}
		if v.EffectiveTo != nil && !v.EffectiveTo.UTC().After(at) {
			continue
		}
		if matched == nil || v.EffectiveFrom.UTC().After(matched.EffectiveFrom.UTC()) {
			matched = v
		}
	}
	if matched != nil {
		spec, err := ParseOncallRotationSpec(matched.Timezone, matched.RotationStartDate, matched.HandoffTime, matched.ShiftLengthDays)
		if err != nil {
			return OncallRotationSpec{}, nil, err
		}
		return spec, matched.EffectiveTo, nil
	}
	spec, err := ParseOncallRotationSpec(fallback.Timezone, fallback.RotationStartDate, fallback.HandoffTime, fallback.ShiftLengthDays)
	return spec, nil, err
}

// BuildVersionedScheduleTimeline computes exact half-open UTC [from, to) segments
// across effective-dated spec versions so historical timelines are never rewritten
// when timezone, start date, handoff time, or shift length are edited ([W1-P0-12]).
func BuildVersionedScheduleTimeline(
	specVersions []model.OncallScheduleSpecVersion,
	fallbackSpec OncallRotationSpec,
	allMembers []model.OncallRotationMember,
	overrides []model.OncallOverride,
	fromUTC, toUTC time.Time,
) ([]model.OncallTimelineSegment, error) {
	from := fromUTC.UTC()
	to := toUTC.UTC()
	if !to.After(from) {
		return nil, fmt.Errorf("timeline 'to' must be after 'from'")
	}
	if len(specVersions) == 0 {
		return BuildScheduleTimeline(fallbackSpec, allMembers, overrides, from, to)
	}
	versions := append([]model.OncallScheduleSpecVersion(nil), specVersions...)
	sort.Slice(versions, func(i, j int) bool {
		if !versions[i].EffectiveFrom.Equal(versions[j].EffectiveFrom) {
			return versions[i].EffectiveFrom.Before(versions[j].EffectiveFrom)
		}
		return versions[i].ID < versions[j].ID
	})

	var baseSegments []model.OncallTimelineSegment
	for _, v := range versions {
		vFrom := v.EffectiveFrom.UTC()
		if vFrom.Before(from) {
			vFrom = from
		}
		vTo := to
		if v.EffectiveTo != nil && v.EffectiveTo.UTC().Before(vTo) {
			vTo = v.EffectiveTo.UTC()
		}
		if !vTo.After(vFrom) {
			continue
		}
		vSpec, err := ParseOncallRotationSpec(v.Timezone, v.RotationStartDate, v.HandoffTime, v.ShiftLengthDays)
		if err != nil {
			return nil, err
		}
		segs := buildBaseRotationSegments(vSpec, allMembers, vFrom, vTo)
		baseSegments = append(baseSegments, segs...)
	}
	return applyOverridesToSegments(baseSegments, overrides, from, to), nil
}

// ResolveVersionedCurrentOnCall evaluates who is on call at instant atUTC using
// the spec version effective at atUTC (falling back to fallbackSpec when empty).
func ResolveVersionedCurrentOnCall(
	specVersions []model.OncallScheduleSpecVersion,
	fallbackSpec OncallRotationSpec,
	allMembers []model.OncallRotationMember,
	overrides []model.OncallOverride,
	atUTC time.Time,
) (*model.OncallTimelineSegment, *time.Time) {
	at := atUTC.UTC()
	activeSpec := fallbackSpec
	var specEnd *time.Time
	for i := range specVersions {
		v := &specVersions[i]
		if v.EffectiveFrom.UTC().After(at) {
			continue
		}
		if v.EffectiveTo != nil && !v.EffectiveTo.UTC().After(at) {
			continue
		}
		if parsed, err := ParseOncallRotationSpec(v.Timezone, v.RotationStartDate, v.HandoffTime, v.ShiftLengthDays); err == nil {
			activeSpec = parsed
			specEnd = v.EffectiveTo
		}
	}
	seg, nextHandoff := ResolveCurrentOnCall(activeSpec, allMembers, overrides, at)
	if specEnd != nil {
		cut := specEnd.UTC()
		if nextHandoff == nil || cut.Before(*nextHandoff) {
			cp := cut
			nextHandoff = &cp
		}
		if seg != nil && seg.Source == model.OncallSourceRotation && seg.EndsAt.After(cut) {
			seg.EndsAt = cut
		}
	}
	return seg, nextHandoff
}

func buildBaseRotationSegments(
	spec OncallRotationSpec,
	allMembers []model.OncallRotationMember,
	from, to time.Time,
) []model.OncallTimelineSegment {
	rotStart := spec.RotationStartUTC()
	cursor := from
	if cursor.Before(rotStart) {
		cursor = rotStart
	}

	var baseSegments []model.OncallTimelineSegment
	if cursor.Before(to) {
		win, ok := spec.ShiftWindowAt(cursor)
		if ok {
			for idx := win.Index; ; idx++ {
				w := spec.ShiftWindowForIndex(idx)
				if !w.StartUTC.Before(to) {
					break
				}
				if !w.EndUTC.After(from) {
					continue
				}
				segStart := w.StartUTC
				if segStart.Before(from) {
					segStart = from
				}
				segEnd := w.EndUTC
				if segEnd.After(to) {
					segEnd = to
				}
				if !segEnd.After(segStart) {
					continue
				}
				// Evaluate roster version at the shift's start instant so a member edit
				// taking effect at a later handoff never rewrites this shift ([W2-P0-2]).
				roster := MembersEffectiveAt(allMembers, w.StartUTC)
				if len(roster) == 0 {
					continue
				}
				slot := int(w.Index % int64(len(roster)))
				if slot < 0 {
					slot += len(roster)
				}
				chosen := roster[slot]
				baseSegments = append(baseSegments, model.OncallTimelineSegment{
					UserID:      chosen.UserID,
					DisplayName: chosen.DisplayName,
					Source:      model.OncallSourceRotation,
					StartsAt:    segStart,
					EndsAt:      segEnd,
				})
			}
		}
	}
	return baseSegments
}

func applyOverridesToSegments(
	baseSegments []model.OncallTimelineSegment,
	overrides []model.OncallOverride,
	from, to time.Time,
) []model.OncallTimelineSegment {
	// Overlay half-open overrides [StartsAt, EndsAt), splitting or replacing underlying rotation spans.
	relevantOverrides := make([]model.OncallOverride, 0, len(overrides))
	for _, ov := range overrides {
		if !ov.EndsAt.UTC().After(from) || !ov.StartsAt.UTC().Before(to) {
			continue
		}
		relevantOverrides = append(relevantOverrides, ov)
	}
	if len(relevantOverrides) == 0 {
		if baseSegments == nil {
			return []model.OncallTimelineSegment{}
		}
		return baseSegments
	}
	sort.Slice(relevantOverrides, func(i, j int) bool {
		if !relevantOverrides[i].StartsAt.Equal(relevantOverrides[j].StartsAt) {
			return relevantOverrides[i].StartsAt.Before(relevantOverrides[j].StartsAt)
		}
		return relevantOverrides[i].ID < relevantOverrides[j].ID
	})

	segments := baseSegments
	for _, ov := range relevantOverrides {
		ovStart := ov.StartsAt.UTC()
		if ovStart.Before(from) {
			ovStart = from
		}
		ovEnd := ov.EndsAt.UTC()
		if ovEnd.After(to) {
			ovEnd = to
		}
		if !ovEnd.After(ovStart) {
			continue
		}
		next := make([]model.OncallTimelineSegment, 0, len(segments)+2)
		for _, seg := range segments {
			if !seg.EndsAt.After(ovStart) || !seg.StartsAt.Before(ovEnd) {
				next = append(next, seg)
				continue
			}
			if seg.StartsAt.Before(ovStart) {
				left := seg
				left.EndsAt = ovStart
				next = append(next, left)
			}
			if seg.EndsAt.After(ovEnd) {
				right := seg
				right.StartsAt = ovEnd
				next = append(next, right)
			}
		}
		ovID := ov.ID
		next = append(next, model.OncallTimelineSegment{
			UserID:      ov.UserID,
			DisplayName: ov.DisplayName,
			Source:      model.OncallSourceOverride,
			OverrideID:  &ovID,
			StartsAt:    ovStart,
			EndsAt:      ovEnd,
		})
		segments = next
	}

	sort.Slice(segments, func(i, j int) bool {
		if !segments[i].StartsAt.Equal(segments[j].StartsAt) {
			return segments[i].StartsAt.Before(segments[j].StartsAt)
		}
		return segments[i].EndsAt.Before(segments[j].EndsAt)
	})
	if segments == nil {
		return []model.OncallTimelineSegment{}
	}
	return segments
}

// ResolveCurrentOnCall determines who is on call at instant atUTC along with the
// exact shift or override boundaries and next scheduled rotation handoff.
func ResolveCurrentOnCall(
	spec OncallRotationSpec,
	allMembers []model.OncallRotationMember,
	overrides []model.OncallOverride,
	atUTC time.Time,
) (*model.OncallTimelineSegment, *time.Time) {
	at := atUTC.UTC()
	nextHandoff := spec.NextHandoffAfter(at)

	// Overrides take precedence over rotation when at ∈ [StartsAt, EndsAt).
	for _, ov := range overrides {
		s := ov.StartsAt.UTC()
		e := ov.EndsAt.UTC()
		if !at.Before(s) && at.Before(e) {
			ovID := ov.ID
			return &model.OncallTimelineSegment{
				UserID:      ov.UserID,
				DisplayName: ov.DisplayName,
				Source:      model.OncallSourceOverride,
				OverrideID:  &ovID,
				StartsAt:    s,
				EndsAt:      e,
			}, &nextHandoff
		}
	}

	win, ok := spec.ShiftWindowAt(at)
	if !ok {
		return nil, &nextHandoff
	}
	roster := MembersEffectiveAt(allMembers, win.StartUTC)
	if len(roster) == 0 {
		return nil, &nextHandoff
	}
	slot := int(win.Index % int64(len(roster)))
	if slot < 0 {
		slot += len(roster)
	}
	chosen := roster[slot]
	return &model.OncallTimelineSegment{
		UserID:      chosen.UserID,
		DisplayName: chosen.DisplayName,
		Source:      model.OncallSourceRotation,
		StartsAt:    win.StartUTC,
		EndsAt:      win.EndUTC,
	}, &nextHandoff
}
