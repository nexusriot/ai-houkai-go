package transcripts

import (
	"math"
	"math/big"
	"strings"
	"time"
	"unicode/utf8"
)

// timestamp reads an authored time: epoch seconds, epoch milliseconds or an
// ISO 8601 string. Anything else is no time at all.
func timestamp(v any) *float64 {
	var f float64
	switch v := v.(type) {
	case integer:
		n, _ := asInt(v)
		f, _ = new(big.Float).SetInt(n).Float64()
	case float64:
		f = v
	case string:
		t, ok := parseISO(strings.ReplaceAll(v, "Z", "+00:00"))
		if !ok {
			return nil
		}
		return &t
	default:
		return nil
	}
	if !(f > 0) {
		return nil
	}
	if f > 1e11 {
		f /= 1000
	}
	return &f
}

// parseISO is datetime.fromisoformat(s).timestamp() with UTC as the default
// zone. time.Parse cannot stand in: Python also takes the basic format, week
// dates, partial times, any separator and zone offsets with seconds.
func parseISO(s string) (float64, bool) {
	if len(s) < 7 {
		return 0, false
	}
	cut := isoDateLen(s)
	if cut < 0 || cut > len(s) {
		return 0, false
	}
	day, ok := isoDate(s[:cut])
	if !ok {
		return 0, false
	}
	var clock, zone int64 // microseconds
	if rest := s[cut:]; rest != "" {
		_, size := utf8.DecodeRuneInString(rest)
		if clock, zone, ok = isoTime(rest[size:]); !ok {
			return 0, false
		}
	}
	// Rounded once from the exact value, as timedelta.total_seconds does.
	micros := day.Unix()*1e6 + clock - zone
	f, _ := big.NewRat(micros, 1e6).Float64()
	return f, true
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// isoDateLen finds where the date ends, resolving the ambiguous week forms
// the way CPython does. -1 means no date can be read.
func isoDateLen(s string) int {
	n := len(s)
	if n == 7 {
		return 7
	}
	if s[4] == '-' {
		if s[5] != 'W' {
			return 10
		}
		if n > 8 && s[8] == '-' {
			if n == 9 {
				return -1
			}
			if n > 10 && isDigit(s[10]) {
				return 8 // YYYY-Www-HH: the dash is the separator
			}
			return 10
		}
		return 8
	}
	if s[4] != 'W' {
		return 8
	}
	pos := 7
	for pos < n && isDigit(s[pos]) {
		pos++
	}
	if pos < 9 {
		return pos
	}
	if pos%2 == 0 {
		return 7
	}
	return 8
}

// digits reads exactly n ASCII digits at the start of s.
func digits(s string, n int) (int, bool) {
	if len(s) < n {
		return 0, false
	}
	v := 0
	for i := 0; i < n; i++ {
		if !isDigit(s[i]) {
			return 0, false
		}
		v = v*10 + int(s[i]-'0')
	}
	return v, true
}

func isoDate(s string) (time.Time, bool) {
	none := time.Time{}
	year, ok := digits(s, 4)
	if !ok || year < 1 {
		return none, false
	}
	rest := s[4:]
	sep := rest[0] == '-'
	if sep {
		rest = rest[1:]
	}
	if rest[0] == 'W' {
		week, ok := digits(rest[1:], 2)
		if !ok {
			return none, false
		}
		weekday := 1
		if rest = rest[3:]; rest != "" {
			if (rest[0] == '-') != sep {
				return none, false
			}
			if sep {
				rest = rest[1:]
			}
			if weekday, ok = digits(rest, 1); !ok || len(rest) != 1 {
				return none, false
			}
		}
		if week < 1 || weekday < 1 || weekday > 7 {
			return none, false
		}
		// 4 January is always in week 1.
		jan4 := time.Date(year, 1, 4, 0, 0, 0, 0, time.UTC)
		monday := jan4.AddDate(0, 0, -(int(jan4.Weekday())+6)%7+(week-1)*7)
		if y, w := monday.ISOWeek(); y != year || w != week {
			return none, false // the year has no week 53
		}
		day := monday.AddDate(0, 0, weekday-1)
		return day, day.Year() >= 1 && day.Year() <= 9999
	}
	month, ok := digits(rest, 2)
	if !ok {
		return none, false
	}
	rest = rest[2:]
	if (rest != "" && rest[0] == '-') != sep {
		return none, false
	}
	if sep {
		rest = rest[1:]
	}
	day, ok := digits(rest, 2)
	if !ok || len(rest) != 2 {
		return none, false
	}
	t := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	return t, t.Day() == day && int(t.Month()) == month
}

// isoTime reads a time of day and its UTC offset, both in microseconds.
func isoTime(s string) (clock, zone int64, ok bool) {
	at := strings.IndexAny(s, "+-")
	hms := s
	if at >= 0 {
		hms = s[:at]
	}
	h, m, sec, us, ok := isoClock(hms)
	if !ok || h > 23 || m > 59 || sec > 59 {
		return 0, 0, false
	}
	clock = micros(h, m, sec, us)
	if at < 0 {
		return clock, 0, true
	}
	h, m, sec, us, ok = isoClock(s[at+1:])
	zone = micros(h, m, sec, us)
	if !ok || zone >= 24*3600*1e6 {
		return 0, 0, false
	}
	if s[at] == '-' {
		zone = -zone
	}
	return clock, zone, true
}

func micros(h, m, s, us int) int64 {
	return int64(h*3600+m*60+s)*1e6 + int64(us)
}

// isoClock reads HH[:MM[:SS[.f+]]], with or without the colons.
func isoClock(s string) (h, m, sec, us int, ok bool) {
	var part [3]int
	sep := false
	for i := range part {
		if part[i], ok = digits(s, 2); !ok {
			return 0, 0, 0, 0, false
		}
		s = s[2:]
		if i == 0 {
			sep = s != "" && s[0] == ':'
		}
		if s == "" || i == 2 {
			break
		}
		if sep {
			if s[0] != ':' {
				return 0, 0, 0, 0, false
			}
			s = s[1:]
		}
	}
	if s != "" {
		if s[0] != '.' && s[0] != ',' {
			return 0, 0, 0, 0, false
		}
		s = s[1:]
		n := min(len(s), 6)
		if us, ok = digits(s, n); !ok || n == 0 {
			return 0, 0, 0, 0, false
		}
		us *= int(math.Pow10(6 - n))
		// Digits beyond microseconds are dropped, but must be digits.
		if _, ok = digits(s[n:], len(s)-n); !ok {
			return 0, 0, 0, 0, false
		}
	}
	return part[0], part[1], part[2], us, true
}
