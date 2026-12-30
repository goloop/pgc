package pgtype

import (
	"math/rand/v2"
	"reflect"
	"testing"
	"time"
)

// The short path may decline a value but must never disagree.
func checkQuick(t *testing.T, id uint32, s string) bool {
	t.Helper()
	quick, ok := quickTime(id, []byte(s))
	if !ok {
		return false
	}
	want, err := parseTime(id, s)
	if err != nil || !reflect.DeepEqual(quick, want) {
		t.Fatalf("%d %q: %v, want %v (%v)", id, s, quick, want, err)
	}
	return true
}

func TestQuickTime(t *testing.T) {
	// Every day of a full Gregorian cycle and both ends of the range.
	for _, from := range []int{1, 1600, 1890, 9600} {
		for d := time.Date(from, 1, 1, 23, 59, 58, 0, time.UTC); d.Year() < from+400 && d.Year() < 10000; d = d.AddDate(0, 0, 1) {
			s := d.Format(time.DateTime)
			if !checkQuick(t, timestamp, s) {
				t.Fatal("declined", s)
			}
		}
	}
	for range 50_000 {
		d := time.Unix(rand.Int64N(250_000_000_000)-62_000_000_000, rand.Int64N(1e9)).UTC()
		offset := time.FixedZone("", (rand.IntN(47)-23)*3600)
		checkQuick(t, timestamptz, d.In(offset).Truncate(time.Microsecond).Format("2006-01-02 15:04:05.999999-07"))
	}
	for _, s := range []string{"", "infinity", "2026-01-01", "2026-01-01 00:00:00.", "2026-01-01 00:00:00.1234567",
		"2026-02-29 00:00:00", "1900-02-29 00:00:00", "2024-02-30 00:00:00", "2026-04-31 00:00:00", "2026-01-32 00:00:00", "2026-13-01 00:00:00", "2026-01-00 00:00:00", "0000-01-01 00:00:00", "10000-01-01 00:00:00",
		"2026-01-01 24:00:00", "2026-01-01 00:60:00", "2026-01-01 00:00:60", "0044-03-15 00:00:00 BC", "2026-01-01T00:00:00",
		"2026-01-01 00:00:00+00", "20x6-01-01 00:00:00", "2026-01-01 00:00:0/"} {
		if _, ok := quickTime(timestamp, []byte(s)); ok {
			t.Errorf("accepted timestamp %q", s)
		}
	}
	for _, s := range []string{"2026-01-01 00:00:00", "2026-01-01 00:00:00+05:45", "2026-01-01 00:00:00+24", "2026-01-01 00:00:00Z"} {
		if _, ok := quickTime(timestamptz, []byte(s)); ok {
			t.Errorf("accepted timestamptz %q", s)
		}
	}
}

func FuzzQuickTime(f *testing.F) {
	f.Add("2026-12-31 23:59:59.123456+02")
	f.Add("0001-01-01 00:00:00-23")
	f.Fuzz(func(t *testing.T, s string) {
		checkQuick(t, timestamp, s)
		checkQuick(t, timestamptz, s)
	})
}

func BenchmarkTimestamptz(b *testing.B) {
	p := []byte("2026-12-31 23:59:59.123456+02")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Decode(timestamptz, p); err != nil {
			b.Fatal(err)
		}
	}
}
