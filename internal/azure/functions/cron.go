package functions

import (
	"math/bits"
	"strconv"
	"strings"
	"time"
)

// schedule is an NCRONTAB expression: second, minute, hour, day, month and day
// of the week. A bit stands for each value. All of the fields must match.
type schedule [6]uint64

var fields = [6]struct {
	low, high int
	names     string
}{{0, 59, ""}, {0, 59, ""}, {0, 23, ""}, {1, 31, ""}, {1, 12, "janfebmaraprmayjunjulaugsepoctnovdec"}, {0, 6, "sunmontuewedthufrisat"}}

// parseSchedule reads an expression with six fields, or with five, whose second
// is 0.
func parseSchedule(text string) (schedule, bool) {
	var s schedule
	parts := strings.Fields(text)
	if len(parts) == 5 {
		parts = append([]string{"0"}, parts...)
	}
	if len(text) > 200 || len(parts) != 6 {
		return s, false
	}
	for i, part := range parts {
		for _, item := range strings.Split(part, ",") {
			span, step, stepped := strings.Cut(item, "/")
			first, last, ranged := strings.Cut(span, "-")
			low, high, every, ok := fields[i].low, fields[i].high, 1, true
			if stepped {
				n, err := strconv.Atoi(step)
				if every = n; err != nil || n < 1 || n > 60 {
					return s, false
				}
			}
			if span != "*" {
				if low, ok = value(i, first); !ok {
					return s, false
				}
				if ranged {
					high, ok = value(i, last)
				} else if !stepped {
					high = low
				}
			}
			if !ok || low > high {
				return s, false
			}
			for n := low; n <= high; n += every {
				s[i] |= 1 << n
			}
		}
	}
	return s, true
}

func value(field int, text string) (int, bool) {
	f := fields[field]
	if len(text) == 3 && f.names != "" {
		if at := strings.Index(f.names, strings.ToLower(text)); at >= 0 && at%3 == 0 {
			return f.low + at/3, true
		}
	}
	n, err := strconv.Atoi(text)
	return n, err == nil && n >= f.low && n <= f.high
}

func (s schedule) has(field, n int) bool { return s[field]&(1<<n) != 0 }

// next is the first time after a time that fits, in UTC. It is zero when none
// comes within eight years, as for February 30.
func (s schedule) next(after time.Time) time.Time {
	t := after.UTC().Truncate(time.Second).Add(time.Second)
	for limit := t.AddDate(8, 0, 1); t.Before(limit); {
		day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		if s.has(3, t.Day()) && s.has(4, int(t.Month())) && s.has(5, int(t.Weekday())) {
			for hour := t.Hour(); hour < 24; hour++ {
				if !s.has(2, hour) {
					continue
				}
				minute, second := 0, 0
				if hour == t.Hour() {
					minute, second = t.Minute(), t.Second()
				}
				for ; minute < 60; minute, second = minute+1, 0 {
					if rest := s[0] >> second; s.has(1, minute) && rest != 0 {
						return day.Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute + time.Duration(second+bits.TrailingZeros64(rest))*time.Second)
					}
				}
			}
		}
		t = day.AddDate(0, 0, 1)
	}
	return time.Time{}
}
