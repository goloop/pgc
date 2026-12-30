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
