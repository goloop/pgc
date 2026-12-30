package pgtype

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var errTime = errors.New("invalid ISO date or timestamp")

// parseTime accepts ISO output including BC dates, years beyond 9999 and
// historical time zones whose offsets have seconds. A timestamp without a
// zone is a wall reading. A timestamp with one represents an instant.
func parseTime(id uint32, s string) (time.Time, error) {
	s, bc := strings.CutSuffix(s, " BC")
	y, rest, ok := strings.Cut(s, "-")
	if !ok || len(y) < 4 || len(y) > 7 || len(rest) < 5 || rest[2] != '-' {
		return time.Time{}, errTime
	}
	year, err := strconv.Atoi(y)
	// No PostgreSQL date or timestamp reaches beyond the date type's
	// upper bound, even with a time zone offset.
	if err != nil || year < 1 || year > 5_874_897 || y[0] == '+' {
		return time.Time{}, errTime
	}
	if bc {
		year = 1 - year
	}
	month, day := pair(rest), pair(rest[3:])
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return time.Time{}, errTime
	}
	rest = rest[5:]
	var h, m, sec, ns, offset int
	if id != date {
		if len(rest) < 9 || rest[0] != ' ' || rest[3] != ':' || rest[6] != ':' {
			return time.Time{}, errTime
		}
		h, m, sec = pair(rest[1:]), pair(rest[4:]), pair(rest[7:])
		if h < 0 || h > 23 || m < 0 || m > 59 || sec < 0 || sec > 59 {
			return time.Time{}, errTime
		}
		rest = rest[9:]
		if strings.HasPrefix(rest, ".") {
			rest = rest[1:]
			factor := 100_000_000
			for len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9' {
				if factor == 0 {
					return time.Time{}, errTime
				}
				ns += int(rest[0]-'0') * factor
				rest = rest[1:]
				factor /= 10
			}
			if factor == 100_000_000 {
				return time.Time{}, errTime
			}
		}
	}
	if id == timestamptz {
		offset, err = parseOffset(rest)
		if err != nil {
			return time.Time{}, err
		}
	} else if rest != "" {
		return time.Time{}, errTime
	}

	t := time.Date(year, time.Month(month), day, h, m, sec, ns, time.UTC)
	if t.Day() != day {
		return time.Time{}, errTime
	}
	return t.Add(-time.Duration(offset) * time.Second), nil
}

// quickTime reads the layout the server uses for almost every value: a
// four-digit year, up to six fractional digits and a whole-hour offset.
// It declines anything else, valid or not, and parseTime decides.
func quickTime(id uint32, p []byte) (time.Time, bool) {
	if len(p) < 19 || p[4] != '-' || p[7] != '-' || p[10] != ' ' || p[13] != ':' || p[16] != ':' {
		return time.Time{}, false
	}
	century, short := digits(p[0], p[1]), digits(p[2], p[3])
	month, day := digits(p[5], p[6]), digits(p[8], p[9])
	h, m, sec := digits(p[11], p[12]), digits(p[14], p[15]), digits(p[17], p[18])
	// digits reports an error as a value above every limit.
	if century > 99 || short > 99 || month-1 > 11 || day-1 > 30 || h > 23 || m > 59 || sec > 59 {
		return time.Time{}, false
	}
	year := int64(century*100 + short)
	if year == 0 || day > 28 && day > monthDays(year, month) {
		return time.Time{}, false
	}
	rest := p[19:]
	var ns int64
	if len(rest) > 1 && rest[0] == '.' {
		rest = rest[1:]
		unit := int64(time.Second)
		for len(rest) > 0 && rest[0]-'0' <= 9 {
			if unit == int64(time.Microsecond) {
				return time.Time{}, false
			}
			unit /= 10
			ns += int64(rest[0]-'0') * unit
			rest = rest[1:]
		}
		if unit == int64(time.Second) {
			return time.Time{}, false
		}
	}
	var offset int64
	if id == timestamptz {
		if len(rest) != 3 || rest[0] != '+' && rest[0] != '-' {
			return time.Time{}, false
		}
		hours := digits(rest[1], rest[2])
		if hours > 23 {
			return time.Time{}, false
		}
		offset = int64(hours) * 3600
		if rest[0] == '-' {
			offset = -offset
		}
	} else if len(rest) != 0 {
		return time.Time{}, false
	}
	// Count days from a year starting in March, so a leap day comes last.
	mon := int64(month)
	if mon <= 2 {
		year--
		mon += 12
	}
	days := 365*year + year/4 - year/100 + year/400 + (153*(mon-3)+2)/5 + int64(day) - 1 - 719468
	return time.Unix(days*86400+int64(h*3600+m*60+sec)-offset, ns).UTC(), true
}

func monthDays(year int64, month uint) uint {
	switch month {
	case 2:
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			return 29
		}
		return 28
	case 4, 6, 9, 11:
		return 30
	}
	return 31
}

// digits reads two decimal digits, or returns a value above 99.
func digits(a, b byte) uint {
	a, b = a-'0', b-'0'
	if a > 9 || b > 9 {
		return 255
	}
	return uint(a)*10 + uint(b)
}

func pair(s string) int {
	if len(s) < 2 || s[0] < '0' || s[0] > '9' || s[1] < '0' || s[1] > '9' {
		return -1
	}
	return int(s[0]-'0')*10 + int(s[1]-'0')
}

func parseOffset(s string) (int, error) {
	if len(s) != 3 && len(s) != 6 && len(s) != 9 {
		return 0, errTime
	}
	if s[0] != '+' && s[0] != '-' {
		return 0, errTime
	}
	h, m, sec := pair(s[1:]), 0, 0
	if len(s) >= 6 {
		if s[3] != ':' {
			return 0, errTime
		}
		m = pair(s[4:])
	}
	if len(s) == 9 {
		if s[6] != ':' {
			return 0, errTime
		}
		sec = pair(s[7:])
	}
	if h < 0 || h > 23 || m < 0 || m > 59 || sec < 0 || sec > 59 {
		return 0, errTime
	}
	offset := 3600*h + 60*m + sec
	if s[0] == '-' {
		offset = -offset
	}
	return offset, nil
}

func formatTime(id uint32, t time.Time) []byte {
	// Keep the microsecond containing t, including before the Unix epoch.
	// Rounding on the server can advance a version or cross midnight.
	switch id {
	case timestamp, timestamptz, timeOID, timetz:
		t = t.Truncate(time.Microsecond)
	}
	const clock = "15:04:05.999999999"
	switch id {
	case timeOID:
		return t.AppendFormat(nil, clock)
	case timetz:
		return t.AppendFormat(nil, clock+"-07:00:00")
	case timestamptz:
		t = t.UTC()
	}
	// PostgreSQL has no year zero. Format the year separately to preserve
	// February 29 even when the corresponding positive year is not a leap year.
	year := t.Year()
	bc := year <= 0
	if bc {
		year = 1 - year
	}
	b := fmt.Appendf(nil, "%04d", year)
	b = t.AppendFormat(b, "-01-02")
	if id != date {
		b = t.AppendFormat(b, " "+clock)
		if id != timestamp {
			b = t.AppendFormat(b, "-07:00:00")
		}
	}
	if bc {
		b = append(b, " BC"...)
	}
	return b
}
