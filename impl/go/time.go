package jed

import (
	"math"
	"strconv"
	"strings"
)

// The `time` time-of-day type — parsing, rendering, typmod rounding, and the wrap arithmetic
// (spec/design/time.md). A value is an int64 count of microseconds since midnight,
// 0 ..= 86_400_000_000; the top value is 24:00:00, a distinct end-of-day time. The field readers
// are timestamp's (spec/design/timestamp.md §3), so the digit and whitespace rules cannot drift
// between the datetime types.

// microsPerDay (interval.go) is the microseconds in one day — the exclusive bound of arithmetic
// results and the value of 24:00:00.

// maxTimePrecision is the largest time(p) precision; a larger declared precision is reduced to it.
const maxTimePrecision uint8 = 6

// isValidTime reports whether micros is a valid stored time (0 ..= 24:00:00). A reader rejects any
// other value as XX001 (spec/design/time.md §5).
func isValidTime(micros int64) bool {
	return micros >= 0 && micros <= microsPerDay
}

func badTimeInput() error {
	return invalidDatetime("invalid input syntax for type time")
}

// parseTime parses a time input string (spec/design/time.md §2): `[date ' '] H:M[:S[.frac]]`, an
// optional numeric offset (validated, ignored) and an optional trailing era (ignored), or the
// constant `allballs`. Malformed syntax traps 22007; a field out of range 22008.
func parseTime(input string) (int64, error) {
	s := trimASCIIWS(input)
	low := strings.ToLower(s)
	if low == "allballs" {
		return 0, nil
	}

	// Trailing era ` BC` / ` AD` (case-insensitive): accepted and unused, as in PostgreSQL.
	bc := false
	body := s
	if strings.HasSuffix(low, " bc") {
		bc = true
		body = trimASCIIWS(s[:len(s)-3])
	} else if strings.HasSuffix(low, " ad") {
		body = trimASCIIWS(s[:len(s)-3])
	}

	b := body
	i := 0

	// An optional leading date: digits followed by '-'. It is validated as a timestamp's date is,
	// then dropped.
	j := 0
	for j < len(b) && b[j] >= '0' && b[j] <= '9' {
		j++
	}
	if j > 0 && j < len(b) && b[j] == '-' {
		year, err := readUint(b, &i)
		if err != nil {
			return 0, err
		}
		if err := expectByte(b, &i, '-'); err != nil {
			return 0, err
		}
		month, err := readUint(b, &i)
		if err != nil {
			return 0, err
		}
		if err := expectByte(b, &i, '-'); err != nil {
			return 0, err
		}
		day, err := readUint(b, &i)
		if err != nil {
			return 0, err
		}
		if i < len(b) && b[i] == ' ' {
			i++
		} else {
			return 0, badTimeInput() // a date alone has no time
		}
		if year < 1 || year > 999_999 {
			return 0, datetimeFieldOverflow("year out of range")
		}
		if month < 1 || month > 12 {
			return 0, datetimeFieldOverflow("month out of range")
		}
		astro := year
		if bc {
			astro = 1 - year
		}
		if day < 1 || day > daysInMonth(astro, month) {
			return 0, datetimeFieldOverflow("day out of range for month")
		}
	}

	// time: hour ':' minute [ ':' second [ '.' frac ] ]
	hour, err := readUint(b, &i)
	if err != nil {
		return 0, err
	}
	if err := expectByte(b, &i, ':'); err != nil {
		return 0, err
	}
	minute, err := readUint(b, &i)
	if err != nil {
		return 0, err
	}
	var second, micro int64
	if i < len(b) && b[i] == ':' {
		i++
		if second, err = readUint(b, &i); err != nil {
			return 0, err
		}
		if i < len(b) && b[i] == '.' {
			i++
			if micro, err = readFrac(b, &i); err != nil {
				return 0, err
			}
		}
	}

	// optional offset (Z / +HH[:MM[:SS]] / -HH[:MM[:SS]]) — validated, then ignored.
	if i < len(b) {
		switch b[i] {
		case 'Z', 'z':
			i++
		case '+', '-':
			i++
			oh, err := readUint(b, &i)
			if err != nil {
				return 0, err
			}
			var om, os int64
			if i < len(b) && b[i] == ':' {
				i++
				if om, err = readUint(b, &i); err != nil {
					return 0, err
				}
				if i < len(b) && b[i] == ':' {
					i++
					if os, err = readUint(b, &i); err != nil {
						return 0, err
					}
				}
			}
			if oh > 15 || om > 59 || os > 59 {
				return 0, datetimeFieldOverflow("time zone offset out of range")
			}
		default:
			return 0, badTimeInput()
		}
	}
	if i != len(b) {
		return 0, badTimeInput()
	}

	// hour 0..=23, plus 24 with zero minutes, seconds and rounded fraction.
	is24 := hour == 24 && minute == 0 && second == 0 && micro == 0
	if hour > 23 && !is24 {
		return 0, datetimeFieldOverflow("date/time field value out of range")
	}
	if minute > 59 || second > 59 {
		return 0, datetimeFieldOverflow("date/time field value out of range")
	}
	// ≤ 23:59:59 + 1 s of carried fraction = 24:00:00 exactly; never past it.
	return ((hour*60+minute)*60+second)*microsPerSec + micro, nil
}

// renderTime renders a time value as `HH:MM:SS[.ffffff]` (trailing fraction zeros trimmed;
// 24:00:00 at the top of the range).
func renderTime(micros int64) string {
	us := micros % microsPerSec
	secs := micros / microsPerSec
	h, m, s := secs/3600, secs/60%60, secs%60
	var sb strings.Builder
	sb.Grow(15)
	pad2 := func(n int64) {
		if n < 10 {
			sb.WriteByte('0')
		}
		sb.WriteString(strconv.FormatInt(n, 10))
	}
	pad2(h)
	sb.WriteByte(':')
	pad2(m)
	sb.WriteByte(':')
	pad2(s)
	if us != 0 {
		frac := strconv.FormatInt(us, 10)
		frac = strings.Repeat("0", 6-len(frac)) + frac
		sb.WriteByte('.')
		sb.WriteString(strings.TrimRight(frac, "0"))
	}
	return sb.String()
}

// adjustTimeForTypmod rounds a time to precision fractional-second digits — PostgreSQL's
// AdjustTimeForTypmod: half up from midnight (time is never negative, so this is half away from
// zero). May reach 24:00:00; never past it, since every valid input is at most 24:00:00.
func adjustTimeForTypmod(micros int64, precision uint8) int64 {
	if precision >= maxTimePrecision {
		return micros
	}
	scale := int64(1)
	for i := precision; i < maxTimePrecision; i++ {
		scale *= 10
	}
	return (micros + scale/2) / scale * scale
}

// adjustTimeTypmod rounds a time to a time(p) typmod (time.md §4); no typmod (or no precision)
// passes it through.
func adjustTimeTypmod(t int64, tm *temporalTypmod) int64 {
	if tm == nil || tm.Precision == noTemporalPrecision {
		return t
	}
	return adjustTimeForTypmod(t, tm.Precision)
}

// timeAddMicros is t + spanMicros wrapped into one day with a floor modulo (PostgreSQL's
// time_pl_interval). The span is reduced modulo a day first so the sum cannot overflow.
func timeAddMicros(t, spanMicros int64) int64 {
	return floorMod(t+floorMod(spanMicros, microsPerDay), microsPerDay)
}

// timeSubMicros is t − spanMicros wrapped into one day (PostgreSQL's time_mi_interval).
func timeSubMicros(t, spanMicros int64) int64 {
	return floorMod(t-floorMod(spanMicros, microsPerDay), microsPerDay)
}

// timeOfDay is the time of day of a wall-clock instant (µs since the 1970 epoch) — the
// timestamp → time cast.
func timeOfDay(wallMicros int64) int64 {
	return floorMod(wallMicros, microsPerDay)
}

// makeTime builds a time from its fields — PostgreSQL's make_time with float_time_overflows'
// checks (spec/design/time.md §8): hour 0..=24, minute 0..=59, sec rounded to µs in 0 ..= 60 s, and
// the total not past 24:00:00, else 22008. sec folds to µs as make_timestamp's does (one
// correctly-rounded multiply, half away from zero).
func makeTime(hour, minute int64, sec float64) (int64, error) {
	errOut := func() error { return datetimeFieldOverflow("time field value out of range") }
	if hour < 0 || hour > 24 || minute < 0 || minute > 59 {
		return 0, errOut()
	}
	secMicros := math.Round(sec * float64(microsPerSec))
	if math.IsNaN(secMicros) || math.IsInf(secMicros, 0) || secMicros < 0 || secMicros > 60_000_000 {
		return 0, errOut()
	}
	t := ((hour*60+minute)*60)*microsPerSec + int64(secMicros)
	if t > microsPerDay {
		return 0, errOut()
	}
	return t, nil
}
