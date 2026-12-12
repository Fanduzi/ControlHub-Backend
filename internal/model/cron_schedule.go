package model

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	MaxCronExprLen                = 100
	cronSearchHorizonYears        = 5
	cronCadenceSampleCount        = 128
	cronMinuteMaskFull     uint64 = (uint64(1) << 60) - 1
	cronHourMaskFull       uint32 = (uint32(1) << 24) - 1
	cronDOMMaskFull        uint32 = ((uint32(1) << 31) - 1) << 1
	cronMonthMaskFull      uint16 = ((uint16(1) << 12) - 1) << 1
	cronDOWMaskFull        uint8  = (uint8(1) << 7) - 1
)

// CronSchedule is a parsed, immutable standard 5-field POSIX cron schedule
// (minute hour day-of-month month day-of-week) evaluated in an explicit IANA
// timezone with DST-safe civil-time semantics (ADR-4 / W1-P0-4).
type CronSchedule struct {
	expr       string
	minuteMask uint64 // bits 0..59
	hourMask   uint32 // bits 0..23
	domMask    uint32 // bits 1..31
	monthMask  uint16 // bits 1..12
	dowMask    uint8  // bits 0..6 (Sunday=0)
	domWild    bool
	dowWild    bool
}

// ParseCronSchedule parses a strict 5-field POSIX cron expression.
// Rejects seconds, @-macros (@every/@daily), ?, L, W, #, non-ASCII, and >100 chars.
func ParseCronSchedule(raw string) (CronSchedule, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > MaxCronExprLen {
		return CronSchedule{}, fmt.Errorf("cronExpr must be between 1 and %d ASCII characters", MaxCronExprLen)
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c < 0x20 || c > 0x7e {
			return CronSchedule{}, errors.New("cronExpr must contain printable ASCII characters only")
		}
		if c == '@' || c == '?' || c == 'L' || c == 'l' || c == 'W' || c == 'w' || c == '#' {
			return CronSchedule{}, errors.New("cronExpr supports standard 5-field POSIX syntax only (no @-macros, ?, L, W, or #)")
		}
	}

	fields := strings.Fields(trimmed)
	if len(fields) != 5 {
		return CronSchedule{}, errors.New("cronExpr must have exactly 5 fields: minute hour day-of-month month day-of-week")
	}

	minMask, _, err := parseCronField(fields[0], 0, 59, false)
	if err != nil {
		return CronSchedule{}, fmt.Errorf("invalid minute field: %w", err)
	}
	hourMask, _, err := parseCronField(fields[1], 0, 23, false)
	if err != nil {
		return CronSchedule{}, fmt.Errorf("invalid hour field: %w", err)
	}
	domMask, domWild, err := parseCronField(fields[2], 1, 31, false)
	if err != nil {
		return CronSchedule{}, fmt.Errorf("invalid day-of-month field: %w", err)
	}
	monthMask, _, err := parseCronField(fields[3], 1, 12, false)
	if err != nil {
		return CronSchedule{}, fmt.Errorf("invalid month field: %w", err)
	}
	dowMask, dowWild, err := parseCronField(fields[4], 0, 7, true)
	if err != nil {
		return CronSchedule{}, fmt.Errorf("invalid day-of-week field: %w", err)
	}

	return CronSchedule{
		expr:       strings.Join(fields, " "),
		minuteMask: minMask,
		hourMask:   uint32(hourMask),
		domMask:    uint32(domMask),
		monthMask:  uint16(monthMask),
		dowMask:    uint8(dowMask),
		domWild:    domWild,
		dowWild:    dowWild,
	}, nil
}

// String returns the canonical single-space-normalized 5-field expression.
func (s CronSchedule) String() string {
	return s.expr
}

// Next returns the next strictly future UTC occurrence (> after) evaluated in
// civil time of loc within a bounded 5-year horizon.
//
// DST semantics:
//   - Spring-forward non-existent civil times (e.g. 02:30 during a 02:00->03:00
//     jump) are skipped cleanly without looping.
//   - Fall-back ambiguous civil times (e.g. 01:30 occurring twice) fire ONCE at
//     the earlier UTC instant and never double-fire on the repeated hour.
func (s CronSchedule) Next(after time.Time, loc *time.Location) (time.Time, error) {
	if loc == nil {
		loc = time.UTC
	}
	afterUTC := after.UTC()
	limitUTC := afterUTC.AddDate(cronSearchHorizonYears, 0, 0)

	// Start at the civil minute of after.In(loc). Even if after is inside the
	// second (standard-time) copy of a fall-back hour, canonicalCivilInstant
	// checks t.After(afterUTC) against the earlier UTC instant so repeated slots
	// never double-fire.
	startLocal := afterUTC.In(loc)
	y, m, d := startLocal.Date()
	hour, minute := startLocal.Hour(), startLocal.Minute()

	// Advance one civil minute if after is on an exact minute boundary or later
	// within this minute, UNLESS this exact civil minute is ambiguous and we
	// haven't passed its canonical instant yet (impossible since canonical is
	// the earliest instant of that civil minute, so <= afterUTC already).
	minute++
	if minute >= 60 {
		minute = 0
		hour++
		if hour >= 24 {
			hour = 0
			y, m, d = nextCivilDate(y, m, d)
		}
	}

	limitYear := limitUTC.In(loc).Year() + 1

	for y <= limitYear {
		if (s.monthMask & (uint16(1) << uint(m))) == 0 {
			m++
			if m > time.December {
				m = time.January
				y++
			}
			d = 1
			hour = 0
			minute = 0
			continue
		}

		daysInMonth := civilDaysInMonth(y, m)
		if d > daysInMonth {
			m++
			if m > time.December {
				m = time.January
				y++
			}
			d = 1
			hour = 0
			minute = 0
			continue
		}

		if !s.matchesDay(y, m, d) {
			d++
			hour = 0
			minute = 0
			continue
		}

		if (s.hourMask & (uint32(1) << uint(hour))) == 0 {
			hour++
			minute = 0
			if hour >= 24 {
				hour = 0
				d++
			}
			continue
		}

		if (s.minuteMask & (uint64(1) << uint(minute))) == 0 {
			minute++
			if minute >= 60 {
				minute = 0
				hour++
				if hour >= 24 {
					hour = 0
					d++
				}
			}
			continue
		}

		if instant, ok := canonicalCivilInstant(y, m, d, hour, minute, loc); ok {
			instantUTC := instant.UTC().Truncate(time.Microsecond)
			if instantUTC.After(limitUTC) {
				return time.Time{}, errors.New("cronExpr has no valid occurrence within 5 years")
			}
			if instantUTC.After(afterUTC) {
				return instantUTC, nil
			}
		}

		// Either non-existent spring-forward slot or canonical instant <= afterUTC.
		minute++
		if minute >= 60 {
			minute = 0
			hour++
			if hour >= 24 {
				hour = 0
				d++
			}
		}
	}

	return time.Time{}, errors.New("cronExpr has no valid occurrence within 5 years")
}

// NextMinCadence returns the next strictly future UTC occurrence (> after)
// evaluated in loc that is also at least minInterval after prevSlot (when
// prevSlot is non-zero and minInterval > 0). This enforces the runtime minimum
// cadence floor even across future DST spring-forward transitions.
func (s CronSchedule) NextMinCadence(after, prevSlot time.Time, loc *time.Location, minInterval time.Duration) (time.Time, error) {
	next, err := s.Next(after, loc)
	if err != nil {
		return time.Time{}, err
	}
	if minInterval <= 0 || prevSlot.IsZero() {
		return next, nil
	}
	minAllowed := prevSlot.UTC().Add(minInterval)
	for next.Before(minAllowed) {
		next, err = s.Next(next, loc)
		if err != nil {
			return time.Time{}, err
		}
	}
	return next, nil
}

// ValidateMinCadence verifies that the schedule produces at least one valid
// occurrence within the 5-year horizon (rejecting impossible dates like Feb 31)
// and that consecutive occurrences are separated by at least minInterval across:
//  1. O(1) static minute-mask and consecutive-hour (including 23->00) wraparound,
//  2. the next 128 ticks from now, and
//  3. every DST transition window in the next 366 days for loc.
func (s CronSchedule) ValidateMinCadence(minInterval time.Duration, loc *time.Location, now time.Time) error {
	if loc == nil {
		loc = time.UTC
	}
	nowUTC := now.UTC()
	prev, err := s.Next(nowUTC, loc)
	if err != nil {
		return err
	}
	if minInterval <= 0 {
		return nil
	}
	if err := s.validateStaticMinuteMaskCadence(minInterval); err != nil {
		return err
	}
	for i := 1; i < cronCadenceSampleCount; i++ {
		next, err := s.Next(prev, loc)
		if err != nil {
			// Rare schedules (e.g. Feb 29 every 4 years) only fit 1..2 times in 5y;
			// any gap >= 4y clearly satisfies all minute-scale cadence floors.
			return nil
		}
		if gap := next.Sub(prev); gap < minInterval {
			return fmt.Errorf("cronExpr cadence (%s) is shorter than minimum allowed interval (%s)", gap, minInterval)
		}
		prev = next
	}
	// Check every DST offset transition in the upcoming 366 days so spring-forward
	// gaps (e.g. 01:59 -> 03:00 in America/New_York = 60s) beyond the 128-tick
	// prefix are also rejected at schedule validation time.
	if err := s.validateDSTTransitionCadence(minInterval, loc, nowUTC); err != nil {
		return err
	}
	return nil
}

func (s CronSchedule) validateStaticMinuteMaskCadence(minInterval time.Duration) error {
	minGapMinutes := int((minInterval + time.Minute - 1) / time.Minute)
	if minGapMinutes <= 1 {
		return nil
	}
	firstMin, lastMin, prevMin := -1, -1, -1
	for m := 0; m < 60; m++ {
		if (s.minuteMask & (uint64(1) << uint(m))) == 0 {
			continue
		}
		if firstMin == -1 {
			firstMin = m
		}
		if prevMin != -1 && (m-prevMin) < minGapMinutes {
			return fmt.Errorf("cronExpr cadence (%s) is shorter than minimum allowed interval (%s)",
				time.Duration(m-prevMin)*time.Minute, minInterval)
		}
		prevMin = m
		lastMin = m
	}
	if firstMin == -1 || lastMin == -1 {
		return nil
	}
	wrapGap := (60 - lastMin) + firstMin
	if wrapGap >= minGapMinutes {
		return nil
	}
	// Check consecutive same-day hours h -> h+1.
	for h := 0; h < 23; h++ {
		if (s.hourMask&(uint32(1)<<uint(h))) != 0 && (s.hourMask&(uint32(1)<<uint(h+1))) != 0 {
			return fmt.Errorf("cronExpr cadence (%s) across hour boundary is shorter than minimum allowed interval (%s)",
				time.Duration(wrapGap)*time.Minute, minInterval)
		}
	}
	// Check midnight wraparound 23:lastMin -> 00:firstMin when consecutive days can match.
	if (s.hourMask&(uint32(1)<<23)) != 0 && (s.hourMask&1) != 0 && s.hasConsecutiveMatchingDays() {
		return fmt.Errorf("cronExpr cadence (%s) across midnight boundary is shorter than minimum allowed interval (%s)",
			time.Duration(wrapGap)*time.Minute, minInterval)
	}
	return nil
}

func (s CronSchedule) hasConsecutiveMatchingDays() bool {
	// Check across a 400-day span covering leap/non-leap month boundaries.
	base := time.Date(2024, time.January, 1, 12, 0, 0, 0, time.UTC)
	prevMatched := false
	for i := 0; i < 400; i++ {
		cur := base.AddDate(0, 0, i)
		y, m, d := cur.Date()
		matched := (s.monthMask&(uint16(1)<<uint(m))) != 0 && s.matchesDay(y, m, d)
		if matched && prevMatched {
			return true
		}
		prevMatched = matched
	}
	return false
}

func (s CronSchedule) validateDSTTransitionCadence(minInterval time.Duration, loc *time.Location, nowUTC time.Time) error {
	if loc == nil || loc == time.UTC {
		return nil
	}
	dayStart := nowUTC.Truncate(24 * time.Hour)
	_, prevOff := dayStart.In(loc).Zone()
	for i := 1; i <= 366; i++ {
		cur := dayStart.AddDate(0, 0, i)
		_, curOff := cur.In(loc).Zone()
		if curOff != prevOff {
			// Inspect consecutive ticks across [cur-24h, cur+24h].
			winStart := cur.Add(-24 * time.Hour)
			winEnd := cur.Add(24 * time.Hour)
			p, err := s.Next(winStart, loc)
			for err == nil && !p.After(winEnd) {
				n, nErr := s.Next(p, loc)
				if nErr != nil {
					break
				}
				if gap := n.Sub(p); gap < minInterval {
					return fmt.Errorf("cronExpr cadence (%s) across DST transition is shorter than minimum allowed interval (%s)", gap, minInterval)
				}
				p = n
			}
		}
		prevOff = curOff
	}
	return nil
}

func (s CronSchedule) matchesDay(y int, m time.Month, d int) bool {
	domMatch := (s.domMask & (uint32(1) << uint(d))) != 0
	// Weekday depends only on the civil calendar date (independent of timezone).
	wd := time.Date(y, m, d, 12, 0, 0, 0, time.UTC).Weekday()
	dowMatch := (s.dowMask & (uint8(1) << uint(wd))) != 0

	switch {
	case s.domWild && s.dowWild:
		return true
	case s.domWild:
		return dowMatch
	case s.dowWild:
		return domMatch
	default:
		// Standard POSIX cron: when both DOM and DOW are restricted, either matches.
		return domMatch || dowMatch
	}
}

// canonicalCivilInstant resolves civil (y, m, d, h, min) in loc.
// Returns (zero, false) if that civil time does not exist due to a DST spring-forward.
// If that civil time occurs twice due to a DST fall-back, returns the EARLIER UTC instant.
func canonicalCivilInstant(y int, m time.Month, d, hour, minute int, loc *time.Location) (time.Time, bool) {
	t := time.Date(y, m, d, hour, minute, 0, 0, loc)
	ty, tm, td := t.Date()
	if ty != y || tm != m || td != d || t.Hour() != hour || t.Minute() != minute {
		return time.Time{}, false
	}
	// Check standard 1h (and rare 30m, e.g. Australia/Lord_Howe) fall-back shifts.
	for _, shift := range []time.Duration{time.Hour, 30 * time.Minute} {
		earlier := t.Add(-shift).In(loc)
		ey, em, ed := earlier.Date()
		if ey == y && em == m && ed == d && earlier.Hour() == hour && earlier.Minute() == minute {
			return earlier, true
		}
	}
	return t, true
}

func civilDaysInMonth(y int, m time.Month) int {
	// Day 0 of next month is the last day of month m.
	return time.Date(y, m+1, 0, 12, 0, 0, 0, time.UTC).Day()
}

func nextCivilDate(y int, m time.Month, d int) (int, time.Month, int) {
	next := time.Date(y, m, d+1, 12, 0, 0, 0, time.UTC)
	return next.Date()
}

func parseCronField(field string, minVal, maxVal int, isDOW bool) (uint64, bool, error) {
	if field == "" {
		return 0, false, errors.New("empty field")
	}
	isWild := field == "*"
	var mask uint64
	parts := strings.Split(field, ",")
	for _, part := range parts {
		if part == "" {
			return 0, false, errors.New("empty list element")
		}
		step := 1
		rangeExpr := part
		if strings.Contains(part, "/") {
			pieces := strings.Split(part, "/")
			if len(pieces) != 2 || pieces[0] == "" || pieces[1] == "" {
				return 0, false, fmt.Errorf("malformed step %q", part)
			}
			rangeExpr = pieces[0]
			parsedStep, err := parseStrictCronInt(pieces[1])
			if err != nil || parsedStep <= 0 || parsedStep > (maxVal-minVal+1) {
				return 0, false, fmt.Errorf("invalid step %q", pieces[1])
			}
			step = parsedStep
		}

		var start, end int
		switch {
		case rangeExpr == "*":
			start = minVal
			end = maxVal
			if isDOW {
				// Avoid matching Sunday twice as both 0 and 7 with steps like */2.
				end = 6
			}
		case strings.Contains(rangeExpr, "-"):
			bounds := strings.Split(rangeExpr, "-")
			if len(bounds) != 2 || bounds[0] == "" || bounds[1] == "" {
				return 0, false, fmt.Errorf("malformed range %q", rangeExpr)
			}
			var err error
			start, err = parseStrictCronInt(bounds[0])
			if err != nil {
				return 0, false, fmt.Errorf("invalid range start %q", bounds[0])
			}
			end, err = parseStrictCronInt(bounds[1])
			if err != nil {
				return 0, false, fmt.Errorf("invalid range end %q", bounds[1])
			}
			if start < minVal || end > maxVal || start > end {
				return 0, false, fmt.Errorf("range %q out of bounds [%d..%d]", rangeExpr, minVal, maxVal)
			}
		default:
			v, err := parseStrictCronInt(rangeExpr)
			if err != nil || v < minVal || v > maxVal {
				return 0, false, fmt.Errorf("value %q out of bounds [%d..%d]", rangeExpr, minVal, maxVal)
			}
			start = v
			if strings.Contains(part, "/") {
				end = maxVal
				if isDOW {
					end = 6
				}
			} else {
				end = v
			}
		}

		for v := start; v <= end; v += step {
			bit := v
			if isDOW && bit == 7 {
				bit = 0
			}
			mask |= uint64(1) << uint(bit)
		}
	}
	if mask == 0 {
		return 0, false, errors.New("field matches no values")
	}
	return mask, isWild, nil
}

func parseStrictCronInt(s string) (int, error) {
	if s == "" || len(s) > 2 {
		return 0, errors.New("invalid integer")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("non-digit character")
		}
	}
	return strconv.Atoi(s)
}
