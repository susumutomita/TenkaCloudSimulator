package cloudscheduler

import (
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // the zones do not depend on the host

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// cron is a schedule in the unix-cron format, a set of bits for each field:
// https://docs.cloud.google.com/scheduler/docs/configuring/cron-job-schedules
type cron struct {
	minutes, hours, days, months, weekdays uint64
	anyDay, anyWeekday                     bool
	zone                                   *time.Location
}

const (
	maxSchedule = 500
	maxZone     = 64
	// The longest time between two runs: a schedule for February 29 waits eight years around 2100.
	longestGap = 9 * 366 * 24 * time.Hour
)

var (
	monthNames   = []string{"JAN", "FEB", "MAR", "APR", "MAY", "JUN", "JUL", "AUG", "SEP", "OCT", "NOV", "DEC"}
	weekdayNames = []string{"SUN", "MON", "TUE", "WED", "THU", "FRI", "SAT"}
)

func parseCron(schedule, zone string) (*cron, error) {
	if len(schedule) > maxSchedule {
		return nil, rest.Invalid("Job.schedule is longer than %d characters.", maxSchedule)
	}
	fields := strings.Fields(schedule)
	if len(fields) != 5 {
		return nil, rest.Invalid("Job.schedule must have the five fields of the unix-cron format, such as \"*/5 * * * *\". The simulator does not read English-like schedules.")
	}
	c := &cron{anyDay: fields[2] == "*", anyWeekday: fields[4] == "*"}
	for i, field := range []struct {
		name        string
		first, last int
		names       []string
		bits        *uint64
	}{{"minute", 0, 59, nil, &c.minutes}, {"hour", 0, 23, nil, &c.hours}, {"day of the month", 1, 31, nil, &c.days}, {"month", 1, 12, monthNames, &c.months}, {"day of the week", 0, 7, weekdayNames, &c.weekdays}} {
		bits, ok := parseField(fields[i], field.first, field.last, field.names)
		if !ok {
			return nil, rest.Invalid("Job.schedule: %.64q is not a valid %s. It must be *, a value, a range or a list of them, from %d to %d. A step can follow * and a range.", fields[i], field.name, field.first, field.last)
		}
		*field.bits = bits
	}
	c.weekdays |= c.weekdays >> 7 // 7 is Sunday as well.
	switch {
	case zone == "" || strings.EqualFold(zone, "utc"):
		c.zone = time.UTC
	default:
		var err error
		// Local would be the zone of the host.
		if len(zone) > maxZone || zone == "Local" {
			err = strconv.ErrRange
		} else {
			c.zone, err = time.LoadLocation(zone)
		}
		if err != nil {
			return nil, rest.Invalid("Job.timeZone must be a name of the tz database, such as \"Asia/Tokyo\".")
		}
	}
	return c, nil
}

// parseField reads a field with values from first to last. names are those of
// the values from first on.
func parseField(text string, first, last int, names []string) (bits uint64, ok bool) {
	value := func(text string) (int, bool) {
		for i, name := range names {
			if text == name {
				return first + i, true
			}
		}
		n, err := strconv.Atoi(text)
		return n, err == nil && len(text) <= 2 && text[0] != '+' && n >= first && n <= last
	}
	for part := range strings.SplitSeq(text, ",") {
		span, rate, stepped := strings.Cut(part, "/")
		from, to, ranged := strings.Cut(span, "-")
		step, low, high := 1, first, last
		if stepped {
			n, err := strconv.Atoi(rate)
			if err != nil || len(rate) > 2 || rate[0] == '+' || n < 1 || n > last || !ranged && span != "*" {
				return 0, false
			}
			step = n
		}
		if span != "*" {
			if low, ok = value(from); !ok {
				return 0, false
			}
			if high = low; ranged {
				if high, ok = value(to); !ok || low >= high {
					return 0, false
				}
			}
		} else if last == 7 {
			high = 6 // Seven would repeat Sunday, a step away from Saturday.
		}
		for n := low; n <= high; n += step {
			bits |= 1 << n
		}
	}
	return bits, true
}

// next returns the first time after a time at which the wall clock of the zone
// matches, or false with the end of the search. A time that daylight saving
// skips does not come, and one that it repeats comes twice.
func (c *cron) next(after time.Time) (time.Time, bool) {
	has := func(bits uint64, n int) bool { return bits&(1<<n) != 0 }
	t := after.Truncate(time.Minute).Add(time.Minute)
	end := after.Add(longestGap)
	for t.Before(end) {
		wall := t.In(c.zone)
		year, month, day := wall.Date()
		skip := t
		switch {
		case !has(c.months, int(month)):
			skip = time.Date(year, month+1, 1, 0, 0, 0, 0, c.zone)
		case !c.onDay(has(c.days, day), has(c.weekdays, int(wall.Weekday()))):
			skip = time.Date(year, month, day+1, 0, 0, 0, 0, c.zone)
		case !has(c.hours, wall.Hour()):
			skip = t.Add(time.Duration(60-wall.Minute()) * time.Minute)
		case !has(c.minutes, wall.Minute()):
			skip = t.Add(time.Minute)
		default:
			return t.UTC(), true
		}
		if !skip.After(t) { // The clock skips the midnight.
			skip = t.Add(time.Hour)
		}
		t = skip
	}
	return end, false
}

// onDay joins the two fields of days: each restricts, and a day that one of
// two restricted fields names is enough.
func (c *cron) onDay(day, weekday bool) bool {
	if c.anyDay || c.anyWeekday {
		return day && weekday
	}
	return day || weekday
}
