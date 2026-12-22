package types

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	tzCacheMu sync.RWMutex
	tzCache   = map[string]*time.Location{
		"UTC":   time.UTC,
		"GMT":   time.UTC,
		"Z":     time.UTC,
		"LOCAL": time.Local,
	}

	tzAbbrevOffsets = map[string]int{
		"EST":  -5 * 3600,
		"EDT":  -4 * 3600,
		"CST":  -6 * 3600,
		"CDT":  -5 * 3600,
		"MST":  -7 * 3600,
		"MDT":  -6 * 3600,
		"PST":  -8 * 3600,
		"PDT":  -7 * 3600,
		"AKST": -9 * 3600,
		"AKDT": -8 * 3600,
		"HST":  -10 * 3600,
		"CET":  +1 * 3600,
		"CEST": +2 * 3600,
		"EET":  +2 * 3600,
		"IST":  +5*3600 + 1800,
		"JST":  +9 * 3600,
		"AEST": +10 * 3600,
	}
)

// LoadTimezone resolves an IANA timezone name (e.g. "America/Chicago", "America/Phoenix", "UTC"),
// numeric UTC offset (e.g. "-06:00", "+05:30", "-06", "+0900"), "LOCAL", or common abbreviation.
// Results are cached in memory for O(1) repeated lookups during query execution.
func LoadTimezone(name string) (*time.Location, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return time.UTC, nil
	}
	upper := strings.ToUpper(trimmed)

	tzCacheMu.RLock()
	if loc, ok := tzCache[trimmed]; ok {
		tzCacheMu.RUnlock()
		return loc, nil
	}
	if loc, ok := tzCache[upper]; ok {
		tzCacheMu.RUnlock()
		return loc, nil
	}
	tzCacheMu.RUnlock()

	if upper == "DEFAULT" {
		return time.UTC, nil
	}

	// 1. Numeric offset: +HH:MM, -HH:MM, +HHMM, -HHMM, +HH, -HH
	if loc, ok := parseFixedOffsetZone(trimmed); ok {
		tzCacheMu.Lock()
		tzCache[trimmed] = loc
		tzCacheMu.Unlock()
		return loc, nil
	}

	// 2. Standard IANA timezone database via Go stdlib time.LoadLocation
	if loc, err := time.LoadLocation(trimmed); err == nil {
		tzCacheMu.Lock()
		tzCache[trimmed] = loc
		tzCacheMu.Unlock()
		return loc, nil
	}

	// 3. Fallback common timezone abbreviations
	if sec, ok := tzAbbrevOffsets[upper]; ok {
		loc := time.FixedZone(upper, sec)
		tzCacheMu.Lock()
		tzCache[upper] = loc
		tzCacheMu.Unlock()
		return loc, nil
	}

	return nil, fmt.Errorf("unknown timezone %q", name)
}

func parseFixedOffsetZone(s string) (*time.Location, bool) {
	if len(s) < 2 || (s[0] != '+' && s[0] != '-') {
		return nil, false
	}
	sign := 1
	if s[0] == '-' {
		sign = -1
	}
	rest := s[1:]
	var hrs, mins int
	var err error
	if idx := strings.IndexByte(rest, ':'); idx >= 0 {
		hrs, err = strconv.Atoi(rest[:idx])
		if err != nil {
			return nil, false
		}
		mins, err = strconv.Atoi(rest[idx+1:])
		if err != nil {
			return nil, false
		}
	} else if len(rest) == 4 {
		hrs, err = strconv.Atoi(rest[:2])
		if err != nil {
			return nil, false
		}
		mins, err = strconv.Atoi(rest[2:])
		if err != nil {
			return nil, false
		}
	} else if len(rest) == 1 || len(rest) == 2 {
		hrs, err = strconv.Atoi(rest)
		if err != nil {
			return nil, false
		}
	} else {
		return nil, false
	}
	if hrs < 0 || hrs > 14 || mins < 0 || mins >= 60 {
		return nil, false
	}
	sec := sign * (hrs*3600 + mins*60)
	canonical := fmt.Sprintf("%c%02d:%02d", s[0], hrs, mins)
	return time.FixedZone(canonical, sec), true
}

// ParseTimestampInZone parses a SQL timestamp/timestamptz literal.
// Supports RFC3339 offsets, PostgreSQL "YYYY-MM-DD HH:MM:SS+HH[:MM]" offsets,
// trailing IANA/abbreviation timezone names ("2026-12-14 16:00:00 America/Chicago"),
// and zone-less timestamps (interpreted in defaultLoc, defaulting to UTC).
func ParseTimestampInZone(s string, defaultLoc *time.Location) (time.Time, error) {
	t, err := parseTimestampInZone(s, defaultLoc)
	if err == nil {
		err = checkTimestampRange(t)
	}
	if err != nil {
		return time.Time{}, err
	}
	return t, nil
}

// checkTimestampRange rejects instants that do not fit in 64-bit Unix nanoseconds (about
// 1677-09-21 to 2262-04-11); time.Time.UnixNano silently wraps outside that range.
func checkTimestampRange(t time.Time) error {
	if !time.Unix(0, t.UnixNano()).Equal(t) {
		return fmt.Errorf("%w: %s", ErrTimestampOutOfRange, t.Format("2006-01-02 15:04:05"))
	}
	return nil
}

// TimestampFromUnix builds a TIMESTAMPTZ from Unix seconds and nanoseconds with range checking.
func TimestampFromUnix(sec, nsec int64, displayTZ string) (Value, error) {
	t := time.Unix(sec, nsec)
	if err := checkTimestampRange(t); err != nil {
		return NullValue(), err
	}
	return TimestamptzValue(t.UTC(), displayTZ), nil
}

func parseTimestampInZone(s string, defaultLoc *time.Location) (time.Time, error) {
	if defaultLoc == nil {
		defaultLoc = time.UTC
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, fmt.Errorf("cannot parse empty timestamp")
	}

	// 1. Formats containing an explicit numeric timezone offset or 'Z'
	offsetFormats := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05.999999999-0700",
		"2006-01-02 15:04:05-0700",
		"2006-01-02 15:04:05.999999999-07",
		"2006-01-02 15:04:05-07",
		"2006-01-02T15:04:05.999999999-0700",
		"2006-01-02T15:04:05-0700",
		"2006-01-02T15:04:05-07",
	}
	for _, layout := range offsetFormats {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}

	// 2. Formats with a trailing space-separated timezone name (e.g., "2026-12-14 16:00:00 America/Chicago")
	if lastSpace := strings.LastIndexByte(s, ' '); lastSpace > 10 {
		prefix := strings.TrimSpace(s[:lastSpace])
		tzPart := strings.TrimSpace(s[lastSpace+1:])
		if loc, err := LoadTimezone(tzPart); err == nil {
			if t, perr := parseWallClockInLoc(prefix, loc); perr == nil {
				return t.UTC(), nil
			}
		}
	}

	// 3. Wall-clock formats without an explicit zone -> interpret in defaultLoc
	if t, err := parseWallClockInLoc(s, defaultLoc); err == nil {
		return t.UTC(), nil
	}

	return time.Time{}, fmt.Errorf("cannot parse timestamp %q", s)
}

func parseWallClockInLoc(s string, loc *time.Location) (time.Time, error) {
	wallFormats := []string{
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04",
		"2006-01-02",
	}
	for _, layout := range wallFormats {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse wall-clock timestamp %q", s)
}

// ParseTimestamp parses a SQL timestamp literal using UTC as the default zone.
func ParseTimestamp(s string) (time.Time, error) {
	return ParseTimestampInZone(s, time.UTC)
}

// TimestamptzValue constructs a timezone-aware TIMESTAMPTZ Value storing exact UTC Unix nanos
// and optional display timezone name (empty defaults to UTC).
func TimestamptzValue(t time.Time, displayTZ string) Value {
	return Value{Type: TypeTimestamptz, Int: t.UTC().UnixNano(), Str: displayTZ}
}

// TimestamptzNanosValue constructs a TIMESTAMPTZ Value from UTC Unix nanos.
func TimestamptzNanosValue(ns int64, displayTZ string) Value {
	return Value{Type: TypeTimestamptz, Int: ns, Str: displayTZ}
}

// WithDisplayZone stamps a TIMESTAMPTZ Value with a display timezone name (does not alter the UTC instant).
func (v Value) WithDisplayZone(tzName string) Value {
	if v.Type != TypeTimestamptz {
		return v
	}
	v.Str = tzName
	return v
}

// AsTimeInLoc returns the time.Time represented by a TypeTimestamp or TypeTimestamptz in loc.
func (v Value) AsTimeInLoc(defaultLoc *time.Location) time.Time {
	if v.Type == TypeTimestamptz {
		loc := defaultLoc
		if v.Str != "" {
			if l, err := LoadTimezone(v.Str); err == nil {
				loc = l
			}
		}
		if loc == nil {
			loc = time.UTC
		}
		return time.Unix(0, v.Int).In(loc)
	}
	return time.Unix(0, v.Int).UTC()
}

// ApplyAtTimeZone implements PostgreSQL `expr AT TIME ZONE zone` semantics:
//   - TIMESTAMPTZ AT TIME ZONE zone -> TIMESTAMP (wall-clock time in zone, without offset)
//   - TIMESTAMP   AT TIME ZONE zone -> TIMESTAMPTZ (interprets wall-clock time as being in zone, returning exact UTC instant)
func ApplyAtTimeZone(v Value, tzName string, sessionLoc *time.Location) (Value, error) {
	if v.IsNull() {
		return NullValue(), nil
	}
	loc, err := LoadTimezone(tzName)
	if err != nil {
		return NullValue(), err
	}

	// If text literal, parse it first!
	if v.Type == TypeText {
		// Check if string has an explicit timezone offset/name -> treat as TIMESTAMPTZ, else TIMESTAMP
		if hasExplicitZone(v.Str) {
			t, err := ParseTimestampInZone(v.Str, time.UTC)
			if err != nil {
				return NullValue(), err
			}
			v = TimestamptzValue(t, "")
		} else {
			t, err := parseWallClockInLoc(strings.TrimSpace(v.Str), time.UTC)
			if err == nil {
				err = checkTimestampRange(t)
			}
			if err != nil {
				return NullValue(), err
			}
			v = TimestampValue(t)
		}
	}

	switch v.Type {
	case TypeTimestamptz:
		// Convert UTC instant -> wall-clock local time in loc, returned as TIMESTAMP (without time zone)!
		localT := time.Unix(0, v.Int).In(loc)
		wallAsUTC := time.Date(
			localT.Year(), localT.Month(), localT.Day(),
			localT.Hour(), localT.Minute(), localT.Second(), localT.Nanosecond(),
			time.UTC,
		)
		return TimestampValue(wallAsUTC), nil

	case TypeTimestamp:
		// Interpret wall-clock fields as local time in loc -> exact UTC instant as TIMESTAMPTZ!
		wall := time.Unix(0, v.Int).UTC()
		zoned := time.Date(
			wall.Year(), wall.Month(), wall.Day(),
			wall.Hour(), wall.Minute(), wall.Second(), wall.Nanosecond(),
			loc,
		)
		dispTZ := ""
		if sessionLoc != nil && sessionLoc != time.UTC {
			dispTZ = sessionLoc.String()
		}
		return TimestamptzValue(zoned.UTC(), dispTZ), nil

	default:
		return NullValue(), fmt.Errorf("AT TIME ZONE requires TIMESTAMP or TIMESTAMPTZ, got %s", v.Type)
	}
}

func hasExplicitZone(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) == 0 {
		return false
	}
	last := s[len(s)-1]
	if last == 'Z' || last == 'z' {
		return true
	}
	// Check trailing +HH:MM / -HH:MM / +HH / -HH after time portion (position > 10)
	if len(s) > 10 {
		tail := s[10:]
		if strings.ContainsAny(tail, "+-") {
			return true
		}
		if idx := strings.LastIndexByte(s, ' '); idx > 10 {
			if _, err := LoadTimezone(s[idx+1:]); err == nil {
				return true
			}
		}
	}
	return false
}
